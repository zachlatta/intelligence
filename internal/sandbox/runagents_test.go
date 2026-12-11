package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var relayEnv = map[string]string{
	"HTTPS_PROXY": "http://127.0.0.1:13128", "https_proxy": "http://127.0.0.1:13128",
	"ANTHROPIC_BASE_URL": "http://127.0.0.1:13128/anthropic", "ANTHROPIC_AUTH_TOKEN": "intelligence-gateway-relay",
}

func routed(now time.Time, providers ...string) RunAgents {
	return RunAgents{UpdatedAt: now, Workspaces: []string{"wks_run"}, Env: relayEnv, Relay: "127.0.0.1:13128", Providers: providers}
}

func relayUp(string) error { return nil }

func has(env []string, kv string) bool { return slices.Contains(env, kv) }

func hasKey(env []string, key string) bool {
	return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, key+"=") })
}

// Every agent in a workflow run's Paseo workspace, the sub-agents the orchestrator starts with
// `paseo run` included (they never pass through the host client's create_agent), reaches its
// provider through the host's gateway relay: Claude Code on the gateway's /anthropic route with
// the relay's placeholder, never another credential from its env.
func TestRouteRunAgentPointsAClaudeSubAgentAtTheRelay(t *testing.T) {
	t.Parallel()
	now := time.Now()
	env := []string{"PATH=/bin", "PASEO_WORKSPACE_ID=wks_run", "CLAUDE_CODE_OAUTH_TOKEN=x", "ANTHROPIC_API_KEY=y"}
	args := []string{"claude", "--print"}
	gotEnv, gotArgs, note := RouteRunAgent(env, args, routed(now, "claude"), now, relayUp)
	if note != "" {
		t.Fatalf("note %q", note)
	}
	for k, v := range relayEnv {
		if !has(gotEnv, k+"="+v) {
			t.Fatalf("missing %s in %v", k, gotEnv)
		}
	}
	if hasKey(gotEnv, "CLAUDE_CODE_OAUTH_TOKEN") || hasKey(gotEnv, "ANTHROPIC_API_KEY") {
		t.Fatalf("kept an overriding credential: %v", gotEnv)
	}
	if !has(gotEnv, "PATH=/bin") || !has(gotEnv, "PASEO_WORKSPACE_ID=wks_run") {
		t.Fatalf("dropped the agent's own env: %v", gotEnv)
	}
	if !slices.Equal(gotArgs, args) {
		t.Fatalf("claude args changed: %v", gotArgs)
	}
}

// Codex runs on the gateway's /openai route through the relay when the host token allows codex:
// a custom model_provider (verified in docs/v2/provider-egress-matrix.md) whose env_key holds the
// relay's placeholder, so no token reaches the agent's env, args or disk.
func TestRouteRunAgentGivesCodexTheGatewayProvider(t *testing.T) {
	t.Parallel()
	now := time.Now()
	env := []string{"PASEO_WORKSPACE_ID=wks_run", "OPENAI_API_KEY=z"}
	gotEnv, gotArgs, _ := RouteRunAgent(env, []string{"/usr/local/bin/codex", "app-server"}, routed(now, "claude", "codex"), now, relayUp)
	want := []string{"/usr/local/bin/codex",
		"-c", `model_providers.intelligence={name="Intelligence gateway",base_url="http://127.0.0.1:13128/openai/backend-api/codex",wire_api="responses",env_key="INTELLIGENCE_GATEWAY_RELAY_TOKEN"}`,
		"-c", `model_provider="intelligence"`, "app-server"}
	if !slices.Equal(gotArgs, want) {
		t.Fatalf("args\n got %q\nwant %q", gotArgs, want)
	}
	if !has(gotEnv, "INTELLIGENCE_GATEWAY_RELAY_TOKEN=intelligence-gateway-relay") || hasKey(gotEnv, "OPENAI_API_KEY") {
		t.Fatalf("env %v", gotEnv)
	}
	if !has(gotEnv, "HTTPS_PROXY=http://127.0.0.1:13128") {
		t.Fatalf("codex not on the relay's proxy: %v", gotEnv)
	}
	// a host token without codex: Codex keeps its own login, its traffic through the relay's tunnel
	gotEnv, gotArgs, _ = RouteRunAgent(env, []string{"codex", "app-server"}, routed(now, "claude"), now, relayUp)
	if !slices.Equal(gotArgs, []string{"codex", "app-server"}) || hasKey(gotEnv, "INTELLIGENCE_GATEWAY_RELAY_TOKEN") {
		t.Fatalf("codex routed without codex allowed: %v %v", gotArgs, gotEnv)
	}
	if !has(gotEnv, "HTTPS_PROXY=http://127.0.0.1:13128") {
		t.Fatalf("codex not on the relay's proxy: %v", gotEnv)
	}
}

// Nothing else changes: an agent outside a run's workspace (Zach's own Paseo agents), one bound
// to a leased broker login, any agent when gateway mode is off, and any agent when the note is
// stale or the relay is down, which runs on the host's own login as before (with a note why, for
// the last two), so a host client that stopped never strands an agent.
func TestRouteRunAgentLeavesEverythingElseAlone(t *testing.T) {
	t.Parallel()
	now := time.Now()
	args := []string{"claude"}
	cases := []struct {
		name string
		env  []string
		ra   RunAgents
		dial func(string) error
		note string
	}{
		{"not a run's workspace", []string{"PASEO_WORKSPACE_ID=wks_mine", "CLAUDE_CODE_OAUTH_TOKEN=x"}, routed(now, "claude"), relayUp, ""},
		{"no workspace", []string{"CLAUDE_CODE_OAUTH_TOKEN=x"}, routed(now, "claude"), relayUp, ""},
		{"leased login", []string{"PASEO_WORKSPACE_ID=wks_run", "INTELLIGENCE_CREDENTIALS_DIR=/run/x", "CLAUDE_CODE_OAUTH_TOKEN=x"}, routed(now, "claude"), relayUp, ""},
		{"gateway mode off", []string{"PASEO_WORKSPACE_ID=wks_run", "CLAUDE_CODE_OAUTH_TOKEN=x"}, RunAgents{UpdatedAt: now, Workspaces: []string{"wks_run"}}, relayUp, ""},
		{"stale note", []string{"PASEO_WORKSPACE_ID=wks_run", "CLAUDE_CODE_OAUTH_TOKEN=x"}, routed(now.Add(-RunAgentsMaxAge-time.Second), "claude"), relayUp, "stale"},
		{"relay down", []string{"PASEO_WORKSPACE_ID=wks_run", "CLAUDE_CODE_OAUTH_TOKEN=x"}, routed(now, "claude"), func(string) error { return errors.New("refused") }, "relay"},
	}
	for _, c := range cases {
		gotEnv, gotArgs, note := RouteRunAgent(c.env, args, c.ra, now, c.dial)
		if !slices.Equal(gotEnv, c.env) || !slices.Equal(gotArgs, args) {
			t.Errorf("%s: changed %v %v", c.name, gotEnv, gotArgs)
		}
		if (c.note == "") != (note == "") || !strings.Contains(note, c.note) {
			t.Errorf("%s: note %q, want one about %q", c.name, note, c.note)
		}
	}
}

// The host client writes the note atomically, private to its user; a missing or unreadable one
// reads as no routing.
func TestRunAgentsFileRoundTrip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "intelligence", "run-agents.json")
	now := time.Now().UTC().Truncate(time.Second)
	if err := WriteRunAgents(path, routed(now, "claude")); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", st, err)
	}
	got, err := ReadRunAgents(path)
	if err != nil || !got.UpdatedAt.Equal(now) || !slices.Equal(got.Workspaces, []string{"wks_run"}) || got.Env["ANTHROPIC_BASE_URL"] == "" {
		t.Fatalf("read %+v %v", got, err)
	}
	if got, err := ReadRunAgents(filepath.Join(t.TempDir(), "none.json")); err != nil || len(got.Workspaces) != 0 {
		t.Fatalf("missing file: %+v %v", got, err)
	}
	if got := RunAgentsPath("/home/someone"); got != "/home/someone/.config/intelligence/run-agents.json" {
		t.Fatalf("path %s", got)
	}
}

// The wrapper reads the note from its user's home and routes a run's sub-agent with it before it
// execs the CLI; a broken note is reported and changes nothing.
func TestExecPlanFollowsTheHostClientsNote(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	now := time.Now()
	if err := WriteRunAgents(RunAgentsPath(home), routed(now, "claude")); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, "PASEO_WORKSPACE_ID=wks_run", "CLAUDE_CODE_OAUTH_TOKEN=x"}
	gotEnv, gotArgs, notes, err := execPlan(env, []string{"claude"}, now, relayUp, 0)
	if err != nil || len(notes) != 0 || !slices.Equal(gotArgs, []string{"claude"}) {
		t.Fatalf("plan %v %v %v", gotArgs, notes, err)
	}
	if !has(gotEnv, "ANTHROPIC_BASE_URL=http://127.0.0.1:13128/anthropic") || hasKey(gotEnv, "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Fatalf("not routed: %v", gotEnv)
	}
	if err := os.WriteFile(RunAgentsPath(home), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotEnv, _, notes, err = execPlan(env, []string{"claude"}, now, relayUp, 0)
	if err != nil || len(notes) != 1 || !slices.Equal(gotEnv, env) {
		t.Fatalf("broken note: %v %v %v", gotEnv, notes, err)
	}
}

// CodexGatewayArgs puts the gateway's model provider ahead of the CLI's own arguments, and
// GatewayEnv lays the gateway's env over env with no other credential left to override it: what
// a run agent and a direct client (internal/clientgw) both start with.
func TestGatewayArgsAndEnv(t *testing.T) {
	t.Parallel()
	args := CodexGatewayArgs([]string{"codex", "exec", "hi"}, "https://gw.example/openai/backend-api/codex", "TOK")
	want := []string{"codex",
		"-c", `model_providers.intelligence={name="Intelligence gateway",base_url="https://gw.example/openai/backend-api/codex",wire_api="responses",env_key="TOK"}`,
		"-c", `model_provider="intelligence"`, "exec", "hi"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q", args)
	}
	env := GatewayEnv([]string{"PATH=/bin", "OPENAI_API_KEY=sk", "TOK=old", "HOME=/h"}, map[string]string{"TOK": "new", "A": "1"})
	if !slices.Equal(env, []string{"PATH=/bin", "HOME=/h", "A=1", "TOK=new"}) {
		t.Fatalf("env = %q", env)
	}
}
