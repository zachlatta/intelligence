package db_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestAuditIsAppendOnlyAndEachAccountsOwn(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()

	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("CheckContract: %v", err)
	}

	_, poolA, poolB := twoAccounts(t, d)
	const acctA, acctB int64 = 1, 2

	var idA int64
	if err := d.Owner.QueryRow(ctx, `INSERT INTO audit
		(account_id, actor_kind, actor_id, action, object_kind, object_id, data, client)
		VALUES ($1, 'browser', 'alice', 'host.remove', 'host', 'host-alpha', '{"host": "host-alpha", "deleted_counts": {"transcripts": 3}}', '{"device": "Chrome on Mac", "client_addr": "192.0.2.10"}')
		RETURNING id`, acctA).Scan(&idA); err != nil {
		t.Fatalf("insert audit A: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit
		(account_id, actor_kind, actor_id, action, object_kind, object_id, result)
		VALUES ($1, 'browser', 'bob', 'host.remove', 'host', 'host-beta', 'done')`, acctB); err != nil {
		t.Fatalf("insert audit B: %v", err)
	}
	// Anonymous refusal with NULL account_id must not be visible to any account.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit
		(account_id, actor_kind, actor_id, action, object_kind, object_id, result)
		VALUES (NULL, 'anonymous', '', 'session.sign_in', 'session', '', 'refused')`); err != nil {
		t.Fatalf("insert audit NULL account: %v", err)
	}

	// UPDATE is refused even as DB owner.
	if _, err := d.Owner.Exec(ctx, `UPDATE audit SET action = 'tampered' WHERE id = $1`, idA); err == nil {
		t.Fatal("UPDATE on audit succeeded; want append-only trigger refusal")
	}
	// DELETE is refused even as DB owner for recent rows.
	if _, err := d.Owner.Exec(ctx, `DELETE FROM audit WHERE id = $1`, idA); err == nil {
		t.Fatal("DELETE on audit succeeded; want append-only trigger refusal")
	}
	if _, err := d.Owner.Exec(ctx, `TRUNCATE audit`); err == nil {
		t.Fatal("TRUNCATE of audit succeeded; want refusal")
	}
	// A server row without an account is hidden, as it may be about another account's host...
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit (account_id, actor_kind, action, object_kind, object_id, result) VALUES
		(NULL, 'server', 'server_cleanup.remove_chats', 'host', 'host-gamma', 'done'),
		(NULL, 'server', 'server_cleanup.prune_request_timings', 'host', 'host-gamma', 'done'),
		(NULL, 'server', 'server_cleanup.prune_host_metrics', 'server_cleanup', 'prune_host_metrics', 'done'),
		(NULL, 'host_key', 'server_cleanup.prune_request_timings', 'server_cleanup', 'prune_request_timings', 'done')`); err != nil {
		t.Fatal(err)
	}
	// ...except how many requests nobody was signed in for were pruned: everyone could read those.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit (account_id, actor_kind, action, object_kind, object_id, result)
		VALUES (NULL, 'server', 'server_cleanup.prune_request_timings', 'server_cleanup', 'prune_request_timings', 'done')`); err != nil {
		t.Fatal(err)
	}

	// An audit_log with every row of audit: no row of another account, or of none, in either.
	for name, pool := range map[string]*pgxpool.Pool{"A": poolA, "B": poolB, "readonly": d.Readonly} {
		var table, view string
		if err := pool.QueryRow(ctx, `SELECT (SELECT string_agg(action || ' ' || object_id, ',' ORDER BY id) FROM audit),
			(SELECT string_agg(action || ' ' || object_id, ',' ORDER BY event_id) FROM audit_log)`).Scan(&table, &view); err != nil || table != view {
			t.Errorf("%s reads audit as %q and audit_log as %q (%v)", name, table, view, err)
		}
	}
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

	// Nothing that an act names keeps a row from being written, or takes one with it. Only the account that is deleted does.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit (account_id, actor_kind, action, run_id, bot_id, turn_id, request_id, grant_id)
		SELECT 2, 'server', 'run.gone', i, i, i, i, i FROM gen_random_uuid() i; DELETE FROM accounts WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := d.Owner.QueryRow(ctx, `SELECT concat_ws(' ', count(*) FILTER (WHERE account_id = 1), count(*) FILTER (WHERE account_id = 2), count(*) FILTER (WHERE account_id IS NULL)) FROM audit`).Scan(&left); err != nil || left != "1 0 6" {
		t.Errorf("after account 2 was deleted audit has %s rows of 1, of 2 and of nobody (%v), want 1 0 6", left, err)
	}
}
