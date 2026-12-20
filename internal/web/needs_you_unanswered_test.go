package web

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// A run that owed an answer and ended (failed or canceled) without one shows in Needs you, with
// Retry (failed runs) and Dismiss, until it is answered, retried or dismissed.
func TestNeedsYouListsEndedRunsThatOwedAnAnswer(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	wfID := createWorkflow(t, h, voiceMemoWorkflowDef())

	endRun := func(input, status, orchestrator string) string {
		t.Helper()
		id := startRun(t, h, wfID, input)
		_ = host.command()
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status=$2, orchestrator_id=$3, error='Example host went offline',
			pending_command=NULL, finished_at=now()-interval '5 minutes' WHERE id=$1`, id, status, orchestrator); err != nil {
			t.Fatal(err)
		}
		return id
	}
	neverStarted := endRun("Voice memo: water the example ferns", "failed", "")
	failedLater := endRun("Voice memo: sort the example invoices", "failed", "orch-example")
	retried := endRun("Voice memo: book the example room", "failed", "")
	succeeded := endRun("Voice memo: list the example tasks", "succeeded", "orch-example-2")
	answered := endRun("Voice memo: send the example notes", "failed", "orch-example-3")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_answers (run_id, account_id, channel, message_id, sent_at, checked)
		SELECT id, account_id, 'email', 'msg-example-1', now(), true FROM workflow_runs WHERE id=$1`, answered); err != nil {
		t.Fatal(err)
	}
	canceled := startRun(t, h, wfID, "Voice memo: plan the example picnic")
	_ = host.command()
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+canceled+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	// A failed run that owed no answer (a task) is not listed.
	task := startRun(t, h, fixedWorkflow(t, h), "Routine example refactor")
	_ = host.command()
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='failed', pending_command=NULL, finished_at=now() WHERE id=$1`, task); err != nil {
		t.Fatal(err)
	}

	// Readable with read-only SQL.
	code, res := sqlPost(t, h, q(`SELECT id::text, status, nothing_ran FROM workflow_runs_ended_unanswered ORDER BY requested_at, id`))
	if code != http.StatusOK {
		t.Fatalf("view = %d %+v", code, res)
	}
	got := map[string][]any{}
	for _, row := range res.Rows {
		got[row[0].(string)] = row
	}
	for _, id := range []string{neverStarted, failedLater, retried, canceled} {
		if _, ok := got[id]; !ok {
			t.Errorf("view misses %s: %+v", id, res.Rows)
		}
	}
	for _, id := range []string{succeeded, answered, task} {
		if _, ok := got[id]; ok {
			t.Errorf("view lists %s: %+v", id, res.Rows)
		}
	}
	if r := got[neverStarted]; r == nil || r[2] != true {
		t.Errorf("never-started row = %+v, want nothing_ran", r)
	}

	section := func() string {
		t.Helper()
		page := get(t, h, "/workflows", nil).Body.String()
		start := strings.Index(page, `<section id="waiting-runs"`)
		if start < 0 {
			t.Fatal("no Needs you section")
		}
		end := strings.Index(page[start:], `<section id="workflow-map"`)
		if end < 0 {
			t.Fatal("no workflow map after Needs you")
		}
		return page[start : start+end]
	}
	// The Runs table's Needs you tab counts and lists them too, as the section above it does.
	needsYouTab := func() (int, string) {
		t.Helper()
		page := get(t, h, "/workflows?status=waiting", nil).Body.String()
		m := regexp.MustCompile(`data-run-count="waiting">(\d+)<`).FindStringSubmatch(page)
		if m == nil {
			t.Fatal("no Needs you tab count")
		}
		n, _ := strconv.Atoi(m[1])
		start := strings.Index(page, `<div id="runs">`)
		if start < 0 {
			t.Fatal("no runs table")
		}
		return n, page[start:]
	}
	n, runs := needsYouTab()
	if n != 4 {
		t.Errorf("Needs you tab count = %d, want 4 (two failed, one retried-to-be, one canceled)", n)
	}
	for _, id := range []string{neverStarted, failedLater, retried, canceled} {
		if !strings.Contains(runs, `href="/workflow-runs/`+id+`"`) {
			t.Errorf("Needs you tab misses %s", id)
		}
	}
	for _, id := range []string{succeeded, answered, task} {
		if strings.Contains(runs, `href="/workflow-runs/`+id+`"`) {
			t.Errorf("Needs you tab lists %s", id)
		}
	}

	s := section()
	if !strings.HasPrefix(s, `<section id="waiting-runs" aria-label="Needs you">`) {
		t.Fatalf("Needs you section is hidden: %.200s", s)
	}
	for _, id := range []string{neverStarted, failedLater, retried, canceled} {
		if !strings.Contains(s, `data-unanswered-run="`+id+`"`) {
			t.Errorf("Needs you misses %s", id)
		}
		if !strings.Contains(s, `data-dismiss-unanswered="`+id+`"`) {
			t.Errorf("Needs you has no Dismiss for %s", id)
		}
	}
	for _, id := range []string{neverStarted, failedLater, retried} {
		if !strings.Contains(s, `data-retry-run="`+id+`"`) {
			t.Errorf("Needs you has no Retry for failed run %s", id)
		}
	}
	if strings.Contains(s, `data-retry-run="`+canceled+`"`) {
		t.Error("a canceled run cannot be retried, so has no Retry")
	}
	for _, id := range []string{succeeded, answered, task} {
		if strings.Contains(s, id) {
			t.Errorf("Needs you lists %s", id)
		}
	}
	for _, label := range []string{"Never answered: failed before it started", "Never answered: failed", "Never answered: canceled"} {
		if !strings.Contains(s, label) {
			t.Errorf("Needs you lacks label %q", label)
		}
	}

	// Dismiss needs a reason, and only an ended run that owed an answer can be dismissed.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+neverStarted+"/answer-dismissal", `{"reason":"  "}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("dismiss without reason = %d %s, want 400", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+task+"/answer-dismissal", `{"reason":"not a request"}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("dismiss of a run that owed no answer = %d %s, want 409", rec.Code, rec.Body)
	}
	// Dismiss records a not-needed answer, and the run leaves Needs you.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+neverStarted+"/answer-dismissal", `{"reason":"Handled by hand"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("dismiss = %d %s", rec.Code, rec.Body)
	}
	// An identical repeat is accepted.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+neverStarted+"/answer-dismissal", `{"reason":"Handled by hand"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("repeat dismiss = %d %s", rec.Code, rec.Body)
	}
	code, st := sqlPost(t, h, q(`SELECT resolution, reason FROM workflow_run_answer_status WHERE id = `+sqlString(neverStarted)))
	if code != http.StatusOK || len(st.Rows) != 1 || st.Rows[0][0] != "not_needed" || st.Rows[0][1] != "Handled by hand" {
		t.Fatalf("answer status after dismiss = %d %+v", code, st)
	}
	code, ev := sqlPost(t, h, q(`SELECT count(*) FROM workflow_run_events WHERE kind = 'answer_dismissed' AND run_id = `+sqlString(neverStarted)))
	if code != http.StatusOK || ev.Rows[0][0] != float64(1) {
		t.Fatalf("dismiss events = %d %+v, want 1", code, ev)
	}
	// Canceled runs are dismissed the same way.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+canceled+"/answer-dismissal", `{"reason":"Canceled on purpose"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("dismiss canceled = %d %s", rec.Code, rec.Body)
	}

	// Retry hands the request to the new run; the failed run leaves Needs you.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+retried+"/retry", `{}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body)
	}

	s = section()
	for _, id := range []string{neverStarted, canceled, retried} {
		if strings.Contains(s, `data-unanswered-run="`+id+`"`) {
			t.Errorf("Needs you still lists %s after it was dismissed or retried", id)
		}
	}
	if !strings.Contains(s, `data-unanswered-run="`+failedLater+`"`) {
		t.Errorf("Needs you dropped %s, which is still unanswered", failedLater)
	}
	n, runs = needsYouTab()
	if n != 1 {
		t.Errorf("Needs you tab count after Dismiss and Retry = %d, want 1", n)
	}
	for _, id := range []string{neverStarted, canceled, retried} {
		if strings.Contains(runs, `href="/workflow-runs/`+id+`"`) {
			t.Errorf("Needs you tab still lists %s after it was dismissed or retried", id)
		}
	}
	if !strings.Contains(runs, `href="/workflow-runs/`+failedLater+`"`) {
		t.Errorf("Needs you tab dropped %s, which is still unanswered", failedLater)
	}

	// An answer recorded later (by its host) drops it too.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_answers (run_id, account_id, channel, message_id, sent_at, checked)
		SELECT id, account_id, 'email', 'msg-example-2', now(), true FROM workflow_runs WHERE id=$1`, failedLater); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(section(), `data-unanswered-run="`+failedLater+`"`) {
		t.Errorf("Needs you still lists %s after it was answered", failedLater)
	}
	if n, _ := needsYouTab(); n != 0 {
		t.Errorf("Needs you tab count after the answer = %d, want 0", n)
	}
}
