package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/promptcache"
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
	gotEnv, gotArgs, notes, err := execPlan(env, []string{"claude"}, now, relayUp, 0, nil)
	if err != nil || len(notes) != 0 || !slices.Equal(gotArgs, []string{"claude"}) {
		t.Fatalf("plan %v %v %v", gotArgs, notes, err)
	}
	if !has(gotEnv, "ANTHROPIC_BASE_URL=http://127.0.0.1:13128/anthropic") || hasKey(gotEnv, "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Fatalf("not routed: %v", gotEnv)
	}
	if err := os.WriteFile(RunAgentsPath(home), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotEnv, _, notes, err = execPlan(env, []string{"claude"}, now, relayUp, 0, nil)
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

// clientStub is the host's client gateway as the wrapper sees it (clientgw.AgentRoute): it routes
// the CLIs in routes, putting the marker in their env, and declines any other with decline as its
// note. calls records each CLI it was asked about.
type clientStub struct {
	routes  []string
	decline string
	calls   []string
}

func (c *clientStub) route(env, args []string) ([]string, []string, string, bool) {
	name := filepath.Base(args[0])
	c.calls = append(c.calls, name)
	if !slices.Contains(c.routes, name) {
		return env, args, c.decline, false
	}
	return append(slices.Clone(env), "CLIENT_GATEWAY="+name), append([]string{args[0], "--via-client"}, args[1:]...), "", true
}

// Every Paseo agent on a host whose client gateway is set up reaches its provider through the
// gateway, not just a workflow run's: Zach's own agents and scheduled ones go through the client
// gateway token, as his interactive CLIs do. A run's agent whose provider the relay routes keeps
// the relay, and the client gateway is never asked about it.
func TestExecPlanRoutesEveryPaseoAgentThroughTheGateway(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	now := time.Now()
	if err := WriteRunAgents(RunAgentsPath(home), routed(now, "claude", "codex")); err != nil {
		t.Fatal(err)
	}
	client := &clientStub{routes: []string{"claude", "codex", "agy"}}
	mine := []string{"HOME=" + home, "PASEO_WORKSPACE_ID=wks_mine"}
	for _, cli := range []string{"claude", "codex", "agy"} {
		gotEnv, gotArgs, notes, err := execPlan(mine, []string{cli, "acp"}, now, relayUp, 0, client.route)
		if err != nil || len(notes) != 0 {
			t.Fatalf("%s: %v %v", cli, notes, err)
		}
		if !has(gotEnv, "CLIENT_GATEWAY="+cli) || !slices.Equal(gotArgs, []string{cli, "--via-client", "acp"}) {
			t.Fatalf("%s outside a run not on the client gateway: %v %v", cli, gotEnv, gotArgs)
		}
	}
	client.calls = nil
	run := []string{"HOME=" + home, "PASEO_WORKSPACE_ID=wks_run"}
	for _, cli := range []string{"claude", "codex"} {
		gotEnv, _, notes, err := execPlan(run, []string{cli}, now, relayUp, 0, client.route)
		if err != nil || len(notes) != 0 || hasKey(gotEnv, "CLIENT_GATEWAY") || !has(gotEnv, "HTTPS_PROXY=http://127.0.0.1:13128") {
			t.Fatalf("run's %s not on the relay: %v %v %v", cli, gotEnv, notes, err)
		}
	}
	if len(client.calls) != 0 {
		t.Fatalf("asked the client gateway about a relay-routed agent: %v", client.calls)
	}
}

// The relay's host token never allows antigravity (its CONNECT port would intercept TLS every
// agent on the relay does not trust), so a run's agy goes through the client gateway, which has
// the gateway CA and agy's overlay; with no client gateway it keeps the relay's tunnel on the
// host's own login as before, and says why. The same holds for Codex when the host token does
// not allow codex.
func TestExecPlanSendsARunsAgyThroughTheClientGateway(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	now := time.Now()
	if err := WriteRunAgents(RunAgentsPath(home), routed(now, "claude")); err != nil {
		t.Fatal(err)
	}
	run := []string{"HOME=" + home, "PASEO_WORKSPACE_ID=wks_run"}
	client := &clientStub{routes: []string{"agy", "codex"}}
	for _, cli := range []string{"agy", "codex"} {
		gotEnv, _, notes, err := execPlan(run, []string{cli}, now, relayUp, 0, client.route)
		if err != nil || len(notes) != 0 || !has(gotEnv, "CLIENT_GATEWAY="+cli) || hasKey(gotEnv, "ANTHROPIC_BASE_URL") {
			t.Fatalf("run's %s not on the client gateway alone: %v %v %v", cli, gotEnv, notes, err)
		}
	}
	none := &clientStub{decline: "the client gateway setup does not allow antigravity: starting agy on this host's own login"}
	gotEnv, gotArgs, notes, err := execPlan(run, []string{"agy"}, now, relayUp, 0, none.route)
	if err != nil || !slices.Equal(gotArgs, []string{"agy"}) || !has(gotEnv, "HTTPS_PROXY=http://127.0.0.1:13128") {
		t.Fatalf("declined agy lost the relay's tunnel: %v %v %v", gotEnv, gotArgs, err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "does not allow antigravity") {
		t.Fatalf("notes %q", notes)
	}
}

// A run's agent whose relay is down or whose note is stale goes through the client gateway
// rather than the host's own login, with no note saying it starts on the host's login; with no
// client gateway it starts on the host's own login as before.
func TestExecPlanFallsBackToTheClientGatewayWhenTheRelayIsGone(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	now := time.Now()
	if err := WriteRunAgents(RunAgentsPath(home), routed(now.Add(-RunAgentsMaxAge-time.Minute), "claude")); err != nil {
		t.Fatal(err)
	}
	run := []string{"HOME=" + home, "PASEO_WORKSPACE_ID=wks_run"}
	gotEnv, _, notes, err := execPlan(run, []string{"claude"}, now, relayUp, 0, (&clientStub{routes: []string{"claude"}}).route)
	if err != nil || len(notes) != 0 || !has(gotEnv, "CLIENT_GATEWAY=claude") {
		t.Fatalf("stale note: %v %v %v", gotEnv, notes, err)
	}
	gotEnv, _, notes, err = execPlan(run, []string{"claude"}, now, relayUp, 0, nil)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "stale") || !slices.Equal(gotEnv, run) {
		t.Fatalf("no client gateway: %v %v %v", gotEnv, notes, err)
	}
}

// A CLI neither route knows, and an agent bound to a leased broker login, are left alone by the
// wrapper (the client gateway declines both on its own, silently).
func TestExecPlanLeavesUnknownCLIsToTheClientGateway(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	env := []string{"HOME=" + home, "PASEO_WORKSPACE_ID=wks_mine"}
	client := &clientStub{routes: []string{"claude"}}
	gotEnv, gotArgs, notes, err := execPlan(env, []string{"muse"}, time.Now(), relayUp, 0, client.route)
	if err != nil || len(notes) != 0 || !slices.Equal(gotEnv, env) || !slices.Equal(gotArgs, []string{"muse"}) {
		t.Fatalf("muse changed: %v %v %v %v", gotEnv, gotArgs, notes, err)
	}
}

func TestRouteRunAgentRoutesBotWorkspaceThroughBotPrefix(t *testing.T) {
	t.Parallel()
	now := time.Now()
	const botID = "11111111-2222-4333-8444-555555555555"
	ra := routed(now, "claude", "codex")
	ra.BotWorkspaces = map[string]string{"wks_bot": botID}
	env := []string{"PASEO_WORKSPACE_ID=wks_bot"}

	outEnv, _, note := RouteRunAgent(env, []string{"claude"}, ra, now, relayUp)
	if note != "" || !has(outEnv, "ANTHROPIC_BASE_URL=http://127.0.0.1:13128/bot/"+botID+"/anthropic") {
		t.Fatalf("claude bot workspace: env=%v note=%q", outEnv, note)
	}

	_, outArgs, note := RouteRunAgent(env, []string{"codex", "exec"}, ra, now, relayUp)
	if note != "" || !strings.Contains(strings.Join(outArgs, " "), "http://127.0.0.1:13128/bot/"+botID+"/openai/backend-api/codex") {
		t.Fatalf("codex bot workspace: args=%v note=%q", outArgs, note)
	}
}

const mainTTL, subagentTTL = "CLAUDE_CODE_PROMPT_CACHE_TTL", "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"

// A builder may wait between turns even when its launch omits --env. A fresh checker
// requests the short cache explicitly. Both routes must respect that choice.
func TestClaudeWorkerPromptCacheOnRelayAndClientGateway(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	now := time.Now()
	note := routed(now, "claude", "codex")
	note.BotWorkspaces = map[string]string{"wks_bot": "00000000-0000-4000-8000-000000000001"}
	if err := WriteRunAgents(RunAgentsPath(home), note); err != nil {
		t.Fatal(err)
	}
	relayDown := func(string) error { return errors.New("refused") }
	client := func(env, args []string) ([]string, []string, string, bool) {
		// Match clientgw.Route's default for a session the wrapper leaves unset.
		return promptcache.Default(env, promptcache.Long), args, "", true
	}
	for name, dial := range map[string]func(string) error{"relay": relayUp, "client gateway": relayDown} {
		for _, tc := range []struct{ ws, launch, want string }{
			{"wks_run", "", "1h"},
			{"wks_run", "5m", "5m"},
			{"wks_run", "1h", "1h"},
			{"wks_bot", "", "5m"},
			{"wks_bot", "1h", "1h"},
		} {
			env := []string{"HOME=" + home, "PASEO_WORKSPACE_ID=" + tc.ws}
			if tc.launch != "" {
				env = append(env, mainTTL+"="+tc.launch)
			}
			got, _, _, err := execPlan(env, []string{"claude"}, now, dial, 0, client)
			if err != nil || envValue(got, mainTTL) != tc.want || envValue(got, subagentTTL) != "5m" {
				t.Errorf("%s, %s, launch %q: want %s and 5m, got %v (%v)", name, tc.ws, tc.launch, tc.want, got, err)
			}
		}
	}
	got, _, _, _ := execPlan([]string{"HOME=" + home, "PASEO_WORKSPACE_ID=wks_run"}, []string{"codex"}, now, relayUp, 0, nil)
	if hasKey(got, mainTTL) {
		t.Errorf("codex got a Claude cache TTL: %v", got)
	}
}

// A Paseo schedule's agent works in one burst. Paseo records the run's workspace in the schedule's
// file before it starts the agent. Any other agent is left to the client gateway's own default.
func TestAPaseoSchedulesClaudeAgentGetsTheShortPromptCache(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	dir := filepath.Join(home, ".paseo", "schedules")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"broken.json": `{"runs": "wks_mine"`,
		"a1.json":     `{"id":"a1","prompt":"see \"wks_mine\"","runs":[{"id":"r1","workspaceId":"wks_old"},{"id":"r2","workspaceId":"wks_sched","agentId":null}]}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	client := (&clientStub{routes: []string{"claude"}}).route
	plan := func(env ...string) []string {
		t.Helper()
		got, _, _, err := execPlan(env, []string{"claude"}, time.Now(), relayUp, 0, client)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := plan("HOME="+home, "PASEO_WORKSPACE_ID=wks_sched"); !has(got, mainTTL+"=5m") || !has(got, subagentTTL+"=5m") {
		t.Errorf("schedule's agent: %v", got)
	}
	if got := plan("HOME="+t.TempDir(), "PASEO_HOME="+filepath.Join(home, ".paseo"), "PASEO_WORKSPACE_ID=wks_sched"); !has(got, mainTTL+"=5m") {
		t.Errorf("schedule's agent under PASEO_HOME: %v", got)
	}
	if got := plan("HOME="+home, "PASEO_WORKSPACE_ID=wks_mine"); hasKey(got, mainTTL) {
		t.Errorf("an interactive agent got a schedule's TTL: %v", got)
	}
}

const routeBot, routeLane = "11111111-2222-4333-8444-555555555555", "22222222-3333-4444-8555-666666666666"

// A bot turn's first agent starts before the host client's note lists its workspace (it is written
// every few seconds), so its own env names its route and it is routed all the same. The env wins
// over the note's, and a route that is not a UUID is not followed.
func TestABotsAgentIsRoutedBeforeTheNoteListsItsWorkspace(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ra := routed(now, "claude", "codex")
	route := func(env ...string) string {
		t.Helper()
		_, args, note := RouteRunAgent(append(env, "PASEO_WORKSPACE_ID=wks_new"), []string{"codex", "app-server"}, ra, now, relayUp)
		if note != "" {
			t.Fatalf("note %q", note)
		}
		return strings.Join(args, " ")
	}
	want := "http://127.0.0.1:13128/bot/" + routeLane + "/openai/backend-api/codex"
	if got := route(BotRouteEnv + "=" + routeLane); !strings.Contains(got, want) {
		t.Fatalf("codex before the note: %s", got)
	}
	if got := route(BotRouteEnv + "=../anthropic"); got != "codex app-server" {
		t.Fatalf("followed a route that is no UUID: %s", got)
	}
	ra.BotWorkspaces = map[string]string{"wks_new": routeBot}
	if got := route(BotRouteEnv + "=" + routeLane); !strings.Contains(got, want) {
		t.Fatalf("the note overrode the agent's own route: %s", got)
	}
}

// A bot's agy keeps what the client gateway gives it (the overlay, the gateway CA and CONNECT port)
// but makes its model calls through the relay's route for its lane, where they get the turn's token.
// Two lanes at once each have their own. Any other agy, one whose host client does not take
// antigravity on bot routes, and one whose relay is gone stay wholly on the client gateway.
func TestExecPlanSendsABotsAgyThroughItsLanesRelayRoute(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	now := time.Now()
	const direct = "https://gw.example/google"
	client := func(env, args []string) ([]string, []string, string, bool) {
		return GatewayEnv(env, map[string]string{"CLOUD_CODE_URL": direct, "HTTPS_PROXY": "http://gw.example:3128"}), args, "", true
	}
	plan := func(ra RunAgents, dial func(string) error, env ...string) string {
		t.Helper()
		if err := WriteRunAgents(RunAgentsPath(home), ra); err != nil {
			t.Fatal(err)
		}
		got, _, notes, err := execPlan(append(env, "HOME="+home), []string{"/bin/agy", "acp"}, now, dial, 0, client)
		if err != nil || len(notes) != 0 {
			t.Fatalf("%v %v", notes, err)
		}
		if !has(got, "HTTPS_PROXY=http://gw.example:3128") || hasKey(got, "ANTHROPIC_BASE_URL") && !hasKey(env, "ANTHROPIC_BASE_URL") {
			t.Fatalf("agy lost the client gateway's env: %v", got)
		}
		return envValue(got, "CLOUD_CODE_URL")
	}
	bots := routed(now, "claude", "codex")
	bots.BotProviders = []string{"claude", "codex", "antigravity"}
	bots.BotWorkspaces = map[string]string{"wks_bot": routeBot}
	relayRoute := func(id string) string { return "http://127.0.0.1:13128/bot/" + id + "/google" }
	down := func(string) error { return errors.New("refused") }
	stale, older := bots, bots
	stale.UpdatedAt = now.Add(-RunAgentsMaxAge - time.Second)
	older.BotProviders = nil
	for _, c := range []struct {
		name string
		ra   RunAgents
		dial func(string) error
		env  string
		want string
	}{
		{"main folder, from the note", bots, relayUp, "PASEO_WORKSPACE_ID=wks_bot", relayRoute(routeBot)},
		{"a lane, from its env", bots, relayUp, BotRouteEnv + "=" + routeLane, relayRoute(routeLane)},
		{"not a bot's", bots, relayUp, "PASEO_WORKSPACE_ID=wks_mine", direct},
		{"a run's", bots, relayUp, "PASEO_WORKSPACE_ID=wks_run", direct},
		{"an older host client", older, relayUp, "PASEO_WORKSPACE_ID=wks_bot", direct},
		{"relay down", bots, down, "PASEO_WORKSPACE_ID=wks_bot", direct},
		{"stale note", stale, relayUp, "PASEO_WORKSPACE_ID=wks_bot", direct},
	} {
		if got := plan(c.ra, c.dial, c.env); got != c.want {
			t.Errorf("%s: CLOUD_CODE_URL = %q, want %q", c.name, got, c.want)
		}
	}
}

// A note that comes with a routed agent (what agy's overlay left as it was) reaches stderr; the
// agent stays routed.
func TestExecPlanKeepsARoutedAgentsNote(t *testing.T) {
	t.Parallel()
	client := func(env, args []string) ([]string, []string, string, bool) {
		return append(slices.Clone(env), "CLIENT_GATEWAY=agy"), args, "brain stays", true
	}
	gotEnv, _, notes, err := execPlan([]string{"HOME=" + t.TempDir()}, []string{"agy"}, time.Now(), relayUp, 0, client)
	if err != nil || !has(gotEnv, "CLIENT_GATEWAY=agy") || !slices.Equal(notes, []string{"brain stays"}) {
		t.Fatalf("%v %q %v", gotEnv, notes, err)
	}
}
