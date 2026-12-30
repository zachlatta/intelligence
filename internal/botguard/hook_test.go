package botguard

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// What each program sends about a command, and what it takes for an answer, as Claude Code 2.1, Codex 0.180 and Antigravity 1.6 do.
func TestHookAnswersEachProgramInItsOwnWords(t *testing.T) {
	ask := func(provider, command string) string {
		c, _ := json.Marshal(command)
		in := `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":` + string(c) + `},"cwd":"/srv/bot"}`
		if provider == "antigravity" {
			in = `{"hookEventName":"PreToolUse","lastUserInput":"gh workflow run test.yml","toolCall":{"name":"run_command","args":{"CommandLine":` + string(c) + `}}}`
		}
		return string(Hook(provider, strings.NewReader(in)))
	}
	for _, provider := range []string{"claude", "codex", "antigravity"} {
		for _, c := range free {
			if got := ask(provider, c); got != "" && got != "{}\n" {
				t.Errorf("%s: %s is answered %s", provider, short(c), got)
			}
		}
		for k, list := range refused {
			for _, c := range list {
				var no struct {
					Decision, Reason string
					Out              struct{ HookEventName, PermissionDecision, PermissionDecisionReason string } `json:"hookSpecificOutput"`
				}
				if err := json.Unmarshal([]byte(ask(provider, c)), &no); err != nil {
					t.Fatalf("%s: %s: %v", provider, short(c), err)
				}
				says, why := no.Out.PermissionDecision, no.Out.PermissionDecisionReason
				if provider == "antigravity" {
					says, why = no.Decision, no.Reason
				}
				if says != "deny" || why != k.Refusal() {
					t.Errorf("%s: %s is answered %q: %q", provider, short(c), says, why)
				}
			}
		}
		for _, broken := range []string{"", "{", "[]", `{"tool_input":{"command":7},"toolCall":7}`, "\x00"} {
			if got := string(Hook(provider, strings.NewReader(broken))); got != "" && got != "{}\n" {
				t.Errorf("%s: %q is answered %s", provider, broken, got)
			}
		}
	}
}

// The line that the programs run does nothing outside a turn, or without its binary, and never fails.
func TestTheHookIsOnlyForATurn(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "it's here")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho asked \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "old")
	if err := os.WriteFile(old, []byte("#!/bin/sh\necho unknown command >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, exe, turn, want string }{
		{"in a turn", exe, "turn-1", "asked bot-guard hook claude"}, {"a run's agent, or a person", exe, "", ""}, {"with the binary gone", exe + "x", "turn-1", ""},
		{"with an older binary, or a crash", old, "turn-1", ""},
	} {
		cmd := exec.Command("sh", "-c", Command(c.exe, "claude"))
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), TurnEnv + "=" + c.turn}
		if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != c.want {
			t.Errorf("%s: %q, %v", c.name, out, err)
		}
	}
}

func TestTheHookIsWrittenOnceBesideOthers(t *testing.T) {
	settings := map[string]any{}
	if err := json.Unmarshal([]byte(`{"permissions":{"deny":["Monitor"]},"hooks":{"Stop":[1],"PreToolUse":[{"matcher":"Edit","hooks":[]}]}}`), &settings); err != nil {
		t.Fatal(err)
	}
	for _, exe := range []string{"/old/intelligence", "/new/intelligence", "/new/intelligence"} {
		if !ClaudeSettings(settings, exe) {
			t.Fatal("not taken")
		}
		raw, _ := json.Marshal(settings) // as the next turn reads it
		settings = map[string]any{}
		if err := json.Unmarshal(raw, &settings); err != nil {
			t.Fatal(err)
		}
	}
	raw := string(compact(settings))
	if strings.Count(raw, "bot-guard hook claude") != 1 || strings.Contains(raw, "/old/") || !strings.Contains(raw, `"matcher":"Edit"`) || !strings.Contains(raw, `"Stop":[1]`) || !strings.Contains(raw, "Monitor") {
		t.Errorf("settings: %s", raw)
	}
	for _, odd := range []map[string]any{{"hooks": "x"}, {"hooks": map[string]any{"PreToolUse": "x"}}} {
		if ClaudeSettings(odd, "/x") {
			t.Errorf("%v was changed", odd)
		}
	}
}

// Codex runs a hook only when its hash is the one that it reckons itself. This one it gave for this hook (0.180.0, hooks/list).
func TestCodexArgsNameTheHashThatCodexReckons(t *testing.T) {
	args := CodexArgs([]string{"/bin/codex", "app-server"}, "/opt/example/intelligence")
	if len(args) != 6 || args[0] != "/bin/codex" || args[5] != "app-server" {
		t.Fatalf("args: %q", args)
	}
	const want = `hooks.state={"/<session-flags>/config.toml:pre_tool_use:0:0"={trusted_hash="sha256:25e27c50b88db98a059a45b1f7a950ffa7341b274aebe874c6c23bb0bf78dd2a"}}`
	if args[4] != want {
		t.Errorf("state: %s", args[4])
	}
	if codex, err := exec.LookPath("codex"); err == nil && os.Getenv("BOTGUARD_REAL_CODEX") != "" {
		if got := codexTrusts(t, codex, args[1:5]); got != "trusted" {
			t.Errorf("the Codex here says that it is %q", got)
		}
	}
	if !slices.Contains(args, "-c") {
		t.Error("no -c")
	}
}

// codexTrusts asks a real Codex what it makes of the hook. It takes no login and starts no turn.
func codexTrusts(t *testing.T, codex string, args []string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), codex, append(slices.Clone(args), "app-server")...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "CODEX_HOME="+t.TempDir())
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	_, _ = in.Write([]byte(`{"id":1,"method":"initialize","params":{"clientInfo":{"name":"test","version":"1"},"capabilities":{"experimentalApi":true}}}` + "\n" +
		`{"method":"initialized","params":{}}` + "\n" + `{"id":2,"method":"hooks/list","params":{"cwds":["` + cmd.Dir + `"]}}` + "\n"))
	for dec := json.NewDecoder(out); ; {
		var a struct {
			ID     int
			Result struct {
				Data []struct {
					Hooks []struct{ TrustStatus, CurrentHash string }
				}
			}
		}
		if err := dec.Decode(&a); err != nil {
			t.Fatal(err)
		}
		if a.ID == 2 {
			if len(a.Result.Data) != 1 || len(a.Result.Data[0].Hooks) != 1 {
				return "not there"
			}
			t.Logf("its hash: %s", a.Result.Data[0].Hooks[0].CurrentHash)
			return a.Result.Data[0].Hooks[0].TrustStatus
		}
	}
}
