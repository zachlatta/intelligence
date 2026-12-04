package grimm

import (
	"strings"
	"testing"
	"time"
)

// TestBatchRollupRidesWithEachLandedRun: when one run of a multi-run batch finishes, the manager's
// update carries one line on the whole batch (landed, failed, still running and the latest ETA),
// while the batch's routine steps still wake nobody.
func TestBatchRollupRidesWithEachLandedRun(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	runA := requestAndApproveRun(t, r, wf, sid, "Task A")
	runB := requestAndApproveRun(t, r, wf, sid, "Task B")
	runC := requestAndApproveRun(t, r, wf, sid, "Task C")
	for _, id := range []string{runA, runB, runC} {
		r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, id)
	}
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("starting the batch woke the manager: %q", wakes)
	}
	r.later(time.Minute)
	r.exec(`UPDATE workflow_runs SET activity_eta = $2, activity_eta_estimated = false, activity_waiting_on = '' WHERE id = $1`,
		runB, r.clock().Add(20*time.Minute+10*time.Second))
	r.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, runA)
	wakes := flushWakeups(t, r, sid)
	if len(wakes) != 1 {
		t.Fatalf("run A landing woke the manager %d times, want 1: %q", len(wakes), wakes)
	}
	if !strings.Contains(wakes[0], "1/3 landed; 2 running (~20m ETA)") {
		t.Fatalf("landing update has no batch rollup: %q", wakes[0])
	}
	if got := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'workflow_batch'`, sid); got != int64(1) {
		t.Fatalf("workflow_batch events = %v, want 1", got)
	}

	// A routine step in the batch is still folded: no rollup, no wakeup.
	r.later(time.Minute)
	r.exec(`UPDATE workflow_runs SET step = 2 WHERE id = $1`, runC)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("a routine step woke the manager: %q", wakes)
	}

	r.later(time.Minute)
	r.exec(`UPDATE workflow_runs SET status = 'failed', error = 'tests failed', finished_at = now() WHERE id = $1`, runC)
	wakes = flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "1/3 landed; 1 failed; 1 running") {
		t.Fatalf("run C failing: %q, want one update with 1/3 landed; 1 failed; 1 running", wakes)
	}

	r.later(time.Minute)
	r.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, runB)
	wakes = flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "2/3 landed; 1 failed") || strings.Contains(wakes[0], "running") {
		t.Fatalf("last run landing: %q, want 2/3 landed; 1 failed and nothing running", wakes)
	}
}

// TestASingleRunHasNoBatchRollup: one run on its own is not a batch.
func TestASingleRunHasNoBatchRollup(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	run := requestAndApproveRun(t, r, wf, sid, "Solo task")
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, run)
	flushWakeups(t, r, sid)
	r.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, run)
	wakes := flushWakeups(t, r, sid)
	if len(wakes) != 1 || strings.Contains(wakes[0], "landed") {
		t.Fatalf("a lone run's update = %q, want one without a batch rollup", wakes)
	}
}

// TestALinkedRunThatStopsMovingWakesTheManagerOnce: a run in one step, waiting on a dependency or
// queued for StallAfter wakes the manager once (so it can diagnose, move it or give a new ETA),
// and again only after the run moves and stops again.
func TestALinkedRunThatStopsMovingWakesTheManagerOnce(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	run := requestAndApproveRun(t, r, wf, sid, "Slow task")
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, run)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("start woke the manager: %q", wakes)
	}

	r.later(StallAfter - time.Minute)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("woke before StallAfter: %q", wakes)
	}
	r.later(2 * time.Minute)
	wakes := flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "step 2/4 (Do the work)") || !strings.Contains(wakes[0], "has not moved for 46m") {
		t.Fatalf("stalled step wakeups = %q, want one naming step 2/4 and 46m", wakes)
	}
	if !strings.Contains(wakes[0], "workflow peek") {
		t.Fatalf("stall wakeup gives no way to look: %q", wakes[0])
	}
	r.later(StallAfter * 2)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("a run still stuck woke the manager again: %q", wakes)
	}

	// It moves (folded), then waits on a dependency: one more wakeup after StallAfter.
	r.exec(`UPDATE workflow_runs SET status = 'waiting_dependency', step = 1 WHERE id = $1`, run)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("moving to waiting_dependency woke the manager: %q", wakes)
	}
	r.later(StallAfter + time.Minute)
	wakes = flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "waiting on a dependency") {
		t.Fatalf("dependency stall wakeups = %q, want one", wakes)
	}

	// A run waiting on the human is the human's: no stall wakeup beyond its ask.
	r.exec(`UPDATE workflow_runs SET status = 'waiting', note = 'Which colour?' WHERE id = $1`, run)
	flushWakeups(t, r, sid)
	r.later(StallAfter * 3)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("a run waiting on the human woke the manager as stalled: %q", wakes)
	}
	if got := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'workflow_no_movement'`, sid); got != int64(2) {
		t.Fatalf("workflow_no_movement events = %v, want 2", got)
	}
}

// TestAQueuedRunWakesAfterStallAfterAndThenEveryQueueRenotify: a run that has sat in the queue for
// StallAfter wakes the manager once, and that wakeup counts as the queue's last notice, so the
// long-wait re-notifications that follow keep their QueueRenotifyAfter spacing.
func TestAQueuedRunWakesAfterStallAfterAndThenEveryQueueRenotify(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	run := requestAndApproveRun(t, r, wf, sid, "Queued task")
	r.exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = '2 runs queued on host-1 ahead of it' WHERE id = $1`, run)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("approved straight into the queue woke the manager: %q", wakes)
	}
	r.later(StallAfter + time.Minute)
	wakes := flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "still **queued**") || !strings.Contains(wakes[0], "has not moved for 46m") {
		t.Fatalf("queued stall wakeups = %q, want one", wakes)
	}
	if !strings.Contains(wakes[0], "devbox") {
		t.Fatalf("queued stall wakeup does not suggest another host or a devbox: %q", wakes[0])
	}
	r.later(QueueRenotifyAfter - 2*time.Minute)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("re-notified before QueueRenotifyAfter from the stall wakeup: %q", wakes)
	}
	r.later(3 * time.Minute)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 1 {
		t.Fatalf("long-wait re-notification = %q, want one", wakes)
	}
}

// TestAQuietWorkerWakesItsManagerOncePerTurn: a worker whose turn has gone QuietWorkerAfter with no
// transcript entry or bus post wakes the manager once; activity keeps it quiet.
func TestAQuietWorkerWakesItsManagerOncePerTurn(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.freeze()
	id := r.ready()
	r.setAgent("mgr", "idle")
	r.started(id, "athena", "w1")
	r.started(id, "hermes", "w2")

	// hermes keeps writing; athena says nothing.
	r.later(QuietWorkerAfter + time.Minute)
	r.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'w2', 'e1', now())`)
	r.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, at, received_at, item)
		VALUES ('host-1', 'w2', 1, 1, $1, $1, '{"type":"assistant_message","text":"Still reading the logs"}')`, r.clock().Add(-30*time.Second))
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id)
	sends := r.sendsTo("mgr")
	if len(sends) != 1 || !strings.Contains(sends[0], "athena") || !strings.Contains(sends[0], "no new activity for 7m") {
		t.Fatalf("quiet worker wakeups = %q, want one about athena", sends)
	}
	if strings.Contains(sends[0], "hermes") {
		t.Fatalf("an active worker was reported quiet: %q", sends[0])
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message' AND status IN ('queued', 'sent')`)

	r.later(QuietWorkerAfter * 2)
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id)
	for _, s := range r.sendsTo("mgr") {
		if strings.Contains(s, "athena") {
			t.Fatalf("athena was reported quiet twice in one turn: %q", s)
		}
	}
	if n := r.events("worker_quiet"); n < 1 {
		t.Fatalf("worker_quiet events = %d, want at least 1", n)
	}
}

func TestManagerPromptDocumentsTheNudges(t *testing.T) {
	t.Parallel()
	sess := Session{ID: "11111111-1111-4111-8111-111111111111", Host: "host-1", Repo: "/w/desk", Branch: "grimm/11111111", MaxWorkers: 10}
	mp := managerPrompt(sess, []string{SeedDirective}, []string{"Check status"})
	for _, want := range []string{"has not moved for 45 minutes", "no new activity for 6 minutes", "3/5 landed; 2 running (~20m ETA)"} {
		if !strings.Contains(mp, want) {
			t.Errorf("managerPrompt does not say %q", want)
		}
	}
	if v := CurrentPromptVersion(); v < 10 {
		t.Errorf("CurrentPromptVersion() = %d, want >= 10 for the nudges (9 is fast pass-through)", v)
	}
	if StallAfter != 45*time.Minute || QuietWorkerAfter != 6*time.Minute {
		t.Errorf("StallAfter, QuietWorkerAfter = %v, %v; the prompt says 45 and 6 minutes", StallAfter, QuietWorkerAfter)
	}
}
