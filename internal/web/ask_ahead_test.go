package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// aheadRun is a running run of build, a gate, then a publish step that needs Zach's credential.
func aheadRun(t *testing.T, h http.Handler, d dbtest.DB) (key, run string) {
	t.Helper()
	sendReport(t, h, wfReport())
	key = keyOf(t, h, "host-1")
	def := workflow.Starting
	def.Trigger = workflow.TriggerManual
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Build the image."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Check it."},
		{ID: "publish", Kind: workflow.KindStep, Title: "Publish the image", Instructions: "Push it to the registry."},
	}
	run = startRun(t, h, createWorkflow(t, h, def), "Publish the runtime image")
	if _, err := d.Owner.Exec(context.Background(), `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-1', workspace_id = 'ws-1' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	return key, run
}

func lastSendMessage(t *testing.T, d dbtest.DB) string {
	t.Helper()
	var text string
	if err := d.Owner.QueryRow(context.Background(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' ORDER BY created_at DESC, id DESC LIMIT 1`).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

// The evidence (2026-12-06): a builder found two minutes in that publishing needed a registry login
// only Zach could give, and the run asked him two hours later, at landing. An ask for a later
// step's prerequisite goes to Zach the moment it is made, with its password field, while the run
// keeps running: no step waits on it, no agent is parked, and his answer reaches the orchestrator
// as soon as he gives it.
func TestAskAheadReachesZachAtOnceAndTheRunKeepsGoing(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	key, run := aheadRun(t, h, d)

	ask := map[string]any{"move": "ask", "forStep": "publish", "note": "Publishing needs a registry login on this host.",
		"secrets": []map[string]string{{"name": "Registry token", "purpose": "Push the runtime image"}}}
	code, msg := moveAny(t, h, key, run, ask)
	if code != http.StatusOK {
		t.Fatalf("ask ahead = %d %s", code, msg)
	}
	if strings.Contains(msg, "End your turn") || !strings.Contains(msg, "Keep going") {
		t.Errorf("ask ahead told the orchestrator %q, want it to keep going", msg)
	}
	r := readRun(t, h, run)
	if r["status"] != workflow.Running || r["step"] != float64(0) || !strings.Contains(r["note"].(string), "registry login") {
		t.Fatalf("after ask ahead: %v", r)
	}
	if n := countRows(t, d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask' AND step = 0 AND to_step = 2`, run); n != 1 {
		t.Fatalf("ask ahead events = %d, want one at step 0 for step 2", n)
	}
	if n := countRows(t, d, `SELECT count(*) FROM commands WHERE kind = 'park_agents'`); n != 0 {
		t.Fatalf("ask ahead parked the run's agents (%d park commands)", n)
	}
	if n := countRows(t, d, `SELECT count(*) FROM notification_events WHERE kind = 'workflow_ask' AND conversation_id = $1`, "workflow-"+run); n != 1 {
		t.Fatalf("ask ahead notifications = %d, want 1", n)
	}
	page := call(t, h, http.MethodGet, "/workflow-runs/"+run, "", nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "registry login") || !strings.Contains(page.Body.String(), "Registry token") ||
		!strings.Contains(page.Body.String(), `id="store-secrets"`) || !strings.Contains(page.Body.String(), "ahead, for Publish the image") ||
		!strings.Contains(page.Body.String(), "Asked Zach ahead, for step 3") {
		t.Fatalf("run page does not show the ask ahead with its secret field: %d", page.Code)
	}
	if code, res := sqlPost(t, h, q(`SELECT id FROM workflow_runs WHERE status = 'running' AND note <> '' AND id = `+sqlString(run))); code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("an open ask ahead is not readable with SQL: %d %+v", code, res)
	}

	// One open ask ahead at a time: a second waits for his answer or goes in a plain ask.
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "ask", "forStep": "publish", "note": "Also a deploy key."}); code != http.StatusConflict {
		t.Fatalf("second ask ahead = %d %s, want 409", code, msg)
	}

	// The work and the gates go on.
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
		t.Fatalf("next while the ask ahead is open = %d %s", code, msg)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Running || r["step"] != float64(1) || !strings.Contains(r["note"].(string), "registry login") {
		t.Fatalf("after next: %v", r)
	}

	// Zach answers at once, on the run page, while the gate runs.
	ids := secretIDs(t, d, run)
	if len(ids) != 1 {
		t.Fatalf("secret requests = %v", ids)
	}
	body, _ := json.Marshal(map[string]any{"secrets": []map[string]string{{"id": ids[0], "value": "registry-value-0123456789"}}})
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/secrets", string(body), sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("store secret on a running run's ask ahead = %d %s", rec.Code, rec.Body)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Running || r["step"] != float64(1) || r["note"] != "" {
		t.Fatalf("after Zach's answer: %v", r)
	}
	text := lastSendMessage(t, d)
	for _, want := range []string{"Registry token", "intelligence secret env", "Publish the image"} {
		if !strings.Contains(text, want) {
			t.Errorf("answer message lacks %q: %s", want, text)
		}
	}
	if n := countRows(t, d, `SELECT count(*) FROM commands WHERE kind = 'park_agents'`); n != 0 {
		t.Fatalf("answering parked agents (%d)", n)
	}
	assertNoLeak(t, d, run, map[string]string{"send_message": text}, "registry-value-0123456789")

	// Answered, the publish step starts like any other.
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Meets it"}); code != http.StatusOK || strings.Contains(msg, "End your turn") {
		t.Fatalf("next into the answered step = %d %s", code, msg)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Running || r["step"] != float64(2) {
		t.Fatalf("at publish: %v", r)
	}
}

// Reaching the step an ask ahead is for, unanswered, turns it into an ordinary wait: the step does
// not start without Zach, and his reply resumes it.
func TestAskAheadUnansweredWaitsAtItsStep(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	key, run := aheadRun(t, h, d)

	for _, bad := range []map[string]string{
		{"move": "ask", "forStep": "build", "note": "Current step"},
		{"move": "ask", "forStep": "nope", "note": "No such step"},
	} {
		if code, msg := move(t, h, key, run, bad); code != http.StatusBadRequest || !strings.Contains(msg, "later step") {
			t.Errorf("ask --for-step %s = %d %s, want 400 naming a later step", bad["forStep"], code, msg)
		}
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "forStep": "publish", "note": "Which registry account publishes it?"}); code != http.StatusOK {
		t.Fatalf("ask ahead = %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK || strings.Contains(msg, "End your turn") {
		t.Fatalf("next into the gate = %d %s", code, msg)
	}
	code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Meets it"})
	if code != http.StatusOK || !strings.Contains(msg, "End your turn") || !strings.Contains(msg, "Publish the image") {
		t.Fatalf("next into the unanswered step = %d %s", code, msg)
	}
	r := readRun(t, h, run)
	if r["status"] != workflow.Waiting || r["step"] != float64(2) || !strings.Contains(r["note"].(string), "Which registry account") {
		t.Fatalf("at the unanswered step: %v", r)
	}
	if n := countRows(t, d, `SELECT count(*) FROM commands WHERE kind = 'park_agents'`); n != 1 {
		t.Fatalf("park commands = %d, want 1", n)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Published"}); code != http.StatusConflict {
		t.Fatalf("next while waiting = %d %s, want 409", code, msg)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Use the org account."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Running || r["note"] != "" {
		t.Fatalf("after reply: %v", r)
	}
	if text := lastSendMessage(t, d); !strings.Contains(text, "Use the org account.") {
		t.Fatalf("reply not sent: %s", text)
	}
}

// A plain reply answers an open ask ahead on a running run; and a plain ask while one is open
// carries its question and its secret fields, so nothing Zach was asked is lost.
func TestAskAheadPlainReplyAndAPlainAskCarryingIt(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	key, run := aheadRun(t, h, d)

	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Hi"}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("reply to a running run with no ask = %d, want 409", rec.Code)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "forStep": "publish", "note": "Which registry account publishes it?"}); code != http.StatusOK {
		t.Fatalf("ask ahead = %d %s", code, msg)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"The org account."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply to the ask ahead = %d %s", rec.Code, rec.Body)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Running || r["note"] != "" {
		t.Fatalf("after reply: %v", r)
	}
	text := lastSendMessage(t, d)
	if !strings.Contains(text, "The org account.") || !strings.Contains(text, "Publish the image") {
		t.Fatalf("reply message = %s", text)
	}

	// Asked again ahead, then a plain ask about the current step before he answers.
	ask := map[string]any{"move": "ask", "forStep": "publish", "note": "Publishing needs a registry login.",
		"secrets": []map[string]string{{"name": "Registry token", "purpose": "Push the image"}}}
	if code, msg := moveAny(t, h, key, run, ask); code != http.StatusOK {
		t.Fatalf("second ask ahead after the answer = %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Which base image?"}); code != http.StatusOK {
		t.Fatalf("plain ask = %d %s", code, msg)
	}
	r := readRun(t, h, run)
	note, _ := r["note"].(string)
	if r["status"] != workflow.Waiting || !strings.Contains(note, "Which base image?") || !strings.Contains(note, "registry login") {
		t.Fatalf("plain ask over an open ask ahead: %v", r)
	}
	if n := countRows(t, d, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending'
		AND ask_event_id = (SELECT max(id) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask')`, run); n != 1 {
		t.Fatalf("pending secrets on the plain ask = %d, want the ask ahead's one", n)
	}
}
