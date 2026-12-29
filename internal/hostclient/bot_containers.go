package hostclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

// Container bots (README, Bots: V2 container turns): a bot whose runtime is container runs each
// turn in a fenced V2 run container of its own (runner.Manager, keyed by the turn's id), not in a
// directory on the host. The host writes the bot's files into the container's /work/bot, starts
// the turn's agent in the container's own Paseo daemon, watches it, and tells the server its final
// answer with the turn's run credential (FinishBotTurn). bot_workspace_collect reads /work/bot
// back and removes the container.

// BotContainerSpec is what a container bot's turn runs in: the run container's image, resources
// and gateway token (Providers, Routes; pdw reaches PDW's tools API with full write access), and
// an optional repository checked out beside /work/bot.
type BotContainerSpec struct {
	Image      string   `json:"image"`
	Repo       string   `json:"repo,omitempty"`
	CPUs       float64  `json:"cpus,omitempty"`
	MemoryMB   int      `json:"memoryMb,omitempty"`
	Providers  []string `json:"providers,omitempty"`
	Routes     []string `json:"routes,omitempty"`
	TTLSeconds int64    `json:"ttlSeconds,omitempty"`
	// Generation counts the turn's earlier starts that failed: each start has a container and a run
	// credential of its own, since a removed container's credential is never minted again.
	Generation int `json:"generation,omitempty"`
	// ClaudeModels are RunContainerCreateArgs.ClaudeModels, for the turn's container.
	ClaudeModels []Model `json:"claudeModels,omitempty"`
}

// BotContainerFinish aliases runner.BotTurnFinish for callers in hostclient, bot, and web.
type BotContainerFinish = runner.BotTurnFinish

// BotContainers is what a host with its runner on (runner.Manager) adds for container bots.
type BotContainers interface {
	// BotDir is the host directory mounted at runner.BotWorkDir in the turn's container.
	BotDir(turnID string) (string, error)
	// FinishBotTurn tells the server the turn's agent finished with finish (answer or error).
	FinishBotTurn(ctx context.Context, turnID string, finish BotContainerFinish) error
}

// BotGateContainers is what it adds for their routines' gates, apart so that a stand-in may lack it.
type BotGateContainers interface {
	// RunBotGate runs a gate in a container of its own, gone when it returns.
	RunBotGate(ctx context.Context, g runner.BotGate) (runner.BotGateExit, error)
}

// runBotContainerGate runs a container bot's gate, command id, in a container of its own with the bot's
// files as they are now. What the gate writes there goes with the container.
func (w *Watcher) runBotContainerGate(ctx context.Context, id string, a BotGateRunArgs) (CommandResult, error) {
	gates, ok := w.RunContainers.(BotGateContainers)
	if !ok {
		return CommandResult{}, errors.New("this host does not run container bots (HOST_RUNNER is off)")
	}
	limit := w.botGateLimit()
	stdout, stderr := &capBuffer{max: botGateMaxOutput}, &capBuffer{max: botGateMaxStderr}
	out, err := gates.RunBotGate(ctx, runner.BotGate{ID: id, BotID: a.BotID, Image: a.Container.Image, Command: a.Command, Routes: a.Container.Routes,
		TTL: time.Duration(a.Container.TTLSeconds) * time.Second, Limit: limit, Stdout: stdout, Stderr: stderr,
		Files: func(dir string) error {
			if err := materializeBotFiles(dir, a.Files, a.KeepFiles); err != nil {
				return err
			}
			main, err := w.existingBotDir(botLane{bot: a.BotID})
			if err != nil || main == "" {
				return err
			}
			return layUnsaved(main, dir)
		}})
	if err != nil {
		return CommandResult{}, fmt.Errorf("the gate's container: %w", err)
	}
	g := botGateResult(out.Code, stdout, stderr, out.Took, limit, out.TimedOut, out.Err)
	return CommandResult{Gate: &g}, nil
}

// botContainerPoll is how often the host looks at a container bot turn's agent by default.
const botContainerPoll = 5 * time.Second

// botContainerWatch bounds how long the host watches one turn (the server's turn timeout is 2h).
const botContainerWatch = 3 * time.Hour

func (w *Watcher) botContainers() (RunContainers, BotContainers, error) {
	rc := w.RunContainers
	bc, ok := rc.(BotContainers)
	if rc == nil || !ok {
		return nil, nil, errors.New("this host does not run container bots (HOST_RUNNER is off)")
	}
	return rc, bc, nil
}

// startBotContainerTurn starts the turn's container, writes the bot's files into its /work/bot
// and starts the turn's agent there; a watcher then reports the agent's answer.
func (w *Watcher) startBotContainerTurn(ctx context.Context, cmd Command, a BotTurnStartArgs) (CommandResult, error) {
	rc, bc, err := w.botContainers()
	if err != nil {
		return CommandResult{}, err
	}
	s := a.Container
	spec := runner.CreateSpec{RunID: a.TurnID, Generation: s.Generation, BotID: a.BotID, Image: s.Image, Repo: s.Repo, Branch: "bot-" + a.TurnID[:8],
		CPUs: s.CPUs, MemoryMB: s.MemoryMB, Providers: s.Providers, Routes: s.Routes, NoRestore: true,
		TTL: time.Duration(s.TTLSeconds) * time.Second, ClaudeModels: PaseoModels(s.ClaudeModels)}
	if _, err := rc.Create(ctx, spec); err != nil {
		return CommandResult{}, fmt.Errorf("the bot turn's container: %w", err)
	}
	res, err := w.startInBotContainer(ctx, cmd, a, rc, bc)
	if err != nil {
		// No agent: the container goes now rather than at the turn's settling.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if _, rerr := rc.Remove(cctx, a.TurnID, false); rerr != nil {
			err = fmt.Errorf("%w (and removing its container: %v)", err, rerr)
		}
		return res, err
	}
	go w.watchBotContainerTurn(a.TurnID, res.AgentID, rc, bc)
	return res, nil
}

func (w *Watcher) startInBotContainer(ctx context.Context, cmd Command, a BotTurnStartArgs, rc RunContainers, bc BotContainers) (CommandResult, error) {
	dir, err := bc.BotDir(a.TurnID)
	if err != nil {
		return CommandResult{}, err
	}
	if err := materializeBotFiles(dir, a.Files, a.KeepFiles); err != nil {
		return CommandResult{}, err
	}
	if main, err := w.existingBotDir(botLane{bot: a.BotID}); err != nil {
		return CommandResult{}, err
	} else if main != "" {
		if err := layUnsaved(main, dir); err != nil {
			return CommandResult{}, err
		}
	}
	if err := materializeImages(dir, a.Attachments); err != nil {
		return CommandResult{}, err
	}
	if err := writeBotFile(dir, botTurnFile, a.TurnID+"\n"); err != nil {
		return CommandResult{}, err
	}
	c, err := rc.Paseo(ctx, a.TurnID)
	if err != nil {
		return CommandResult{}, fmt.Errorf("the bot turn's Paseo daemon: %w", err)
	}
	key := cmp.Or(cmd.IdempotencyKey, cmd.ID)
	ws, err := c.CreateWorkspace(ctx, paseo.CreateWorkspace{Cwd: runner.BotWorkDir, Title: a.Title, IdempotencyKey: key + ":workspace"})
	if err != nil {
		return CommandResult{}, fmt.Errorf("bot workspace: %w", err)
	}
	labels := map[string]string{botLabel: a.BotID, botTurnLabel: a.TurnID}
	maps.Copy(labels, a.Labels)
	// The container's own env has the bot's ids and the agent socket; no host env or login goes in.
	env := botAgentEnv(a, runner.BotWorkDir)
	ag := CreateAgentArgs{WorkspaceID: ws.ID, Cwd: runner.BotWorkDir, Provider: a.Provider, Model: a.Model, Thinking: a.Thinking, Mode: a.Mode,
		Title: a.Title, Prompt: a.Prompt, Labels: labels}
	res, err := createBotAgent(ctx, c, nil, env, ag, key, key+":agent", key+":agent:retry:"+cmd.ID)
	res.WorkspaceID = cmp.Or(res.WorkspaceID, ws.ID)
	if err != nil {
		return res, fmt.Errorf("bot agent: %w", err)
	}
	return res, nil
}

// watchBotContainerTurn waits for the turn's agent to settle (idle twice in a row after it ran),
// then reports its last answer; an agent that errors or closes fails the turn.
func (w *Watcher) watchBotContainerTurn(turnID, agentID string, rc RunContainers, bc BotContainers) {
	ctx, cancel := context.WithTimeout(context.Background(), botContainerWatch)
	defer cancel()
	idle := 0
	t := time.NewTicker(cmp.Or(w.BotContainerPoll, botContainerPoll))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c, err := rc.Paseo(ctx, turnID)
		if err != nil {
			if errors.Is(err, runner.ErrNoRun) {
				return // collected and removed
			}
			continue
		}
		ag, err := c.InspectAgent(ctx, agentID)
		if err != nil || ag == nil {
			continue
		}
		switch ag.Status {
		case "error":
			var finish BotContainerFinish
			if tl, terr := c.Timeline(ctx, agentID, nil); terr == nil {
				finish = SummarizeBotTurn(tl.Entries, turnID)
			}
			finish.Error = BotAgentErrored
			w.finishBotContainerTurn(ctx, bc, turnID, finish)
			return
		case "closed":
			w.finishBotContainerTurn(ctx, bc, turnID, BotContainerFinish{Error: "its agent " + ag.Status})
			return
		case "idle":
			idle++
		default:
			idle = 0
		}
		if idle < 2 {
			continue
		}
		tl, err := c.Timeline(ctx, agentID, nil)
		if err != nil {
			continue
		}
		w.finishBotContainerTurn(ctx, bc, turnID, SummarizeBotTurn(tl.Entries, turnID))
		return
	}
}

func (w *Watcher) finishBotContainerTurn(ctx context.Context, bc BotContainers, turnID string, finish BotContainerFinish) {
	if err := bc.FinishBotTurn(ctx, turnID, finish); err != nil {
		log.Printf("bot turn %s: telling the server it finished: %v", turnID, err)
	}
}

// collectBotContainer reads the turn's /work/bot back, then removes its container. A container
// already gone (a restarted host with no record, an earlier collect) has nothing to give. What cannot be
// saved is kept in the bot's folder on the host; the container stays when that fails, as it has the only copy.
func (w *Watcher) collectBotContainer(ctx context.Context, a BotWorkspaceCollectArgs) (CommandResult, error) {
	rc, bc, err := w.botContainers()
	if err != nil {
		return CommandResult{}, err
	}
	out := BotFilesResult{Changed: []BotFileChange{}}
	if a.Discard {
		// a canceled turn: what its agent left is not synced, so nothing is read
	} else if dir, derr := bc.BotDir(a.TurnID); derr == nil {
		main := func() (string, error) { return w.botDir(botLane{bot: a.BotID}) }
		var lost bool
		if out, lost, err = collectBotFiles(&unsavedFiles{dir: dir, container: main}, a.Base); err != nil {
			return CommandResult{}, err
		}
		if lost {
			return CommandResult{BotFiles: &out}, nil
		}
	} else if !errors.Is(derr, runner.ErrNoRun) {
		return CommandResult{}, derr
	}
	if _, err := rc.Remove(ctx, a.TurnID, false); err != nil {
		return CommandResult{BotFiles: &out}, fmt.Errorf("removing the bot turn's container: %w", err)
	}
	return CommandResult{BotFiles: &out}, nil
}

// A host's runner runs container bots.
var (
	_ BotContainers     = (*runner.Manager)(nil)
	_ BotGateContainers = (*runner.Manager)(nil)
)
