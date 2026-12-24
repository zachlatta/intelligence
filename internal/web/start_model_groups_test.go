package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// setGroupQuota uses up pct of the quota behind setupModelQuotaFixture's group.
func setGroupQuota(t *testing.T, d dbtest.DB, pct int) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct=$1, last_observed=now() WHERE provider='claude' AND account='one'`, pct); err != nil {
		t.Fatal(err)
	}
}

// groupDefinition is a one-step workflow whose orchestrator, and finder when it matches its
// project, use the model group token.
func groupDefinition(token string, match bool) workflow.Definition {
	d := workflow.Starting
	d.Orchestrator = workflow.Orchestrator{ModelGroup: token, Instructions: "Run the steps."}
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	if match {
		d.Project = workflow.Project{Mode: workflow.ProjectMatch, ModelGroup: token, Instructions: "Pick one."}
	}
	d.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do it", Instructions: "Do {{input}}."}}
	return d
}

func wantGroupModel(t *testing.T, what, provider, model, thinking, mode string) {
	t.Helper()
	if provider != "claude" || model != "claude-opus-5-5" || thinking != "high" || mode != "bypassPermissions" {
		t.Fatalf("%s started on %s/%s %q %q, want the group's model", what, provider, model, thinking, mode)
	}
}

func startedWorkspace(t *testing.T, cmd hostclient.Command) hostclient.CreateWorkspaceArgs {
	t.Helper()
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(cmd.Args, &ws); err != nil || ws.Agent == nil {
		t.Fatalf("command %s %s: %v", cmd.Kind, cmd.Args, err)
	}
	return ws
}

func oneRow(t *testing.T, h http.Handler, query string) []any {
	t.Helper()
	code, r := sqlPost(t, h, q(query))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("%s: %d %+v", query, code, r)
	}
	return r.Rows[0]
}

func TestWorkflowAgentsStartOnTheirModelGroup(t *testing.T) {
	t.Parallel()
	h, d, _, _, b, _, token := setupModelQuotaFixture(t)
	setGroupQuota(t, d, 10)
	run := startRun(t, h, createWorkflow(t, h, groupDefinition(token, true)), "Fix the widget")

	cmd := b.command()
	var finder hostclient.CreateAgentArgs
	if err := json.Unmarshal(cmd.Args, &finder); err != nil || cmd.Kind != hostclient.CreateAgentKind {
		t.Fatalf("finder: %s %v", cmd.Kind, err)
	}
	wantGroupModel(t, "the finder", finder.Provider, finder.Model, finder.Thinking, finder.Mode)
	succeed(t, b, cmd, `{"agentId":"finder-1"}`)
	if code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": "project", "directory": "/w/app"}); code != 200 {
		t.Fatalf("project: %d %s", code, msg)
	}
	cmds := commandsByKind(t, b, 2)
	ws := startedWorkspace(t, cmds[hostclient.CreateWorkspaceKind])
	wantGroupModel(t, "the orchestrator", ws.Agent.Provider, ws.Agent.Model, ws.Agent.Thinking, ws.Agent.Mode)

	// Each start is a recorded suggestion, charged to the group's quota pool, and an event.
	code, r := sqlPost(t, h, q("SELECT role, provider, login FROM workflow_model_suggestions WHERE run_id='"+run+"' ORDER BY created_at, role DESC"))
	if code != 200 || len(r.Rows) != 2 || r.Rows[0][0] != "project_finder" || r.Rows[1][0] != "orchestrator" || r.Rows[1][2] != "one" {
		t.Fatalf("suggestions: %d %+v", code, r)
	}
	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	if !strings.Contains(page, "Orchestrator: Claude Opus 5.5") || !strings.Contains(page, "Project finder: Claude Opus 5.5") {
		t.Error("the run page does not say which models the group gave its agents")
	}
}

func TestWorkflowModelGroupValidation(t *testing.T) {
	t.Parallel()
	h, _, _, _, _, _, token := setupModelQuotaFixture(t)
	refused := func(name, want string, change func(*workflow.Definition)) {
		t.Helper()
		def := groupDefinition(token, true)
		change(&def)
		rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, name, def), sameOriginFetch)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s, want 400 with %q", name, rec.Code, rec.Body, want)
		}
	}
	refused("both", "not both", func(d *workflow.Definition) { d.Orchestrator.Provider = "claude" })
	refused("finder thinking", "not both", func(d *workflow.Definition) { d.Project.Thinking = "high" })
	refused("tier", "not both", func(d *workflow.Definition) { d.Orchestrator.ServiceTier = "priority" })
	refused("unknown", "unknown model group", func(d *workflow.Definition) { d.Orchestrator.ModelGroup = "missing_model" })
	refused("unknown finder", "unknown model group", func(d *workflow.Definition) { d.Project.ModelGroup = "missing_model" })
	refused("neither", "provider", func(d *workflow.Definition) { d.Orchestrator.ModelGroup = "" })

	// {{token}}, as step instructions write it, is the same group; and a group in use stays.
	def := groupDefinition("{{"+token+"}}", false)
	id := createWorkflow(t, h, def)
	if got := oneRow(t, h, "SELECT definition->'orchestrator'->>'modelGroup' FROM workflow_versions WHERE workflow_id='"+id+"'")[0]; got != token {
		t.Errorf("saved model group %v, want %s", got, token)
	}
	group := oneRow(t, h, "SELECT id FROM model_groups")[0].(string)
	// The fixture's own workflow names the token in its steps: delete it so only the orchestrator does.
	other := oneRow(t, h, "SELECT id FROM workflows WHERE id<>'"+id+"'")[0].(string)
	if rec := call(t, h, http.MethodDelete, "/api/workflows/"+other, "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("delete workflow: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, "/api/model-groups/"+group, "", sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("delete a group an orchestrator uses: %d %s, want 409", rec.Code, rec.Body)
	}
}

// With no eligible model the run waits in its host's queue, saying so, and starts by itself.
func TestRunWaitsInTheQueueForItsOrchestratorsGroup(t *testing.T) {
	t.Parallel()
	h, d, clock, e, b, _, token := setupModelQuotaFixture(t)
	notifier := &fakeQuotaNotifier{}
	e.Notify, e.NotifyAccount = notifier, h.acct.Username
	run := startRun(t, h, createWorkflow(t, h, groupDefinition(token, false)), "Fix the widget")
	row := func() []any {
		t.Helper()
		return oneRow(t, h, "SELECT status, queue_reason, (SELECT count(*) FROM workflow_model_waits w WHERE w.run_id=r.id AND w.role='orchestrator' AND w.resolved_at IS NULL) FROM workflow_runs r WHERE id='"+run+"'")
	}
	pass := func() {
		t.Helper()
		if err := e.StartQueued(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := e.ReconcileModelWaits(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	if r := row(); r[0] != "queued" || !strings.Contains(r[1].(string), "model quota") || !strings.Contains(r[1].(string), "Claude Opus 5.5") || r[2] != float64(1) {
		t.Fatalf("out of quota: %v", r)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("start now without a model: %d %s, want 409", rec.Code, rec.Body)
	}
	clock.Add(31 * time.Minute)
	pass()
	if len(notifier.notices) != 1 || !strings.Contains(notifier.notices[0].Body, run[:8]) {
		t.Fatalf("a long wait should alert once: %+v", notifier.notices)
	}
	setGroupQuota(t, d, 10)
	rep := wfReport()
	rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{
		{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Thinking: []string{"high"}}}},
	})
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	pass()
	ws := startedWorkspace(t, b.command())
	wantGroupModel(t, "the orchestrator", ws.Agent.Provider, ws.Agent.Model, ws.Agent.Thinking, ws.Agent.Mode)
	if r := row(); r[0] != "starting" || r[2] != float64(0) {
		t.Fatalf("quota back: %v", r)
	}
}

// The finder ran, then the group ran out: the chosen project is kept and the orchestrator waits.
func TestOrchestratorsGroupRunsOutAfterTheFinder(t *testing.T) {
	t.Parallel()
	h, d, _, e, b, _, token := setupModelQuotaFixture(t)
	setGroupQuota(t, d, 10)
	run := startRun(t, h, createWorkflow(t, h, groupDefinition(token, true)), "Fix the widget")
	succeed(t, b, b.command(), `{"agentId":"finder-1"}`)
	setGroupQuota(t, d, 100)
	code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": "project", "directory": "/w/app"})
	if code != 200 || !strings.Contains(msg, "queued") {
		t.Fatalf("project: %d %s", code, msg)
	}
	if r := oneRow(t, h, "SELECT status, repo FROM workflow_runs WHERE id='"+run+"'"); r[0] != "queued" || r[1] != "/w/app" {
		t.Fatalf("run: %v", r)
	}
	if c := b.command(); c.Kind != hostclient.ArchiveAgentKind {
		t.Fatalf("want only the finder's archive, got %s", c.Kind)
	}
	setGroupQuota(t, d, 10)
	if err := e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	ws := startedWorkspace(t, b.command())
	wantGroupModel(t, "the orchestrator", ws.Agent.Provider, ws.Agent.Model, ws.Agent.Thinking, ws.Agent.Mode)
}

// A start retry asks the group again, and waits unspent while it has nothing.
func TestStartRetryWaitsForTheGroup(t *testing.T) {
	t.Parallel()
	h, d, clock, e, b, _, token := setupModelQuotaFixture(t)
	clock.Add(time.Since(clock.Now())) // host_status reads the database's clock
	setGroupQuota(t, d, 10)
	run := startRun(t, h, createWorkflow(t, h, groupDefinition(token, false)), "Fix the widget")
	cmd := b.command()
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandFailed, Error: "daemon hiccup"}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	setGroupQuota(t, d, 100)
	// Past the retry's backoff, and past how long a retry waits for room before it fails.
	for _, dt := range []time.Duration{20 * time.Second, 6 * time.Minute} {
		clock.Add(dt)
		rep := wfReport()
		rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{
			{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Thinking: []string{"high"}}}},
		})
		if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		if err := e.RetryStarts(t.Context()); err != nil {
			t.Fatal(err)
		}
		if r := oneRow(t, h, "SELECT status, start_retries, queue_reason FROM workflow_runs WHERE id='"+run+"'"); r[0] != "starting" || r[1] != float64(0) || !strings.Contains(r[2].(string), "model quota") {
			t.Fatalf("after %s: %v", dt, r)
		}
	}
	setGroupQuota(t, d, 10)
	clock.Add(5 * time.Second)
	if err := e.RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}
	ws := startedWorkspace(t, b.command())
	wantGroupModel(t, "the retry", ws.Agent.Provider, ws.Agent.Model, ws.Agent.Thinking, ws.Agent.Mode)
}

// A V2 run asks its group when its container is ready, and waits there while it has nothing.
func TestV2RunWaitsInItsContainerForItsGroup(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	token := g.quotaGroup(map[string]int{"one": 100}, "one")
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Orchestrator = workflow.Orchestrator{ModelGroup: token, Instructions: "Run the steps."}
	run := g.start(g.workflow("Grouped", d), "Add a feature")
	g.pass()
	g.deliver()
	started := func() int {
		return g.count(`SELECT count(*) FROM commands WHERE kind = 'create_workspace' AND args->>'runContainer' = $1`, run)
	}
	waits := func() int {
		return g.count(`SELECT count(*) FROM workflow_model_waits WHERE run_id = $1 AND role = 'orchestrator' AND resolved_at IS NULL`, run)
	}
	if started() != 0 || waits() != 1 {
		t.Fatalf("out of quota: %d starts, %d waits", started(), waits())
	}
	reconcile := func() {
		t.Helper()
		if err := g.h.srv.wf.ReconcileModelWaits(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	if started() != 0 || waits() != 1 {
		t.Fatalf("still out of quota: %d starts, %d waits", started(), waits())
	}
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct = 10, last_observed = now()`); err != nil {
		t.Fatal(err)
	}
	reconcile()
	reconcile()
	if started() != 1 || waits() != 0 {
		t.Fatalf("quota back: %d starts, %d waits", started(), waits())
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'create_workspace' AND args->'agent'->>'provider' = 'claude' AND args->'agent'->>'model' = 'claude-opus-5-5'`); n != 1 {
		t.Fatal("the orchestrator did not start on the group's model")
	}
}

// The group's pick is refused by the host's daemon: the start is retried there with another model of
// the group, and fails once it has none.
func TestRefusedProviderTriesTheGroupsNextModel(t *testing.T) {
	t.Parallel()
	h, d, clock, e, b, _, token := setupModelQuotaFixture(t)
	clock.Add(time.Since(clock.Now())) // host_status reads the database's clock
	report := func() {
		t.Helper()
		rep := wfReport()
		rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{
			{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Thinking: []string{"high"}}}},
			{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "sol"}}},
		})
		if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
	}
	report()
	for _, q := range []string{
		`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('codex','one',now(),now())`,
		`INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES('host-1','codex','one',true,now())`,
		`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1','codex','one',now(),now())`,
		`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
			VALUES('codex','one','7d',604800,1,now()+interval '1 day',now(),now())`,
		`INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window,enabled)
			SELECT account_id,id,1,'codex','sol','','one','7d',true FROM model_groups`,
	} {
		if _, err := d.Owner.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	setGroupQuota(t, d, 50)
	run := startRun(t, h, createWorkflow(t, h, groupDefinition(token, false)), "Fix the widget")
	refuse := func(provider string) {
		t.Helper()
		cmd := b.command()
		if ws := startedWorkspace(t, cmd); ws.Agent.Provider != provider {
			t.Fatalf("started on %s, want %s", ws.Agent.Provider, provider)
		}
		if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandFailed, Error: "Provider '" + provider + "' is disabled"}}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
	}
	refuse("codex") // the most quota
	clock.Add(20 * time.Second)
	report()
	if err := e.RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}
	refuse("claude")
	if r := oneRow(t, h, "SELECT status, error FROM workflow_runs WHERE id='"+run+"'"); r[0] != "failed" || !strings.Contains(r[1].(string), "refused provider claude") {
		t.Fatalf("with no model left: %v", r)
	}
}
