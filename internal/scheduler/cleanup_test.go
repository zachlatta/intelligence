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
	id := f.str(`SELECT command_id::text FROM run_container_cleanups WHERE run_id = $1`, run)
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
	if got := f.str(`SELECT status FROM run_container_cleanups WHERE run_id = $1`, run); got != "pending" {
		t.Errorf("status = %q, want pending (retried)", got)
	}
	if got := f.str(`SELECT last_error FROM run_container_cleanups WHERE run_id = $1`, run); !utf8.ValidString(got) || len(got) != 999 {
		t.Errorf("last_error is %d bytes, want the 999 that end on a whole character", len(got))
	}
}
