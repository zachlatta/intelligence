package grimm

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func (r *rig) withOpusThinkingCatalog() {
	r.t.Helper()
	rep := hostclient.Report{Name: "host-1", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true,
		Providers: []hostclient.Provider{
			{Name: "claude", Available: true, Models: []hostclient.Model{
				{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Thinking: []string{"low", "medium", "high"}, DefaultThinking: "medium"},
			}},
			{Name: "codex", Available: true, Models: []hostclient.Model{
				{ID: "gpt-6.2-sol", Label: "GPT-6.2 Sol", Thinking: []string{"medium", "high", "xhigh"}, DefaultThinking: "high"},
			}},
		},
		Workspaces: []hostclient.Workspace{{ID: "ws-1", Name: "grimm", Kind: "worktree", Status: "running", Directory: "/w/app-grimm"}}}}
	if err := r.reg.Record(r.t.Context(), rep, time.Now()); err != nil {
		r.t.Fatal(err)
	}
}

func TestManagerThinkingAppliesToDefaultManager(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.withOpusThinkingCatalog()
	ctx := t.Context()

	id, err := r.s.CreateSession(ctx, r.acct, NewSession{
		Host:            "host-1",
		Repo:            "/w/app",
		ManagerThinking: "high",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if got := r.one(`SELECT requested_manager_thinking FROM grimm_sessions WHERE id = $1`, id); got != "high" {
		t.Fatalf("requested_manager_thinking = %v, want high", got)
	}
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)

	mgr := r.take("create_agent")
	if mgr.Args["provider"] != "claude" || mgr.Args["model"] != "claude-opus-5-5" {
		t.Fatalf("manager started on %v/%v, want claude/claude-opus-5-5", mgr.Args["provider"], mgr.Args["model"])
	}
	if mgr.Args["thinking"] != "high" {
		t.Fatalf("manager thinking = %v, want high (args %+v)", mgr.Args["thinking"], mgr.Args)
	}
	if got := r.one(`SELECT thinking FROM grimm_managers WHERE session_id = $1 ORDER BY epoch DESC LIMIT 1`, id); got != "high" {
		t.Errorf("grimm_managers.thinking = %v, want high", got)
	}
}

func TestManagerThinkingAppliesToExplicitModel(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.withOpusThinkingCatalog()
	ctx := t.Context()

	id, err := r.s.CreateSession(ctx, r.acct, NewSession{
		Host:            "host-1",
		Repo:            "/w/app",
		ManagerProvider: "codex",
		ManagerModel:    "gpt-6.2-sol",
		ManagerThinking: "xhigh",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)

	mgr := r.take("create_agent")
	if mgr.Args["provider"] != "codex" || mgr.Args["model"] != "gpt-6.2-sol" || mgr.Args["thinking"] != "xhigh" {
		t.Fatalf("manager args = %+v, want codex/gpt-6.2-sol thinking=xhigh", mgr.Args)
	}
}

func TestManagerThinkingValidation(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.withOpusThinkingCatalog()
	ctx := t.Context()

	// Too-long thinking level is refused even when using the default manager model.
	if _, err := r.s.CreateSession(ctx, r.acct, NewSession{
		Host:            "host-1",
		Repo:            "/w/app",
		ManagerThinking: strings.Repeat("x", 65),
	}); err == nil {
		t.Error("expected overlong managerThinking to be refused")
	}

	// Unsupported thinking level for the default model on this host is refused.
	if _, err := r.s.CreateSession(ctx, r.acct, NewSession{
		Host:            "host-1",
		Repo:            "/w/app",
		ManagerThinking: "bogus",
	}); err == nil {
		t.Error("expected unsupported managerThinking 'bogus' to be refused for default model")
	}

	// Unsupported thinking level for an explicit model on this host is refused.
	if _, err := r.s.CreateSession(ctx, r.acct, NewSession{
		Host:            "host-1",
		Repo:            "/w/app",
		ManagerProvider: "codex",
		ManagerModel:    "gpt-6.2-sol",
		ManagerThinking: "low",
	}); err == nil {
		t.Error("expected unsupported managerThinking 'low' to be refused for codex/gpt-6.2-sol")
	}
}

// Changing a live session's manager model is checked like choosing it at creation: a thinking
// level the model lacks, or a provider the sandbox does not wrap, is refused before the running
// manager is ended for it.
func TestUpdateSessionManagerChoiceValidation(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.withOpusThinkingCatalog()
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	prov, model, low, bogus := "codex", "gpt-6.2-sol", "low", "bogus"
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{ManagerProvider: &prov, ManagerModel: &model, ManagerThinking: &low}); err == nil {
		t.Error("expected unsupported managerThinking 'low' to be refused for codex/gpt-6.2-sol")
	}
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{ManagerThinking: &bogus}); err == nil {
		t.Error("expected unsupported managerThinking 'bogus' to be refused for the default model")
	}

	r.exec(`UPDATE hosts SET container_available = true, container_runtime = 'docker', container_default_image = 'intelligence-sandbox:latest', container_providers = ARRAY['claude'] WHERE name = 'host-1'`)
	sid, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app", Sandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.UpdateSession(ctx, r.acct, sid, SessionUpdate{ManagerProvider: &prov, ManagerModel: &model}); err == nil {
		t.Error("expected codex to be refused for a sandbox session whose host wraps only claude")
	}
	if got := r.one(`SELECT requested_manager_provider FROM grimm_sessions WHERE id = $1`, sid); got != "" {
		t.Fatalf("requested_manager_provider after refused update = %q, want empty", got)
	}
}
