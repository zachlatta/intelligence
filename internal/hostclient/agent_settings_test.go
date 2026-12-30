package hostclient

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// claudeLocalSettings reads the worktree's .claude/settings.local.json.
func claudeLocalSettings(t *testing.T, dir string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, ".claude", "settings.local.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func deniedTools(t *testing.T, s map[string]any) []string {
	t.Helper()
	perms, _ := s["permissions"].(map[string]any)
	raw, _ := perms["deny"].([]any)
	var out []string
	for _, v := range raw {
		out = append(out, v.(string))
	}
	return out
}

// Claude Code's Monitor, ScheduleWakeup and CronCreate never wake an idle Paseo agent: a worker
// that ends its turn on one stops. Every Claude agent in a workflow worktree (the orchestrator and
// the sub-agents it starts there with paseo run) loads the worktree's local settings, so they deny
// those tools, and Git ignores the file, so no commit carries it.
func TestWorkflowWorktreeSettingsDenyWakeupTools(t *testing.T) {
	t.Parallel()
	_, wt := hookRepo(t, false)
	for range 2 { // a retried command changes nothing
		if err := installAgentSettings(wt); err != nil {
			t.Fatal(err)
		}
	}
	got := deniedTools(t, claudeLocalSettings(t, wt))
	for _, tool := range []string{"Monitor", "ScheduleWakeup", "CronCreate"} {
		if n := slices.Index(got, tool); n < 0 || slices.Index(got[n+1:], tool) >= 0 {
			t.Errorf("deny = %v, want %s once", got, tool)
		}
	}
	if out, err := exec.Command("git", "-C", wt, "status", "--porcelain").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("git status = %q, %v; want the settings ignored", out, err)
	}
}

// A worktree's own local settings are kept: the deny list is added to them.
func TestWorkflowWorktreeSettingsKeepExistingOnes(t *testing.T) {
	t.Parallel()
	_, wt := hookRepo(t, false)
	if err := os.MkdirAll(filepath.Join(wt, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{"model":"x","permissions":{"deny":["Bash(rm:*)","Monitor"],"allow":["Read"]}}`
	if err := os.WriteFile(filepath.Join(wt, ".claude", "settings.local.json"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installAgentSettings(wt); err != nil {
		t.Fatal(err)
	}
	s := claudeLocalSettings(t, wt)
	perms := s["permissions"].(map[string]any)
	if s["model"] != "x" || len(perms["allow"].([]any)) != 1 {
		t.Errorf("settings = %v, want the existing keys kept", s)
	}
	if got := deniedTools(t, s); !slices.Equal(got, []string{"Bash(rm:*)", "Monitor", "ScheduleWakeup", "CronCreate"}) {
		t.Errorf("deny = %v", got)
	}
}

// Settings that are not JSON are left alone, and the error says so.
func TestWorkflowWorktreeSettingsRefuseToOverwriteBadJSON(t *testing.T) {
	t.Parallel()
	_, wt := hookRepo(t, false)
	if err := os.MkdirAll(filepath.Join(wt, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(wt, ".claude", "settings.local.json")
	if err := os.WriteFile(file, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installAgentSettings(wt); err == nil {
		t.Fatal("no error for unreadable settings")
	}
	if raw, _ := os.ReadFile(file); string(raw) != "{not json" {
		t.Errorf("settings rewritten: %q", raw)
	}
}

// The host writes the settings when it makes a workflow's orchestrator worktree, before any agent
// runs there, whether or not the repository has commit hooks.
func TestCreateWorkflowWorkspaceDeniesWakeupTools(t *testing.T) {
	main, _ := hookRepo(t, false)
	created := main + "-worktrees/wf-run"
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "-q", "-b", "wf-run", created).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	raw, err := json.Marshal(CreateWorkspaceArgs{Cwd: main, Worktree: true, Branch: "wf-run", Base: "main",
		Agent: &CreateAgentArgs{Provider: "claude", Labels: map[string]string{"intelligence.run": "run", "intelligence.role": "orchestrator"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := execute(t, w, CreateWorkspaceKind, string(raw)); err != nil || res.WorkspaceID == "" {
		t.Fatalf("workspace creation: %+v, %v", res, err)
	}
	if got := deniedTools(t, claudeLocalSettings(t, created)); !slices.Contains(got, "ScheduleWakeup") {
		t.Errorf("deny = %v", got)
	}
}

// Every Claude agent Intelligence starts for a run gets the wake-up tools disallowed at launch,
// wherever it runs: a worktree, a run with no repository (its orchestrator starts in ~), a run
// container's checkout, or a worker started into a workspace. Agents that are not a run's, and other
// providers, are started as they were.
func TestRunClaudeAgentsLaunchWithoutWakeupTools(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	run := `"labels":{"intelligence.run":"run-1","intelligence.role":"orchestrator"}`
	for i, c := range []struct{ kind, args string }{
		{CreateWorkspaceKind, `{"cwd":"/w/home","agent":{"provider":"claude","prompt":"go",` + run + `}}`},      // no repository: ~
		{CreateWorkspaceKind, `{"cwd":"/w/container","agent":{"provider":"claude","prompt":"go",` + run + `}}`}, // a container's checkout
		{CreateAgentKind, `{"cwd":"/w/app","provider":"claude","prompt":"go","labels":{"intelligence.run":"run-1","intelligence.role":"worker"}}`},
		{CreateAgentKind, `{"cwd":"/w/app","provider":"claude","prompt":"go"}`},            // not a run's
		{CreateAgentKind, `{"cwd":"/w/app","provider":"codex","prompt":"go",` + run + `}`}, // not Claude
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := w.Execute(ctx, Command{ID: fmt.Sprintf("cmd-%d", i), Kind: c.kind, Args: json.RawMessage(c.args)})
		cancel()
		if err != nil {
			t.Fatal(c.args, err)
		}
	}
	reqs := d.Requests("agent.create.request")
	if len(reqs) != 5 {
		t.Fatalf("%d agent requests", len(reqs))
	}
	for i, req := range reqs {
		cfg := req["config"].(map[string]any)
		env, _ := req["env"].(map[string]any)
		window, set := env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"]
		if set != (i < 2) || set && window != "150000" {
			t.Errorf("request %d: Claude orchestrator compaction window = %v", i, window)
		}
		opts, _ := cfg["providerOptions"].(map[string]any)
		var tools []string
		for _, v := range func() []any { l, _ := opts["disallowedTools"].([]any); return l }() {
			tools = append(tools, v.(string))
		}
		if want := i < 3; want != slices.Equal(tools, []string{"Monitor", "ScheduleWakeup", "CronCreate"}) || !want && cfg["providerOptions"] != nil {
			t.Errorf("request %d: config = %v, want disallowed wake-up tools: %v", i, cfg, want)
		}
	}
}
