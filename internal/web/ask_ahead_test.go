package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/webpush"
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
	// Zach was told when it was asked: the same ask, now that the run waits on it, does not alert him again.
	if n := countRows(t, d, `SELECT count(*) FROM notification_events WHERE kind = 'workflow_ask' AND conversation_id = $1`, "workflow-"+run); n != 1 {
		t.Fatalf("ask notifications = %d, want 1", n)
	}
	// That one notice is linked to the run's card, for this ask, and stands until he answers.
	closed := func() (open, shut int) {
		t.Helper()
		if err := webpush.CloseCards(t.Context(), d.Owner, nil); err != nil {
			t.Fatal(err)
		}
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE card_closed_at IS NULL), count(*) FILTER (WHERE card_closed_at IS NOT NULL)
			FROM notification_events WHERE card_kind = 'run' AND card_id = $1 AND card_revision = ask_event_id`, run).Scan(&open, &shut); err != nil {
			t.Fatal(err)
		}
		return open, shut
	}
	if open, shut := closed(); open != 1 || shut != 0 {
		t.Fatalf("while the ask waits, %d notices stand and %d are closed; want 1 and 0", open, shut)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Published"}); code != http.StatusConflict {
		t.Fatalf("next while waiting = %d %s, want 409", code, msg)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Use the org account."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if open, shut := closed(); open != 0 || shut != 1 {
		t.Fatalf("answered, %d notices stand and %d are closed; want 0 and 1", open, shut)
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

// M1: Intelligence approves most sign-offs itself, after reading the change, and moves the run on
// without the orchestrator. The ask ahead stays on show and answerable through that, and the run
// still stops at the step it is for.
func TestAskAheadSurvivesAnAutomaticSignoff(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	note := func(run string) string {
		var n string
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT note FROM workflow_runs WHERE id = $1`, run).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// For the step right after the sign-off: the approval moves the run there, and it waits.
	wf := g.workflow("Ship docs", signoffDefinition(g.repo, "risk", false))
	run, work := g.startedRun(wf, "Document it")
	if code, body := g.moveCode(run, `{"move":"ask","forStep":"ship","note":"Shipping needs a registry login."}`); code != http.StatusOK {
		t.Fatalf("ask ahead = %d %s", code, body)
	}
	g.deliver()
	g.commit(work, "docs/guide.md", "# Guide\n\nRun the tests before you push.\n")
	g.workMove(run, `{"move":"next","summary":"wrote the guide"}`)
	g.deliver()
	if decision, _, _ := g.review(run); decision != "auto" {
		t.Fatalf("sign-off review %s, want auto", decision)
	}
	if status, _, step := g.run(run); status != workflow.Waiting || step != 2 || !strings.Contains(note(run), "registry login") {
		t.Fatalf("after the automatic sign-off the run is %s at step %d, note %q; want waiting at step 2 with the ask", status, step, note(run))
	}
	// An automatic sign-off (signoff_auto) closes no notice, so the first still stands and the owner is not told again.
	if n := countRows(t, g.d, `SELECT count(*) FROM notification_events WHERE kind = 'workflow_ask' AND conversation_id = $1`, "workflow-"+run); n != 1 {
		t.Fatalf("ask notifications after the automatic sign-off = %d, want 1", n)
	}
	if msg := g.lastMessage(run); !strings.Contains(msg, "End your turn") || !strings.Contains(msg, "approved automatically") {
		t.Fatalf("the orchestrator was told %q", msg)
	}

	// For a step two past the sign-off: the run goes on, with the ask still on its page.
	d := signoffDefinition(g.repo, "risk", false)
	d.Steps = append(d.Steps[:2:2], workflow.Step{ID: "public", Kind: workflow.KindStep, Title: "Public repo check", Instructions: "Check it."}, d.Steps[2])
	run2, work2 := g.startedRun(g.workflow("Ship docs later", d), "Document it again")
	if code, body := g.moveCode(run2, `{"move":"ask","forStep":"ship","note":"Shipping needs a registry login."}`); code != http.StatusOK {
		t.Fatalf("ask ahead = %d %s", code, body)
	}
	g.deliver()
	g.commit(work2, "docs/guide.md", "# Guide\n\nRun the tests before you push.\n")
	g.workMove(run2, `{"move":"next","summary":"wrote the guide"}`)
	g.deliver()
	if status, _, step := g.run(run2); status != workflow.Running || step != 2 || !strings.Contains(note(run2), "registry login") {
		t.Fatalf("after the automatic sign-off the run is %s at step %d, note %q; want running at step 2 with the ask", status, step, note(run2))
	}
	if page := call(t, g.h, http.MethodGet, "/workflow-runs/"+run2, "", nil); !strings.Contains(page.Body.String(), "ahead, for Ship it") || !strings.Contains(page.Body.String(), "registry login") {
		t.Fatalf("the run page lost the ask ahead after the automatic sign-off")
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run2+"/reply", `{"text":"Use the org account."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if msg := g.lastMessage(run2); !strings.Contains(msg, "Use the org account.") {
		t.Fatalf("reply not sent: %q", msg)
	}
}

// An approval with a hold records signoff_approved and no reply: it closes the notice of an ask ahead
// (webpush.CloseCards), which is open still. The owner is told anew when the run reaches the step.
func TestAskAheadAlertsAgainAfterAnApproval(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	key, run := aheadRun(t, h, d)
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "forStep": "publish", "note": "Which registry account publishes it?"}); code != http.StatusOK {
		t.Fatalf("ask ahead = %d %s", code, msg)
	}
	ownerExec(t, d, `INSERT INTO workflow_run_events (run_id, account_id, kind, at) SELECT id, account_id, 'signoff_approved', now() FROM workflow_runs WHERE id = $1`, run)
	for _, summary := range []string{"Built", "Meets it"} {
		if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": summary}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
	}
	if r := readRun(t, h, run); r["status"] != workflow.Waiting || r["step"] != float64(2) {
		t.Fatalf("at the unanswered step: %v", r)
	}
	if n := countRows(t, d, `SELECT count(*) FROM notification_events WHERE kind = 'workflow_ask' AND conversation_id = $1`, "workflow-"+run); n != 2 {
		t.Fatalf("ask notifications after the approval = %d, want 2", n)
	}
	// The new notice is the one that stands for the ask now.
	if n := countRows(t, d, `SELECT count(*) FROM notification_events n WHERE n.ask_event_id IS NOT NULL AND n.conversation_id = $1
		AND n.id = (SELECT max(id) FROM notification_events WHERE conversation_id = $1)`, "workflow-"+run); n != 1 {
		t.Fatalf("the new notice is not linked to the ask")
	}
}

// M1: while the run waits on model quota or the gateway, or is stalled, its open ask ahead is still
// on its page and Zach can still answer it; answering does not end those waits.
func TestAskAheadIsAnswerableInEveryLiveStatus(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	for _, tc := range []struct {
		status, after string
		secret        bool
	}{
		{workflow.WaitingQuota, workflow.WaitingQuota, true},
		{workflow.WaitingGateway, workflow.WaitingGateway, false},
		{workflow.Stalled, workflow.Running, true},
		{workflow.Stalled, workflow.Running, false},
	} {
		key, run := aheadRun(t, h, d)
		ask := map[string]any{"move": "ask", "forStep": "publish", "note": "Publishing needs a registry login.",
			"secrets": []map[string]string{{"name": "Registry token", "purpose": "Push the image"}}}
		if code, msg := moveAny(t, h, key, run, ask); code != http.StatusOK {
			t.Fatalf("%s: ask ahead = %d %s", tc.status, code, msg)
		}
		// These waits are set by paths that do not keep the note.
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = $2, note = '' WHERE id = $1`, run, tc.status); err != nil {
			t.Fatal(err)
		}
		page := call(t, h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String()
		if !strings.Contains(page, "registry login") || !strings.Contains(page, `id="store-secrets"`) || !strings.Contains(page, "ahead, for Publish the image") {
			t.Fatalf("%s: the run page does not show the open ask ahead", tc.status)
		}
		if tc.secret {
			ids := secretIDs(t, d, run)
			body, _ := json.Marshal(map[string]any{"secrets": []map[string]string{{"id": ids[0], "value": "registry-value-0123456789"}}})
			if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/secrets", string(body), sameOriginFetch); rec.Code != http.StatusNoContent {
				t.Fatalf("%s: store secret = %d %s", tc.status, rec.Code, rec.Body)
			}
		} else if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Use the org account."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("%s: reply = %d %s", tc.status, rec.Code, rec.Body)
		}
		if r := readRun(t, h, run); r["status"] != tc.after {
			t.Fatalf("%s: after the answer the run is %v, want %s", tc.status, r["status"], tc.after)
		}
		if text := lastSendMessage(t, d); !strings.Contains(text, "ask ahead for step 3") {
			t.Fatalf("%s: answer message = %s", tc.status, text)
		}
		// Answered, it is gone: a second answer is refused unless the run waits on something else.
		if tc.after == workflow.Running {
			if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Again"}`, sameOriginFetch); rec.Code != http.StatusConflict {
				t.Fatalf("%s: second reply = %d, want 409", tc.status, rec.Code)
			}
		}
	}
}

// M1: a model-availability ask that Intelligence resolves by itself when quota returns is not an
// answer to the ask ahead: the run resumes with the ask ahead still open and on show.
func TestAskAheadSurvivesAQuotaResume(t *testing.T) {
	t.Parallel()
	h, d, clock, e, b, wfID, token := setupModelQuotaFixture(t)
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, wfID, "Publish the image")
	succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-run"}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "forStep": "land", "note": "Landing needs a registry login."}); code != http.StatusOK {
		t.Fatalf("ask ahead = %d %s", code, msg)
	}
	// Then parked on a model-only ask, as TestParkedModelOnlyAskResumesAutomatically does.
	if _, err := d.Owner.Exec(t.Context(), `DELETE FROM workflow_model_waits WHERE run_id=$1`, run); err != nil {
		t.Fatal(err)
	}
	askNote := "No eligible model in " + token + ". May I launch the checker on claude/claude-opus-5-5 directly?"
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='waiting', note=$2, activity_waiting_on='Zach' WHERE id=$1`, run, askNote); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text)
		SELECT id,account_id,$2,'ask',step,$3 FROM workflow_runs WHERE id=$1`, run, clock.Now(), askNote); err != nil {
		t.Fatal(err)
	}
	if err := e.ReconcileModelWaits(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct=10, last_observed=now() WHERE provider='claude' AND account='one'`); err != nil {
		t.Fatal(err)
	}
	clock.Add(2 * time.Minute)
	if err := e.ReconcileModelWaits(t.Context()); err != nil {
		t.Fatal(err)
	}
	succeed(t, b, b.command(), `{}`)
	r := readRun(t, h, run)
	if r["status"] != workflow.Running || !strings.Contains(r["note"].(string), "registry login") {
		t.Fatalf("after the quota resume: %v; want running with the ask ahead's question", r)
	}
	if page := call(t, h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String(); !strings.Contains(page, "registry login") {
		t.Fatal("the run page lost the ask ahead after the quota resume")
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Use the org account."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
}
