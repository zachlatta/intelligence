package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestAuditEventsAppendOnlyAndAccountSeparation(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()

	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("CheckContract: %v", err)
	}

	_, poolA, poolB := twoAccounts(t, d)
	const acctA, acctB int64 = 1, 2

	var idA int64
	if err := d.Owner.QueryRow(ctx, `INSERT INTO audit_events
		(account_id, actor_kind, actor_id, action, object_type, object_id, result, summary, deleted_counts, device, client_addr)
		VALUES ($1, 'browser', 'alice', 'host.remove', 'host', 'host-alpha', 'done', '{"host":"host-alpha"}'::jsonb, '{"transcripts":3}'::jsonb, 'Chrome on Mac', '192.0.2.10')
		RETURNING id`, acctA).Scan(&idA); err != nil {
		t.Fatalf("insert audit_events A: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit_events
		(account_id, actor_kind, actor_id, action, object_type, object_id, result)
		VALUES ($1, 'browser', 'bob', 'host.remove', 'host', 'host-beta', 'done')`, acctB); err != nil {
		t.Fatalf("insert audit_events B: %v", err)
	}
	// Anonymous refusal with NULL account_id must not be visible to any account.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit_events
		(account_id, actor_kind, actor_id, action, object_type, object_id, result)
		VALUES (NULL, 'anonymous', '', 'session.sign_in', 'session', '', 'refused')`); err != nil {
		t.Fatalf("insert audit_events NULL account: %v", err)
	}

	// UPDATE is refused even as DB owner.
	if _, err := d.Owner.Exec(ctx, `UPDATE audit_events SET action = 'tampered' WHERE id = $1`, idA); err == nil {
		t.Fatal("UPDATE on audit_events succeeded; want append-only trigger refusal")
	}
	// DELETE is refused even as DB owner for recent rows.
	if _, err := d.Owner.Exec(ctx, `DELETE FROM audit_events WHERE id = $1`, idA); err == nil {
		t.Fatal("DELETE on audit_events succeeded; want append-only trigger refusal")
	}
	if _, err := d.Owner.Exec(ctx, `TRUNCATE audit_events`); err == nil {
		t.Fatal("TRUNCATE of audit_events succeeded; want refusal")
	}
	// A server row without an account is hidden, as it may be about another account's host...
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit_events (account_id, actor_kind, action, object_type, object_id, result) VALUES
		(NULL, 'server', 'server_cleanup.remove_chats', 'host', 'host-gamma', 'done'),
		(NULL, 'server', 'server_cleanup.prune_request_timings', 'host', 'host-gamma', 'done'),
		(NULL, 'server', 'server_cleanup.prune_host_metrics', 'server_cleanup', 'prune_host_metrics', 'done'),
		(NULL, 'host_key', 'server_cleanup.prune_request_timings', 'server_cleanup', 'prune_request_timings', 'done')`); err != nil {
		t.Fatal(err)
	}
	// ...except how many requests nobody was signed in for were pruned: everyone could read those.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit_events (account_id, actor_kind, action, object_type, object_id, result)
		VALUES (NULL, 'server', 'server_cleanup.prune_request_timings', 'server_cleanup', 'prune_request_timings', 'done')`); err != nil {
		t.Fatal(err)
	}

	// Account separation on both audit_events and audit_log view.
	var countA, countB, countRO int
	if err := poolA.QueryRow(ctx, `SELECT count(*) FROM audit_log`).Scan(&countA); err != nil {
		t.Fatalf("query audit_log as A: %v", err)
	}
	if err := poolB.QueryRow(ctx, `SELECT count(*) FROM audit_log`).Scan(&countB); err != nil {
		t.Fatalf("query audit_log as B: %v", err)
	}
	if err := d.Readonly.QueryRow(ctx, `SELECT count(*) FROM audit_log`).Scan(&countRO); err != nil {
		t.Fatalf("query audit_log as shared readonly: %v", err)
	}
	if countA != 2 || countB != 2 || countRO != 1 {
		t.Fatalf("RLS counts: A=%d B=%d readonly=%d, want their own and the server's: 2, 2, 1", countA, countB, countRO)
	}

	var gotObject string
	if err := poolA.QueryRow(ctx, `SELECT object_id FROM audit_log WHERE action = 'host.remove'`).Scan(&gotObject); err != nil {
		t.Fatalf("read audit_log row as A: %v", err)
	}
	if gotObject != "host-alpha" {
		t.Fatalf("A saw object_id=%q, want host-alpha", gotObject)
	}
}
