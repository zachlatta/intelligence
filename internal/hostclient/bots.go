package hostclient

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/promptcache"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

// Bots (README, Bots): each bot's turns run in a directory of its own on the host,
// <BotsDir>/<bot id> (~/.local/share/intelligence/bots/<bot id>, mode 0700), or a lane's folder
// under it (botlanes.go), as a Paseo directory workspace: no Git repository. The server sends the bot's files with each turn; the host writes
// them there, continues the bot's warm agent or starts one, and later returns what the agent
// changed so it lands in bot_files. A routine's gate command runs there too, with no agent.
const (
	// BotTurnStartKind writes the bot's files into its directory and starts the turn's agent.
	BotTurnStartKind = "bot_turn_start"
	// BotWorkspaceCollectKind returns the bot's workspace files that changed during a turn.
	BotWorkspaceCollectKind = "bot_workspace_collect"
	// BotGateRunKind runs a routine's gate command in the bot's directory.
	BotGateRunKind = "bot_gate_run"
)

// BotAgentErrored is the error of a bot turn whose agent ended in Paseo's "error" status. The server
// looks in the agent's last message for the provider's own error before it settles for this one.
const BotAgentErrored = "its agent error"

// Bot workspace limits.
const (
	BotFileMaxBytes      = 256 << 10 // a workspace file the host collects, as bot_files holds
	botCollectMaxBytes   = 8 << 20   // all the content one collect returns
	botGateMaxOutput     = 1 << 20   // a gate's stdout
	botGateMaxStderr     = 64 << 10
	botGateDefaultLimit  = 30 * time.Second
	BotMaxFiles          = 2000 // the bot files one command carries
	botMaxSkillFiles     = 1000 // the companion skill files of a folder that are synced: leaves the others room in BotMaxFiles
	botMaxPathBytes      = 512
	botMaxPathDepth      = 8
	botTurnFile          = ".turn" // the turn the bot's directory serves now, for `intelligence bot`
	botTurnIDEnv         = "INTELLIGENCE_BOT_TURN_ID"
	botIDEnv             = "INTELLIGENCE_BOT_ID"
	botDirEnv            = "INTELLIGENCE_BOT_DIR"
	botLabel             = "intelligence.bot"
	botTurnLabel         = "intelligence.bot-turn"
	botEnvHashLabel      = "intelligence.bot-env-hash"
	botIsolatedLabel     = "intelligence.bot-isolated" // the agent of an isolated turn, which no other goes on from
	defaultBotsDirSuffix = ".local/share/intelligence/bots"
)

// BotSkillsDir is the directory of a bot's own skills: one directory per skill, with its SKILL.md.
const BotSkillsDir = "skills"

// BotSkillPath is the path of the bot's own skill name's SKILL.md.
func BotSkillPath(name string) string { return path.Join(BotSkillsDir, name, "SKILL.md") }

var botUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// BotFile is one of a bot's files, as the server sends it to its directory.
type BotFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// BotTurnStartArgs start a bot's turn: its Files are written into its directory (and its other
// workspace files and instruction shadows there removed), then ReuseAgentID, the bot's warm
// agent, gets TurnPrompt, unless the turn is isolated, the agent is gone or errored, or it runs
// another provider or model; else a new agent starts there with Prompt (the whole bot prompt).
type BotTurnStartArgs struct {
	BotID  string `json:"botId"`
	TurnID string `json:"turnId"`
	// LaneID, a thread's or a routine's id, runs the turn in that lane's own folder, beside the
	// bot's other turns; empty: in the bot's main folder. A host that does not report BotLanes
	// refuses the field, so the server never sends it one.
	LaneID string    `json:"laneId,omitempty"`
	Files  []BotFile `json:"files,omitempty"`
	// KeepFiles are the companion skill files the server has but had no room to send: what the folder
	// has at those paths stays. A host that does not report BotKeepFiles refuses the field, and
	// removes no such file anyway, so the server never sends it one.
	KeepFiles       []string          `json:"keepFiles,omitempty"`
	Provider        string            `json:"provider"`
	Model           string            `json:"model,omitempty"`
	Thinking        string            `json:"thinking,omitempty"`
	Mode            string            `json:"mode,omitempty"`
	Title           string            `json:"title,omitempty"`
	Prompt          string            `json:"prompt"`
	TurnPrompt      string            `json:"turnPrompt,omitempty"`
	ReuseAgentID    string            `json:"reuseAgentId,omitempty"`
	IsolatedSession bool              `json:"isolatedSession,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	// Container runs the turn in a V2 run container of its own (a container bot), not in the
	// bot's directory on this host (bot_containers.go).
	Container *BotContainerSpec `json:"container,omitempty"`
	// Attachments are the files the turn's messages attach: the command queue resolves their
	// [attachment:<id>] references (fleet), and the host writes each at its Path under the bot's
	// directory before the agent gets the turn. They are never bot files.
	Attachments []attachment.Image `json:"attachments,omitempty"`
}

// BotWorkspaceCollectArgs collect a bot's workspace files that differ from Base ({path: sha256},
// what its turn started with).
type BotWorkspaceCollectArgs struct {
	BotID  string            `json:"botId"`
	TurnID string            `json:"turnId"`
	LaneID string            `json:"laneId,omitempty"` // the turn's (BotTurnStartArgs.LaneID)
	Base   map[string]string `json:"base,omitempty"`
	// Container: the turn ran in its own container: read its /work/bot, then remove it.
	Container bool `json:"container,omitempty"`
	// Discard (with Container): the turn was canceled: remove its container without reading it.
	Discard bool `json:"discard,omitempty"`
	// KeepSession (with Container): what the turn's session is kept as (bot_sessions.go). A host that does not report
	// BotSessions refuses it, so the server never sends it one.
	KeepSession *BotSessionKeep `json:"keepSession,omitempty"`
}

// BotGateRunArgs run Command with sh -c in the bot's directory.
type BotGateRunArgs struct {
	BotID   string `json:"botId"`
	Command string `json:"command"`
	// LaneID is the routine's: the gate runs in its lane's folder (BotTurnStartArgs.LaneID).
	LaneID string `json:"laneId,omitempty"`
	// Files are the bot's files now, written there first when no turn is at work in the folder:
	// other threads and the owner change them between the routine's turns. AfterTurn is the lane's
	// last turn on this host as the server knew it: once a newer one has the folder, they are stale
	// and not written.
	Files     []BotFile `json:"files,omitempty"`
	KeepFiles []string  `json:"keepFiles,omitempty"` // as BotTurnStartArgs.KeepFiles
	AfterTurn string    `json:"afterTurn,omitempty"`
	// Container runs the gate in a V2 container of its own (a container bot's), with Files in its
	// /work/bot, not in a folder on this host (bot_containers.go).
	Container *BotContainerSpec `json:"container,omitempty"`
}

// BotFileChange is a workspace file that changed during a turn, with its kind (soul, agents,
// user, memory, skill, page or state).
type BotFileChange struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	Content string `json:"content"`
	SHA256  string `json:"sha256"`
}

// BotFilesResult is bot_workspace_collect's: the changed files, the base files the agent
// deleted, and the files it could not take, each with why and where it is kept (botunsaved.go).
type BotFilesResult struct {
	Changed []BotFileChange `json:"changed"`
	Deleted []string        `json:"deleted,omitempty"`
	// Unsaved is a new name, not the "skipped" lines of an older host, which no server read.
	Unsaved []BotUnsavedFile `json:"unsaved,omitempty"`
}

// BotGateResult is bot_gate_run's: whether to wake the routine's agent, what the gate said, and
// what it printed. It fails closed: WakeAgent is true only for an OK verdict (exit 0 and a last
// non-empty stdout line that is a JSON object with a boolean wakeAgent); anything else (a nonzero
// exit, a timeout, no output, output that is no such object) says why in Error and never wakes.
type BotGateResult struct {
	WakeAgent bool            `json:"wakeAgent"`
	Summary   string          `json:"summary,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	ExitCode  int             `json:"exitCode"`
	// ValidJSON: the last non-empty stdout line is a verdict ({"wakeAgent": true|false, ...}),
	// whatever the exit code. A host older than it never sends it, so its verdict fails closed.
	ValidJSON  bool   `json:"validJson,omitempty"`
	Error      string `json:"error,omitempty"`  // why the gate failed; empty for an OK verdict
	Stdout     string `json:"stdout,omitempty"` // its tail
	Stderr     string `json:"stderr,omitempty"` // its tail
	DurationMs int64  `json:"durationMs,omitempty"`
}

// OK reports whether g is a verdict to act on: valid JSON, exit 0 and no error.
func (g BotGateResult) OK() bool { return g.ValidJSON && g.ExitCode == 0 && g.Error == "" }

// Gate output limits: what a result carries of each stream, a verdict's summary and data.
const (
	botGateOutputTail = 4000
	botGateMaxSummary = 2000
	botGateMaxData    = 64 << 10
)

// ParseBotGate reads a finished gate's verdict from its exit code and output. The verdict is
// stdout's last non-empty line: a JSON object with a boolean "wakeAgent", an optional string
// "summary" and optional "data" (any JSON). Anything else, or a nonzero exit, fails closed, and so does a quiet
// verdict when stderr says that a shell did not find a command (missedCommand).
func ParseBotGate(exitCode int, stdout, stderr string) BotGateResult {
	g := BotGateResult{ExitCode: exitCode, Stdout: clipRunes(tail(stdout, botGateOutputTail), botGateOutputTail),
		Stderr: clipRunes(tail(stderr, botGateOutputTail), botGateOutputTail)}
	verdict, why := parseGateVerdict(lastLine(stdout))
	if why == "" {
		g.ValidJSON = true
		g.Summary, g.Data = verdict.summary, verdict.data
	}
	switch {
	case exitCode != 0:
		g.Error = fmt.Sprintf("gate exited %d", exitCode)
		if why != "" {
			g.Error += "; " + why
		}
	case why != "":
		g.Error = why
	case !verdict.wake && missedCommand(stderr) != "": // it may have found nothing to do only because it could not look
		g.Error = fmt.Sprintf("gate said there is nothing to do, but did not find a command that it runs: %.100s", missedCommand(stderr))
	default:
		g.WakeAgent = verdict.wake
	}
	return g
}

type gateVerdict struct {
	wake    bool
	summary string
	data    json.RawMessage
}

// parseGateVerdict reads line as a verdict, or says why it is none.
func parseGateVerdict(line string) (gateVerdict, string) {
	const shape = `{"wakeAgent": true|false, "summary"?: "...", "data"?: ...}`
	if line == "" {
		return gateVerdict{}, "gate printed no output: its last line must be " + shape
	}
	var fields map[string]json.RawMessage
	if !strings.HasPrefix(line, "{") || json.Unmarshal([]byte(line), &fields) != nil || fields == nil {
		return gateVerdict{}, fmt.Sprintf("gate's last line is not a JSON object (want %s): %.200s", shape, line)
	}
	var v gateVerdict
	raw, ok := fields["wakeAgent"]
	if !ok || json.Unmarshal(raw, &v.wake) != nil || string(raw) == "null" {
		return gateVerdict{}, fmt.Sprintf("gate's verdict needs a boolean wakeAgent (true or false), got %.100s", cmp.Or(string(raw), "none"))
	}
	if raw, ok := fields["summary"]; ok && string(raw) != "null" {
		if json.Unmarshal(raw, &v.summary) != nil {
			return gateVerdict{}, "gate's summary must be a string"
		}
		v.summary = clipRunes(v.summary, botGateMaxSummary)
	}
	if raw, ok := fields["data"]; ok && string(raw) != "null" {
		if len(raw) > botGateMaxData {
			return gateVerdict{}, "gate's data is larger than 64 KiB"
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return gateVerdict{}, "gate's data is not JSON"
		}
		v.data = compact.Bytes()
	}
	return v, ""
}

// BotFilePath checks p as a path in a bot's directory: relative, at most 512 bytes and 8
// segments, UTF-8, with no empty, hidden (.name), . or .. segment, backslash or control character.
func BotFilePath(p string) error {
	switch {
	case p == "" || len(p) > botMaxPathBytes || !utf8.ValidString(p):
		return fmt.Errorf("bot file path %q: 1 to %d bytes of UTF-8", p, botMaxPathBytes)
	case strings.HasPrefix(p, "/") || strings.ContainsRune(p, '\\'):
		return fmt.Errorf("bot file path %q must be relative, with / between directories", p)
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return fmt.Errorf("bot file path %q has a control character", p)
		}
	}
	segs := strings.Split(p, "/")
	if len(segs) > botMaxPathDepth {
		return fmt.Errorf("bot file path %q is deeper than %d directories", p, botMaxPathDepth)
	}
	for _, s := range segs {
		if s == "" || strings.HasPrefix(s, ".") || strings.TrimSpace(s) != s {
			return fmt.Errorf("bot file path %q has an empty, hidden or padded segment: it stays in the bot's directory", p)
		}
	}
	return nil
}

// BotWorkspaceKind is the kind of a workspace file the host syncs back (SOUL.md, AGENTS.md,
// USER.md, MEMORY.md, memory/*.md, each skill's SKILL.md and companion text files under
// its skill directory up to one subdirectory deep, pages/*.md, state/*.json), or false.
func BotWorkspaceKind(p string) (string, bool) {
	switch p {
	case "SOUL.md":
		return "soul", true
	case "AGENTS.md":
		return "agents", true
	case "USER.md":
		return "user", true
	case "MEMORY.md":
		return "memory", true
	}
	segs := strings.Split(p, "/")
	if BotFilePath(p) != nil {
		return "", false
	}
	switch {
	case len(segs) == 2 && segs[0] == "memory" && strings.HasSuffix(segs[1], ".md"):
		return "memory", true
	case (len(segs) == 3 || len(segs) == 4) && segs[0] == BotSkillsDir:
		return "skill", true
	case len(segs) == 2 && segs[0] == "pages" && strings.HasSuffix(segs[1], ".md"):
		return "page", true
	case len(segs) == 2 && segs[0] == "state" && strings.HasSuffix(segs[1], ".json"):
		return "state", true
	}
	return "", false
}

func checkBotID(kind, id string) error {
	if !botUUIDRe.MatchString(id) {
		return fmt.Errorf("%s needs botId, the bot's lower-case UUID", kind)
	}
	return nil
}

// parseBot checks the bot command kinds' arguments (ParseCommand).
func parseBot(kind string, decode func(any) error) (any, error) {
	switch kind {
	case BotTurnStartKind:
		var a BotTurnStartArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if err := errors.Join(checkBotID(kind, a.BotID), checkBotLane(kind, a.LaneID)); err != nil {
			return nil, err
		}
		if !botUUIDRe.MatchString(a.TurnID) {
			return nil, errors.New("bot_turn_start needs turnId, the turn's lower-case UUID")
		}
		if a.Provider == "" || strings.TrimSpace(a.Prompt) == "" {
			return nil, errors.New("bot_turn_start needs a provider and a prompt")
		}
		if a.Container != nil && (a.Container.Image == "" || a.ReuseAgentID != "") {
			return nil, errors.New("bot_turn_start: a container turn needs its image, and starts a fresh agent")
		}
		if a.Container != nil {
			if err := a.Container.Session.check(a); err != nil {
				return nil, err
			}
		}
		if len(a.Files) > BotMaxFiles {
			return nil, fmt.Errorf("bot_turn_start: at most %d files", BotMaxFiles)
		}
		if len(a.Attachments) > attachment.MaxCount {
			return nil, fmt.Errorf("bot_turn_start: at most %d attachments", attachment.MaxCount)
		}
		seen := map[string]bool{}
		for _, f := range a.Files {
			if err := BotFilePath(f.Path); err != nil {
				return nil, fmt.Errorf("bot_turn_start: %w", err)
			}
			if seen[f.Path] {
				return nil, fmt.Errorf("bot_turn_start: %s twice", f.Path)
			}
			seen[f.Path] = true
		}
		for _, p := range a.KeepFiles {
			if err := BotFilePath(p); err != nil {
				return nil, fmt.Errorf("bot_turn_start: %w", err)
			}
		}
		return a, nil
	case BotWorkspaceCollectKind:
		var a BotWorkspaceCollectArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if err := errors.Join(checkBotID(kind, a.BotID), checkBotLane(kind, a.LaneID)); err != nil {
			return nil, err
		}
		if a.Container && !botUUIDRe.MatchString(a.TurnID) {
			return nil, errors.New("bot_workspace_collect of a container turn needs its turnId")
		}
		if a.Discard && !a.Container {
			return nil, errors.New("bot_workspace_collect discards only a container turn's container")
		}
		if a.KeepSession != nil {
			if err := a.session().Validate(); err != nil || !a.Container {
				return nil, errors.Join(errors.New("bot_workspace_collect keeps only a container turn's session, by its ids"), err)
			}
		}
		for p := range a.Base {
			if err := BotFilePath(p); err != nil {
				return nil, fmt.Errorf("bot_workspace_collect: %w", err)
			}
		}
		return a, nil
	case BotSessionDropKind:
		return parseBotSessionDrop(decode)
	case BotGateRunKind:
		var a BotGateRunArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if err := errors.Join(checkBotID(kind, a.BotID), checkBotLane(kind, a.LaneID)); err != nil {
			return nil, err
		}
		if strings.TrimSpace(a.Command) == "" || len(a.Command) > 4096 || strings.ContainsRune(a.Command, 0) {
			return nil, errors.New("bot_gate_run needs a command of at most 4096 bytes")
		}
		if a.Container != nil && (a.Container.Image == "" || a.LaneID != "" || a.Container.Session != nil) {
			return nil, errors.New("bot_gate_run: a container's gate needs its image, and has no lane's folder or session")
		}
		if len(a.Files) > BotMaxFiles || len(a.Files) > 0 && a.LaneID == "" && a.Container == nil {
			return nil, fmt.Errorf("bot_gate_run: at most %d files, and only for a lane's folder", BotMaxFiles)
		}
		for _, f := range a.Files {
			if err := BotFilePath(f.Path); err != nil {
				return nil, fmt.Errorf("bot_gate_run: %w", err)
			}
		}
		return a, nil
	}
	return nil, fmt.Errorf("unknown command kind %q", kind)
}

func isBotKind(kind string) bool {
	return kind == BotTurnStartKind || kind == BotWorkspaceCollectKind || kind == BotGateRunKind || kind == BotSessionDropKind
}

// botsDir is where bots' directories are: BotsDir, else ~/.local/share/intelligence/bots.
func (w *Watcher) botsDir() (string, error) {
	if w.BotsDir != "" {
		return w.BotsDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("no home directory for the bots' directories")
	}
	return filepath.Join(home, defaultBotsDirSuffix), nil
}

// executeBot runs a bot command kind: gate and collect need no Paseo daemon.
func (w *Watcher) executeBot(ctx context.Context, cmd Command, parsed any) (CommandResult, error) {
	switch a := parsed.(type) {
	case BotGateRunArgs:
		if a.Container != nil {
			return w.runBotContainerGate(ctx, cmd.ID, a)
		}
		path := gatePath()
		if err := checkGateTools(path); err != nil {
			return CommandResult{}, err
		}
		dir, err := w.botDir(botLane{a.BotID, a.LaneID})
		if err != nil {
			return CommandResult{}, err
		}
		if len(a.Files) > 0 {
			if err := w.refreshBotDir(dir, a); err != nil {
				return CommandResult{}, err
			}
		}
		g := w.runBotGate(ctx, dir, path, a)
		return CommandResult{Gate: &g}, nil
	case BotWorkspaceCollectArgs:
		if a.Container {
			return w.collectBotContainer(ctx, cmd.ID, a)
		}
		dir, err := w.existingBotDir(botLane{a.BotID, a.LaneID})
		if err != nil {
			return CommandResult{}, err
		}
		if dir == "" {
			return CommandResult{BotFiles: &BotFilesResult{Changed: []BotFileChange{}}}, nil
		}
		r, err := collectBotWorkspace(dir, a.Base)
		return CommandResult{BotFiles: &r}, err
	case BotSessionDropArgs:
		return w.dropBotSession(a)
	case BotTurnStartArgs:
		defer w.noteBotStart(a.ReuseAgentID)()
		start := w.startBotTurn
		if a.Container != nil {
			start = w.startBotContainerTurn
		}
		cmd.mark = w.BotStartMarks.command(cmd.ID)
		res, err := start(ctx, cmd, a)
		var maybe *mayHaveStartedError
		res.NotStarted = err != nil && !errors.As(err, &maybe)
		res.NeverGiven = res.NotStarted && cmd.mark != nil && !cmd.mark.failed && w.BotStartMarks.NeverGiven(cmd)
		return res, err
	}
	return CommandResult{}, fmt.Errorf("unknown command kind %q", cmd.Kind)
}

// mayHaveStartedError is a bot_turn_start's failure after an agent may have been given the turn.
// Only two requests give one a turn: sending to the warm agent and creating a new one
// (createBotAgent). A failure without this error comes before either, or the daemon refused.
type mayHaveStartedError struct{ error }

func (e *mayHaveStartedError) Unwrap() error { return e.error }

// createBotAgent is createAgent for a bot's turn. A failure is a mayHaveStartedError unless the
// request never left this host, or the daemon refused it and keeps no agent (archived ones
// included) with the command's label. A check that does not prove so leaves the start in doubt. cmd's mark is
// made before the request, and taken back with that proof.
func createBotAgent(ctx context.Context, c *paseo.Client, creds *devboxsecrets.Dir, env map[string]string, a CreateAgentArgs, cmd Command, key, freshKey string) (CommandResult, error) {
	if _, err := LoginEnv(creds, a.Provider, a.Login); err != nil {
		return CommandResult{}, err
	}
	if err := cmd.mark.set(); err != nil {
		return CommandResult{}, err
	}
	res, err := createAgent(ctx, c, creds, env, a, cmd.ID, key, freshKey)
	if err == nil && res.AgentID == "" {
		err = errors.New("the Paseo daemon started no agent")
	}
	if err == nil {
		return res, nil
	}
	if paseo.NotSent(err) {
		cmd.mark.takeBack()
		return res, err
	}
	if paseo.Refused(err) {
		began := time.Now()
		made, lerr := c.HasAgentLabelled(ctx, "intelligence.command", cmd.ID)
		took := time.Since(began).Round(time.Millisecond)
		switch {
		case lerr != nil:
			log.Printf("bot start %s refused; whether it left an agent is unknown (%s): %v", cmd.ID, took, lerr)
		case made:
			log.Printf("bot start %s refused, but it left an agent (%s)", cmd.ID, took)
		default:
			log.Printf("bot start %s refused and left no agent (%s)", cmd.ID, took)
			cmd.mark.takeBack()
			return res, err
		}
	}
	return res, &mayHaveStartedError{err}
}

// botTurnEnv is the launch environment of the agent that runs a's turn in dir.
func (w *Watcher) botTurnEnv(a BotTurnStartArgs, lane botLane, dir string) map[string]string {
	env := botAgentEnv(a, dir)
	env[gitParametersEnv] = NoPushToGitHub // here, not in botAgentEnv: a container's git goes through its own gateway
	maps.Copy(env, w.AgentEnv)
	if w.GatewayRelayAddr != "" && env["ANTHROPIC_BASE_URL"] != "" {
		env["ANTHROPIC_BASE_URL"] = "http://" + w.GatewayRelayAddr + "/bot/" + lane.key() + "/anthropic"
		if a.Provider != "claude" {
			// The wrapper routes Codex and agy, and may start one before the note it reads lists a new
			// workspace. Not Claude, whose base URL is its route: a changed env ends every warm session.
			env[sandbox.BotRouteEnv] = lane.key()
		}
	}
	maps.Copy(env, w.BotPDW.Env(w.GatewayRelayAddr, lane))
	return env
}

// botAgentEnv is what the agent of a's turn is told of its bot, in a container too, and for Claude
// how long to keep its prompt cache: a warm session goes on after the turn, while an isolated one ends with it, as does
// one in a container that is not to be kept.
func botAgentEnv(a BotTurnStartArgs, dir string) map[string]string {
	env := map[string]string{botIDEnv: a.BotID, botTurnIDEnv: a.TurnID, botDirEnv: dir}
	if a.Provider == "claude" {
		ttl := promptcache.Long
		if a.IsolatedSession || a.Container != nil && a.Container.Session == nil {
			ttl = promptcache.Short
		}
		maps.Copy(env, promptcache.Env(ttl))
	}
	return env
}

// startBotTurn runs startBotTurnSteps, records in the result how long each step took, also of one
// that failed, and logs a slow one.
func (w *Watcher) startBotTurn(ctx context.Context, cmd Command, a BotTurnStartArgs) (CommandResult, error) {
	clock := newBotStartClock()
	res, err := w.startBotTurnSteps(ctx, cmd, a, clock)
	res.BotStart = clock.done()
	w.logSlowBotStart(a, res.BotStart)
	return res, err
}

// startBotTurnSteps writes the bot's files into the turn's folder (its lane's, else the bot's), then continues its warm agent or starts one.
func (w *Watcher) startBotTurnSteps(ctx context.Context, cmd Command, a BotTurnStartArgs, clock *botStartClock) (CommandResult, error) {
	lane := botLane{a.BotID, a.LaneID}
	dir, err := w.prepareBotDir(lane, a)
	if err == nil && w.BotGuard != "" {
		if err := installBotGuard(dir, w.BotGuard); err != nil {
			log.Printf("bot %s: its turn starts without the reminder on outside changes: %v", a.BotID, err)
		}
	}
	clock.lap(&clock.times.FilesMs)
	if err != nil {
		return CommandResult{}, err
	}
	if err := noteTurnKey(dir, a.TurnID, cmd.BotTurnKey); err != nil {
		return CommandResult{}, err
	}
	if w.BotGateway != nil {
		w.BotGateway.SetTurn(lane.key(), a.TurnID)
	}
	w.BotPDW.SetTurn(lane, a.TurnID)
	c := w.waitClient(ctx, cmd)
	clock.lap(&clock.times.ConnectMs)
	if c == nil {
		return CommandResult{}, errors.New("not connected to the Paseo daemon")
	}
	key := cmd.IdempotencyKey
	if key == "" {
		key = cmd.ID
	}
	model, thinking := w.startModel(a.Provider, a.Model, a.Thinking)
	turnPrompt := a.TurnPrompt
	if turnPrompt == "" {
		turnPrompt = a.Prompt
	}
	env := w.botTurnEnv(a, lane, dir)
	envHash := botEnvFingerprint(env)
	var skipReason string
	if a.ReuseAgentID != "" && !a.IsolatedSession {
		r, why, ok, err := w.continueBotAgent(ctx, c, cmd, a, dir, model, turnPrompt, envHash, clock)
		if ok || err != nil {
			return r, err
		}
		skipReason = why
	}
	wsID := ""
	w.mu.Lock()
	for _, ws := range w.workspaces {
		if ws.Directory == dir {
			wsID = ws.ID
			break
		}
	}
	w.mu.Unlock()
	if wsID == "" {
		ws, err := c.CreateWorkspace(ctx, paseo.CreateWorkspace{Cwd: dir, Title: a.Title, IdempotencyKey: key + ":workspace"})
		if err != nil {
			return CommandResult{}, fmt.Errorf("bot workspace: %w", err)
		}
		wsID = ws.ID
	}
	err = w.ensureProviderReady(ctx, a.Provider)
	clock.lap(&clock.times.WorkspaceMs)
	if err != nil {
		return CommandResult{WorkspaceID: wsID}, err
	}
	labels := map[string]string{botLabel: a.BotID, botTurnLabel: a.TurnID, botEnvHashLabel: envHash}
	if a.LaneID != "" {
		labels[botLaneLabel] = a.LaneID
	}
	maps.Copy(labels, a.Labels)
	if a.IsolatedSession {
		labels[botIsolatedLabel] = "true"
	}
	ag := CreateAgentArgs{WorkspaceID: wsID, Cwd: dir, Provider: a.Provider, Model: model, Thinking: thinking, Mode: a.Mode,
		Title: a.Title, Prompt: a.Prompt, Labels: labels}
	gen := w.antigravityLeaseGen()
	res, err := createBotAgent(ctx, c, w.Credentials, env, ag, cmd, key+":agent", key+":agent:retry:"+cmd.ID)
	clock.lap(&clock.times.CreateMs)
	res.WorkspaceID = cmp.Or(res.WorkspaceID, wsID)
	res.ReuseSkipReason = skipReason
	if err != nil {
		return res, fmt.Errorf("bot agent: %w", err)
	}
	if a.Provider == "antigravity" {
		w.noteAntigravityAgentFresh(res.AgentID, gen)
	}
	if err := noteAgentTurn(dir, res.AgentID, a.TurnID); err != nil {
		log.Printf("bot %s: note agent %s's turn: %v", a.BotID, res.AgentID, err) // .turn still names it
	}
	return res, nil
}

// BotTurnKindLabel is the label in which the server tells the host a turn's kind.
const BotTurnKindLabel = "intelligence.bot-turn-kind"

// reopenClosedForTurn reports whether a turn of kind may reload an idle-closed agent: chat and
// goal turns do; routines and heartbeats stay on their prior behavior (a closed agent starts a
// fresh session instead of growing one endless routine session). An empty kind (older server)
// keeps chat-style reopening.
func reopenClosedForTurn(kind string) bool {
	return kind == "" || kind == "message" || kind == "goal"
}

// botEnvFingerprint hashes the stable (non-turn-specific) launch environment of a bot agent so a
// warm session whose gateway relay or proxy changed since creation starts fresh instead of
// keeping the environment it was launched with.
func botEnvFingerprint(env map[string]string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		if k == botTurnIDEnv {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(env[k]))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// continueBotAgent steers the turn into the bot's warm agent when it is still the bot's (in its
// directory, on the same provider, model and launch environment, not errored), reloading it first
// if idle-closed, archived or holding an Antigravity token from before a lease rotation. It returns
// why it fell back when ok is false and err is nil, and errors only when the agent may have got the
// turn (a new agent would then run it a second time) or no agent can be given it (botStartMark.set).
func (w *Watcher) continueBotAgent(ctx context.Context, c *paseo.Client, cmd Command, a BotTurnStartArgs, dir, model, text, envHash string, clock *botStartClock) (CommandResult, string, bool, error) {
	unlock, err := w.lockAgent(ctx, a.ReuseAgentID)
	clock.lap(&clock.times.LockMs)
	if err != nil {
		return CommandResult{}, "", false, err
	}
	defer unlock()
	ag, err := c.InspectAgent(ctx, a.ReuseAgentID)
	clock.lap(&clock.times.InspectMs)
	if err != nil || ag == nil {
		return CommandResult{}, "agent_missing", false, nil
	}
	if end, from := w.lastTurnEnd(ag); !end.IsZero() {
		idle := max(0, clock.start.Sub(end).Milliseconds())
		clock.times.IdleMs, clock.times.IdleFrom = &idle, from
	}
	switch {
	case ag.Cwd != "" && filepath.Clean(ag.Cwd) != dir:
		return CommandResult{}, "cwd_changed", false, nil
	case ag.Provider != a.Provider:
		return CommandResult{}, "provider_changed", false, nil
	case a.Model != "" && ag.Model != a.Model && ag.Model != model && ag.ModelName() != a.Model && ag.ModelName() != model:
		return CommandResult{}, "model_changed", false, nil
	case ag.Status == "error":
		clock.times.ReloadReason = ReloadError
		return CommandResult{}, "agent_errored", false, nil
	case ag.Status == "closed" && !reopenClosedForTurn(a.Labels[BotTurnKindLabel]):
		return CommandResult{}, "agent_closed", false, nil
	case ag.Labels[botEnvHashLabel] == "":
		return CommandResult{}, "env_untracked", false, nil
	case ag.Labels[botEnvHashLabel] != envHash:
		return CommandResult{}, "env_changed", false, nil
	}
	reload := w.turnReload(ag)
	clock.times.ReloadReason = reload
	if reload != ReloadNone {
		err := w.reloadForTurn(ctx, c, ag)
		clock.lap(&clock.times.ReloadMs)
		if err != nil {
			return CommandResult{}, "refresh_failed", false, nil
		}
		if refreshed, ierr := c.InspectAgent(ctx, ag.ID); ierr == nil && refreshed != nil {
			ag = refreshed
		} else {
			ag.ArchivedAt = time.Time{}
			if ag.Status == "closed" {
				ag.Status = "idle"
			}
		}
		clock.lap(&clock.times.InspectMs)
		if ag.Status == "error" || ag.Status == "closed" {
			return CommandResult{}, "refresh_failed", false, nil
		}
		w.mu.Lock()
		if w.agents != nil {
			ag.ArchivedAt = time.Time{}
			w.setAgentLocked(*ag)
		}
		w.mu.Unlock()
	}
	// before the message: the agent may run a command for the turn as soon as it has it
	if err := noteAgentTurn(dir, ag.ID, a.TurnID); err != nil {
		return CommandResult{}, "note_turn_failed", false, nil
	}
	if err := cmd.mark.set(); err != nil {
		return CommandResult{}, "", false, err
	}
	err = c.SendMessage(ctx, ag.ID, text, cmd.ID, paseo.Steer)
	clock.lap(&clock.times.SendMs)
	if err != nil {
		if paseo.NotSent(err) || paseo.Refused(err) {
			cmd.mark.takeBack()
			return CommandResult{}, "send_refused", false, nil
		}
		return CommandResult{}, "", false, &mayHaveStartedError{fmt.Errorf("sending the turn to the bot's agent: %w", err)}
	}
	return CommandResult{WorkspaceID: ag.WorkspaceID, AgentID: ag.ID, Reused: true}, "", true, nil
}

// safeBotPath is rel under dir, refusing any symlink or non-directory on the way, and making the
// missing directories (0700).
func safeBotPath(dir, rel string) (string, error) {
	segs := strings.Split(rel, "/")
	cur := dir
	for _, s := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, s)
		st, err := os.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(cur, 0o700); err != nil {
				return "", err
			}
			continue
		case err != nil:
			return "", err
		case st.Mode()&fs.ModeSymlink != 0:
			return "", fmt.Errorf("bot file %s: %s is a symlink: a bot writes only inside its own directory", rel, cur)
		case !st.IsDir():
			return "", fmt.Errorf("bot file %s: %s is not a directory", rel, cur)
		}
	}
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if r, err := filepath.Rel(dir, full); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("bot file %s escapes the bot's directory", rel)
	}
	if st, err := os.Lstat(full); err == nil && (st.Mode()&fs.ModeSymlink != 0 || !st.Mode().IsRegular()) {
		return "", fmt.Errorf("bot file %s is a symlink or not a regular file", rel)
	}
	return full, nil
}

// writeBotFile writes content at rel in dir (0600, a skill's script 0700) through a temporary file, so a reader never
// sees half of it.
func writeBotFile(dir, rel, content string) error {
	full, err := safeBotPath(dir, rel)
	if err != nil {
		return err
	}
	if cur, err := os.ReadFile(full); err == nil && string(cur) == content {
		return nil
	}
	if err := keepIfUnsavable(dir, rel); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), ".write-*")
	if err != nil {
		return err
	}
	_, werr := tmp.WriteString(content)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		mode := fs.FileMode(0o600)
		if strings.HasPrefix(content, "#!") && BotSkillCompanion(rel) { // a skill's script, run by its path
			mode = 0o700
		}
		werr = os.Chmod(tmp.Name(), mode)
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), full)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}

// BotInstructionShadows are the files in a bot's directory that stop its agent loading AGENTS.md
// there: Claude Code's CLAUDE.md and CLAUDE.local.md, and Codex's AGENTS.override.md. The bot
// prompt leaves AGENTS.md to the agent only when none of them is a bot file, so the host keeps
// them exactly as the turn sends them: one left from an earlier turn, a deleted bot file or one
// the agent wrote itself, is removed, never to hide AGENTS.md from an agent that is not given it.
var BotInstructionShadows = []string{"CLAUDE.md", "CLAUDE.local.md", "AGENTS.override.md"}

// materializeBotFiles makes dir's workspace files exactly files: each is written, and a workspace
// file (BotWorkspaceKind) or instruction shadow (BotInstructionShadows) the turn did not send is
// removed. Anything else there stays, a companion skill file the server never sent (notedSkillFiles)
// or names in keep included.
func materializeBotFiles(dir string, files []BotFile, keep []string) error {
	want := map[string]bool{}
	synced, note := notedSkillFiles(dir), map[string]string{}
	for _, p := range keep {
		if sum, ok := synced[p]; ok && BotSkillCompanion(p) {
			want[p], note[p] = true, sum
		}
	}
	for _, f := range files {
		if err := BotFilePath(f.Path); err != nil {
			return err
		}
		if err := keepNeverSent(dir, f.Path, f.Content, synced); err != nil {
			return err
		}
		if err := writeBotFile(dir, f.Path, f.Content); err != nil {
			return err
		}
		want[f.Path] = true
		if BotSkillCompanion(f.Path) {
			note[f.Path] = sha256Hex(f.Content)
		}
	}
	for _, name := range BotInstructionShadows {
		st, err := os.Lstat(filepath.Join(dir, name))
		if want[name] || errors.Is(err, fs.ErrNotExist) || err == nil && st.IsDir() {
			continue // sent, absent or a directory (no instructions)
		}
		if err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	if err := walkBotWorkspace(dir, func(rel string, d fs.DirEntry) error {
		if _, had := synced[rel]; want[rel] || !d.Type().IsRegular() || BotSkillCompanion(rel) && !had {
			return nil
		}
		if err := keepIfUnsavable(dir, rel); err != nil {
			return err
		}
		return os.Remove(filepath.Join(dir, filepath.FromSlash(rel)))
	}); err != nil {
		return err
	}
	return noteSkillFiles(dir, note)
}

// walkBotWorkspace calls fn for each entry at a workspace file's path (BotWorkspaceKind) in dir,
// symlinks included, without following one or going into any other directory.
func walkBotWorkspace(dir string, fn func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir {
				return err
			}
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			segs := strings.Split(rel, "/")
			switch {
			case len(segs) == 1 && slices.Contains([]string{"memory", BotSkillsDir, "pages", "state"}, rel):
				return nil
			case skillDir(rel):
				return nil
			}
			return filepath.SkipDir
		}
		if _, ok := BotWorkspaceKind(rel); !ok {
			return nil
		}
		return fn(rel, d)
	})
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// collectBotWorkspace is dir's workspace files that differ from base, and base's that are gone. The
// companion skill files come last, so no number or size of them keeps another file from being saved;
// a new one is taken only while the folder syncs fewer than botMaxSkillFiles. What it cannot take is kept
// (unsavedFiles).
func collectBotWorkspace(dir string, base map[string]string) (BotFilesResult, error) {
	r, _, err := collectBotFiles(&unsavedFiles{main: botMainDir(dir), dir: dir}, base)
	return r, err
}

// collectBotFiles is collectBotWorkspace with left for what it cannot take. lost: some of that could not
// be kept either.
func collectBotFiles(left *unsavedFiles, base map[string]string) (r BotFilesResult, lost bool, err error) {
	dir := left.dir
	r = BotFilesResult{Changed: []BotFileChange{}}
	total := 0
	present := map[string]bool{}
	synced := notedSkillFiles(dir)
	for p, sum := range base {
		if BotSkillCompanion(p) {
			synced[p] = sum
		}
	}
	room := botMaxSkillFiles - len(synced)
	take := func(rel string, d fs.DirEntry) error {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if d.Type()&fs.ModeSymlink != 0 {
			if !linksToShared(botMainDir(dir), full) {
				left.note(rel, BotUnsavedSymlink)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			left.note(rel, BotUnsavedNotRegular)
			return nil
		}
		start, had := synced[rel]
		fresh := BotSkillCompanion(rel) && !had
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if fresh && room <= 0 {
			left.add(rel, info.Size(), BotUnsavedTooMany, false)
			return nil
		}
		b, why := readSavable(full, info.Size())
		if why != "" {
			left.add(rel, info.Size(), why, had)
			return nil
		}
		content := string(b)
		sum := sha256Hex(content)
		if base[rel] == sum || had && start == sum {
			return nil
		}
		if total+len(b) > botCollectMaxBytes {
			left.add(rel, info.Size(), BotUnsavedCollectFull, had)
			return nil
		}
		total += len(b)
		kind, _ := BotWorkspaceKind(rel)
		r.Changed = append(r.Changed, BotFileChange{Path: rel, Kind: kind, Content: content, SHA256: sum})
		if fresh {
			room--
		}
		return nil
	}
	type entry struct {
		rel string
		d   fs.DirEntry
	}
	var companions []entry
	err = walkBotWorkspace(dir, func(rel string, d fs.DirEntry) error {
		present[rel] = true
		if BotSkillCompanion(rel) {
			companions = append(companions, entry{rel, d})
			return nil
		}
		return take(rel, d)
	})
	if err != nil {
		return r, left.lost, err
	}
	for _, c := range companions {
		if err := take(c.rel, c.d); err != nil {
			return r, left.lost, err
		}
	}
	r.Unsaved = left.all()
	for p := range base {
		if _, ok := BotWorkspaceKind(p); ok && !present[p] {
			r.Deleted = append(r.Deleted, p)
		}
	}
	slices.Sort(r.Deleted)
	slices.SortFunc(r.Changed, func(a, b BotFileChange) int { return strings.Compare(a.Path, b.Path) })
	return r, left.lost, nil
}

// capBuffer keeps at most max bytes and remembers whether more came.
type capBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (b *capBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room < len(p) {
		b.over = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

// runBotGate runs a's command with sh -c in dir, in its own process group, for at most 30s, and
// reads its verdict (ParseBotGate). A gate that times out, prints too much or cannot start fails
// closed with why; its result still carries what it printed. path is its PATH (gatePath).
func (w *Watcher) runBotGate(ctx context.Context, dir, path string, a BotGateRunArgs) BotGateResult {
	limit := w.botGateLimit()
	cctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(cctx, gateShell, "-c", a.Command)
	cmd.Args[0] = "sh" // as its messages name it
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+path, botIDEnv+"="+a.BotID, botDirEnv+"="+dir)
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	stdout, stderr := &capBuffer{max: botGateMaxOutput}, &capBuffer{max: botGateMaxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	start := time.Now()
	err := cmd.Run()
	exit := 0
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		exit = ee.ExitCode()
	case err != nil:
		exit = -1
	}
	if ee != nil {
		err = nil
	}
	return botGateResult(exit, stdout, stderr, time.Since(start), limit, cctx.Err() == context.DeadlineExceeded, err)
}

func (w *Watcher) botGateLimit() time.Duration {
	if w.botGateTimeout > 0 {
		return w.botGateTimeout
	}
	return botGateDefaultLimit
}

// botGateResult is the verdict of a gate that exited with exit after took, or was cut at limit
// (timedOut), or could not run (err).
func botGateResult(exit int, stdout, stderr *capBuffer, took, limit time.Duration, timedOut bool, err error) BotGateResult {
	g := ParseBotGate(exit, stdout.buf.String(), stderr.buf.String())
	g.DurationMs = took.Milliseconds()
	failed := ""
	switch {
	case timedOut:
		failed = fmt.Sprintf("gate command timed out after %s", limit)
	case stdout.over:
		failed = "gate command wrote more than 1 MiB to stdout"
	case err != nil:
		failed = fmt.Sprintf("gate command could not run: %v", err)
	}
	if failed != "" {
		g.Error, g.WakeAgent, g.Summary, g.Data = failed, false, "", nil
	}
	return g
}

func lastLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

func tail(s string, n int) string {
	if len(s) <= n {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(strings.ToValidUTF8(s[len(s)-n:], ""))
}

func clipRunes(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
