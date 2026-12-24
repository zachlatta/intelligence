package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/schedule"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A schedule's runs' orchestrators use its model group, whatever the workflow's model is.
func TestScheduleRunsUseItsModelGroup(t *testing.T) {
	t.Parallel()
	h, d, _, _, b, _, token := setupModelQuotaFixture(t)
	setGroupQuota(t, d, 10)
	wf := scheduleWorkflow(t, h)
	body := func(model string) string {
		return `{"workflowId":"` + wf + `","name":"Nightly check","input":"Check the build.","cron":"0 2 * * *",` + model + `}`
	}
	for name, model := range map[string]string{
		"unknown": `"modelGroup":"missing_model"`,
		"both":    `"modelGroup":"` + token + `","provider":"claude","model":"claude-opus-5-5"`,
	} {
		if code, msg, _ := createSchedule(t, h, sameOriginFetch, body(model)); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, msg)
		}
	}
	code, status, id := createSchedule(t, h, sameOriginFetch, body(`"modelGroup":"`+token+`"`))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, status)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/run", `{}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("run: %d %s", rec.Code, rec.Body)
	}
	ws := startedWorkspace(t, b.command())
	wantGroupModel(t, "the scheduled run", ws.Agent.Provider, ws.Agent.Model, ws.Agent.Thinking, ws.Agent.Mode)
	if got := oneRow(t, h, "SELECT orchestrator_model_group FROM workflow_runs WHERE schedule_id='"+id+"'")[0]; got != token {
		t.Errorf("run's group %v", got)
	}
	// The group cannot go while the schedule uses it.
	other := oneRow(t, h, "SELECT id FROM workflows WHERE id<>'"+wf+"'")[0].(string)
	if rec := call(t, h, http.MethodDelete, "/api/workflows/"+other, "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("delete workflow: %d %s", rec.Code, rec.Body)
	}
	group := oneRow(t, h, "SELECT id FROM model_groups")[0].(string)
	if rec := call(t, h, http.MethodDelete, "/api/model-groups/"+group, "", sameOriginFetch); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Nightly check") {
		t.Errorf("delete a schedule's group: %d %s, want 409", rec.Code, rec.Body)
	}
	page := get(t, h, "/schedules/"+id, nil).Body.String()
	if !strings.Contains(page, "model group Claude Opus 5.5") || !strings.Contains(page, `<option value="`+token+`" selected>`) {
		t.Error("the schedule's page does not show its model group")
	}
}

// A host key's change of only the model waits for approval while the schedule fires on with the
// model it was approved with. Any other change of a host key's stops it, as before.
func TestHostKeysModelChangeKeepsTheScheduleFiring(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO model_groups(account_id,name,token) SELECT id, 'Everyday', 'everyday_model' FROM accounts`); err != nil {
		t.Fatal(err)
	}
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	_, _, id := createSchedule(t, h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Hourly watch","input":"Look.","every":"1h","provider":"claude","model":"claude-opus-5-5","thinking":"medium"}`)
	state := func() string {
		t.Helper()
		r := oneRow(t, h, `SELECT status || ' ' || (next_fire_at IS NOT NULL) || ' ' || orchestrator_provider || '/' || orchestrator_model || ' ' || orchestrator_model_group
			|| ' waiting:' || coalesce(pending_model->>'modelGroup', 'none') FROM workflow_schedule_status WHERE id='`+id+`'`)
		return r[0].(string)
	}
	ask := func(body string) {
		t.Helper()
		if rec := call(t, anon(h), http.MethodPut, "/api/workflow-schedules/"+id, body, asHost); rec.Code != http.StatusNoContent {
			t.Fatalf("host update %s: %d %s", body, rec.Code, rec.Body)
		}
	}
	want := func(when, s string) {
		t.Helper()
		if got := state(); got != s {
			t.Fatalf("%s: %q, want %q", when, got, s)
		}
	}
	const before = "active true claude/claude-opus-5-5  waiting:"
	ask(`{"modelGroup":"everyday_model"}`)
	want("asked", before+"everyday_model")
	for _, page := range []string{"/schedules", "/schedules/" + id} {
		body := get(t, h, page, nil).Body.String()
		for _, s := range []string{"claude · claude-opus-5-5 · medium thinking", "model group Everyday", `data-ws-action="approve"`, `data-ws-action="keep-model"`} {
			if !strings.Contains(body, s) {
				t.Errorf("%s lacks %q while a model change waits", page, s)
			}
		}
	}
	// Only a browser approves, and only what it saw.
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-schedules/"+id+"/approve", `{}`, asHost); rec.Code != http.StatusForbidden {
		t.Fatalf("host approve: %d, want 403", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/approve", `{"version":"1000000"}`, sameOriginFetch); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("approve an old version: %d %s, want 412", rec.Code, rec.Body)
	}
	want("not approved", before+"everyday_model")

	// The owner keeps the old model, or takes the new one, and it never stops firing.
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/keep-model", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("keep: %d %s", rec.Code, rec.Body)
	}
	want("kept", before+"none")
	ask(`{"modelGroup":"everyday_model"}`)
	s, err := schedule.Load(t.Context(), d.Owner, id)
	if err != nil {
		t.Fatal(err)
	}
	next := *s.NextFireAt
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/approve", `{"version":"`+s.Version()+`"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	want("approved", "active true / everyday_model waiting:none")
	if s, err = schedule.Load(t.Context(), d.Owner, id); err != nil || !s.NextFireAt.Equal(next) {
		t.Fatalf("approval moved the next slot from %s to %v (%v)", next, s.NextFireAt, err)
	}

	// Asking for what it uses already leaves nothing to approve; asking for more stops it.
	ask(`{"modelGroup":"everyday_model"}`)
	want("no change", "active true / everyday_model waiting:none")
	ask(`{"provider":"claude","model":"claude-opus-5-5"}`)
	ask(`{"input":"Look harder."}`)
	want("another change", "pending_approval false claude/claude-opus-5-5  waiting:none")
	ask(`{"modelGroup":"everyday_model"}`)
	want("a schedule not approved", "pending_approval false / everyday_model waiting:none")
	if rec := call(t, anon(h), http.MethodPut, "/api/workflow-schedules/"+id, `{"modelGroup":"missing_model"}`, asHost); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown group: %d, want 400", rec.Code)
	}
}

// After a group's token changes, what names it by the old one goes on: a workflow's orchestrator and
// finder start on it, and a schedule runs on it, shows its name and keeps it from being deleted.
func TestOrchestratorsAndSchedulesFollowAGroupsNewToken(t *testing.T) {
	t.Parallel()
	h, d, _, _, b, _, token := setupModelQuotaFixture(t)
	setGroupQuota(t, d, 10)
	wf := createWorkflow(t, h, groupDefinition(token, true))
	body := func(group string) string {
		return `{"workflowId":"` + scheduleWorkflow(t, h) + `","name":"Nightly ` + group + `","input":"Check.","cron":"0 2 * * *","modelGroup":"` + group + `"}`
	}
	_, _, id := createSchedule(t, h, sameOriginFetch, body(token))
	if _, err := d.Owner.Exec(t.Context(), `UPDATE model_groups SET name='S Tier', token='s_tier_model', token_aliases=ARRAY[token] WHERE token=$1`, token); err != nil {
		t.Fatal(err)
	}

	startRun(t, h, wf, "Fix the widget")
	var finder hostclient.CreateAgentArgs
	cmd := b.command()
	if err := json.Unmarshal(cmd.Args, &finder); err != nil || cmd.Kind != hostclient.CreateAgentKind {
		t.Fatalf("finder: %s %v", cmd.Kind, err)
	}
	wantGroupModel(t, "the finder", finder.Provider, finder.Model, finder.Thinking, finder.Mode)
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/run", `{}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("run: %d %s", rec.Code, rec.Body)
	}
	ws := startedWorkspace(t, b.command())
	wantGroupModel(t, "the scheduled run", ws.Agent.Provider, ws.Agent.Model, ws.Agent.Thinking, ws.Agent.Mode)

	page := get(t, h, "/schedules/"+id, nil).Body.String()
	if !strings.Contains(page, "model group S Tier") || !strings.Contains(page, `<option value="s_tier_model" selected>`) || strings.Contains(page, "(deleted)") {
		t.Error("the schedule's page does not show its group")
	}
	// A schedule keeps the token of now, whichever one names the group.
	code, msg, id2 := createSchedule(t, h, sameOriginFetch, body(token))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, msg)
	}
	if got := oneRow(t, h, "SELECT orchestrator_model_group FROM workflow_schedules WHERE id='"+id2+"'")[0]; got != "s_tier_model" {
		t.Errorf("a new schedule's group: %v", got)
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	// Each use by the old token keeps the group: a workflow, then a schedule, then an unfinished run.
	group := oneRow(t, h, "SELECT id FROM model_groups")[0].(string)
	refused := func(why string) {
		t.Helper()
		if rec := call(t, h, http.MethodDelete, "/api/model-groups/"+group, "", sameOriginFetch); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), why) {
			t.Errorf("delete: %d %s, want 409 about %q", rec.Code, rec.Body, why)
		}
	}
	refused("used by a workflow")
	exec(`UPDATE workflow_versions SET definition = replace(definition::text, '` + token + `', 'another_model')::jsonb`)
	exec(`DELETE FROM workflow_schedules WHERE id='` + id2 + `'`)
	refused("the model of schedule")
	exec(`UPDATE workflow_schedules SET status='ended', ended_at=now(), next_fire_at=NULL`)
	refused("the orchestrator's model of an unfinished run")
}

func TestProposalReviewShowsModelGroups(t *testing.T) {
	t.Parallel()
	before, after := &workflow.WorkflowState{}, &workflow.WorkflowState{}
	after.Definition.Orchestrator.ModelGroup, after.Definition.Project.ModelGroup = "frontier_model", "fast_model"
	got := map[string]string{}
	for _, c := range proposalChanges(before, after) {
		got[c.Label] = c.After
	}
	if got["Orchestrator model group"] != "frontier_model" || got["Project model group"] != "fast_model" {
		t.Fatalf("changes: %v", got)
	}
}

func TestScheduleModelApprovalScript(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/workflow_schedules.test.ts", "")
}
