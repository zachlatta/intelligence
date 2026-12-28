package repolimit

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

func TestSettleShardsLockPerAccountAndRepo(t *testing.T) {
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
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at) VALUES ($1, 1, 1, '{"steps":[{"id":"land"}]}', $2), ($3, 2, 1, '{"steps":[{"id":"land"}]}', $2)`, wf1, now, wf2)

	addRun := func(account int64, wf, title, repo string) string {
		t.Helper()
		var id string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, repo, runtime, created_at, updated_at)
			VALUES ($1, $2, 1, 'host-1', $3, 'in', 'queued', $4, 'paseo', $5, $5) RETURNING id::text`, account, wf, title, repo, now).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	runAlpha := addRun(1, wf1, "alpha-run", "https://github.com/acme/alpha")
	runBeta := addRun(1, wf1, "beta-run", "https://github.com/acme/beta")
	runOtherAcct := addRun(2, wf2, "acct2-run", "https://github.com/acme/alpha")

	// Insert unreleased holds that all have room to be released now.
	exec(`INSERT INTO repository_limit_holds (account_id, run_id, repository, enforced, reason, open_runs, run_limit, held_at)
		VALUES (1, $1, 'acme/alpha', false, 'full', 4, 4, $4),
		       (1, $2, 'acme/beta', false, 'full', 4, 4, $4),
		       (2, $3, 'acme/alpha', false, 'full', 4, 4, $4)`, runAlpha, runBeta, runOtherAcct, now)

	// Hold the sharded advisory lock for (1, 'acme/alpha') AND the legacy global lock.
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('repository-limit-holds:1:acme/alpha', 0))`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('repository-limit-holds', 0))`); err != nil {
		t.Fatal(err)
	}

	if err := Settle(ctx, d.Owner, false, now); err != nil {
		t.Fatalf("Settle: %v", err)
	}

	released := func(runID string) bool {
		t.Helper()
		var ok bool
		if err := d.Owner.QueryRow(ctx, `SELECT released_at IS NOT NULL FROM repository_limit_holds WHERE run_id = $1`, runID).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}

	if released(runAlpha) {
		t.Fatal("account 1 acme/alpha was settled despite its shard lock being held")
	}
	if !released(runBeta) {
		t.Fatal("account 1 acme/beta was blocked by acme/alpha's shard lock or global lock")
	}
	if !released(runOtherAcct) {
		t.Fatal("account 2 acme/alpha was blocked by account 1's lock")
	}

	// Releasing the shard lock lets the next Settle release account 1's acme/alpha.
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := Settle(ctx, d.Owner, false, now); err != nil {
		t.Fatalf("Settle after unlock: %v", err)
	}
	if !released(runAlpha) {
		t.Fatal("account 1 acme/alpha was not settled after shard lock released")
	}
}
