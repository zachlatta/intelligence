package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// One proposal that updates several workflows (workflow_update) or several schedules (schedule_update):
// one request, one card, and all of it is applied or none.

// groupFixture is a server with two of the things that kind's operation changes, named Daily Digest
// and Weekly Cleanup.
type groupFixture struct {
	t    *testing.T
	h    *testServer
	d    dbtest.DB
	key  string
	kind string // workflow or schedule
	ids  []string
	// repos are the workflows' fixed directories.
	repos []string
	filer string // the agent that proposes
}

var groupNames = []string{"Daily Digest", "Weekly Cleanup"}

func groupWorkflow(repo, instructions string) workflow.Definition {
	d := workflow.Starting
	d.Host = "host-1"
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: repo}
	d.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do the task", Instructions: instructions}}
	return d
}

func newGroupFixture(t *testing.T, kind string) *groupFixture {
	t.Helper()
	h, d := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	f := &groupFixture{t: t, h: h.(*testServer), d: d, key: keyOf(t, h, "host-1"), kind: kind, repos: []string{"/w/app", "/w/other"}, filer: knownFiler}
	f.ids = makeGroup(t, h, kind, f.repos)
	return f
}

// makeGroup makes two workflows named groupNames, or a schedule of each, and is their ids.
func makeGroup(t *testing.T, h http.Handler, kind string, repos []string) (ids []string) {
	t.Helper()
	for i, name := range groupNames {
		rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, name, groupWorkflow(repos[i], "Do it.")), sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create workflow %s: %d %s", name, rec.Code, rec.Body)
		}
		var out struct{ ID string }
		decodeBotBody(t, rec.Body.Bytes(), &out)
		ids = append(ids, out.ID)
	}
	if kind == "schedule" {
		for i, name := range groupNames {
			code, status, id := createSchedule(t, h, sameOriginFetch, fmt.Sprintf(`{"workflowId":%q,"name":%q,"input":"Look around.","cron":"0 9 * * %d","timezone":"America/New_York"}`, ids[i], name, i+1))
			if code != http.StatusCreated {
				t.Fatalf("create schedule %s: %d %s", name, code, status)
			}
			ids[i] = id
		}
	}
	return ids
}

// item is the change that the group makes to i.
func (f *groupFixture) item(i int) map[string]any {
	if f.kind == "schedule" {
		return map[string]any{"scheduleId": f.ids[i], "schedule": map[string]any{"cron": fmt.Sprintf("30 7 * * %d", i+1)}}
	}
	return map[string]any{"workflowId": f.ids[i], "baseVersion": 1, "workflow": json.RawMessage(wfBody(f.t, groupNames[i], groupWorkflow(f.repos[i], "Do it with care.")))}
}

func (f *groupFixture) request(items ...map[string]any) map[string]any {
	return map[string]any{"operation": f.kind + "_update", "summary": "Run both a little differently", f.kind + "s": items}
}

func (f *groupFixture) post(body map[string]any) *httptest.ResponseRecorder {
	f.t.Helper()
	b, _ := json.Marshal(body)
	return call(f.t, anon(f.h), http.MethodPost, "/api/workflow-proposals", string(b), map[string]string{"Authorization": "Bearer " + f.key, workflow.AgentHeader: f.filer})
}

func (f *groupFixture) propose(items ...map[string]any) string {
	f.t.Helper()
	rec := f.post(f.request(items...))
	if rec.Code != http.StatusCreated {
		f.t.Fatalf("propose: %d %s", rec.Code, rec.Body)
	}
	var out struct{ ID string }
	decodeBotBody(f.t, rec.Body.Bytes(), &out)
	return out.ID
}

func (f *groupFixture) proposeBoth() string {
	f.t.Helper()
	return f.propose(f.item(0), f.item(1))
}

func (f *groupFixture) decide(id, action string) *httptest.ResponseRecorder {
	f.t.Helper()
	return call(f.t, f.h, http.MethodPost, "/api/workflow-proposals/"+id+"/"+action, `{}`, sameOriginFetch)
}

// state is what of i the group changes, as it is now.
func (f *groupFixture) state(i int) string {
	f.t.Helper()
	query := `SELECT cron FROM workflow_schedules WHERE id = $1`
	if f.kind == "workflow" {
		query = `SELECT v.definition->'steps'->0->>'instructions' FROM workflows w
			JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version WHERE w.id = $1`
	}
	return needsValue[string](f.t, f.d, query, f.ids[i])
}

func (f *groupFixture) want(when string, applied bool) {
	f.t.Helper()
	for i, name := range groupNames {
		want := map[string]string{"workflow": "Do it.", "schedule": fmt.Sprintf("0 9 * * %d", i+1)}[f.kind]
		if applied {
			want = map[string]string{"workflow": "Do it with care.", "schedule": fmt.Sprintf("30 7 * * %d", i+1)}[f.kind]
		}
		if got := f.state(i); got != want {
			f.t.Errorf("%s: %s is %q, want %q", when, name, got, want)
		}
	}
}

func (f *groupFixture) wantStatus(id, want string) {
	f.t.Helper()
	if got := needsValue[string](f.t, f.d, `SELECT effective_status FROM workflow_proposal_status WHERE id = $1`, id); got != want {
		f.t.Errorf("proposal is %s, want %s", got, want)
	}
}

// drift changes the second one after the group was proposed.
func (f *groupFixture) drift() {
	f.t.Helper()
	if f.kind == "schedule" {
		if rec := call(f.t, f.h, http.MethodPut, "/api/workflow-schedules/"+f.ids[1], `{"input":"Look elsewhere."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			f.t.Fatalf("change schedule: %d %s", rec.Code, rec.Body)
		}
		return
	}
	needsExec(f.t, f.d, `UPDATE workflows SET description = 'Changed since' WHERE id = $1`, f.ids[1])
}

func eachGroupKind(t *testing.T, test func(t *testing.T, f *groupFixture)) {
	t.Helper()
	for _, kind := range []string{"workflow", "schedule"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			test(t, newGroupFixture(t, kind))
		})
	}
}

func TestGroupUpdateApproveAppliesEveryItemAndUndoRestoresThem(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		id := f.proposeBoth()
		f.want("proposed", false)
		if rows := needsRows(t, f.h); len(rows) != 1 || rows[0].ID != id || rows[0].Operation != f.kind+"_update" {
			t.Errorf("Needs you = %+v, want the one request", rows)
		}
		if rec := f.decide(id, "approve"); rec.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", rec.Code, rec.Body)
		}
		f.want("approved", true)
		f.wantStatus(id, "applied")
		if rec := f.decide(id, "approve"); rec.Code != http.StatusConflict {
			t.Errorf("approve twice: %d %s, want 409", rec.Code, rec.Body)
		}
		if rec := f.decide(id, "undo"); rec.Code != http.StatusOK {
			t.Fatalf("undo: %d %s", rec.Code, rec.Body)
		}
		f.want("undone", false)
		f.wantStatus(id, "undone")
	})
}

func TestGroupUpdateApprovedScheduleKeepsFiring(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "schedule")
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-schedules/"+f.ids[1]+"/pause", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("pause: %d %s", rec.Code, rec.Body)
	}
	id := f.proposeBoth()
	if rec := f.decide(id, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	f.want("approved", true)
	for i, name := range groupNames { // the record of its slots goes on with the new cadence
		if got := needsValue[string](t, f.d, `SELECT cron FROM workflow_schedule_periods WHERE schedule_id = $1 AND ended_at IS NULL`, f.ids[i]); got != f.state(i) {
			t.Errorf("%s's slots are recorded as of %q, want %q", name, got, f.state(i))
		}
	}
	for i, want := range []string{"active true", "paused false"} { // and a paused one stays paused
		if got := needsValue[string](t, f.d, `SELECT status || ' ' || (next_fire_at IS NOT NULL) FROM workflow_schedules WHERE id = $1`, f.ids[i]); got != want {
			t.Errorf("%s is %q, want %q", groupNames[i], got, want)
		}
	}
	// A run of it moves only its own bookkeeping, which is no drift.
	again := f.propose(map[string]any{"scheduleId": f.ids[0], "schedule": map[string]any{"input": "Look again."}})
	needsExec(t, f.d, `UPDATE workflow_schedules SET fired_count = fired_count + 1, last_fired_at = now(), updated_at = now() WHERE id = $1`, f.ids[0])
	f.wantStatus(again, "pending")
	if rec := f.decide(again, "approve"); rec.Code != http.StatusOK {
		t.Errorf("approve after a firing: %d %s", rec.Code, rec.Body)
	}
}

func TestGroupUpdateRejectAppliesNothingAndReopens(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		id := f.proposeBoth()
		if rec := f.decide(id, "reject"); rec.Code != http.StatusOK {
			t.Fatalf("reject: %d %s", rec.Code, rec.Body)
		}
		f.want("rejected", false)
		f.wantStatus(id, "rejected")
		if rec := f.decide(id, "reopen"); rec.Code != http.StatusOK {
			t.Fatalf("reopen: %d %s", rec.Code, rec.Body)
		}
		f.wantStatus(id, "pending")
		if rec := f.decide(id, "reject"); rec.Code != http.StatusOK {
			t.Fatalf("reject again: %d %s", rec.Code, rec.Body)
		}
		f.drift()
		if rec := f.decide(id, "reopen"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Weekly Cleanup") {
			t.Errorf("reopen after a drift: %d %s, want 409 naming it", rec.Code, rec.Body)
		}
	})
}

func TestGroupUpdateDriftOnOneItemAppliesNothing(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		id := f.proposeBoth()
		f.drift()
		f.wantStatus(id, "stale") // before anyone decides, too
		rec := f.decide(id, "approve")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "stale") || !strings.Contains(rec.Body.String(), "Weekly Cleanup") {
			t.Fatalf("approve: %d %s, want 409 stale naming Weekly Cleanup", rec.Code, rec.Body)
		}
		f.want("drifted", false)
		if got := needsValue[string](t, f.d, `SELECT status FROM workflow_proposals WHERE id = $1`, id); got != "stale" {
			t.Errorf("status %s, want stale", got)
		}
	})
}

func TestGroupUpdateUndoOfAChangedItemRestoresNothing(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		id := f.proposeBoth()
		if rec := f.decide(id, "approve"); rec.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", rec.Code, rec.Body)
		}
		f.drift()
		if rec := f.decide(id, "undo"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Weekly Cleanup") {
			t.Errorf("undo: %d %s, want 409 naming Weekly Cleanup", rec.Code, rec.Body)
		}
		f.want("undo refused", true)
		f.wantStatus(id, "applied")
	})
}

// The first item is written before the database refuses the second one.
func TestGroupUpdateFailureHalfwayAppliesNothing(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		id := f.proposeBoth()
		needsExec(t, f.d, `CREATE FUNCTION refuse_second() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF NEW.id = TG_ARGV[0]::uuid THEN RAISE EXCEPTION 'the second one fails'; END IF; RETURN NEW; END $$`)
		needsExec(t, f.d, fmt.Sprintf(`CREATE TRIGGER refuse_second BEFORE UPDATE ON %s FOR EACH ROW EXECUTE FUNCTION refuse_second('%s')`,
			map[string]string{"workflow": "workflows", "schedule": "workflow_schedules"}[f.kind], f.ids[1]))
		if rec := f.decide(id, "approve"); rec.Code < 400 {
			t.Fatalf("approve: %d %s, want a failure", rec.Code, rec.Body)
		}
		f.want("failed halfway", false)
		f.wantStatus(id, "pending")
		if n := needsValue[int](t, f.d, `SELECT count(*) FROM audit WHERE action = 'request.decided' AND request_id = $1 AND data->>'decision' = 'approved'`, id); n != 0 {
			t.Errorf("%d approvals recorded, want none", n)
		}
	})
}

// Whoever may not approve one of the items may not approve the group: a schedule's change is the
// owner's alone, and a workflow's is as far as the token's scope and permissions go.
func TestGroupUpdateAgentTokenMayApproveOnlyWhatItMayApproveOfEach(t *testing.T) {
	t.Parallel()
	all := `"scope":"all","actions":["proposal-approve","proposal-approve-privileged"]`
	approve := func(f *groupFixture, id, grant string) *httptest.ResponseRecorder {
		f.t.Helper()
		_, token := issueAgentToken(f.t, f.h, f.key, `{`+grant+`,"ttl":"1h","reason":"Approve changes"}`)
		knownApprover(f.t, f.d)
		return call(f.t, anon(f.h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(token))
	}
	t.Run("schedule", func(t *testing.T) {
		t.Parallel()
		f := newGroupFixture(t, "schedule")
		id := f.proposeBoth()
		if rec := approve(f, id, all); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "only the owner approves") {
			t.Fatalf("token approves schedules: %d %s, want 403", rec.Code, rec.Body)
		}
		if rec := call(t, anon(f.h), http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, hostJSON(f.key)); rec.Code < 400 {
			t.Fatalf("a host key approves: %d %s", rec.Code, rec.Body)
		}
		f.want("refused", false)
		f.wantStatus(id, "pending")
	})
	t.Run("workflow", func(t *testing.T) {
		t.Parallel()
		f := newGroupFixture(t, "workflow")
		id := f.proposeBoth()
		first := `"scope":"workflow","scopeValue":"` + f.ids[0] + `","actions":["proposal-approve","proposal-approve-privileged"]`
		for name, c := range map[string]struct{ grant, why string }{
			"without the permission for changes": {`"scope":"all","actions":["proposal-approve"]`, "separate proposal-approve-privileged"},
			"for the first workflow only":        {first, "outside the agent approval token's scope"},
			"for the first repository only":      {`"scope":"repo","scopeValue":"/w/app","actions":["proposal-approve","proposal-approve-privileged"]`, "outside the agent approval token's scope"},
		} {
			if rec := approve(f, id, c.grant); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), c.why) {
				t.Errorf("token %s: %d %s, want 403", name, rec.Code, rec.Body)
			}
		}
		f.want("refused", false)
		f.wantStatus(id, "pending")
		// What it may approve of each, it may approve together, as one use.
		if rec := approve(f, f.propose(f.item(0)), first); rec.Code != http.StatusOK {
			t.Fatalf("token for the workflow of a group of one: %d %s", rec.Code, rec.Body)
		}
	})
	t.Run("workflows in scope", func(t *testing.T) {
		t.Parallel()
		f := newGroupFixture(t, "workflow")
		id := f.proposeBoth()
		if rec := approve(f, id, all); rec.Code != http.StatusOK {
			t.Fatalf("token for both: %d %s", rec.Code, rec.Body)
		}
		f.want("approved by a token", true)
		if n := needsValue[int](t, f.d, `SELECT count(*) FROM audit WHERE action = 'grant.use' AND request_id = $1 AND result = 'done'`, id); n != 1 {
			t.Errorf("%d uses recorded, want 1", n)
		}
	})
	t.Run("drift", func(t *testing.T) {
		t.Parallel()
		f := newGroupFixture(t, "workflow")
		id := f.proposeBoth()
		f.drift()
		if rec := approve(f, id, all); rec.Code != http.StatusConflict {
			t.Fatalf("token approves a drifted group: %d %s, want 409", rec.Code, rec.Body)
		}
		f.want("drifted", false)
	})
}

// An agent token approves nothing of an agent that the server has no record of, whether it named itself
// or not. For schedules, that only the owner approves them comes first.
func TestGroupUpdateAgentTokenRefusesAGroupWithNoRecordedFiler(t *testing.T) {
	t.Parallel()
	why := map[string]string{"workflow": "no record of which agent filed this proposal", "schedule": "only the owner approves"}
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		_, token := issueAgentToken(t, f.h, f.key, `{"scope":"all","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"1h","reason":"Approve changes"}`)
		knownApprover(t, f.d)
		for name, filer := range map[string]string{"no agent": "", "an agent that no host reported": "agent-unreported"} {
			f.filer = filer
			id := f.proposeBoth()
			rec := call(t, anon(f.h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(token))
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), why[f.kind]) {
				t.Errorf("filed by %s: %d %s, want 403 saying %q", name, rec.Code, rec.Body, why[f.kind])
			}
			f.want("filed by "+name, false)
			f.wantStatus(id, "pending")
		}
	})
}

// A bot's session with every permission there is approves no change to a schedule, alone or in a group.
func TestGroupUpdateBotSessionMayNotApproveSchedules(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "schedule")
	id := f.proposeBoth()
	_, turn := startedBotTurn(t, f.h, "helper")
	knownTurn(t, f.d, turn, "agent-1")
	grantBotSession(t, f.h, f.key, turn, `{"op":"request","scope":"all","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"1d","reason":"Approve changes"}`)
	if code, body := approveWithSession(t, f.h, f.key, turn, id); code != http.StatusForbidden || !strings.Contains(body, "only the owner approves") {
		t.Errorf("a bot's session approves schedules: %d %s, want 403", code, body)
	}
	f.want("refused", false)
	f.wantStatus(id, "pending")
}

// A token for one workflow of the group may not turn the whole group down either.
func TestGroupUpdateAgentTokenRejectNeedsEveryItemInScope(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		id := f.proposeBoth()
		wf := needsValue[string](t, f.d, `SELECT id::text FROM workflows WHERE name = $1`, groupNames[0])
		_, token := issueAgentToken(t, f.h, f.key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["proposal-reject"],"ttl":"1h","reason":"Triage"}`)
		if rec := call(t, anon(f.h), http.MethodPost, "/api/agent-token/proposals/"+id+"/reject", `{"reason":"No"}`, tokenJSON(token)); rec.Code != http.StatusForbidden {
			t.Errorf("reject: %d %s, want 403", rec.Code, rec.Body)
		}
		f.wantStatus(id, "pending")
	})
}

func TestGroupUpdateRefusesWhatOneItemMayNot(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		gone := f.item(1)
		gone[f.kind+"Id"] = "00000000-0000-4000-8000-000000000000"
		stale := f.item(1)
		stale[map[string]string{"workflow": "baseVersion", "schedule": "baseRevision"}[f.kind]] = 7
		same := map[string]any{"scheduleId": f.ids[1], "schedule": map[string]any{"cron": "0 9 * * 2"}}
		if f.kind == "workflow" {
			same = map[string]any{"workflowId": f.ids[1], "baseVersion": 1, "workflow": json.RawMessage(wfBody(t, groupNames[1], groupWorkflow(f.repos[1], "Do it.")))}
		}
		many := make([]map[string]any, 21)
		for i := range many {
			many[i] = f.item(0)
		}
		for name, c := range map[string]struct {
			items []map[string]any
			code  int
		}{
			"none":          {nil, 400},
			"twice":         {[]map[string]any{f.item(0), f.item(0)}, 400},
			"unknown":       {[]map[string]any{f.item(0), gone}, 400},
			"stale base":    {[]map[string]any{f.item(0), stale}, 409},
			"changes none":  {[]map[string]any{f.item(0), same}, 400},
			"more than max": {many, 400},
		} {
			if rec := f.post(f.request(c.items...)); rec.Code != c.code {
				t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, c.code)
			}
		}
		mixed := f.request(f.item(0), f.item(1))
		mixed["workflowId"] = f.ids[0]
		if rec := f.post(mixed); rec.Code != http.StatusBadRequest {
			t.Errorf("with a workflowId of its own: %d %s, want 400", rec.Code, rec.Body)
		}
		if n := needsValue[int](t, f.d, `SELECT count(*) FROM workflow_proposals`); n != 0 {
			t.Errorf("%d proposals filed, want none", n)
		}
	})
}

// A schedule that waits for its own approval, or has ended, is not changed beside it.
func TestGroupUpdateRefusesAScheduleThatWaitsForApproval(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "schedule")
	if rec := call(t, anon(f.h), http.MethodPut, "/api/workflow-schedules/"+f.ids[1], `{"input":"Look elsewhere."}`, hostJSON(f.key)); rec.Code != http.StatusNoContent {
		t.Fatalf("host's change: %d %s", rec.Code, rec.Body)
	}
	if rec := f.post(f.request(f.item(0), f.item(1))); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Weekly Cleanup") {
		t.Errorf("propose: %d %s, want 409 naming it", rec.Code, rec.Body)
	}
}

// A change of only its host that an agent asked for is decided first, whether it was asked for before the
// group or after.
func TestGroupUpdateWaitsForAScheduleWhoseChangeOfHostWaits(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "schedule")
	id := f.proposeBoth()
	if rec := call(t, anon(f.h), http.MethodPut, "/api/workflow-schedules/"+f.ids[1], `{"host":"auto","why":"Any will do."}`, hostJSON(f.key)); rec.Code != http.StatusNoContent {
		t.Fatalf("host's change: %d %s", rec.Code, rec.Body)
	}
	f.wantStatus(id, "stale")
	if rec := f.decide(id, "approve"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Weekly Cleanup") {
		t.Errorf("approve: %d %s, want 409 naming it", rec.Code, rec.Body)
	}
	if rec := f.post(f.request(f.item(0), f.item(1))); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Weekly Cleanup") {
		t.Errorf("propose: %d %s, want 409 naming it", rec.Code, rec.Body)
	}
	f.want("not approved", false)
}

// The summary says why: a reason on one item would be lost.
func TestGroupUpdateRefusesAReasonOfOneSchedule(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "schedule")
	it := map[string]any{"scheduleId": f.ids[1], "schedule": map[string]any{"host": "auto", "why": "Any will do."}}
	if rec := f.post(f.request(f.item(0), it)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "summary") {
		t.Errorf("propose: %d %s, want 400 pointing to summary", rec.Code, rec.Body)
	}
}

// Saving a workflow saves its model variants too, so one is not reviewed beside its source. And the
// proposals of a workflow are listed with the groups that change it.
func TestGroupUpdateRefusesAVariantBesideItsSourceAndIsListedForEachWorkflow(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	id := f.proposeBoth()
	for i, wf := range f.ids {
		if list := get(t, f.h, "/workflow-proposals?workflow="+wf, nil).Body.String(); !strings.Contains(list, id) {
			t.Errorf("the proposals of %s do not list the group", groupNames[i])
		}
	}
	rec := call(t, f.h, http.MethodPost, "/api/workflows", variantBody(t, "Daily Digest again", groupWorkflow(f.repos[0], "Do it."), &f.ids[0]), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create variant: %d %s", rec.Code, rec.Body)
	}
	f.ids[1] = strings.Split(strings.SplitAfter(rec.Body.String(), `"id":"`)[1], `"`)[0]
	renamed := f.item(1) // its name is its own to change, unlike its steps
	renamed["workflow"] = json.RawMessage(wfBody(t, "Daily Digest, renamed", groupWorkflow(f.repos[0], "Do it.")))
	if rec := f.post(f.request(f.item(0), renamed)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model variant of Daily Digest") {
		t.Errorf("propose: %d %s, want 400 saying which is a variant", rec.Code, rec.Body)
	}
}

// The single update of a workflow, and a host key's own change of a schedule, are as they were.
func TestSingleUpdatesWorkBesideGroups(t *testing.T) {
	t.Parallel()
	t.Run("workflow", func(t *testing.T) {
		t.Parallel()
		f := newGroupFixture(t, "workflow")
		id := proposeWorkflowUpdateForTest(t, f.h, f.key, f.ids[0], "Take more care", groupWorkflow(f.repos[0], "Do it with care."))
		if rec := f.decide(id, "approve"); rec.Code != http.StatusOK {
			t.Fatalf("approve: %d %s", rec.Code, rec.Body)
		}
		if got := f.state(0) + " " + f.state(1); got != "Do it with care. Do it." {
			t.Errorf("after one update: %q", got)
		}
	})
	t.Run("schedule", func(t *testing.T) {
		t.Parallel()
		f := newGroupFixture(t, "schedule")
		if rec := call(t, anon(f.h), http.MethodPut, "/api/workflow-schedules/"+f.ids[0], `{"cron":"30 7 * * 1"}`, hostJSON(f.key)); rec.Code != http.StatusNoContent {
			t.Fatalf("host's change: %d %s", rec.Code, rec.Body)
		}
		if got := scheduleStatus(t, f.h, f.ids[0]); got != "pending_approval" {
			t.Fatalf("status %s, want pending_approval", got)
		}
		if rec := call(t, f.h, http.MethodPost, "/api/workflow-schedules/"+f.ids[0]+"/approve", versionBody(shownVersion(t, f.h, f.ids[0], "approve")), sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("approve: %d %s", rec.Code, rec.Body)
		}
		if got := scheduleStatus(t, f.h, f.ids[0]) + " " + f.state(0) + " " + f.state(1); got != "active 30 7 * * 1 0 9 * * 2" {
			t.Errorf("after one update: %q", got)
		}
	})
	for _, kind := range []string{"workflow", "schedule"} {
		t.Run("group of one "+kind, func(t *testing.T) {
			t.Parallel()
			f := newGroupFixture(t, kind)
			id := f.propose(f.item(0))
			if name := needsValue[string](t, f.d, `SELECT before_state->>'name' FROM workflow_proposals WHERE id = $1`, id); name != groupNames[0] {
				t.Errorf("named %q, want its one item", name)
			}
			if rec := f.decide(id, "approve"); rec.Code != http.StatusOK {
				t.Fatalf("approve: %d %s", rec.Code, rec.Body)
			}
			f.wantStatus(id, "applied")
		})
	}
}

// The review page, the list and the card in a chat all show each item with its own change.
func TestGroupUpdatePagesShowTheChangeOfEachItem(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		_, token := mintMCP(t, f.h)
		var filed proposedAnswer
		decodeBotBody(t, []byte(mcpOK(t, f.h, token, "propose_mutation", f.request(f.item(0), f.item(1)))), &filed)
		page := get(t, f.h, "/workflow-proposals/"+filed.ID, nil).Body.String()
		for i, name := range groupNames {
			item := between(t, page, `data-group-item="`+f.ids[i]+`"`, `</section>`)
			if !strings.Contains(item, name) || !strings.Contains(item, map[string]string{"workflow": "with care", "schedule": "07:30"}[f.kind]) {
				t.Errorf("review page's part of %s = %q", name, item)
			}
		}
		if !strings.Contains(page, "Change 2 "+f.kind+"s") || strings.Count(page, `data-action="approve"`) != 1 {
			t.Error("the review page is not one decision about 2")
		}
		if list := get(t, f.h, "/workflow-proposals", nil).Body.String(); !strings.Contains(list, "2 "+f.kind+"s") || strings.Contains(list, "new workflow") {
			t.Error("the list does not say how many it changes")
		}
		embed := call(t, anon(f.h), http.MethodGet, "/embed/workflow-proposals/"+filed.ID+"?token="+extractEmbedToken(t, filed.EmbedURL), "", nil)
		for i, name := range groupNames {
			want := map[string]string{"workflow": "Do it with care.", "schedule": []string{"Mondays at 07:30", "Tuesdays at 07:30"}[i]}[f.kind]
			if embed.Code != http.StatusOK || !strings.Contains(embed.Body.String(), name) || !strings.Contains(embed.Body.String(), want) {
				t.Errorf("the card in a chat = %d without the change of %s (%s)", embed.Code, name, want)
			}
		}
	})
}

// A question about a group is answered by an agent on the first item's workflow's model, which gets
// every item's change to read.
func TestGroupUpdateQuestionShowsTheAgentEveryItem(t *testing.T) {
	t.Parallel()
	eachGroupKind(t, func(t *testing.T, f *groupFixture) {
		id := f.proposeBoth()
		if rec := call(t, f.h, http.MethodPost, "/api/workflow-proposals/"+id+"/comments", `{"text":"Why both?"}`, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("ask: %d %s", rec.Code, rec.Body)
		}
		prompt := needsValue[string](t, f.d, `SELECT c.args->>'prompt' FROM workflow_proposal_questions q JOIN commands c ON c.id = q.command_id`)
		for _, name := range groupNames {
			if !strings.Contains(prompt, name) {
				t.Errorf("the prompt does not show %s", name)
			}
		}
	})
}

// In a bot's chat the card reads the whole of every item, and its panel approves the group once and undoes it,
// as the signed-in browser's own decision.
func TestGroupUpdateIsDecidedInTheBotsPanel(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"workflow", "schedule"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			s := waitingCardServer(t)
			f := &groupFixture{t: t, h: s.Handler.(*testServer), d: s.DB, key: s.HostKey, kind: kind, repos: []string{"/w/app", "/w/other"}, filer: knownFiler}
			f.ids = makeGroup(t, s.Handler, kind, f.repos)
			id := f.proposeBoth()

			sql, err := reviewReadFiles.ReadFile("ts/mcp_reads/proposal-details.sql")
			if err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]any{"server": "intelligence", "name": "query", "arguments": map[string]any{"query": strings.Replace(string(sql), "$ID", id, 1)}})
			read := call(t, s.Handler, http.MethodPost, "/api/bots/mcp/tools/call", string(body), sameOriginFetch)
			for i, name := range groupNames {
				want := map[string]string{"workflow": "Do it with care.", "schedule": fmt.Sprintf("30 7 * * %d", i+1)}[kind]
				if read.Code != http.StatusOK || !strings.Contains(read.Body.String(), name) || !strings.Contains(read.Body.String(), want) {
					t.Errorf("the card's read = %d without the change of %s (%s)", read.Code, name, want)
				}
			}

			_, form := s.reviewPanel(t, "workflow-proposals", id)
			s.submitPanel(t, "workflow-proposals", id, "approve", form, http.StatusSeeOther)
			f.want("approved in the panel", true)
			f.wantStatus(id, "applied")
			_, form = s.reviewPanel(t, "workflow-proposals", id)
			s.submitPanel(t, "workflow-proposals", id, "undo", form, http.StatusSeeOther)
			f.want("undone in the panel", false)
			f.wantStatus(id, "undone")
		})
	}
}
