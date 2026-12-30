package botguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strconv"
	"strings"
)

// The three agent programs ask a command of ours before they run each of theirs, and take a no with its reason (docs/bots.md):
//
//   - Claude Code and Antigravity read it from a file in the folder that they start in: ClaudeSettings and AntigravityFile, which the
//     host client writes in a bot's folder.
//   - Codex reads such a file only in a folder that somebody trusted, so the provider wrapper gives it as arguments (CodexArgs).
//
// The command (Command) does nothing but in the agent of a bot's own turn, whose environment names the turn.

// TurnEnv names the turn in the environment of its agent.
const TurnEnv = "INTELLIGENCE_BOT_TURN_ID"

const (
	ClaudeFile      = ".claude/settings.local.json"
	AntigravityFile = ".agents/hooks.json"
	antigravityHook = "intelligence-outside-changes"
	hookTimeout     = 10 // seconds, after which the programs run the command
)

// Command is the shell line that asks exe, the intelligence binary, for provider. When it cannot be run, or fails, the program goes
// on: an older binary knows no bot-guard, and Claude Code takes the exit code of a crash for a no.
func Command(exe, provider string) string {
	q := "'" + strings.ReplaceAll(exe, "'", `'\''`) + "'"
	return `[ -z "$` + TurnEnv + `" ] || [ ! -x ` + q + ` ] || ` + q + " bot-guard hook " + provider + " 2>/dev/null || :"
}

func group(matcher, exe, provider string) map[string]any {
	return map[string]any{"matcher": matcher, "hooks": []any{map[string]any{"type": "command", "command": Command(exe, provider), "timeout": hookTimeout}}}
}

// ours says whether a hook group is one that an earlier host client wrote.
func ours(g any) bool {
	raw, err := json.Marshal(g)
	return err == nil && bytes.Contains(raw, []byte(" bot-guard hook "))
}

// ClaudeSettings adds the hook to Claude Code's settings, in place of an older one of ours, and keeps the rest. false: they are of another shape.
func ClaudeSettings(settings map[string]any, exe string) bool {
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok {
		if settings["hooks"] != nil {
			return false
		}
		hooks = map[string]any{}
	}
	had, ok := hooks["PreToolUse"].([]any)
	if !ok && hooks["PreToolUse"] != nil {
		return false
	}
	list := []any{}
	for _, g := range had {
		if !ours(g) {
			list = append(list, g)
		}
	}
	hooks["PreToolUse"] = append(list, group("Bash|Monitor", exe, "claude"))
	settings["hooks"] = hooks
	return true
}

// AntigravityHooks adds the hook to Antigravity's, by its name.
func AntigravityHooks(hooks map[string]any, exe string) {
	hooks[antigravityHook] = map[string]any{"PreToolUse": []any{group("run_command", exe, "antigravity")}}
}

// CodexArgs is Codex's args (args[0] the binary) with the hook, and its word that this one hook is trusted: Codex runs none that is
// not, and names one by where it stands and the hash of what it is. A Codex that reckons either in another way leaves the hook out and starts as ever.
func CodexArgs(args []string, exe string) []string {
	const matcher = "Bash"
	command := Command(exe, "codex")
	hash := sha256.Sum256(compact(map[string]any{"event_name": "pre_tool_use", "matcher": matcher,
		"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": hookTimeout, "async": false}}}))
	return append([]string{args[0],
		"-c", `hooks.PreToolUse=[{matcher="` + matcher + `",hooks=[{type="command",command=` + string(compact(command)) + `,timeout=` + strconv.Itoa(hookTimeout) + `}]}]`,
		"-c", `hooks.state={"/<session-flags>/config.toml:pre_tool_use:0:0"={trusted_hash="sha256:` + hex.EncodeToString(hash[:]) + `"}}`}, args[1:]...)
}

// compact is v as JSON with sorted keys and no escapes that JSON does not need. For a string it is a TOML string too.
func compact(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(v) // maps, strings and numbers
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// Hook answers provider's question on in: nothing (or {}) to let the command run, else a no with the sentence. What it cannot read, it lets run.
func Hook(provider string, in io.Reader) (answer []byte) {
	defer func() {
		if recover() != nil {
			answer = nil
		}
	}()
	var ask struct {
		Input struct {
			Command string `json:"command"`
		} `json:"tool_input"`
		Call struct {
			Args struct {
				Command string `json:"CommandLine"`
			} `json:"args"`
		} `json:"toolCall"`
	}
	_ = json.NewDecoder(io.LimitReader(in, 8<<20)).Decode(&ask)
	command := ask.Input.Command
	if provider == "antigravity" {
		command = ask.Call.Args.Command
	}
	why := Check(command).Refusal()
	var no any
	switch {
	case provider == "antigravity" && why == "":
		return []byte("{}\n")
	case provider == "antigravity":
		no = map[string]string{"decision": "deny", "reason": why}
	case why == "":
		return nil
	default:
		no = map[string]any{"hookSpecificOutput": map[string]string{"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": why}}
	}
	return append(compact(no), '\n')
}
