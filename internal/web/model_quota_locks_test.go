package web

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// quotaWaiter is a run waiting for model quota that has just returned: the next pass should resume it.
func quotaWaiter(t *testing.T) (*testServer, dbtest.DB, *workflow.Engine, string) {
	t.Helper()
	h, d, _, e, b, wfID, _ := setupModelQuotaFixture(t)
	run := startRun(t, h, wfID, "Fix the widget")
	succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct=0, last_observed=now() WHERE provider='claude' AND account='one'`); err != nil {
		t.Fatal(err)
	}
	return h, d, e, run
}

// holdRun opens a transaction holding run's row FOR lock, as another instance's report or move
// does, until the returned function ends it.
func holdRun(t *testing.T, p *pgxpool.Pool, run, lock string) func() {
	t.Helper()
	tx, err := p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	release := func() {
		if err := tx.Rollback(context.WithoutCancel(t.Context())); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Error(err)
		}
	}
	t.Cleanup(release)
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM workflow_runs WHERE id = $1 FOR `+lock, run); err != nil {
		t.Fatal(err)
	}
	return release
}

// waitForLockWaiters returns once n backends of p's database wait on a lock.
func waitForLockWaiters(t *testing.T, p *pgxpool.Pool, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := p.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d backends wait on a lock, want %d", waiting, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func resumeMessages(t *testing.T, d dbtest.DB, run string) (messages, events int) {
	t.Helper()
	if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM commands WHERE kind = 'send_message'),
		(SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'resume')`, run).Scan(&messages, &events); err != nil {
		t.Fatal(err)
	}
	return messages, events
}

// A run whose row another transaction holds FOR SHARE when the watcher reaches it (as reports of an
// instance that still takes that lock do) resumes in the same pass, once the holder lets go.
func TestModelQuotaResumesARunLockedDuringThePass(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"running", "waiting"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			_, d, e, run := quotaWaiter(t)
			if status == "waiting" { // parked on a model-only ask
				if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='waiting', note='No eligible model. May I use an explicit model?', activity_waiting_on='Zach' WHERE id=$1`, run); err != nil {
					t.Fatal(err)
				}
			}
			release := holdRun(t, d.Owner, run, "SHARE")
			done := make(chan error, 1)
			go func() { done <- e.ReconcileModelWaits(t.Context()) }()
			time.Sleep(300 * time.Millisecond)
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if messages, events := resumeMessages(t, d, run); messages != 1 || events != 1 {
				t.Fatalf("the pass sent %d resume messages (%d resume events), want 1: it skipped the locked run", messages, events)
			}
		})
	}
}

// startReport starts a report from host-1 (with the waiting run's agent) and returns once it is
// stopped near its end, with every lock it takes. The returned function lets it finish.
func startReport(t *testing.T, d dbtest.DB) (finish func()) {
	t.Helper()
	var stream string
	if err := d.Owner.QueryRow(t.Context(), `SELECT stream_id::text FROM hosts WHERE name = 'host-1'`).Scan(&stream); err != nil {
		t.Fatal(err)
	}
	// A report's last statements delete stale diffs: this lock stops it there.
	blocker, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { blocker.Rollback(context.WithoutCancel(t.Context())) }) //nolint:errcheck
	if _, err := blocker.Exec(t.Context(), `LOCK TABLE workspace_diffs IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	rep := wfReport()
	rep.Paseo.Workspaces = append(append([]hostclient.Workspace{}, rep.Paseo.Workspaces...), hostclient.Workspace{ID: "w-1", Name: "widget", Directory: "/w/w-1"})
	rep.Paseo.Agents = append(append([]hostclient.Agent{}, rep.Paseo.Agents...), hostclient.Agent{ID: "orch-1", WorkspaceID: "w-1", Status: "idle"})
	reported := make(chan error, 1)
	go func() { reported <- fleet.New(d.Owner).RecordStream(t.Context(), rep, time.Now(), stream) }()
	waitForLockWaiters(t, d.Owner, 1)
	return func() {
		t.Helper()
		if err := blocker.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-reported; err != nil {
			t.Fatal(err)
		}
	}
}

// A host's report in progress does not hold up the watcher at all: it resumes the host's runs while
// the report's transaction is still open.
func TestModelQuotaResumesARunDuringItsHostsReport(t *testing.T) {
	t.Parallel()
	_, d, e, run := quotaWaiter(t)
	finish := startReport(t, d)
	pass, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := e.ReconcileModelWaits(pass); err != nil {
		t.Fatalf("the watcher waited for the report: %v", err)
	}
	if messages, events := resumeMessages(t, d, run); messages != 1 || events != 1 {
		t.Fatalf("the pass sent %d resume messages (%d resume events) during the report, want 1", messages, events)
	}
	finish()
	var captured int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_agents WHERE run_id = $1 AND agent_id = 'orch-1'`, run).Scan(&captured); err != nil {
		t.Fatal(err)
	}
	if captured != 1 {
		t.Fatalf("the report captured %d orchestrators of the run, want 1", captured)
	}
}

// Nor does it hold up the other watchdogs that pass over a locked run.
func TestWatchdogsReachARunDuringItsHostsReport(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		setup string
		sweep func(*workflow.Engine, context.Context) error
		done  string
	}{
		"stalls": {`UPDATE workflow_runs SET stall_checked_at = NULL WHERE id = $1`,
			(*workflow.Engine).ReconcileStalls, `stall_checked_at IS NOT NULL`},
		"bot waits": {`UPDATE workflow_runs SET status = 'waiting', note = 'By size?', owner_bot_slug = 'helper', activity_waiting_on = 'nobody' WHERE id = $1`,
			(*workflow.Engine).ReconcileBotWaitFallbacks, `activity_waiting_on <> 'nobody'`},
		"agent asks": {`WITH token AS (INSERT INTO agent_approval_tokens (account_id, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at)
				SELECT account_id, host, 'all', '{input}', 60, 'made-up', now() FROM workflow_runs WHERE id = $1 RETURNING id)
			UPDATE workflow_runs SET status = 'waiting', note = 'By size?', agent_token_id = (SELECT id FROM token) WHERE id = $1`,
			(*workflow.Engine).SendAgentAskAlerts, `ask_alerted_at IS NOT NULL`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, d, e, run := quotaWaiter(t)
			if _, err := d.Owner.Exec(t.Context(), tc.setup, run); err != nil {
				t.Fatal(err)
			}
			finish := startReport(t, d)
			pass, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if err := tc.sweep(e, pass); err != nil {
				t.Fatal(err)
			}
			var done bool
			if err := d.Owner.QueryRow(t.Context(), `SELECT `+tc.done+` FROM workflow_runs WHERE id = $1`, run).Scan(&done); err != nil {
				t.Fatal(err)
			}
			if !done {
				t.Error("the pass skipped the run")
			}
			finish()
		})
	}
}

// A run that stays locked past the pass's wait is reported (the watcher logs it), holds up no other
// run, and resumes on a later pass.
func TestModelQuotaReportsARunItCouldNotLock(t *testing.T) {
	t.Parallel()
	h, d, _, e, b, wfID, _ := setupModelQuotaFixture(t)
	var runs []string
	for _, n := range []string{"1", "2"} {
		runs = append(runs, startRun(t, h, wfID, "Task "+n))
		succeed(t, b, b.command(), `{"workspaceId":"w-`+n+`","agentId":"orch-`+n+`"}`)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct=0, last_observed=now() WHERE provider='claude' AND account='one'`); err != nil {
		t.Fatal(err)
	}
	e.SweepLockWait = 50 * time.Millisecond
	release := holdRun(t, d.Owner, runs[0], "UPDATE")
	if err := e.ReconcileModelWaits(t.Context()); err == nil || !strings.Contains(err.Error(), runs[0]) || strings.Contains(err.Error(), runs[1]) {
		t.Errorf("the pass that skipped run %s returned %v", runs[0], err)
	}
	if _, events := resumeMessages(t, d, runs[0]); events != 0 {
		t.Error("the locked run was resumed")
	}
	if _, events := resumeMessages(t, d, runs[1]); events != 1 {
		t.Error("the locked run held up the other")
	}
	release()
	if err := e.ReconcileModelWaits(t.Context()); err != nil {
		t.Fatal(err)
	}
	if messages, events := resumeMessages(t, d, runs[0]); messages != 2 || events != 1 {
		t.Errorf("after the lock: %d resume messages in all (%d resume events of the run), want 2 and 1", messages, events)
	}
}

// Two servers' watchers that both wait for the same locked run resume it once.
func TestTwoModelQuotaWatchersSendOneResume(t *testing.T) {
	t.Parallel()
	_, d, e, run := quotaWaiter(t)
	other := workflow.NewEngine(d.Owner, e.Now)
	release := holdRun(t, d.Owner, run, "SHARE")
	done := make(chan error, 2)
	for _, w := range []*workflow.Engine{e, other} {
		go func() { done <- w.ReconcileModelWaits(t.Context()) }()
	}
	waitForLockWaiters(t, d.Owner, 2)
	release()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if messages, events := resumeMessages(t, d, run); messages != 1 || events != 1 {
		t.Fatalf("two watchers sent %d resume messages (%d resume events), want 1", messages, events)
	}
}
