package hostclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"strings"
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

// BotContainers is what a host with its runner on (runner.Manager) adds for container bots.
type BotContainers interface {
	// BotDir is the host directory mounted at runner.BotWorkDir in the turn's container.
	BotDir(turnID string) (string, error)
	// FinishBotTurn tells the server the turn's agent finished with answer, or failed with errText.
	FinishBotTurn(ctx context.Context, turnID, answer, errText string) error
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
	env := map[string]string{botIDEnv: a.BotID, botTurnIDEnv: a.TurnID, botDirEnv: runner.BotWorkDir}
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
			ans := ""
			if tl, terr := c.Timeline(ctx, agentID, nil); terr == nil {
				ans = lastAnswer(tl.Entries)
			}
			w.finishBotContainerTurn(ctx, bc, turnID, ans, BotAgentErrored)
			return
		case "closed":
			w.finishBotContainerTurn(ctx, bc, turnID, "", "its agent "+ag.Status)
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
		w.finishBotContainerTurn(ctx, bc, turnID, lastAnswer(tl.Entries), "")
		return
	}
}

func (w *Watcher) finishBotContainerTurn(ctx context.Context, bc BotContainers, turnID, answer, errText string) {
	if err := bc.FinishBotTurn(ctx, turnID, answer, errText); err != nil {
		log.Printf("bot turn %s: telling the server it finished: %v", turnID, err)
	}
}

// lastAnswer is the text of the last assistant message after the last user message and after the
// turn's last successful `intelligence bot reply` shell tool call, in transcript order.
func lastAnswer(entries []paseo.TimelineEntry) string {
	text := ""
	for _, e := range entries {
		var it struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(e.Item, &it) != nil {
			continue
		}
		switch it.Type {
		case "user_message":
			text = ""
		case "tool_call":
			if IsBotReplyToolCall(e.Item) {
				text = ""
			}
		case "assistant_message", "error":
			if strings.TrimSpace(it.Text) != "" {
				text = it.Text
			}
		}
	}
	return strings.TrimSpace(text)
}

// IsBotReplyToolCall reports whether item (a Paseo transcript `tool_call` JSON object) is a
// shell tool call that ran `intelligence bot reply` without failing.
func IsBotReplyToolCall(item []byte) bool {
	var it struct {
		Type   string          `json:"type"`
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
		Detail struct {
			Type     string `json:"type"`
			Command  string `json:"command"`
			ExitCode *int   `json:"exitCode"`
		} `json:"detail"`
		Input struct {
			Command string `json:"command"`
		} `json:"input"`
	}
	if json.Unmarshal(item, &it) != nil {
		return false
	}
	if it.Type != "" && it.Type != "tool_call" {
		return false
	}
	if strings.EqualFold(it.Status, "failed") || strings.EqualFold(it.Status, "error") {
		return false
	}
	if errRaw := strings.TrimSpace(string(it.Error)); errRaw != "" && errRaw != "null" && errRaw != `""` {
		return false
	}
	if it.Detail.ExitCode != nil && *it.Detail.ExitCode != 0 {
		return false
	}
	if it.Detail.Type != "" && it.Detail.Type != "shell" {
		return false
	}
	cmd := cmp.Or(it.Detail.Command, it.Input.Command)
	return isBotReplyCommand(cmd, 0)
}

func isBotReplyCommand(command string, depth int) bool {
	if depth > 2 || strings.TrimSpace(command) == "" {
		return false
	}
	for _, seg := range splitShellSegments(command) {
		words := splitShellWords(seg)
		for len(words) > 0 {
			w := strings.TrimLeft(words[0], "(")
			if w == "" {
				words = words[1:]
				continue
			}
			words[0] = w
			if isEnvAssignment(w) || w == "env" || w == "command" || w == "exec" {
				words = words[1:]
				continue
			}
			break
		}
		if len(words) < 3 {
			continue
		}
		prog := words[0]
		if i := strings.LastIndex(prog, "/"); i >= 0 {
			prog = prog[i+1:]
		}
		if (prog == "sh" || prog == "bash" || prog == "zsh") && len(words) >= 3 {
			for i := 1; i+1 < len(words); i++ {
				if strings.HasPrefix(words[i], "-") && strings.Contains(words[i], "c") {
					if isBotReplyCommand(words[i+1], depth+1) {
						return true
					}
					break
				}
			}
			continue
		}
		if prog != "intelligence" {
			continue
		}
		var sub []string
		for _, tok := range words[1:] {
			if strings.HasPrefix(tok, "-") {
				continue
			}
			sub = append(sub, tok)
			if len(sub) == 2 {
				break
			}
		}
		if len(sub) == 2 && sub[0] == "bot" && sub[1] == "reply" {
			return true
		}
	}
	return false
}

func isEnvAssignment(w string) bool {
	k, _, ok := strings.Cut(w, "=")
	if !ok || k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func splitShellSegments(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if quote == 0 && c == '\\' {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		if quote == '"' && c == '\\' && i+1 < len(s) {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		if quote != 0 {
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if c == ';' || c == '\n' || c == '|' || c == '&' {
			if seg := strings.TrimSpace(cur.String()); seg != "" {
				out = append(out, seg)
			}
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if seg := strings.TrimSpace(cur.String()); seg != "" {
		out = append(out, seg)
	}
	return out
}

func splitShellWords(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	inWord := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			inWord = true
			continue
		}
		if quote == 0 && c == '\\' {
			escaped = true
			inWord = true
			continue
		}
		if quote == '"' && c == '\\' && i+1 < len(s) {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			inWord = true
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
			continue
		}
		cur.WriteByte(c)
		inWord = true
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
}

// collectBotContainer reads the turn's /work/bot back, then removes its container. A container
// already gone (a restarted host with no record, an earlier collect) has nothing to give.
func (w *Watcher) collectBotContainer(ctx context.Context, a BotWorkspaceCollectArgs) (CommandResult, error) {
	rc, bc, err := w.botContainers()
	if err != nil {
		return CommandResult{}, err
	}
	out := BotFilesResult{Changed: []BotFileChange{}}
	if a.Discard {
		// a canceled turn: what its agent left is not synced, so nothing is read
	} else if dir, derr := bc.BotDir(a.TurnID); derr == nil {
		if out, err = collectBotWorkspace(dir, a.Base); err != nil {
			return CommandResult{}, err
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
var _ BotContainers = (*runner.Manager)(nil)
