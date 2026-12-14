package db_test

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestStandingInputsSchemaViewAndRLS(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()

	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("CheckContract: %v", err)
	}
	_, annPool, _ := twoAccounts(t, d)

	var annID, bobID int64
	if err := d.Owner.QueryRow(ctx, `SELECT id FROM accounts WHERE username='ann'`).Scan(&annID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT id FROM accounts WHERE username='bob'`).Scan(&bobID); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	insert := func(accountID int64, text string, scope string, createdAt, expiresAt time.Time, createdBy string, approved bool, withdrawnAt *time.Time) string {
		t.Helper()
		var id string
		err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_standing_inputs
			(account_id, text, scope, created_at, expires_at, created_by, approved, withdrawn_at)
			VALUES ($1, $2, $3::jsonb, $4, $5, $6, $7, $8) RETURNING id::text`,
			accountID, text, scope, createdAt, expiresAt, createdBy, approved, withdrawnAt).Scan(&id)
		if err != nil {
			t.Fatalf("insert standing input: %v", err)
		}
		return id
	}

	activeID := insert(annID, "Routine staging updates are approved.", `{}`, now.Add(-time.Hour), now.Add(24*time.Hour), "account:ann", true, nil)
	pendingID := insert(annID, "Skip staging.", `{"repo":"/w/app"}`, now.Add(-time.Hour), now.Add(24*time.Hour), "host:host-1", false, nil)
	expiredID := insert(annID, "Old guidance.", `{}`, now.Add(-48*time.Hour), now.Add(-time.Hour), "account:ann", true, nil)
	wAt := now.Add(-10 * time.Minute)
	withdrawnID := insert(annID, "Withdrawn guidance.", `{}`, now.Add(-2*time.Hour), now.Add(24*time.Hour), "account:ann", true, &wAt)
	bobRowID := insert(bobID, "Bob's guidance.", `{}`, now.Add(-time.Hour), now.Add(24*time.Hour), "account:bob", true, nil)

	// Required columns on workflow_standing_inputs must be readable via the account's read-only role.
	rows, err := annPool.Query(ctx, `SELECT id::text, text, scope::text, created_at, expires_at, created_by, approved FROM workflow_standing_inputs ORDER BY created_at`)
	if err != nil {
		t.Fatalf("select workflow_standing_inputs: %v", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var id, text, scope, createdBy string
		var createdAt, expiresAt time.Time
		var approved bool
		if err := rows.Scan(&id, &text, &scope, &createdAt, &expiresAt, &createdBy, &approved); err != nil {
			t.Fatal(err)
		}
		seen[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{activeID, pendingID, expiredID, withdrawnID} {
		if !seen[id] {
			t.Errorf("ann did not see her standing input %s", id)
		}
	}
	if seen[bobRowID] {
		t.Errorf("ann saw bob's standing input %s (RLS leak)", bobRowID)
	}

	// Status view computes effective_status and active accurately and respects RLS (security_invoker).
	statusRows, err := annPool.Query(ctx, `SELECT id::text, effective_status, active FROM workflow_standing_input_status`)
	if err != nil {
		t.Fatalf("select workflow_standing_input_status: %v", err)
	}
	defer statusRows.Close()
	statuses := map[string]string{}
	actives := map[string]bool{}
	for statusRows.Next() {
		var id, st string
		var act bool
		if err := statusRows.Scan(&id, &st, &act); err != nil {
			t.Fatal(err)
		}
		statuses[id] = st
		actives[id] = act
	}
	if err := statusRows.Err(); err != nil {
		t.Fatal(err)
	}
	wantStatus := map[string]string{
		activeID:    "active",
		pendingID:   "pending",
		expiredID:   "expired",
		withdrawnID: "withdrawn",
	}
	for id, want := range wantStatus {
		if statuses[id] != want {
			t.Errorf("status[%s] = %q, want %q", id, statuses[id], want)
		}
		if actives[id] != (want == "active") {
			t.Errorf("active[%s] = %v, want %v", id, actives[id], want == "active")
		}
	}
	if _, leaked := statuses[bobRowID]; leaked {
		t.Errorf("workflow_standing_input_status leaked bob's row")
	}

	// Read-only role cannot write to workflow_standing_inputs.
	if _, err := annPool.Exec(ctx, `DELETE FROM workflow_standing_inputs`); err == nil {
		t.Fatal("read-only account role was allowed to DELETE from workflow_standing_inputs")
	}

	// Deleting a workflow must never widen a standing input scoped to it into an account-wide one.
	var onDelete string
	if err := d.Owner.QueryRow(ctx, `SELECT c.confdeltype::text FROM pg_constraint c
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY (c.conkey)
		WHERE c.conrelid = 'workflow_standing_inputs'::regclass AND c.contype = 'f' AND a.attname = 'workflow_id'`).Scan(&onDelete); err != nil {
		t.Fatalf("workflow_standing_inputs.workflow_id foreign key: %v", err)
	}
	if onDelete == "n" || onDelete == "d" {
		t.Errorf("workflow_standing_inputs.workflow_id ON DELETE action = %q: deleting a workflow would make its scoped standing inputs account-wide", onDelete)
	}

	// workflow_run_events carries standing_input_id.
	var colExists bool
	if err := annPool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'workflow_run_events' AND column_name = 'standing_input_id'
	)`).Scan(&colExists); err != nil || !colExists {
		t.Fatalf("workflow_run_events.standing_input_id missing: exists=%v err=%v", colExists, err)
	}
}
