package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
)

func TestReconcileLandingPlacesShardsLockPerAccountAndRepo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Second)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1'), (2, 'bo', 'x', 'role_2')`)
	var wf1, wf2 string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'W1', 1, $1, $1) RETURNING id::text`, now).Scan(&wf1); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (2, 'W2', 1, $1, $1) RETURNING id::text`, now).Scan(&wf2); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		VALUES ($1, 1, 1, '{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}', $2),
		       ($3, 2, 1, '{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}', $2)`, wf1, now, wf2)

	addLandRun := func(account int64, wf, repo string) string {
		t.Helper()
		var runID string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, step, repo, runtime, activity_updated_at, created_at, updated_at)
			VALUES ($1, $2, 1, 'host-1', 'run', 'in', 'running', 1, $3, 'paseo', $4, $4, $4) RETURNING id::text`, account, wf, repo, now).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		exec(`WITH e AS (INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) VALUES ($1, $2, $3, 'signoff_approved', 0, 0) RETURNING id)
			INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, approved_event_id) SELECT $2, $1, 0, $3, $3, id FROM e`, runID, account, now)
		exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) VALUES ($1, $2, $3, 'next', 0, 1)`, runID, account, now)
		return runID
	}

	e := NewEngine(d.Owner, func() time.Time { return now })

	// 1. Holding the legacy global 'landing_places' lock MUST NOT block ReconcileLandingPlaces.
	runB := addLandRun(1, wf1, "/w/repo-b")
	runAcct2 := addLandRun(2, wf2, "/w/repo-a")

	txGlobal, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txGlobal.Rollback(context.Background()) }()
	if _, err := txGlobal.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('landing_places', 0))`); err != nil {
		t.Fatal(err)
	}
	// Also hold account 1 /w/repo-a's sharded lock — must not block /w/repo-b or account 2.
	repoAKey, _ := repoIdentity("/w/repo-a", "host-1", "")
	if _, err := txGlobal.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('landing_places:' || $1::bigint || ':' || $2::text, 0))`, int64(1), repoAKey); err != nil {
		t.Fatal(err)
	}

	shortCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := e.ReconcileLandingPlaces(shortCtx); err != nil {
		t.Fatalf("ReconcileLandingPlaces blocked by global or unrelated shard lock: %v", err)
	}
	var held int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM landing_places WHERE released_at IS NULL AND run_id IN ($1, $2)`, runB, runAcct2).Scan(&held); err != nil || held != 2 {
		t.Fatalf("expected 2 landing places held, got %d (%v)", held, err)
	}

	// 2. Adding a run for (1, /w/repo-a) MUST serialize behind (1, /w/repo-a)'s shard lock.
	runA := addLandRun(1, wf1, "/w/repo-a")
	waitCtx, waitCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer waitCancel()
	if err := e.ReconcileLandingPlaces(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected (1, repo-a) to wait on its shard lock, got: %v", err)
	}
	if err := txGlobal.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.ReconcileLandingPlaces(ctx); err != nil {
		t.Fatalf("ReconcileLandingPlaces after unlock: %v", err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM landing_places WHERE released_at IS NULL AND run_id = $1`, runA).Scan(&held); err != nil || held != 1 {
		t.Fatalf("expected repo-a landing place held after unlock, got %d (%v)", held, err)
	}
}

func TestRunLandingPlacesWakesOnFleetChanges(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Second)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1')`)
	var wf string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'W1', 1, $1, $1) RETURNING id::text`, now).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		VALUES ($1, 1, 1, '{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}', $2)`, wf, now)

	ch := fleet.NewChanges(d.Owner)
	go ch.Run(ctx)
	ch.Ready(ctx)

	e := NewEngine(d.Owner, func() time.Time { return now })
	e.Changes = ch
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.RunLandingPlaces(ctx)
	}()
	defer func() { cancel(); <-done }()

	// Wait briefly so RunLandingPlaces is subscribed, then insert a ready run and emit a fleet event.
	time.Sleep(50 * time.Millisecond)
	var runID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, step, repo, runtime, activity_updated_at, created_at, updated_at)
		VALUES (1, $1, 1, 'host-1', 'run', 'in', 'running', 1, '/w/repo-wake', 'paseo', $2, $2, $2) RETURNING id::text`, wf, now).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	exec(`WITH e AS (INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) VALUES ($1, 1, $2, 'signoff_approved', 0, 0) RETURNING id)
		INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, approved_event_id) SELECT 1, $1, 0, $2, $2, id FROM e`, runID, now)
	exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step) VALUES ($1, 1, $2, 'next', 0, 1)`, runID, now)
	exec(fleet.NotifySQL, fleet.WorkflowRunTopic(runID))

	deadline := time.Now().Add(2 * time.Second)
	for {
		var held int
		if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM landing_places WHERE released_at IS NULL AND run_id = $1`, runID).Scan(&held); err == nil && held == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("RunLandingPlaces did not wake promptly on fleet.Changes notification")
		}
		time.Sleep(25 * time.Millisecond)
	}
}
