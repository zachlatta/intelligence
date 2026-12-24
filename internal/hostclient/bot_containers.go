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

// BotContainerFinish aliases runner.BotTurnFinish for callers in hostclient, bot, and web.
type BotContainerFinish = runner.BotTurnFinish

// BotContainers is what a host with its runner on (runner.Manager) adds for container bots.
type BotContainers interface {
	// BotDir is the host directory mounted at runner.BotWorkDir in the turn's container.
	BotDir(turnID string) (string, error)
	// FinishBotTurn tells the server the turn's agent finished with finish (answer or error).
	FinishBotTurn(ctx context.Context, turnID string, finish BotContainerFinish) error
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
			var finish BotContainerFinish
			if tl, terr := c.Timeline(ctx, agentID, nil); terr == nil {
				finish = SummarizeContainerTimeline(tl.Entries, turnID)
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
		w.finishBotContainerTurn(ctx, bc, turnID, SummarizeContainerTimeline(tl.Entries, turnID))
		return
	}
}

func (w *Watcher) finishBotContainerTurn(ctx context.Context, bc BotContainers, turnID string, finish BotContainerFinish) {
	if err := bc.FinishBotTurn(ctx, turnID, finish); err != nil {
		log.Printf("bot turn %s: telling the server it finished: %v", turnID, err)
	}
}

// lastAnswer is the text of the last assistant message after the last user message and after the
// turn's last successful `intelligence bot reply` shell tool call, in transcript order.
func lastAnswer(entries []paseo.TimelineEntry) string {
	return SummarizeContainerTimeline(entries, "").Answer
}

// SummarizeContainerTimeline walks a container agent's timeline in transcript order and returns
// both the last assistant text after the last succeeded/proven `intelligence bot reply` call
// (Answer) and the last assistant text after any `intelligence bot reply` shell command regardless
// of exit status (AnswerAfterAnyReply), along with the counts of each so the server can match them
// against recorded replies and fail safe if a recorded reply cannot be placed.
func SummarizeContainerTimeline(entries []paseo.TimelineEntry, turnID string) BotContainerFinish {
	var textAfterSucceeded, textAfterAny string
	var succeededCalls, anyCalls int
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
			textAfterSucceeded = ""
			textAfterAny = ""
		case "tool_call":
			isSucceeded := IsBotReplyToolCallForTurn(e.Item, turnID)
			isAny := isSucceeded || IsBotReplyCommandToolCall(e.Item)
			if isSucceeded {
				succeededCalls++
				textAfterSucceeded = ""
			}
			if isAny {
				anyCalls++
				textAfterAny = ""
			}
		case "assistant_message", "error":
			if trimmed := strings.TrimSpace(it.Text); trimmed != "" {
				textAfterSucceeded = trimmed
				textAfterAny = trimmed
			}
		}
	}
	return BotContainerFinish{
		Answer:              textAfterSucceeded,
		AnswerAfterAnyReply: textAfterAny,
		SucceededReplyCalls: succeededCalls,
		AnyReplyCalls:       anyCalls,
		HasReplyMeta:        true,
	}
}

// IsBotReplyToolCall reports whether item (a Paseo transcript `tool_call` JSON object) is a
// shell tool call that ran `intelligence bot reply` without failing.
func IsBotReplyToolCall(item []byte) bool {
	return IsBotReplyToolCallForTurn(item, "")
}

// IsBotReplyToolCallForTurn reports whether item is a tool_call that posted a bot reply: either a
// non-failed shell call invoking `intelligence bot reply`, or a tool_call whose output contains a
// recorded bot reply JSON object for turnID (proving the reply succeeded even if invoked from a
// script or followed by a later command that exited non-zero).
func IsBotReplyToolCallForTurn(item []byte, turnID string) bool {
	var it struct {
		Type   string          `json:"type"`
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
		Detail struct {
			Type     string          `json:"type"`
			Command  string          `json:"command"`
			ExitCode *int            `json:"exitCode"`
			Output   json.RawMessage `json:"output"`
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
	if turnID != "" && toolCallOutputHasReply(it.Detail.Output, turnID) {
		return true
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

// IsBotReplyCommandToolCall reports whether item is a shell tool_call whose command invokes
// `intelligence bot reply`, regardless of the shell call's overall exit code or status (for
// example, when `intelligence bot reply` succeeded inside a compound command that later exited
// non-zero).
func IsBotReplyCommandToolCall(item []byte) bool {
	var it struct {
		Type   string `json:"type"`
		Detail struct {
			Type    string `json:"type"`
			Command string `json:"command"`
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
	if it.Detail.Type != "" && it.Detail.Type != "shell" {
		return false
	}
	cmd := cmp.Or(it.Detail.Command, it.Input.Command)
	return isBotReplyCommand(cmd, 0)
}

// toolCallOutputHasReply checks whether a shell tool call's output contains the JSON response
// printed by `intelligence bot reply` for turnID (`"turnId":"<turnID>"` and `"role":"bot"`).
func toolCallOutputHasReply(raw json.RawMessage, turnID string) bool {
	if turnID == "" || len(raw) == 0 {
		return false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		s = string(raw)
	}
	if !strings.Contains(s, turnID) {
		return false
	}
	return (strings.Contains(s, `"turnId":"`+turnID+`"`) || strings.Contains(s, `"turnId": "`+turnID+`"`)) &&
		(strings.Contains(s, `"role":"bot"`) || strings.Contains(s, `"role": "bot"`))
}

func isBotReplyCommand(command string, depth int) bool {
	if depth > 3 || strings.TrimSpace(command) == "" {
		return false
	}
	for _, seg := range splitShellSegments(command) {
		words := splitShellWords(seg)
		words = stripCommandPrefixes(words)
		if len(words) < 3 {
			continue
		}
		prog := words[0]
		if i := strings.LastIndex(prog, "/"); i >= 0 {
			prog = prog[i+1:]
		}
		if (prog == "sh" || prog == "bash" || prog == "zsh" || prog == "dash") && len(words) >= 3 {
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

// stripCommandPrefixes strips leading shell keywords, grouping tokens, env assignments, and common
// command wrappers (env, command, exec, nohup, nice, timeout, stdbuf, setsid) so the actual
// invoked command stands at index 0.
func stripCommandPrefixes(words []string) []string {
	for len(words) > 0 {
		w := strings.TrimLeft(words[0], "({")
		if w == "" {
			words = words[1:]
			continue
		}
		words[0] = w
		if isEnvAssignment(w) {
			words = words[1:]
			continue
		}
		switch w {
		case "!", "if", "then", "elif", "else", "do", "time", "nohup":
			words = words[1:]
			continue
		case "command", "setsid":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				if words[0] == "--" {
					words = words[1:]
					break
				}
				words = words[1:]
			}
			continue
		case "exec":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				if flag == "-a" && len(words) > 0 {
					words = words[1:]
				}
			}
			continue
		case "env":
			words = words[1:]
			for len(words) > 0 {
				if words[0] == "--" {
					words = words[1:]
					break
				}
				if strings.HasPrefix(words[0], "-") {
					flag := words[0]
					words = words[1:]
					if (flag == "-u" || flag == "-C" || flag == "-S") && len(words) > 0 {
						words = words[1:]
					}
					continue
				}
				if isEnvAssignment(words[0]) {
					words = words[1:]
					continue
				}
				break
			}
			continue
		case "nice":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				if flag == "-n" && len(words) > 0 {
					words = words[1:]
				}
			}
			continue
		case "timeout":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				if (flag == "-k" || flag == "-s" || flag == "--kill-after" || flag == "--signal") && len(words) > 0 {
					words = words[1:]
				}
			}
			// Drop the mandatory <duration> argument of timeout.
			if len(words) > 0 {
				words = words[1:]
			}
			continue
		case "stdbuf":
			words = words[1:]
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				flag := words[0]
				words = words[1:]
				if flag == "--" {
					break
				}
				if (flag == "-i" || flag == "-o" || flag == "-e") && len(words) > 0 {
					words = words[1:]
				}
			}
			continue
		}
		break
	}
	return words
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

type pendingHeredoc struct {
	delim     string
	stripTabs bool
}

// splitShellSegments splits a shell script into simple command segments while respecting single
// and double quotes, shell comments (`# ...`), heredoc bodies (`<<EOF`, `<<'EOF'`, `<<-EOF`), and
// `$(...)` command substitutions.
func splitShellSegments(s string) []string {
	var out []string
	var cur strings.Builder
	var pending []pendingHeredoc
	var quote byte
	escaped := false
	atWordStart := true

	flush := func() {
		if seg := strings.TrimSpace(cur.String()); seg != "" {
			out = append(out, seg)
		}
		cur.Reset()
		atWordStart = true
	}

	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			atWordStart = false
			continue
		}
		if quote == 0 && c == '\\' {
			cur.WriteByte(c)
			escaped = true
			atWordStart = false
			continue
		}
		if quote == '"' && c == '\\' && i+1 < len(s) {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		// Extract `$(...)` command substitutions outside single quotes so commands inside
		// `out=$(intelligence bot reply ...)` are inspected as segments too.
		if quote != '\'' && c == '$' && i+1 < len(s) && s[i+1] == '(' {
			if inner, endIdx, ok := extractCmdSubst(s, i+2); ok {
				out = append(out, splitShellSegments(inner)...)
				cur.WriteString(s[i : endIdx+1])
				i = endIdx
				atWordStart = false
				continue
			}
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
			atWordStart = false
			continue
		}
		// Unquoted `#` at a word boundary starts a shell comment through the end of the line.
		if c == '#' && atWordStart {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			i-- // let the loop handle '\n' if present
			continue
		}
		// Heredoc operator `<<` or `<<-` (not here-string `<<<`).
		if c == '<' && i+1 < len(s) && s[i+1] == '<' && (i+2 >= len(s) || s[i+2] != '<') {
			j := i + 2
			stripTabs := false
			if j < len(s) && s[j] == '-' {
				stripTabs = true
				j++
			}
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			delim, next := readHeredocDelim(s, j)
			if delim != "" {
				pending = append(pending, pendingHeredoc{delim: delim, stripTabs: stripTabs})
			}
			cur.WriteString(s[i:next])
			i = next - 1
			atWordStart = false
			continue
		}
		if c == ';' || c == '|' || c == '&' {
			flush()
			continue
		}
		if c == '\n' {
			flush()
			if len(pending) > 0 {
				i = skipHeredocBodies(s, i+1, pending) - 1
				pending = nil
			}
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '(' || c == '{' {
			atWordStart = true
		} else {
			atWordStart = false
		}
		cur.WriteByte(c)
	}
	flush()
	return out
}

func readHeredocDelim(s string, start int) (delim string, next int) {
	var b strings.Builder
	var quote byte
	escaped := false
	i := start
	for i < len(s) {
		c := s[i]
		if escaped {
			b.WriteByte(c)
			escaped = false
			i++
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				b.WriteByte(c)
			}
			i++
			continue
		}
		if c == '\\' {
			escaped = true
			i++
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == '&' || c == '|' || c == '<' || c == '>' || c == '(' || c == ')' {
			break
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), i
}

func skipHeredocBodies(s string, pos int, list []pendingHeredoc) int {
	for _, hd := range list {
		for pos < len(s) {
			nl := strings.IndexByte(s[pos:], '\n')
			var line string
			if nl < 0 {
				line = s[pos:]
				pos = len(s)
			} else {
				line = s[pos : pos+nl]
				pos = pos + nl + 1
			}
			line = strings.TrimSuffix(line, "\r")
			if hd.stripTabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == hd.delim {
				break
			}
		}
	}
	return pos
}

func extractCmdSubst(s string, start int) (inner string, endIdx int, ok bool) {
	depth := 1
	var quote byte
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if quote == 0 && c == '\\' {
			escaped = true
			continue
		}
		if quote == '"' && c == '\\' && i+1 < len(s) {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '(' {
			depth++
		} else if c == ')' {
			depth--
			if depth == 0 {
				return s[start:i], i, true
			}
		}
	}
	return "", 0, false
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
