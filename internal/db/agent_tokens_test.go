package db_test

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// TestAgentApprovalTokensSchemaViewAndRLS checks the delegated agent approval tokens: each
// account reads only its own requests, tokens and uses; the status view says where each stands;
// the read-only role cannot write; and run events can name the token that acted.
func TestAgentApprovalTokensSchemaViewAndRLS(t *testing.T) {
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
	n := 0
	insert := func(account int64, status string, requestExpires time.Time, expires, claimed, revoked *time.Time) string {
		t.Helper()
		n++
		var id string
		var scope, value any
		var actions any
		var ttl any
		var decided any
		if status == "approved" {
			scope, value, actions, ttl, decided = "repo", "/w/app", []string{"approve", "input"}, 3600, now.Add(-time.Minute)
		}
		err := d.Owner.QueryRow(ctx, `INSERT INTO agent_approval_tokens
			(account_id, status, requested_host, requested_scope, requested_scope_value, requested_actions,
			 requested_ttl_seconds, claim_hash, created_at, request_expires_at,
			 scope, scope_value, actions, ttl_seconds, decided_at, expires_at, claimed_at, token_hash, revoked_at)
			VALUES ($1, $2, 'host-1', 'all', '', ARRAY['approve'], 3600, $3, $4, $5,
			        $6, $7, $8, $9, $10, $11, $12, CASE WHEN $12::timestamptz IS NULL THEN NULL ELSE $3 || '-token' END, $13)
			RETURNING id::text`,
			account, status, "claimhash"+string(rune('a'+n)), now.Add(-time.Hour), requestExpires,
			scope, value, actions, ttl, decided, expires, claimed, revoked).Scan(&id)
		if err != nil {
			t.Fatalf("insert agent approval token: %v", err)
		}
		return id
	}
	future := now.Add(time.Hour)
	past := now.Add(-time.Minute)
	pendingID := insert(annID, "pending", future, nil, nil, nil)
	requestExpiredID := insert(annID, "pending", past, nil, nil, nil)
	deniedID := insert(annID, "denied", future, nil, nil, nil)
	approvedID := insert(annID, "approved", future, &future, nil, nil)
	activeID := insert(annID, "approved", future, &future, &past, nil)
	expiredID := insert(annID, "approved", future, &past, &past, nil)
	revokedID := insert(annID, "approved", future, &future, &past, &past)
	bobRow := insert(bobID, "pending", future, nil, nil, nil)

	// An approved row without its grant is refused.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO agent_approval_tokens
		(account_id, status, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, created_at, request_expires_at)
		VALUES ($1, 'approved', 'host-1', 'all', ARRAY['approve'], 3600, 'x-grantless', now(), now() + interval '1 hour')`, annID); err == nil {
		t.Error("an approved token without scope, actions and expiry was accepted")
	}
	// An unknown action is refused.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO agent_approval_tokens
		(account_id, status, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, created_at, request_expires_at)
		VALUES ($1, 'pending', 'host-1', 'all', ARRAY['merge'], 3600, 'x-merge', now(), now() + interval '1 hour')`, annID); err == nil {
		t.Error("an unknown action was accepted")
	}

	rows, err := annPool.Query(ctx, `SELECT id::text, effective_status, active FROM agent_approval_token_status`)
	if err != nil {
		t.Fatalf("select agent_approval_token_status: %v", err)
	}
	got := map[string]string{}
	actives := map[string]bool{}
	for rows.Next() {
		var id, st string
		var active bool
		if err := rows.Scan(&id, &st, &active); err != nil {
			t.Fatal(err)
		}
		got[id] = st
		actives[id] = active
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		pendingID:        "pending",
		requestExpiredID: "request_expired",
		deniedID:         "denied",
		approvedID:       "approved",
		activeID:         "active",
		expiredID:        "expired",
		revokedID:        "revoked",
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("effective_status[%s] = %q, want %q", id, got[id], w)
		}
		if actives[id] != (w == "active") {
			t.Errorf("active[%s] = %v, want %v", id, actives[id], w == "active")
		}
	}
	if _, leaked := got[bobRow]; leaked {
		t.Error("agent_approval_token_status leaked bob's row")
	}

	// The view never carries a hash.
	var hashCols int
	if err := annPool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'agent_approval_token_status' AND column_name LIKE '%hash%'`).Scan(&hashCols); err != nil {
		t.Fatal(err)
	}
	if hashCols != 0 {
		t.Errorf("agent_approval_token_status has %d hash columns, want 0", hashCols)
	}

	if _, err := d.Owner.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, action, allowed, refusal)
		VALUES ($1, $2, 'approve', false, 'out of scope'), ($3, $4, 'input', false, 'revoked')`, activeID, annID, bobRow, bobID); err != nil {
		t.Fatalf("insert uses: %v", err)
	}
	var uses int
	if err := annPool.QueryRow(ctx, `SELECT count(*) FROM agent_approval_token_uses`).Scan(&uses); err != nil {
		t.Fatal(err)
	}
	if uses != 1 {
		t.Errorf("ann reads %d token uses, want 1 (her own)", uses)
	}

	for _, stmt := range []string{`DELETE FROM agent_approval_tokens`, `UPDATE agent_approval_tokens SET revoked_at = now()`, `DELETE FROM agent_approval_token_uses`} {
		if _, err := annPool.Exec(ctx, stmt); err == nil {
			t.Errorf("read-only account role ran %q", stmt)
		}
	}

	var colExists bool
	if err := annPool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'workflow_run_events' AND column_name = 'agent_token_id'
	)`).Scan(&colExists); err != nil || !colExists {
		t.Fatalf("workflow_run_events.agent_token_id missing: exists=%v err=%v", colExists, err)
	}
}
