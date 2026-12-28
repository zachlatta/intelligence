package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestTellAskersShardsLockPerAccount(t *testing.T) {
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
	var p2 string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_proposals (account_id, operation, status, summary, proposer, proposed_by, created_at, expires_at, decided_at, decided_by)
		VALUES (2, 'run', 'rejected', 'acct 2 proposal', 'host:h2', 'agent-2', $1::timestamptz, $1::timestamptz + interval '7 days', $1::timestamptz, 'account:bo') RETURNING id::text`, now).Scan(&p2); err != nil {
		t.Fatal(err)
	}

	// Hold the legacy global 'tell-askers' lock AND account 1's sharded lock.
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tell-askers', 0))`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tell-askers:' || $1::bigint, 0))`, int64(1)); err != nil {
		t.Fatal(err)
	}

	e := NewEngine(d.Owner, func() time.Time { return now })

	// Account 2's proposal MUST complete without blocking on the global or account 1 lock.
	shortCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := e.TellAskers(shortCtx); err != nil {
		t.Fatalf("TellAskers for account 2 blocked by global or account 1 lock: %v", err)
	}
	var told bool
	if err := d.Owner.QueryRow(ctx, `SELECT asker_told_at IS NOT NULL FROM workflow_proposals WHERE id = $1`, p2).Scan(&told); err != nil || !told {
		t.Fatalf("account 2 proposal was not marked told (%v, %v)", told, err)
	}

	// Account 1's proposal MUST serialize behind account 1's shard lock.
	var p1 string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_proposals (account_id, operation, status, summary, proposer, proposed_by, created_at, expires_at, decided_at, decided_by)
		VALUES (1, 'run', 'rejected', 'acct 1 proposal', 'host:h1', 'agent-1', $1::timestamptz, $1::timestamptz + interval '7 days', $1::timestamptz, 'account:ann') RETURNING id::text`, now).Scan(&p1); err != nil {
		t.Fatal(err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer waitCancel()
	if err := e.TellAskers(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected account 1 TellAskers to wait on its shard lock, got: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.TellAskers(ctx); err != nil {
		t.Fatalf("TellAskers after unlock: %v", err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT asker_told_at IS NOT NULL FROM workflow_proposals WHERE id = $1`, p1).Scan(&told); err != nil || !told {
		t.Fatalf("account 1 proposal was not marked told after unlock (%v, %v)", told, err)
	}
}
