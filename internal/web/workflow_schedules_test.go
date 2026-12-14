package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// scheduleWorkflow makes a one-step workflow that always runs in /w/app, which wfReport's host
// reports, and returns its id.
func scheduleWorkflow(t *testing.T, h http.Handler) string {
	t.Helper()
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	d.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do the task", Instructions: "Do it."}}
	return createWorkflow(t, h, d)
}

func createSchedule(t *testing.T, h http.Handler, header map[string]string, body string) (int, string, string) {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/workflow-schedules", body, header)
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusCreated {
		return rec.Code, rec.Body.String(), ""
	}
	return rec.Code, out.Status, out.ID
}

func scheduleStatus(t *testing.T, h http.Handler, id string) string {
	t.Helper()
	code, r := sqlPost(t, h, q("SELECT status FROM workflow_schedule_status WHERE id = '"+id+"'"))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("workflow_schedule_status %s: %d %+v", id, code, r)
	}
	return r.Rows[0][0].(string)
}

func TestWorkflowScheduleAPI(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	body := `{"workflowId":"` + wf + `","name":"Nightly check","input":"Check the nightly build.","cron":"0 2 * * *","timezone":"America/New_York"}`

	// The browser writes: same origin and JSON, or refused.
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules", body, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site create = %d, want 403", rec.Code)
	}
	code, status, id := createSchedule(t, h, sameOriginFetch, body)
	if code != http.StatusCreated || status != "active" || id == "" {
		t.Fatalf("create = %d %s %s", code, status, id)
	}
	code, r := sqlPost(t, h, q("SELECT name, workflow_name, cron, timezone, next_fire_at IS NOT NULL, created_by FROM workflow_schedule_status WHERE id = '"+id+"'"))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != "Nightly check" || r.Rows[0][1] != "Task from Intelligence" || r.Rows[0][4] != true || r.Rows[0][5] != "browser:someone" {
		t.Fatalf("status row: %d %+v", code, r)
	}
	for name, bad := range map[string]string{
		"unknown field": `{"workflowId":"` + wf + `","name":"x","input":"y","cron":"0 2 * * *","bogus":1}`,
		"bad cron":      `{"workflowId":"` + wf + `","name":"x","input":"y","cron":"0 25 * * *"}`,
		"no cadence":    `{"workflowId":"` + wf + `","name":"x","input":"y"}`,
	} {
		if rec := call(t, h, http.MethodPost, "/api/workflow-schedules", bad, sameOriginFetch); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, rec.Code, rec.Body)
		}
	}

	// Run now starts a normal run that names its schedule.
	rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/run", `{}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("run now = %d %s", rec.Code, rec.Body)
	}
	var started struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &started)
	code, r = sqlPost(t, h, q("SELECT schedule_id::text, title FROM workflow_runs WHERE id = '"+started.RunID+"'"))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != id || r.Rows[0][1] != "Nightly check" {
		t.Fatalf("run: %d %+v", code, r)
	}
	// The run's page links the schedule that started it.
	runPage := get(t, h, "/workflow-runs/"+started.RunID, nil)
	for _, want := range []string{"Started by a schedule", `href="/schedules/` + id + `"`, "daily at 02:00"} {
		if !strings.Contains(runPage.Body.String(), want) {
			t.Errorf("run page misses %q", want)
		}
	}
	// Overlap skip: a second run now while it is live is refused.
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/run", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("second run now = %d %s, want 409", rec.Code, rec.Body)
	}

	// Edit, pause, resume, delete.
	if rec := call(t, h, http.MethodPut, "/api/workflow-schedules/"+id, `{"cron":"30 3 * * 1-5","timezone":"UTC","overlap":"queue"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("update = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/pause", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent || scheduleStatus(t, h, id) != "paused" {
		t.Fatalf("pause = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/resume", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent || scheduleStatus(t, h, id) != "active" {
		t.Fatalf("resume = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, "/api/workflow-schedules/"+id, "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/pause", `{}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("pause after delete = %d, want 404", rec.Code)
	}
}

// A host's key (an agent) makes schedules that wait for Zach's approval in a browser.
func TestHostKeySchedulesWaitForApproval(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	code, status, id := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Price watch","input":"Check the price.","every":"2h","maxRuns":12}`)
	if code != http.StatusCreated || status != "pending_approval" {
		t.Fatalf("host create = %d %s", code, status)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-schedules/"+id+"/approve", `{}`, asHost); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("host approve = %d, want refused", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-schedules/"+id+"/run", `{}`, asHost); rec.Code != http.StatusForbidden {
		t.Fatalf("host run of a pending schedule = %d %s, want 403", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent || scheduleStatus(t, h, id) != "active" {
		t.Fatalf("browser approve = %d %s", rec.Code, rec.Body)
	}
	// A run's stop condition ends its own schedule with the host's key.
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-schedules/"+id+"/pause", `{}`, asHost); rec.Code != http.StatusNoContent {
		t.Fatalf("host pause = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodDelete, "/api/workflow-schedules/"+id, `{}`, asHost); rec.Code != http.StatusNoContent {
		t.Fatalf("host delete = %d %s", rec.Code, rec.Body)
	}
}

func TestSchedulePagesListAndEditWorkflowSchedules(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	_, _, id := createSchedule(t, h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Morning <b>briefing</b>","input":"Write it.","cron":"0 5 * * *","timezone":"America/New_York"}`)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	_, _, pending := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Agent's watch","input":"Watch.","every":"1h"}`)

	page := get(t, h, "/schedules", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("/schedules = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{"Workflow schedules", "Morning &lt;b&gt;briefing&lt;/b&gt;", "daily at 05:00", "America/New_York",
		`href="/schedules/` + id + `"`, "Waiting for your approval", `href="/schedules/` + pending + `"`, `href="/schedules/new"`} {
		if !strings.Contains(body, want) {
			t.Errorf("/schedules misses %q", want)
		}
	}
	one := get(t, h, "/schedules/"+id, nil)
	if one.Code != http.StatusOK {
		t.Fatalf("/schedules/%s = %d", id, one.Code)
	}
	for _, want := range []string{"Write it.", "Run now", "Pause", "Delete", `data-schedule="` + id + `"`, `data-ws-form="update"`, `src="/workflow_schedules.js"`} {
		if !strings.Contains(one.Body.String(), want) {
			t.Errorf("schedule page misses %q", want)
		}
	}
	if p := get(t, h, "/schedules/"+pending, nil).Body.String(); !strings.Contains(p, "Approve") {
		t.Errorf("a pending schedule's page should offer Approve")
	}
	if rec := get(t, h, "/schedules/00000000-0000-0000-0000-000000000000", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown schedule = %d, want 404", rec.Code)
	}
	form := get(t, h, "/schedules/new", nil)
	if form.Code != http.StatusOK || !strings.Contains(form.Body.String(), `value="`+wf+`"`) || !strings.Contains(form.Body.String(), "Task from Intelligence") {
		t.Fatalf("/schedules/new = %d, should offer the account's workflows", form.Code)
	}

	// A scheduled run's page names its schedule.
	rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/run", `{}`, sameOriginFetch)
	var started struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &started)
	if run := get(t, h, "/workflow-runs/"+started.RunID, nil).Body.String(); !strings.Contains(run, `href="/schedules/`+id+`"`) {
		t.Errorf("the run page should link its schedule")
	}
}

// TestAStagedScheduleIsApprovedPausedAndResumedByItsHost: a host stages a paused schedule; the
// list offers Approve for it and counts it as waiting; approval keeps it paused; the host resumes it.
func TestAStagedScheduleIsApprovedPausedAndResumedByItsHost(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	code, status, id := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Staged watch","input":"Watch.","every":"1h","paused":true}`)
	if code != http.StatusCreated || status != "paused" {
		t.Fatalf("staged create = %d %s", code, status)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-schedules/"+id+"/resume", `{}`, asHost); rec.Code != http.StatusForbidden {
		t.Fatalf("host resume before approval = %d, want 403", rec.Code)
	}
	body := get(t, h, "/schedules", nil).Body.String()
	for _, want := range []string{`data-ws-action="approve" data-schedule="` + id + `"`, "Waiting for your approval: 1 schedule"} {
		if !strings.Contains(body, want) {
			t.Errorf("/schedules misses %q", want)
		}
	}
	if !strings.Contains(get(t, h, "/schedules/"+id, nil).Body.String(), `data-ws-action="approve"`) {
		t.Error("a staged schedule's page should offer Approve")
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-schedules/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent || scheduleStatus(t, h, id) != "paused" {
		t.Fatalf("browser approve = %d, status %s: want it kept paused", rec.Code, scheduleStatus(t, h, id))
	}
	if strings.Contains(get(t, h, "/schedules", nil).Body.String(), `data-ws-action="approve" data-schedule="`+id+`"`) {
		t.Error("an approved paused schedule should not offer Approve again")
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-schedules/"+id+"/resume", `{}`, asHost); rec.Code != http.StatusNoContent || scheduleStatus(t, h, id) != "active" {
		t.Fatalf("host resume after approval = %d, status %s", rec.Code, scheduleStatus(t, h, id))
	}
}
