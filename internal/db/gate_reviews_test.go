package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// gateReviewsMigration made V1 gates rest on recorded verdicts.
const gateReviewsMigration = "20261229T1648_v1_gate_reviews.sql"

// The safe start: a run under way as the rule goes live is not held to it, and neither is one an
// older server creates on the new schema. V2 reviews recorded before, or by that server, stay reviews
// of a commit.
func TestV1GateReviewsStartWithNewRuns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, gateReviewsMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	// What a server from before the rule writes.
	older := func(run string) {
		exec(`INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
			SELECT '` + run + `', account_id, id, 1, 'host-1', 'x', 'x', 'running', now(), now() FROM workflows`)
		exec(`INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id)
			SELECT account_id, id, 1, repeat('a', 40), 'review', 'review', 'pass', 'checker' FROM workflow_runs WHERE id = '` + run + `'`)
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'someone', 'x', 'nobody_in_particular')`)
	exec(`INSERT INTO hosts (name, last_seen) VALUES ('host-1', now())`)
	exec(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'w', 1, now(), now())`)
	exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) SELECT id, 1, 1, '{}', now() FROM workflows`)
	older("00000000-0000-4000-8000-000000000001")
	if err := db.MigrateFrom(ctx, d.Owner, db.MigrationDir()); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	older("00000000-0000-4000-8000-000000000002")
	var held, commits int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE gate_reviews), (SELECT count(*) FROM gate_attestations WHERE work = 'commit' AND report_name = '') FROM workflow_runs`).Scan(&held, &commits); err != nil {
		t.Fatal(err)
	}
	if held != 0 || commits != 2 {
		t.Errorf("%d runs are held to the rule, want 0; %d reviews are of a commit, want 2", held, commits)
	}
	// What let a run leave its gate is said one way or the other, never neither.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO gate_passes (account_id, run_id, step, passed_at) SELECT account_id, id, 1, now() FROM workflow_runs`); err == nil {
		t.Error("a gate pass with neither a verdict nor a reason is kept")
	}
}
