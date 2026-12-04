package grimm

import (
	"testing"
)

// TestNowRunningListsWorkingWorkersAndUnfinishedRuns: grimm_now_running, the chat header's bar,
// has a row per working worker and per unfinished linked run, with the run's step, ETA and why it
// waits, and drops finished runs and idle workers.
func TestNowRunningListsWorkingWorkersAndUnfinishedRuns(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	ctx := t.Context()
	r.started(sid, "athena", "w1")
	r.started(sid, "hermes", "w2")
	r.setAgent("w2", "idle")
	r.reconcile(sid)

	running := requestAndApproveRun(t, r, wf, sid, "Build the export page")
	queued := requestAndApproveRun(t, r, wf, sid, "Write the docs")
	waitingDep := requestAndApproveRun(t, r, wf, sid, "Deploy after the build")
	done := requestAndApproveRun(t, r, wf, sid, "Already finished")
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1, task_summary = 'Export page',
		activity_eta = now() + interval '30 minutes', activity_eta_estimated = true, activity_waiting_on = '' WHERE id = $1`, running)
	r.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) VALUES ($1, $2, now() - interval '5 minutes', 'next', 0, 1)`, running, r.acct)
	r.exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = '2 runs queued on host-1 ahead of it' WHERE id = $1`, queued)
	r.exec(`UPDATE workflow_runs SET status = 'waiting_dependency', title = 'Deploy' WHERE id = $1`, waitingDep)
	r.exec(`INSERT INTO workflow_run_dependencies (account_id, run_id, depends_on_run_id) VALUES ($1, $2, $3)`, r.acct, waitingDep, running)
	r.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, done)

	rows, err := r.d.Owner.Query(ctx, `SELECT kind, item_key, title, status, coalesce(step, 0), coalesce(step_count, 0), step_title,
		step_since IS NOT NULL, eta IS NOT NULL, eta_estimated, wait_kind, wait_reason
		FROM grimm_now_running WHERE session_id = $1 ORDER BY kind DESC, since, item_key`, sid)
	if err != nil {
		t.Fatal(err)
	}
	type nr struct {
		kind, key, title, status  string
		step, steps               int
		stepTitle                 string
		stepSince, eta, estimated bool
		waitKind, waitReason      string
	}
	got := map[string]nr{}
	for rows.Next() {
		var x nr
		if err := rows.Scan(&x.kind, &x.key, &x.title, &x.status, &x.step, &x.steps, &x.stepTitle, &x.stepSince, &x.eta, &x.estimated, &x.waitKind, &x.waitReason); err != nil {
			t.Fatal(err)
		}
		got[x.key] = x
	}
	rows.Close()
	if len(got) != 4 {
		t.Fatalf("now running = %+v, want athena and three runs", got)
	}
	if w := got["athena"]; w.kind != "worker" || w.status != "running" {
		t.Errorf("athena = %+v", w)
	}
	if _, ok := got["hermes"]; ok {
		t.Error("an idle worker is listed as running")
	}
	if _, ok := got[done]; ok {
		t.Error("a finished run is listed as running")
	}
	if x := got[running]; x.title != "Export page" || x.step != 2 || x.steps != 4 || x.stepTitle != "Do the work" || !x.stepSince || !x.eta || !x.estimated || x.waitKind != "" {
		t.Errorf("running run = %+v", x)
	}
	if x := got[queued]; x.waitKind != "queued" || x.waitReason != "2 runs queued on host-1 ahead of it" {
		t.Errorf("queued run = %+v", x)
	}
	if x := got[waitingDep]; x.waitKind != "waiting_dependency" || x.waitReason != "waiting on Export page (running)" {
		t.Errorf("waiting run = %+v", x)
	}

	// An ETA during an external wait is hidden, as workflow_run_activity hides it.
	r.exec(`UPDATE workflow_runs SET activity_waiting_on = 'reviewer' WHERE id = $1`, running)
	if eta := r.one(`SELECT eta IS NULL FROM grimm_now_running WHERE item_key = $1`, running); eta != true {
		t.Error("an ETA shows through an external wait")
	}
}

// TestSessionConnectionSaysWhyAMessageWaits drives the real paths: the human posts with Post, the
// manager's start and a delivery fail on the host, and grimm_session_connection (the chat's
// reconnect banner) must say Grimm is restarting or resending, and count the message as queued,
// through the backoff, the retried start, Paseo dropping and the resend.
func TestSessionConnectionSaysWhyAMessageWaits(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.freeze()
	ctx := t.Context()
	var id string
	state := func(want string, wantQueued int32) {
		t.Helper()
		var s string
		var n int32
		if err := r.d.Owner.QueryRow(ctx, `SELECT state, queued_messages FROM grimm_session_connection WHERE session_id = $1`, id).Scan(&s, &n); err != nil {
			t.Fatal(err)
		}
		if s != want || n != wantQueued {
			t.Fatalf("connection = %s with %d queued; want %s with %d", s, n, want, wantQueued)
		}
	}
	post := func(text string) {
		t.Helper()
		if _, err := r.s.Post(ctx, r.acct, id, text); err != nil {
			t.Fatal(err)
		}
	}
	fail := func(c cmd, why string) {
		t.Helper()
		r.exec(`UPDATE commands SET status = 'failed', error = $2, finished_at = now() WHERE id = $1`, c.ID, why)
	}

	sid, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	id = sid
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-1"}`)
	r.reconcile(id) // the manager pre-starts
	prestart := r.take("create_agent")
	state("ok", 0)

	// The human writes while the first start is in flight: an ordinary start, nothing to report.
	post("Build the CSV tool")
	state("ok", 1)

	// The start fails on the host. The message waits out the backoff before the next start.
	fail(prestart, "provider busy")
	r.reconcile(id)
	if got := r.one(`SELECT status FROM grimm_managers WHERE session_id = $1 ORDER BY epoch DESC LIMIT 1`, id); got != "failed" {
		t.Fatalf("manager after a failed start = %v", got)
	}
	if n := len(r.commands()); n != 0 {
		t.Fatalf("started again inside the backoff: %+v", r.commands())
	}
	state("restarting", 1)

	// A second message starts the manager again at once (Post skips the backoff); while that start
	// is in flight, both messages wait in it.
	post("Are you there?")
	retry := r.take("create_agent")
	if got := r.one(`SELECT status FROM grimm_managers WHERE session_id = $1 ORDER BY epoch DESC LIMIT 1`, id); got != "starting" {
		t.Fatalf("manager after the second message = %v", got)
	}
	state("restarting", 2)

	// It starts: nothing waits any more.
	r.succeed(retry, `{"agentId":"mgr"}`)
	r.reconcile(id)
	r.setAgent("mgr", "idle")
	r.reconcile(id)
	state("ok", 0)

	// A message goes out as send_message; Paseo drops and the send fails. The supervisor holds the
	// retry until Paseo is back, and the message is still the human's queued one.
	post("Status?")
	send := r.take("send_message")
	state("ok", 1)
	r.exec(`UPDATE hosts SET connected = false WHERE name = 'host-1'`)
	fail(send, "Paseo is not connected")
	r.reconcile(id)
	if n := len(r.commands()); n != 0 {
		t.Fatalf("resent while Paseo is down: %+v", r.commands())
	}
	state("paseo_down", 1)

	// Paseo is back: the failed send waits for the supervisor, then goes again.
	r.exec(`UPDATE hosts SET connected = true WHERE name = 'host-1'`)
	state("retrying", 1)
	r.reconcile(id)
	resend := r.take("send_message")
	if resend.Args["text"] != "Status?" {
		t.Fatalf("resent %+v", resend.Args)
	}
	state("retrying", 1)
	r.succeed(resend, `{}`)
	state("ok", 0)

	// A message given up on is not queued: the thread already says it did not reach Grimm.
	post("One more")
	last := r.take("send_message")
	r.exec(`UPDATE grimm_messages SET data = data || '{"delivery_attempts": 3}' WHERE body = 'One more'`)
	fail(last, "agent busy")
	r.reconcile(id)
	state("ok", 0)
	if got := r.one(`SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'notice' AND body LIKE 'That message did not reach Grimm%'`, id); got != int64(1) {
		t.Fatalf("give-up notices = %v, want 1", got)
	}
	if maxHumanDeliveryRetries != 3 {
		t.Fatalf("maxHumanDeliveryRetries = %d; grimm_session_connection counts a failed send as queued below 3 attempts", maxHumanDeliveryRetries)
	}
}
