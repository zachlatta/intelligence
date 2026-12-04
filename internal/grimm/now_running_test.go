package grimm

import (
	"testing"
	"time"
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

// TestSessionConnectionSaysWhyAMessageWaits: grimm_session_connection, the chat's reconnect
// banner, names what keeps a message from Grimm and counts the human's queued messages.
func TestSessionConnectionSaysWhyAMessageWaits(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	sid := r.ready()
	r.setAgent("mgr", "idle")
	r.reconcile(sid)
	state := func() (string, int32) {
		t.Helper()
		var s string
		var n int32
		if err := r.d.Owner.QueryRow(t.Context(), `SELECT state, queued_messages FROM grimm_session_connection WHERE session_id = $1`, sid).Scan(&s, &n); err != nil {
			t.Fatal(err)
		}
		return s, n
	}
	if s, n := state(); s != "ok" || n != 0 {
		t.Fatalf("healthy session = %s, %d queued", s, n)
	}

	// The host loses its Paseo daemon; a message sent now waits in a queued command.
	r.exec(`UPDATE hosts SET connected = false WHERE name = 'host-1'`)
	if _, err := r.s.Post(t.Context(), r.acct, sid, "status?"); err != nil {
		t.Fatal(err)
	}
	r.reconcile(sid)
	if s, n := state(); s != "paseo_down" || n != 1 {
		t.Fatalf("Paseo down = %s, %d queued; want paseo_down, 1", s, n)
	}

	// The host's stream drops altogether.
	r.exec(`UPDATE hosts SET stream_id = NULL WHERE name = 'host-1'`)
	if s, _ := state(); s != "host_offline" {
		t.Fatalf("host gone = %s, want host_offline", s)
	}

	// Back, with the manager's agent being resumed.
	r.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = now(), connected = true WHERE name = 'host-1'`)
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)
	r.exec(`UPDATE grimm_managers SET resume_command_id = gen_random_uuid() WHERE session_id = $1`, sid)
	if s, n := state(); s != "reconnecting" || n != 0 {
		t.Fatalf("resuming = %s, %d queued; want reconnecting, 0", s, n)
	}

	// The manager failed to start and a message waits for the retry.
	r.exec(`UPDATE grimm_managers SET resume_command_id = NULL, status = 'failed', error = 'provider busy', ended_at = $2 WHERE session_id = $1`, sid, r.clock())
	r.later(time.Second)
	r.exec(`INSERT INTO grimm_messages (session_id, account_id, channel, kind, sender, body, created_at) VALUES ($1, $2, 'thread', 'human', 'zach', 'still there?', now())`, sid, r.acct)
	if s, n := state(); s != "retrying" || n != 1 {
		t.Fatalf("start retry = %s, %d queued; want retrying, 1", s, n)
	}
}
