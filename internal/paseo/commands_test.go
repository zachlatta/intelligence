package paseo_test

import (
	"strings"
	"testing"

	. "github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func TestCreateWorkspaceFromADirectory(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	w, err := c.CreateWorkspace(ctx5(t), CreateWorkspace{Cwd: "/w/app", Title: "Docs", IdempotencyKey: "cmd-1"})
	if err != nil {
		t.Fatal(err)
	}
	if w.ID == "" || w.Directory != "/w/app" {
		t.Errorf("workspace = %+v", w)
	}
	req := f.Requests("workspace.create.request")[0]
	src := req["source"].(map[string]any)
	if src["kind"] != "directory" || src["path"] != "/w/app" || req["title"] != "Docs" || req["idempotencyKey"] != "cmd-1" {
		t.Errorf("request = %v", req)
	}
}

func TestCreateWorkspaceAsAWorktree(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	if _, err := c.CreateWorkspace(ctx5(t), CreateWorkspace{Cwd: "/w/app", Worktree: true, Branch: "fix-login", Base: "main",
		WorktreeSlug: "wf-fix-login-123456789abc", IdempotencyKey: "cmd-2"}); err != nil {
		t.Fatal(err)
	}
	src := f.Requests("workspace.create.request")[0]["source"].(map[string]any)
	if src["kind"] != "worktree" || src["cwd"] != "/w/app" || src["action"] != "branch-off" || src["branchName"] != "fix-login" ||
		src["baseBranch"] != "main" || src["worktreeSlug"] != "wf-fix-login-123456789abc" {
		t.Errorf("source = %v", src)
	}
}

func TestCreateWorkspaceTheSameKeyTwiceMakesOne(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	a, err := c.CreateWorkspace(ctx5(t), CreateWorkspace{Cwd: "/w/app", IdempotencyKey: "cmd-1"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.CreateWorkspace(ctx5(t), CreateWorkspace{Cwd: "/w/app", IdempotencyKey: "cmd-1"})
	if err != nil || b.ID != a.ID {
		t.Fatalf("second create = %+v, %v; want the first, %s", b, err, a.ID)
	}
}

func TestCreateAgent(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	a, err := c.CreateAgent(ctx5(t), CreateAgent{WorkspaceID: "wks_1", Cwd: "/w/wks_1", Provider: "claude", Model: "claude-opus-5-5",
		Thinking: "high", Mode: "bypassPermissions", Title: "Fix login", Prompt: "fix the login bug",
		Labels: map[string]string{"intelligence.command": "cmd-3"}, IdempotencyKey: "cmd-3"})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == "" || a.WorkspaceID != "wks_1" {
		t.Errorf("agent = %+v", a)
	}
	req := f.Requests("agent.create.request")[0]
	cfg := req["config"].(map[string]any)
	if cfg["provider"] != "claude" || cfg["cwd"] != "/w/wks_1" || cfg["model"] != "claude-opus-5-5" || cfg["thinkingOptionId"] != "high" ||
		cfg["modeId"] != "bypassPermissions" || cfg["title"] != "Fix login" {
		t.Errorf("config = %v", cfg)
	}
	if req["workspaceId"] != "wks_1" || req["initialPrompt"] != "fix the login bug" || req["idempotencyKey"] != "cmd-3" {
		t.Errorf("request = %v", req)
	}
	if l := req["labels"].(map[string]any); l["intelligence.command"] != "cmd-3" {
		t.Errorf("labels = %v", l)
	}
}

func TestCreateAgentSendsTheServiceTierAsAFeatureValue(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	if _, err := c.CreateAgent(ctx5(t), CreateAgent{Cwd: "/w/wks_1", Provider: "codex", Model: "gpt-6.2-sol", Thinking: "high",
		ServiceTier: "ultrafast", IdempotencyKey: "cmd-4"}); err != nil {
		t.Fatal(err)
	}
	cfg := f.Requests("agent.create.request")[0]["config"].(map[string]any)
	fv, _ := cfg["featureValues"].(map[string]any)
	if fv["service_tier"] != "ultrafast" {
		t.Errorf("config = %v: the tier is the codex service_tier feature value, set at creation", cfg)
	}
	if _, err := c.CreateAgent(ctx5(t), CreateAgent{Cwd: "/w/wks_1", Provider: "claude", IdempotencyKey: "cmd-5"}); err != nil {
		t.Fatal(err)
	}
	if cfg := f.Requests("agent.create.request")[1]["config"].(map[string]any); cfg["featureValues"] != nil {
		t.Errorf("config = %v: no tier, no feature values", cfg)
	}
}

func TestDaemonRefusalsAreErrors(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	if _, err := c.CreateAgent(ctx5(t), CreateAgent{Cwd: "/w/x", Provider: "nope", IdempotencyKey: "k"}); err == nil ||
		!strings.Contains(err.Error(), "provider") {
		t.Errorf("unknown provider: err = %v", err)
	}
	if err := c.ArchiveWorkspace(ctx5(t), "missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("archive missing workspace: err = %v", err)
	}
	if err := c.SetWorkspaceTitle(ctx5(t), "missing", "x"); err == nil {
		t.Errorf("title of a missing workspace: no error")
	}
	if err := c.RenameAgent(ctx5(t), "missing", "x"); err == nil {
		t.Errorf("rename a missing agent: no error")
	}
	if err := c.SendMessage(ctx5(t), "missing", "hi", "m1", ""); err == nil {
		t.Errorf("message a missing agent: no error")
	}
}

func TestWorkspaceAndAgentActions(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetWorkspaces(paseotest.Workspace("wks_1", "worktree", "done"))
	f.SetAgents(paseotest.Agent("a1", "wks_1", "idle"))
	c := dial(t, f)
	ctx := ctx5(t)
	for name, err := range map[string]error{
		"title":   c.SetWorkspaceTitle(ctx, "wks_1", "Login fix"),
		"rename":  c.RenameAgent(ctx, "a1", "Fixer"),
		"message": c.SendMessage(ctx, "a1", "keep going", "cmd-9", Steer),
		"cancel":  c.CancelAgent(ctx, "a1"),
		"archA":   c.ArchiveAgent(ctx, "a1"),
		"archW":   c.ArchiveWorkspace(ctx, "wks_1"),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if r := f.Requests("workspace.title.set.request")[0]; r["workspaceId"] != "wks_1" || r["title"] != "Login fix" {
		t.Errorf("title request = %v", r)
	}
	if r := f.Requests("update_agent_request")[0]; r["agentId"] != "a1" || r["name"] != "Fixer" {
		t.Errorf("rename request = %v", r)
	}
	if r := f.Requests("send_agent_message_request")[0]; r["agentId"] != "a1" || r["text"] != "keep going" || r["messageId"] != "cmd-9" ||
		r["activeTurnBehavior"] != "steer" {
		t.Errorf("message request = %v", r)
	}
	if r := f.Requests("cancel_agent_request")[0]; r["agentId"] != "a1" {
		t.Errorf("cancel request = %v", r)
	}
	if r := f.Requests("archive_agent_request")[0]; r["agentId"] != "a1" {
		t.Errorf("archive agent request = %v", r)
	}
	if r := f.Requests("archive_workspace_request")[0]; r["workspaceId"] != "wks_1" {
		t.Errorf("archive workspace request = %v", r)
	}
}

func TestSendMessageSaysHowToTreatARunningTurn(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetAgents(paseotest.Agent("a1", "wks_1", "idle"))
	c := dial(t, f)
	if err := c.SendMessage(ctx5(t), "a1", "stop that", "m1", Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := c.SendMessage(ctx5(t), "a1", "plain", "m2", ""); err != nil {
		t.Fatal(err)
	}
	reqs := f.Requests("send_agent_message_request")
	if reqs[0]["activeTurnBehavior"] != "interrupt" {
		t.Errorf("interrupt request = %v", reqs[0])
	}
	if _, ok := reqs[1]["activeTurnBehavior"]; ok {
		t.Errorf("no behavior sent none, leaving the daemon's default: %v", reqs[1])
	}
	if err := c.SendMessage(ctx5(t), "a1", "x", "m3", "later"); err == nil {
		t.Errorf("an unknown behavior was sent")
	}
}

func TestTheDaemonStartsATurnForAMessage(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetAgents(paseotest.Agent("a1", "wks_1", "idle"))
	c := dial(t, f)
	if err := c.SendMessage(ctx5(t), "a1", "go", "m1", Steer); err != nil {
		t.Fatal(err)
	}
	if st := f.AgentStatus("a1"); st != "running" {
		t.Errorf("status after a message = %q, want running", st)
	}
}

// An agent's env goes out as agent.create.request's top-level env, which Paseo keeps as the
// agent's launchEnv, on disk, and replays on every resume: so it carries pointers (a credential
// directory, a login's name) and never a token. One that looks like a token is refused before
// anything is sent.
func TestCreateAgentEnvIsPointersOnly(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	c := dial(t, f)
	env := map[string]string{"CLAUDE_SECURESTORAGE_CONFIG_DIR": "/run/user/1000/intelligence-creds/claude/someone@example.com",
		"INTELLIGENCE_LOGIN": "claude:someone@example.com"}
	if _, err := c.CreateAgent(ctx5(t), CreateAgent{Cwd: "/w/wks_1", Provider: "claude", Env: env, IdempotencyKey: "cmd-6"}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.Requests("agent.create.request")[0]["env"].(map[string]any)
	if len(got) != 2 || got["INTELLIGENCE_LOGIN"] != "claude:someone@example.com" {
		t.Fatalf("env = %v", got)
	}
	for _, bad := range []string{"sk-ant-oat01-abc", "sk-proj-abc", "eyJhbGciOiJIUzI1NiJ9.e30.x", "ya29.a0abc", "Bearer sk-ant-x"} {
		_, err := c.CreateAgent(ctx5(t), CreateAgent{Cwd: "/w/wks_1", Provider: "claude", Env: map[string]string{"X": bad}, IdempotencyKey: "cmd-7"})
		if err == nil || strings.Contains(err.Error(), bad) {
			t.Fatalf("env value %q: %v", bad, err)
		}
	}
	for _, key := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY"} {
		if _, err := c.CreateAgent(ctx5(t), CreateAgent{Cwd: "/w/wks_1", Provider: "claude", Env: map[string]string{key: "/x"}, IdempotencyKey: "cmd-8"}); err == nil {
			t.Fatalf("env key %s sent", key)
		}
	}
	if n := len(f.Requests("agent.create.request")); n != 1 {
		t.Fatalf("%d requests sent", n)
	}
	if _, err := c.CreateAgent(ctx5(t), CreateAgent{Cwd: "/w/wks_1", Provider: "claude", IdempotencyKey: "cmd-9"}); err != nil {
		t.Fatal(err)
	}
	if e := f.Requests("agent.create.request")[1]["env"]; e != nil {
		t.Fatalf("no env, but sent %v", e)
	}
}
