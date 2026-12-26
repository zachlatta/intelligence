package db_test

import (
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const signInBackoffsMigration = "20261229T0739_sign_in_backoffs.sql"

// An account reads its own failed sign-ins, nobody reads those of an address or of a username nobody
// has, and none of them can be changed through the read-only roles.
func TestSignInBackoffsAreReadOnlyByTheirAccount(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO sign_in_backoffs (subject, account_id, failures, last_failed_at, retry_at) VALUES
		('account:1', 1, 3, now(), now()), ('account:2', 2, 4, now(), now()), ('account:1 address:192.0.2.1', 1, 2, now(), now()),
		('unknown:abc address:192.0.2.1', NULL, 2, now(), now()),
		('address:192.0.2.1', NULL, 5, now(), now()), ('unknown:abc', NULL, 6, now(), now())`); err != nil {
		t.Fatal(err)
	}
	const read = `SELECT subject FROM sign_in_backoffs ORDER BY 1`
	if got := strings1(t, ann, read); !slices.Equal(got, []string{"account:1", "account:1 address:192.0.2.1"}) {
		t.Errorf("ann reads %q", got)
	}
	if got := strings1(t, bob, read); !slices.Equal(got, []string{"account:2"}) {
		t.Errorf("bob reads %q", got)
	}
	if got := strings1(t, d.Readonly, read); len(got) != 0 {
		t.Errorf("the shared read-only role reads %q", got)
	}
	for _, write := range []string{`DELETE FROM sign_in_backoffs`, `UPDATE sign_in_backoffs SET failures = 0`} {
		if _, err := ann.Exec(ctx, "SET default_transaction_read_only = off; "+write); err == nil {
			t.Errorf("an account's role ran %s", write)
		}
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Error(err)
	}
}

// Upgrading adds the empty table and leaves accounts and sessions as they are. The server from before
// it signs people in beside it: these are its own statements.
func TestSignInBackoffsAreAddedBesideThePreviousServer(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	stored := func() (out string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, `SELECT (SELECT jsonb_agg(to_jsonb(a) ORDER BY id) FROM accounts a)::text || (SELECT jsonb_agg(to_jsonb(s) ORDER BY token_hash) FROM sessions s)::text`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	signIn := func(token string) {
		t.Helper()
		var id int64
		var role, hash, session string
		if err := d.Owner.QueryRow(ctx, "SELECT id, role_name, password_hash FROM accounts WHERE username = $1", "ann").Scan(&id, &role, &hash); err != nil {
			t.Fatal(err)
		}
		if err := d.Owner.QueryRow(ctx, `INSERT INTO sessions (token_hash, account_id, created_at, expires_at, last_seen_at, user_agent, created_from_path, kind, client_ip)
			VALUES ($1, $2, now(), now() + interval '30 days', now(), '', '/login', 'browser', '192.0.2.1') RETURNING id::text`, token, id).Scan(&session); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, signInBackoffsMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader')`)
	signIn("before")
	before := stored()
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if got := stored(); got != before {
		t.Errorf("the upgrade changed %s\nto %s", before, got)
	}
	signIn("after")
	exec(`INSERT INTO sign_in_backoffs (subject, account_id, failures, last_failed_at, retry_at) VALUES ('account:1', 1, 1, now(), now())`)
	exec(`DELETE FROM accounts WHERE id = 1`)
	var left int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM sign_in_backoffs`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows left of a deleted account (%v)", left, err)
	}
}
