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
	// Session is the turn's part in its lane's session (bot_sessions.go); nil: none, as for an isolated turn.
	Session *BotContainerSession `json:"session,omitempty"`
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
const botContainerPoll = time.Second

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
func (w *Watcher) startBotContainerTurn(ctx context.Context, cmd Command, a BotTurnStartArgs) (res CommandResult, err error) {
	clock := newBotStartClock()
	times := &BotContainerTimes{StartedUnixMs: clock.start.UnixMilli()}
	clock.times.Container = times
	defer func() { res.BotStart = clock.done() }()
	rc, bc, err := w.botContainers()
	if err != nil {
		return CommandResult{}, err
	}
	s := a.Container
	spec := runner.CreateSpec{RunID: a.TurnID, Generation: s.Generation, BotID: a.BotID, Image: s.Image, Repo: s.Repo, Branch: "bot-" + a.TurnID[:8],
		BotSession: s.Session != nil && !a.IsolatedSession, ResumeBot: s.Resumes(),
		CPUs: s.CPUs, MemoryMB: s.MemoryMB, Providers: s.Providers, Routes: s.Routes, NoRestore: true,
		TTL: time.Duration(s.TTLSeconds) * time.Second, ClaudeModels: PaseoModels(s.ClaudeModels)}
	created, err := rc.Create(ctx, spec)
	times.StandbyMs = created.StandbyMs
	if !created.RunBegan.IsZero() {
		clock.lapAt(&times.PrepareMs, created.RunBegan)
		clock.lapAt(&times.RunMs, created.RunEnded)
		times.RunEndedUnixMs = created.RunEnded.UnixMilli()
	} else if err != nil {
		clock.lap(&times.PrepareMs)
	}
	clock.lap(&times.DaemonMs)
	if err != nil {
		return CommandResult{}, fmt.Errorf("the bot turn's container: %w", err)
	}
	res, session, err := w.startInBotContainer(ctx, cmd, a, rc, bc, clock)
	if err != nil {
		// No agent: the container goes now rather than at the turn's settling.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if _, rerr := rc.Remove(cctx, a.TurnID, false); rerr != nil {
			err = fmt.Errorf("%w (and removing its container: %v)", err, rerr)
		}
		return res, err
	}
	tr := w.trackBotTranscript(a.TurnID, res.AgentID, session, bc)
	live := newLiveBotTurn(res.AgentID)
	w.botLive.Store(a.TurnID, live) // before the start's result, which a follow-up may come right after
	go w.watchBotContainerTurn(a.TurnID, live, session, rc, bc, tr)
	return res, nil
}

func (w *Watcher) startInBotContainer(ctx context.Context, cmd Command, a BotTurnStartArgs, rc RunContainers, bc BotContainers, clock *botStartClock) (CommandResult, *botSessionWatch, error) {
	dir, err := bc.BotDir(a.TurnID)
	if err != nil {
		return CommandResult{}, nil, err
	}
	if err := materializeBotFiles(dir, a.Files, a.KeepFiles); err != nil {
		return CommandResult{}, nil, err
	}
	if main, err := w.existingBotDir(botLane{bot: a.BotID}); err != nil {
		return CommandResult{}, nil, err
	} else if main != "" {
		if err := layUnsaved(main, dir); err != nil {
			return CommandResult{}, nil, err
		}
	}
	if err := materializeImages(dir, a.Attachments); err != nil {
		return CommandResult{}, nil, err
	}
	if err := writeBotFile(dir, botTurnFile, a.TurnID+"\n"); err != nil {
		return CommandResult{}, nil, err
	}
	clock.lap(&clock.times.FilesMs)
	c, err := rc.Paseo(ctx, a.TurnID)
	clock.lap(&clock.times.ConnectMs)
	if err != nil {
		return CommandResult{}, nil, fmt.Errorf("the bot turn's Paseo daemon: %w", err)
	}
	key := cmp.Or(cmd.IdempotencyKey, cmd.ID)
	ws, err := c.CreateWorkspace(ctx, paseo.CreateWorkspace{Cwd: runner.BotWorkDir, Title: a.Title, IdempotencyKey: key + ":workspace"})
	clock.lap(&clock.times.WorkspaceMs)
	if err != nil {
		return CommandResult{}, nil, fmt.Errorf("bot workspace: %w", err)
	}
	labels := map[string]string{botLabel: a.BotID, botTurnLabel: a.TurnID}
	maps.Copy(labels, a.Labels)
	// The container's own env has the bot's ids and the agent socket; no host env or login goes in.
	env := botAgentEnv(a, runner.BotWorkDir)
	ag := CreateAgentArgs{WorkspaceID: ws.ID, Cwd: runner.BotWorkDir, Provider: a.Provider, Model: a.Model, Thinking: a.Thinking, Mode: a.Mode,
		Title: a.Title, Prompt: a.Prompt, Labels: labels}
	create := func(ctx context.Context, c *paseo.Client) (CommandResult, error) {
		res, err := createBotAgent(ctx, c, nil, env, ag, key, key+":agent", key+":agent:retry:"+cmd.ID)
		res.WorkspaceID = cmp.Or(res.WorkspaceID, ws.ID)
		if err != nil {
			return res, fmt.Errorf("bot agent: %w", err)
		}
		return res, nil
	}
	res, from, why, err := w.resumeBotSession(ctx, c, cmd, a, ws.ID, clock)
	if err == nil && !res.Reused {
		clock.times.Container.HandoffUnixMs = time.Now().UnixMilli()
		res, err = create(ctx, c)
		clock.lap(&clock.times.CreateMs)
		res.ReuseSkipReason = why
	}
	if a.Container.Session == nil {
		return res, nil, err
	}
	return res, &botSessionWatch{from: from, anew: func(ctx context.Context, c *paseo.Client) (string, error) {
		res, err := create(ctx, c)
		return res.AgentID, err
	}}, err
}

// watchBotContainerTurn waits for the turn's agent to settle (idle twice in a row after it did something, and after it
// had each message steered into it), then reports its last answer; an agent that errors or closes fails the turn.
// Each look has the turn to itself, so a steer comes wholly before or after it (bot_steer.go). session: bot_sessions.go.
func (w *Watcher) watchBotContainerTurn(turnID string, live *liveBotTurn, session *botSessionWatch, rc RunContainers, bc BotContainers, tr *botTranscript) {
	ctx, cancel := context.WithTimeout(context.Background(), botContainerWatch)
	defer cancel()
	defer func() {
		live.end()
		w.botLive.CompareAndDelete(turnID, live)
	}()
	watch := botCompletion{interval: cmp.Or(w.BotContainerPoll, botContainerPoll)}
	watch.subscribe(ctx, rc, turnID)
	agentID, steers := live.agent, 0
	// look answers how the turn ended (nil: its container is gone), once it is over.
	look := func() (finish *BotContainerFinish, over bool) {
		if !live.hold(ctx) {
			return nil, true
		}
		defer live.release()
		defer func() { agentID = live.agent }()
		if n := len(live.steers); n != steers {
			steers, watch.idle = n, 0
		}
		ends := func(f BotContainerFinish, ag *paseo.Agent) (*BotContainerFinish, bool) {
			live.over = true // from here on no steer is taken: the server queues it a turn of its own
			f.Steered = live.taken()
			f = session.finish(f, ag)
			return &f, true
		}
		c, err := rc.Paseo(ctx, turnID)
		if err != nil {
			live.over = errors.Is(err, runner.ErrNoRun) // collected and removed
			return nil, live.over
		}
		ag, err := c.InspectAgent(ctx, live.agent)
		if err != nil || ag == nil {
			return nil, false
		}
		// anew has a new agent take the turn, if this one could do nothing in it for its session's sake.
		anew := func(tl paseo.Timeline, errored, asked bool) (tookOver bool, err error) {
			if !goesNoFurther(tl, errored, asked) {
				return false, nil
			}
			id, tookOver, err := session.startAnew(ctx, c, turnID, live.agent)
			if err != nil {
				return false, fmt.Errorf("its session did not go on, and no new agent started: %w", err)
			}
			if tookOver {
				live.agent, watch.idle = id, 0
				tr.replaced(id)
			}
			return tookOver, nil
		}
		switch ag.Status {
		case "error":
			var finish BotContainerFinish
			if tl, asked, terr := session.timeline(ctx, c, live.agent); terr == nil {
				if tookOver, err := anew(tl, true, asked); err != nil {
					return ends(BotContainerFinish{Error: err.Error()}, nil)
				} else if tookOver {
					return nil, false
				}
				if asked {
					w.ended(tr, tl)
				}
				finish = SummarizeBotTurn(live.answered(tl.Entries), turnID)
			}
			finish.Error = BotAgentErrored
			return ends(finish, ag)
		case "closed":
			return ends(BotContainerFinish{Error: "its agent " + ag.Status}, ag)
		}
		if !live.passOn(ctx, rc, turnID) {
			watch.idle = 0
			return nil, false
		}
		if !watch.observe(ag) {
			tr.poll(c)
			return nil, false
		}
		tl, asked, err := session.timeline(ctx, c, live.agent)
		if err != nil || !asked && watch.idle < messageWait || !begun(tl) && watch.idle < beginWait || watch.idle < live.looks(tl.Entries) {
			return nil, false
		}
		// A late continuation may have started while we read the timeline.
		current, err := c.InspectAgent(ctx, live.agent)
		if err != nil || current == nil || current.Status != "idle" || !current.UpdatedAt.Equal(ag.UpdatedAt) {
			watch.idle = 0
			return nil, false
		}
		if tookOver, err := anew(tl, false, asked); err != nil {
			return ends(BotContainerFinish{Error: err.Error()}, nil)
		} else if tookOver {
			return nil, false
		}
		if !asked {
			return ends(BotContainerFinish{Error: "its agent never took the turn's message"}, ag)
		}
		w.ended(tr, tl)
		return ends(SummarizeBotTurn(live.answered(tl.Entries), turnID), ag)
	}
	for first := true; first || watch.wait(ctx, agentID); first = false {
		if finish, over := look(); over {
			if finish != nil {
				w.finishBotContainerTurn(ctx, bc, turnID, *finish)
			}
			return
		}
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
func (w *Watcher) collectBotContainer(ctx context.Context, command string, a BotWorkspaceCollectArgs) (CommandResult, error) {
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
	w.collectBotTranscript(ctx, a.TurnID, command, rc)
	w.keepSession(a)
	if _, err := rc.Remove(ctx, a.TurnID, false); err != nil {
		return CommandResult{BotFiles: &out}, fmt.Errorf("removing the bot turn's container: %w", err)
	}
	return CommandResult{BotFiles: &out, BotSession: w.keptSession(a)}, nil
}

// A host's runner runs container bots.
var (
	_ BotContainers     = (*runner.Manager)(nil)
	_ BotGateContainers = (*runner.Manager)(nil)
)
