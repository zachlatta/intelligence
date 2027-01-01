package scheduler

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// A long host error cut inside a multi-byte character is still recorded: Postgres refuses invalid
// UTF-8, which would leave the cleanup queued for good.
func TestCleanupErrorCutInsideACharacterIsRecorded(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("h1", hostSpec{})
	run := f.run("container", "h1", "lost", time.Minute)
	f.finish(run)
	container, err := runner.ContainerName(run, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO run_credentials (account_id, run_id, host, container_id, generation, token_hash, created_at, hard_expires_at)
		VALUES (1, $1, 'h1', $2, 0, sha256('token'), $3::timestamptz, $3::timestamptz + interval '1 hour')`, run, container, f.now)
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
		return ArmAbandonedCleanupTx(ctx, tx, 1, run, "h1", CleanupReasonTerminalLoss, f.now)
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.ReconcileCleanups(ctx); err != nil {
		t.Fatal(err)
	}
	id := f.str(`SELECT cleanup_command_id::text FROM containers WHERE run_id = $1`, run)
	reg := fleet.New(f.d.Owner)
	f.exec(`UPDATE commands SET status = 'sent' WHERE id = $1`, id)
	if err := reg.UpdateCommand(ctx, "h1", hostclient.CommandUpdate{
		ID: id, Status: hostclient.CommandFailed, Error: "x" + strings.Repeat("é", 600),
	}, f.now); err != nil {
		t.Fatal(err)
	}
	if err := f.s.ReconcileCleanups(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := f.str(`SELECT cleanup_status FROM containers WHERE run_id = $1`, run); got != "pending" {
		t.Errorf("status = %q, want pending (retried)", got)
	}
	if got := f.str(`SELECT cleanup ->> 'error' FROM containers WHERE run_id = $1`, run); !utf8.ValidString(got) || len(got) != 999 {
		t.Errorf("the error is %d bytes, want the 999 that end on a whole character", len(got))
	}
}

// A cleanup that succeeds removes the container, and keeps what each of its tries said of the work on the host. The
// container a live run has is left as its host reported it until the next one reports: the run only waits there.
func TestACleanupEndsItsContainer(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("h1", hostSpec{})
	f.host("h2", hostSpec{})
	run := f.run("container", "h2", "moved", time.Minute)
	name := func(gen int) string {
		t.Helper()
		s, err := runner.ContainerName(run, gen)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	f.exec(`INSERT INTO containers (kind, current, status, run_id, account_id, host, container_id) VALUES ('run', true, 'ready', $1, 1, 'h1', $2)`, run, name(0))
	f.exec(`INSERT INTO run_credentials (account_id, run_id, host, container_id, generation, token_hash, created_at, hard_expires_at, revoked_at, revoke_reason)
		SELECT 1, $1, 'h1', c, g, sha256(c::bytea), $4::timestamptz, $4::timestamptz + interval '1 hour', $4, 'host_lost' FROM (VALUES ($2::text, 0), ($3, 1)) v(c, g)`, run, name(0), name(1), f.now)
	for range 2 { // a second changes nothing
		if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
			return ArmAbandonedCleanupTx(ctx, tx, 1, run, "h1", CleanupReasonMoved, f.now)
		}); err != nil {
			t.Fatal(err)
		}
	}
	reg := fleet.New(f.d.Owner)
	answer := func(u hostclient.CommandUpdate) {
		t.Helper()
		if err := f.s.ReconcileCleanups(ctx); err != nil { // one at a time on a host
			t.Fatal(err)
		}
		u.ID = f.str(`SELECT string_agg(cleanup_command_id::text, ',') FROM containers WHERE cleanup_status = 'queued'`)
		f.exec(`UPDATE commands SET status = 'sent' WHERE id = $1`, u.ID)
		if err := reg.UpdateCommand(ctx, "h1", u, f.now); err != nil {
			t.Fatal(err)
		}
		if err := f.s.ReconcileCleanups(ctx); err != nil {
			t.Fatal(err)
		}
	}
	state := func(want string) {
		t.Helper()
		if got := f.str(`SELECT string_agg(concat_ws(' ', generation, status, current, removed_at IS NOT NULL, cleanup_status, cleanup ->> 'attempts', cleanup ->> 'error',
			cleanup -> 'recovery' ->> 'dir', cleanup -> 'recovery' ->> 'detail', cleanup ->> 'transcripts'), '; ' ORDER BY generation) FROM containers`); got != want {
			t.Errorf("containers: %s, want %s", got, want)
		}
	}
	state(`0 ready t f pending 0; 1 creating f f pending 0`)
	answer(hostclient.CommandUpdate{Status: hostclient.CommandFailed, Error: "busy",
		Result: []byte(`{"runContainer": {"remove": {"failureKind": "transient", "recoveryKept": true, "recoveryDir": "recovered/1", "recoveryDetail": "two files", "transcripts": [{}]}}}`)})
	state(`0 ready t f pending 1 busy recovered/1 two files 1; 1 creating f f queued 1`)
	f.now = f.now.Add(time.Minute)
	f.exec(`UPDATE hosts SET last_seen = $1`, f.now)
	answer(hostclient.CommandUpdate{Status: hostclient.CommandSucceeded})
	state(`0 ready t f queued 2 busy recovered/1 two files 1; 1 removed f t succeeded 1`)
	answer(hostclient.CommandUpdate{Status: hostclient.CommandSucceeded})
	state(`0 ready t f succeeded 2 recovered/1 two files 1; 1 removed f t succeeded 1`)
	if n := f.num(`SELECT count(*) FROM run_container_events`); n != 0 {
		t.Errorf("%d events of a container the run does not have", n)
	}
}

// A cleanup takes its run before its container, as a move that arms one does. It is not sent while another has the run,
// and its result waits for the run with no container taken.
func TestACleanupLocksTheRunFirst(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("h1", hostSpec{})
	run := f.run("container", "h1", "lost", time.Minute)
	f.finish(run)
	container, err := runner.ContainerName(run, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO containers (kind, current, status, run_id, account_id, host, container_id) VALUES ('run', true, 'ready', $1, 1, 'h1', $2)`, run, container)
	// held runs do while another transaction has the run, which takes its container after that.
	held := func(do func()) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM workflow_runs WHERE id = $1 FOR UPDATE`, run); err != nil {
				return err
			}
			if err := ArmAbandonedCleanupTx(ctx, tx, 1, run, "h1", CleanupReasonTerminalLoss, f.now); err != nil {
				return err
			}
			do()
			_, err := tx.Exec(ctx, `SELECT 1 FROM containers FOR UPDATE NOWAIT`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	held(func() {})
	held(func() {
		if err := f.s.ReconcileCleanups(ctx); err != nil {
			t.Error(err)
		}
	})
	if got := f.str(`SELECT cleanup_status FROM containers`); got != "pending" {
		t.Fatalf("the cleanup of a run that another has is %s", got)
	}
	if err := f.s.ReconcileCleanups(ctx); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE commands SET status = 'succeeded', finished_at = $1`, f.now)
	done := make(chan error, 1)
	held(func() {
		go func() { done <- f.s.ReconcileCleanups(ctx) }()
		for f.num(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
	})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := f.str(`SELECT status || ' ' || cleanup_status FROM containers`); got != "removed succeeded" {
		t.Errorf("the container is %s", got)
	}
}
