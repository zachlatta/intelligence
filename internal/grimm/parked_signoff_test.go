package grimm

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// A V2 run parked for Zach's sign-off (parked_signoff) counts as waiting on Zach in a batch's
// rollup, not as running.
func TestBatchRollupCountsParkedSignoffAsWaiting(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	runs := []batchRun{
		{id: "a", status: "parked_signoff", created: now.Add(-time.Hour)},
		{id: "b", status: "running", created: now.Add(-time.Hour)},
	}
	if got := batchRollup(runs, nil, now); got != "0/2 landed; 1 running; 1 waiting on Zach" {
		t.Fatalf("rollup %q", got)
	}
}

// Grimm reads a parked_signoff run as a sign-off ask: the manager is woken with ask_kind=signoff,
// Needs you lists it, its status shows the ask, and the run status view gives its ask kind and its
// step as waiting.
func TestGrimmTreatsParkedSignoffAsASignoffAsk(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	ctx := t.Context()
	run := requestAndApproveRun(t, r, wf, sid, "Add a table")
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 3 WHERE id = $1`, run)
	flushWakeups(t, r, sid)

	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'parked_signoff', step = 3, note = 'Ready for sign-off?' WHERE id = $1`, run)
	texts := flushWakeups(t, r, sid)
	if len(texts) != 1 || !strings.Contains(texts[0], "ask_kind=signoff") || !strings.Contains(texts[0], "Ready for sign-off?") {
		t.Fatalf("parking for sign-off woke the manager with %q", texts)
	}
	if got := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'workflow_waiting'`, sid); got != int64(1) {
		t.Fatalf("grimm_events workflow_waiting = %v, want 1", got)
	}

	var askKind, stepState string
	if err := r.d.Owner.QueryRow(ctx, `SELECT ask_kind, steps->3->>'outcome' FROM grimm_workflow_run_status WHERE run_id = $1`, run).Scan(&askKind, &stepState); err != nil {
		t.Fatal(err)
	}
	if askKind != "signoff" || stepState != "waiting" {
		t.Fatalf("grimm_workflow_run_status ask_kind %q, step outcome %q", askKind, stepState)
	}

	if err := pgx.BeginFunc(ctx, r.d.Owner, func(tx pgx.Tx) error {
		needs, err := workflowNeedsYouText(ctx, tx, r.acct, sid)
		if err != nil {
			return err
		}
		if !strings.Contains(needs, "signoff") || !strings.Contains(needs, "Ready for sign-off?") {
			t.Errorf("Needs you lacks the parked run: %q", needs)
		}
		status, err := workflowStatusText(ctx, tx, sid, run)
		if err != nil {
			return err
		}
		if !strings.Contains(status, "AskKind:  signoff") || !strings.Contains(status, "Question: Ready for sign-off?") {
			t.Errorf("status lacks the ask: %q", status)
		}
		item, err := resolveAccountWorkflowItem(ctx, tx, r.acct, run)
		if err != nil {
			return err
		}
		if item.askKind != "signoff" {
			t.Errorf("resolved item ask kind %q", item.askKind)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !askingZach("parked_signoff") || !askingZach("waiting") || askingZach("running") {
		t.Fatal("askingZach")
	}
}
