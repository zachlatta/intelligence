package grimm

import (
	"strings"
	"testing"
)

// A Codex manager can run at a Codex speed (Paseo's service_tier feature), as a workflow's Codex
// orchestrator can: the session keeps the requested speed, the create_agent command carries it,
// and the manager row and grimm_session_status record it.
func TestACodexManagerRunsAtTheChosenSpeed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.withOpusThinkingCatalog()
	ctx := t.Context()

	id, err := r.s.CreateSession(ctx, r.acct, NewSession{
		Host:               "host-1",
		Repo:               "/w/app",
		ManagerProvider:    "codex",
		ManagerModel:       "gpt-6.2-sol",
		ManagerServiceTier: " ultrafast ",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if got := r.one(`SELECT requested_manager_service_tier FROM grimm_sessions WHERE id = $1`, id); got != "ultrafast" {
		t.Fatalf("requested_manager_service_tier = %v, want ultrafast", got)
	}
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)

	mgr := r.take("create_agent")
	if mgr.Args["provider"] != "codex" || mgr.Args["serviceTier"] != "ultrafast" {
		t.Fatalf("manager args = %+v, want codex at serviceTier ultrafast", mgr.Args)
	}
	if got := r.one(`SELECT service_tier FROM grimm_managers WHERE session_id = $1 ORDER BY epoch DESC LIMIT 1`, id); got != "ultrafast" {
		t.Errorf("grimm_managers.service_tier = %v, want ultrafast", got)
	}
	if got := r.one(`SELECT manager_service_tier FROM grimm_session_status WHERE id = $1`, id); got != "ultrafast" {
		t.Errorf("grimm_session_status.manager_service_tier = %v, want ultrafast", got)
	}
}

// Only Codex takes a speed, and only Paseo's tiers: anything else is refused before a session or
// a manager change is made.
func TestManagerServiceTierValidation(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.withOpusThinkingCatalog()
	ctx := t.Context()

	for _, n := range []NewSession{
		{Host: "host-1", Repo: "/w/app", ManagerServiceTier: "ultrafast"}, // the default manager is Claude
		{Host: "host-1", Repo: "/w/app", ManagerProvider: "claude", ManagerModel: "claude-opus-5-5", ManagerServiceTier: "priority"},
		{Host: "host-1", Repo: "/w/app", ManagerProvider: "codex", ManagerModel: "gpt-6.2-sol", ManagerServiceTier: "ludicrous"},
	} {
		if _, err := r.s.CreateSession(ctx, r.acct, n); err == nil {
			t.Errorf("CreateSession(%+v) was accepted", n)
		}
	}

	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	ultra := "ultrafast"
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{ManagerServiceTier: &ultra}); err == nil {
		t.Error("expected a speed on the default Claude manager to be refused")
	}
	prov, model := "codex", "gpt-6.2-sol"
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{ManagerProvider: &prov, ManagerModel: &model, ManagerServiceTier: &ultra}); err != nil {
		t.Fatalf("switch to codex ultrafast: %v", err)
	}
	if got := r.one(`SELECT requested_manager_service_tier FROM grimm_sessions WHERE id = $1`, id); got != "ultrafast" {
		t.Fatalf("requested_manager_service_tier = %v, want ultrafast", got)
	}
	// Moving the manager back to Claude drops the Codex-only speed rather than refusing.
	claude, opus := "claude", "claude-opus-5-5"
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{ManagerProvider: &claude, ManagerModel: &opus}); err != nil {
		t.Fatalf("switch back to claude: %v", err)
	}
	if got := r.one(`SELECT requested_manager_service_tier FROM grimm_sessions WHERE id = $1`, id); got != "" {
		t.Fatalf("requested_manager_service_tier after switching to claude = %v, want empty", got)
	}
}

// Changing only the speed of a live Codex manager starts a new one at that speed, as changing its
// model does: Codex sets the tier when the agent is made.
func TestChangingALiveCodexManagersSpeedRestartsIt(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.withOpusThinkingCatalog()
	ctx := t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app", ManagerProvider: "codex", ManagerModel: "gpt-6.2-sol"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	first := r.take("create_agent")
	if _, ok := first.Args["serviceTier"]; ok {
		t.Fatalf("a manager with no speed chosen sent serviceTier: %+v", first.Args)
	}
	r.succeed(first, `{"agentId":"mgr"}`)
	r.reconcile(id)
	r.setAgent("mgr", "idle")

	ultra := "ultrafast"
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{ManagerServiceTier: &ultra}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	next := r.take("create_agent")
	if next.Args["provider"] != "codex" || next.Args["serviceTier"] != "ultrafast" {
		t.Fatalf("restarted manager args = %+v, want codex at ultrafast", next.Args)
	}
}

// A worker can be hired at a Codex speed: with no provider named it is hired on Codex, and the
// speed reaches create_agent and grimm_workers. A speed for another provider is refused.
func TestAWorkerCanBeHiredAtACodexSpeed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()

	w, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "builder", Task: "write the parser", ServiceTier: "ultrafast"})
	if err != nil {
		t.Fatalf("hire: %v", err)
	}
	if w.Provider != "codex" {
		t.Fatalf("hired on %s, want codex", w.Provider)
	}
	c := r.take("create_agent")
	if c.Args["provider"] != "codex" || c.Args["serviceTier"] != "ultrafast" {
		t.Fatalf("worker args = %+v, want codex at ultrafast", c.Args)
	}
	if got := r.one(`SELECT service_tier FROM grimm_workers WHERE session_id = $1 AND name = $2`, id, w.Name); got != "ultrafast" {
		t.Errorf("grimm_workers.service_tier = %v, want ultrafast", got)
	}
	if got := r.one(`SELECT service_tier FROM grimm_worker_status WHERE session_id = $1 AND name = $2`, id, w.Name); got != "ultrafast" {
		t.Errorf("grimm_worker_status.service_tier = %v, want ultrafast", got)
	}

	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "builder", Provider: "claude", Task: "x", ServiceTier: "ultrafast"}); err == nil {
		t.Error("expected a speed on a claude hire to be refused")
	}
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "builder", Task: "x", ServiceTier: "ludicrous"}); err == nil {
		t.Error("expected an unknown speed to be refused")
	}
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Role: "reviewer", Task: "x", ServiceTier: "priority"}); err == nil {
		t.Error("expected a speed on an Opus-pinned reviewer to be refused")
	}
}

// /spawn takes --speed, as ctl hire does.
func TestSpawnTakesASpeed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	row, err := r.s.Post(ctx, r.acct, id, "/spawn iris --speed ultrafast write the parser")
	if err != nil {
		t.Fatal(err)
	}
	if out := r.one(`SELECT data->>'output' FROM grimm_messages WHERE id = $1`, row).(string); !strings.HasPrefix(out, "hired iris (worker) on codex/gpt-6.2-sol") {
		t.Fatalf("/spawn = %v", out)
	}
	if got := r.one(`SELECT service_tier FROM grimm_workers WHERE session_id = $1 AND name = 'iris'`, id); got != "ultrafast" {
		t.Errorf("service_tier = %v, want ultrafast", got)
	}
}

func TestCtlHireParsesSpeed(t *testing.T) {
	t.Parallel()
	c, err := ParseCLI([]string{"ctl", "hire", "--role", "builder", "--speed", "ultrafast", "Build it"}, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if c.ServiceTier != "ultrafast" || c.Role != "builder" || c.Text != "Build it" {
		t.Fatalf("call = %+v", c)
	}
}
