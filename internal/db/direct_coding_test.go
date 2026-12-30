package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestDirectCodingWorkflowSchemaContractAndRLS(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.New(t)
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("CheckContract: %v", err)
	}

	_, ann, bob := twoAccounts(t, d)
	var acc1 int64
	if err := d.Owner.QueryRow(ctx, `SELECT id FROM accounts WHERE username = 'ann'`).Scan(&acc1); err != nil {
		t.Fatal(err)
	}
	var wfID, runID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Direct', 1, now(), now()) RETURNING id::text`, acc1).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{}'::jsonb, now())`, wfID, acc1); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at)
		VALUES ($1, $2, 1, 'ann-host', 'T', 'input', 'running', 'container', now(), now()) RETURNING id::text`, acc1, wfID).Scan(&runID); err != nil {
		t.Fatal(err)
	}

	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_direct_runs (run_id, account_id, phase) VALUES ($1, $2, 'building')`, runID, acc1); err != nil {
		t.Fatalf("insert workflow_direct_runs: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_direct_transitions (run_id, account_id, from_phase, to_phase, reason)
		VALUES ($1, $2, 'pending', 'building', 'started')`, runID, acc1); err != nil {
		t.Fatalf("insert workflow_direct_transitions: %v", err)
	}

	// Hard cap check constraints reject >3 check retries or >2 review sendbacks.
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_direct_runs SET max_check_retries = 4 WHERE run_id = $1`, runID); err == nil {
		t.Error("expected CHECK constraint error for max_check_retries = 4")
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_direct_runs SET max_review_sendbacks = 3 WHERE run_id = $1`, runID); err == nil {
		t.Error("expected CHECK constraint error for max_review_sendbacks = 3")
	}

	// Account 1 (ann) reads its rows via its read-only login role; account 2 (bob) sees zero rows.
	for _, tbl := range []string{"workflow_direct_runs", "workflow_direct_transitions"} {
		if got := strings1(t, ann, `SELECT count(*)::text FROM `+tbl); len(got) != 1 || got[0] != "1" {
			t.Errorf("ann (%s): got %v, want [1]", tbl, got)
		}
		if got := strings1(t, bob, `SELECT count(*)::text FROM `+tbl); len(got) != 1 || got[0] != "0" {
			t.Errorf("bob (%s): got %v, want [0]", tbl, got)
		}
	}
}
