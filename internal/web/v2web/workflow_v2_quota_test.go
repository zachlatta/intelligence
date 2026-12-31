package v2web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// A V2 run's agents use the gateway's logins, not its host's: when its group's best model needs
// the host's held login, Intelligence does not switch the shared host's login for it.
func TestV2ModelQuotaNeverSwitchesTheHostsLogin(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	token := g.quotaGroup(map[string]int{"one": 100, "two": 10}, "one")
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps[0].Instructions = "Build with {{" + token + "}}. Task: {{input}}"
	run, _ := g.startedRun(g.workflow("Quota", d), "Add a feature")
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'switch_login'`); n != 0 {
		t.Fatalf("a V2 run queued %d switch_login on its host", n)
	}
	if rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+run+"/suggestions", `{"token":"`+token+`"}`,
		map[string]string{"Authorization": "Bearer " + g.key}); rec.Code != http.StatusOK {
		t.Fatalf("suggest: %d %s", rec.Code, rec.Body)
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'switch_login'`); n != 0 {
		t.Fatalf("a V2 suggestion queued %d switch_login on its host", n)
	}
}

// A V2 run waiting for its model group keeps that wait through its other waits (the gateway down,
// no login), and when quota returns Intelligence sends one message, to the orchestrator in the
// run's ready container, to go on.
func TestV2ModelQuotaWaitResumesTheContainersOrchestrator(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	token := g.quotaGroup(map[string]int{"one": 100}, "one")
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps[0].Instructions = "Build with {{" + token + "}}. Task: {{input}}"
	run, _ := g.startedRun(g.workflow("Quota", d), "Add a feature")
	if p := g.orchestratorPrompt(run); !strings.Contains(p, "No eligible model in "+token) {
		t.Fatalf("the orchestrator was not told to wait for quota:\n%s", p)
	}
	open := func() int {
		return g.count(`SELECT count(*) FROM workflow_model_waits WHERE run_id = $1 AND resolved_at IS NULL`, run)
	}
	messages := func() int {
		return g.count(`SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'runContainer' = $1
			AND args->>'text' LIKE '%eligible model is available%'`, run)
	}
	reconcile := func() {
		t.Helper()
		if err := g.h.App.Workflows().ReconcileModelWaits(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if open() != 1 {
		t.Fatal("setup: no open model wait")
	}
	for _, status := range []string{workflow.WaitingGateway, workflow.WaitingQuota, workflow.WaitingBudget} {
		if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = $2 WHERE id = $1`, run, status); err != nil {
			t.Fatal(err)
		}
		reconcile()
		if open() != 1 {
			t.Fatalf("the model wait was dropped while the run was %s", status)
		}
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if open() != 1 || messages() != 0 {
		t.Fatalf("still out of quota: open %d, messages %d", open(), messages())
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE usage_readings SET used_pct = 10, last_observed = now() WHERE provider = 'claude' AND account = 'one'`); err != nil {
		t.Fatal(err)
	}
	reconcile()
	reconcile()
	if open() != 0 || messages() != 1 {
		t.Fatalf("quota returned: open %d, messages %d, want one message", open(), messages())
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "send_message" {
		t.Fatalf("host-a ran %v", kinds)
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'switch_login'`); n != 0 {
		t.Fatalf("%d switch_login", n)
	}
}
