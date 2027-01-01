package db_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

var ctx = context.Background()

func TestMigrateIsIdempotent(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var n int
	if err := d.Owner.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n); err != nil || n == 0 {
		t.Fatalf("schema_migrations count = %d, err = %v", n, err)
	}
}

func TestEnsureReadonlyRoleIsIdempotent(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if err := db.EnsureReadonlyRole(ctx, d.Owner, d.Role, "another-password"); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
}

func TestContractHoldsOnAFreshDatabase(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("contract: %v", err)
	}
}

func TestUsageCurrentLatestByWindow(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	a := dbtest.Reader(t, d, "host-a")
	b := dbtest.Reader(t, d, "host-b")
	// Each window has a long history, including identical percentages with different resets.
	_, err := d.Owner.Exec(ctx, `
		INSERT INTO usage_accounts (provider, account, label, plan, slot, first_seen, last_seen)
			SELECT p, login, login, 'basic', slot, now(), now() FROM (VALUES
				('alpha','one',1), ('alpha','two',2), ('beta','one',NULL), ('beta','empty',3)
			) s(p, login, slot);
		INSERT INTO usage_sources (host, provider, account, ok, received_at)
			SELECT 'host-a', provider, account, true, now() FROM usage_accounts WHERE provider='alpha'
			UNION ALL SELECT 'host-b', provider, account, true, now() FROM usage_accounts WHERE provider='beta';
		INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
			SELECT provider, account, win, seconds, (i / 2) % 100, reset - i * interval '1 minute',
				now() - (i + age) * interval '1 minute', now() - (i + age) * interval '1 minute'
			FROM usage_accounts CROSS JOIN (VALUES ('short',3600,now() + interval '1 hour',1),
				('long',86400,now() - interval '1 hour',20), ('other',NULL,NULL,2)) w(win,seconds,reset,age)
			CROSS JOIN generate_series(0,499) i WHERE account <> 'empty';
		ANALYZE usage_accounts;
		ANALYZE usage_readings`)
	if err != nil {
		t.Fatal(err)
	}

	// Compare with the original definition in one statement so now() is identical on both sides.
	for _, tc := range []struct {
		name string
		pool *pgxpool.Pool
		want int
	}{{"owner", d.Owner, 9}, {"a", a, 6}, {"b", b, 3}} {
		var count, differences int
		err := tc.pool.QueryRow(ctx, `
			WITH old AS (
				SELECT DISTINCT ON (r.provider, r.account, r.window_id)
					r.provider, r.account, a.label, a.plan, a.slot, r.window_id, r.window_seconds, r.used_pct,
					CASE WHEN r.resets_at IS NOT NULL AND r.resets_at <= now() THEN NULL ELSE 100 - r.used_pct END AS remaining_pct,
					r.resets_at, r.resets_at IS NOT NULL AND r.resets_at <= now() AS elapsed, r.last_observed,
					r.last_observed < now() - interval '15 minutes' AS stale
				FROM usage_readings r JOIN usage_accounts a USING (provider, account)
				ORDER BY r.provider, r.account, r.window_id, r.first_observed DESC
			), actual AS (SELECT * FROM usage_current), diff AS (
				(SELECT * FROM old EXCEPT ALL SELECT * FROM actual)
				UNION ALL (SELECT * FROM actual EXCEPT ALL SELECT * FROM old)
			)
			SELECT (SELECT count(*) FROM actual), (SELECT count(*) FROM diff)`).Scan(&count, &differences)
		if err != nil || count != tc.want || differences != 0 {
			t.Fatalf("%s: got %d windows, want %d, differences %d: %v", tc.name, count, tc.want, differences, err)
		}
	}
	n, scans := rowsRead(t, d.Owner, "usage_readings", "SELECT * FROM usage_current")
	t.Logf("usage_readings for nine windows:\n%s", scans)
	if n == 0 || n > 100 {
		t.Errorf("read %.0f rows for nine windows, want only a few per window:\n%s", n, scans)
	}
	// A candidate lookup for one login must not walk other logins' windows.
	n, scans = rowsRead(t, a, "usage_readings", `SELECT * FROM usage_current
		WHERE provider = 'alpha' AND account = 'one' AND window_id = 'long'`)
	// EXPLAIN rounds the average per loop, so two rows in three loops can count as 2.01.
	if n == 0 || n > 3.5 {
		t.Errorf("read %.0f rows for one login with three windows:\n%s", n, scans)
	}
}

func TestReadonlyRoleCannotWrite(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for _, q := range []string{
		"INSERT INTO schema_migrations (version) VALUES ('x')",
		"DELETE FROM schema_migrations",
		"CREATE TABLE sneaky (x int)",
		"SELECT set_config('role', 'postgres', false)",
	} {
		if _, err := d.Readonly.Exec(ctx, q); err == nil {
			t.Errorf("read-only role ran %q", q)
		}
	}
}

func TestContractFailsForATableTheReadonlyRoleCannotRead(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, "CREATE TABLE hidden (x int); REVOKE SELECT ON hidden FROM "+d.Role); err != nil {
		t.Fatal(err)
	}
	err := db.CheckContract(ctx, d.Owner, d.Readonly)
	if err == nil || !strings.Contains(err.Error(), "hidden") {
		t.Fatalf("err = %v, want a failure naming the unreadable table", err)
	}
}

func TestContractFailsForStateOutsideThePublicSchema(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, "CREATE SCHEMA side; CREATE TABLE side.stash (x int)"); err != nil {
		t.Fatal(err)
	}
	err := db.CheckContract(ctx, d.Owner, d.Readonly)
	if err == nil || !strings.Contains(err.Error(), "side.stash") {
		t.Fatalf("err = %v, want a failure naming the table outside public", err)
	}
}

func TestContractFailsWhenTheReadonlyRoleCanWrite(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, "ALTER ROLE "+d.Role+" SET default_transaction_read_only = off; GRANT INSERT ON schema_migrations TO "+d.Role); err != nil {
		t.Fatal(err)
	}
	d2 := dbtest.Reconnect(t, d) // role settings apply to new sessions
	err := db.CheckContract(ctx, d2.Owner, d2.Readonly)
	if err == nil || !strings.Contains(err.Error(), "write") {
		t.Fatalf("err = %v, want a failure saying the read-only role can write", err)
	}
}

// twoAccounts makes accounts "ann" and "bob", each holding the key to its own host (ann-host and
// bob-host), each host with a workspace and a plan login, and returns each account's read pool.
func twoAccounts(t *testing.T, d dbtest.DB) (roles *db.AccountRoles, ann, bob *pgxpool.Pool) {
	t.Helper()
	roles = db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	pools := map[string]*pgxpool.Pool{}
	for i, name := range []string{"ann", "bob"} {
		id := int64(i + 1)
		role, err := roles.RoleName(id)
		if err != nil {
			t.Fatal(err)
		}
		host := name + "-host"
		if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES ($1, $2, 'x', $3)`, id, name, role); err != nil {
			t.Fatal(err)
		}
		if err := roles.Ensure(ctx, d.Owner, role); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, $1 || '-hash', now())`,
			`INSERT INTO hosts (name, last_seen) SELECT $1, now() WHERE $2::bigint > 0`,
			`INSERT INTO workspaces (host, id, name, kind, status, directory) SELECT $1, 'w', 'W', 'directory', 'done', '/w' WHERE $2::bigint > 0`,
			`INSERT INTO usage_accounts (provider, account, first_seen, last_seen) SELECT 'claude', $1 || '@example.com', now(), now() WHERE $2::bigint > 0`,
			`INSERT INTO usage_sources (host, provider, account, ok, observed_at, received_at) SELECT $1, 'claude', $1 || '@example.com', true, now(), now() WHERE $2::bigint > 0`,
			`INSERT INTO credentials (kind, name, account_id, token_hash, expires_at) VALUES ('sql', $1, $2, sha256(convert_to($1, 'UTF8')), now() + interval '1 day')`,
		} {
			if _, err := d.Owner.Exec(ctx, q, host, id); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		p, err := roles.Pool(ctx, role)
		if err != nil {
			t.Fatal(err)
		}
		pools[name] = p
	}
	return roles, pools["ann"], pools["bob"]
}

func strings1(t *testing.T, p *pgxpool.Pool, q string) []string {
	t.Helper()
	rows, err := p.Query(ctx, q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

func TestAnAccountReadsOnlyItsOwnRows(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	for q, want := range map[string]string{
		"SELECT username FROM accounts":      "ann",
		"SELECT host FROM host_keys":         "ann-host",
		"SELECT name FROM hosts":             "ann-host",
		"SELECT name FROM host_status":       "ann-host",
		"SELECT host FROM workspaces":        "ann-host",
		"SELECT host FROM workspace_status":  "ann-host",
		"SELECT account FROM usage_accounts": "ann-host@example.com",
		"SELECT host FROM usage_sources":     "ann-host",
		"SELECT current_account_id()::text":  "1",
		"SELECT name FROM credentials":       "ann-host",
	} {
		if got := strings1(t, ann, q); len(got) != 1 || got[0] != want {
			t.Errorf("ann: %s = %v, want [%s]", q, got, want)
		}
	}
	if got := strings1(t, bob, "SELECT name FROM host_status"); len(got) != 1 || got[0] != "bob-host" {
		t.Errorf("bob sees %v", got)
	}
	// the shared read-only role reads as no account: it sees no account's rows
	for _, q := range []string{"SELECT username FROM accounts", "SELECT name FROM host_status", "SELECT account FROM usage_accounts"} {
		if got := strings1(t, d.Readonly, q); len(got) != 0 {
			t.Errorf("read-only role: %s = %v, want none", q, got)
		}
	}
}

// The hash of a password can be guessed from, so no query shows it, not even to its own account: every agent that may
// read with SQL would have it. The rest of the row stays readable. Each start of the
// server grants again, so look after a second one too.
func TestNoQueryReadsAPasswordHash(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	for _, start := range []string{"first", "second"} {
		for who, p := range map[string]*pgxpool.Pool{"ann": ann, "the read-only role": d.Readonly} {
			for _, q := range []string{
				"SELECT password_hash FROM accounts",
				"SELECT * FROM accounts",
				"SELECT to_jsonb(a) FROM accounts a",
				"SELECT username FROM accounts WHERE password_hash LIKE '$argon2id$%'",
				"SELECT username FROM accounts ORDER BY password_hash",
			} {
				_, err := p.Exec(ctx, q)
				if pg := new(pgconn.PgError); !errors.As(err, &pg) || pg.Code != "42501" {
					t.Errorf("%s start, %s: %s: %v, want permission denied", start, who, q, err)
				}
			}
		}
		if got := strings1(t, ann, "SELECT concat_ws(' ', id, username, role_name IS NOT NULL, created_at <= now(), password_changed_at <= now()) FROM accounts"); len(got) != 1 || got[0] != "1 ann t t t" {
			t.Errorf("%s start: ann reads %v of ann's row", start, got)
		}
		if got := strings1(t, ann, "SELECT column_name::text FROM information_schema.columns WHERE table_name = 'accounts' ORDER BY ordinal_position"); strings.Join(got, " ") != "id username role_name created_at password_changed_at" {
			t.Errorf("%s start: accounts has the columns %v for ann", start, got)
		}
		if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
			t.Errorf("%s start: %v", start, err)
		}
		if err := db.EnsureReadonlyRole(ctx, d.Owner, d.Role, d.Readonly.Config().ConnConfig.Password); err != nil {
			t.Fatal(err)
		}
	}
}

func TestContractFailsWhenAPasswordHashIsReadable(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, "GRANT SELECT ON accounts TO "+d.Role); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err == nil || !strings.Contains(err.Error(), "can read accounts.password_hash") {
		t.Fatalf("err = %v, want a failure naming the column", err)
	}
}

// Only the columns named in the code are hidden: another of the same table that the role cannot read breaks the contract.
func TestContractFailsForAnotherColumnTheReadonlyRoleCannotRead(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, "ALTER TABLE accounts ADD COLUMN nickname text"); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err == nil || !strings.Contains(err.Error(), "cannot read accounts") {
		t.Fatalf("err = %v, want a failure naming the table", err)
	}
	if err := db.EnsureReadonlyRole(ctx, d.Owner, d.Role, d.Readonly.Config().ConnConfig.Password); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("after the next start: %v", err)
	}
}

// TestAnAccountCannotReadAsAnother: the SQL API runs whatever an account sends, so nothing it can
// say in SQL reads another account's rows or writes.
func TestAnAccountCannotReadAsAnother(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	for _, q := range []string{
		"SET ROLE " + d.Role,
		"RESET ROLE",
		"SET SESSION AUTHORIZATION DEFAULT",
		"SELECT set_config('row_security', 'off', false)",
	} {
		conn, err := ann.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = conn.Exec(ctx, q) // may fail; either way:
		var names []string
		rows, err := conn.Query(ctx, "SELECT name FROM hosts")
		if err == nil {
			names, err = pgx.CollectRows(rows, pgx.RowTo[string])
		}
		if err == nil && slices.Contains(names, "bob-host") {
			t.Errorf("after %q ann reads bob's host", q)
		}
		conn.Release()
	}
	for _, q := range []string{
		"SET ROLE postgres",
		"UPDATE host_keys SET account_id = 1",
		"INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('x', 1, 'h', now())",
		"SET default_transaction_read_only = off; DELETE FROM hosts",
	} {
		if _, err := ann.Exec(ctx, q); err == nil {
			t.Errorf("ann ran %q", q)
		}
	}
}

func TestAccountRolesAreIdempotentAndFollowTheReadonlyPassword(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	roles, _, _ := twoAccounts(t, d)
	role, _ := roles.RoleName(1)
	if err := roles.Ensure(ctx, d.Owner, role); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if err := db.EnsureReadonlyRole(ctx, d.Owner, d.Role, "a-new-password"); err != nil {
		t.Fatal(err)
	}
	d2 := dbtest.ReconnectAs(t, d, d.Role, "a-new-password")
	fresh := db.NewAccountRoles(d2.Owner, d2.Readonly) // a restarted server, with the new password
	defer fresh.Close()
	p, err := fresh.Pool(ctx, role)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings1(t, p, "SELECT username FROM accounts"); len(got) != 1 || got[0] != "ann" {
		t.Errorf("after the password changed: %v", got)
	}
}

// Ensure leaves a role that is already as it should be untouched: any change to a role's
// pg_authid row (a catalog every database shares) clears the cached plans of every backend on the
// cluster, and Ensure runs for each account made and each server that reads as one. A role that
// has drifted is still brought back.
func TestEnsureChangesARoleOnlyWhenItDiffers(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	roles, _, _ := twoAccounts(t, d)
	role, _ := roles.RoleName(1)
	version := func() string {
		t.Helper()
		var v string
		if err := d.Owner.QueryRow(ctx, `SELECT xmin::text FROM pg_authid WHERE rolname = $1`, role).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := version()
	if err := roles.Ensure(ctx, d.Owner, role); err != nil {
		t.Fatal(err)
	}
	if after := version(); after != before {
		t.Errorf("Ensure rewrote an up-to-date role (pg_authid xmin %s -> %s)", before, after)
	}

	for _, drift := range []string{"NOLOGIN", "PASSWORD 'not-the-derived-one'", "CREATEDB", "NOINHERIT"} {
		if _, err := d.Owner.Exec(ctx, "ALTER ROLE "+pgx.Identifier{role}.Sanitize()+" "+drift); err != nil {
			t.Fatal(err)
		}
		if err := roles.Ensure(ctx, d.Owner, role); err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err := d.Owner.QueryRow(ctx, `SELECT rolcanlogin AND rolinherit AND NOT rolcreatedb FROM pg_authid WHERE rolname = $1`, role).Scan(&ok); err != nil || !ok {
			t.Fatalf("after %s, Ensure left the role's attributes wrong: %v, %v", drift, ok, err)
		}
		fresh := db.NewAccountRoles(d.Owner, d.Readonly)
		p, err := fresh.Pool(ctx, role)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings1(t, p, "SELECT username FROM accounts"); len(got) != 1 || got[0] != "ann" {
			t.Errorf("after %s and Ensure, the role reads %v", drift, got)
		}
		fresh.Close()
	}
}

// The SCRAM check matches the verifier Postgres stores for exactly that password, and nothing
// that is not a well-formed SCRAM-SHA-256 verifier.
func TestScramSecretMatchesOnlyItsPassword(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	var secret string
	if err := d.Owner.QueryRow(ctx, `SELECT format('CREATE ROLE %I PASSWORD %L', $1::text, 'pencil')`, d.Role+"_scram").Scan(&secret); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Owner.Exec(context.Background(), "DROP ROLE "+pgx.Identifier{d.Role + "_scram"}.Sanitize()) })
	if err := d.Owner.QueryRow(ctx, `SELECT rolpassword FROM pg_authid WHERE rolname = $1`, d.Role+"_scram").Scan(&secret); err != nil {
		t.Fatal(err)
	}
	if !db.ScramSecretMatches(secret, "pencil") {
		t.Errorf("the verifier Postgres made for pencil does not match it: %s", secret)
	}
	params, keys, _ := strings.Cut(strings.TrimPrefix(secret, "SCRAM-SHA-256$"), "$")
	iterations, salt, _ := strings.Cut(params, ":")
	stored, server, _ := strings.Cut(keys, ":")
	for _, bad := range []struct{ secret, password string }{
		{secret, "pen"},
		{"", "pencil"},
		{"md5" + strings.Repeat("0", 32), "pencil"},
		{"SCRAM-SHA-256$" + params, "pencil"},
		{"SCRAM-SHA-256$" + iterations + "$" + keys, "pencil"},
		{"SCRAM-SHA-256$" + params + "$" + stored, "pencil"},
		{"SCRAM-SHA-256$0:" + salt + "$" + keys, "pencil"},
		{"SCRAM-SHA-256$x:" + salt + "$" + keys, "pencil"},
		{"SCRAM-SHA-256$" + iterations + ":!$" + keys, "pencil"},
		{"SCRAM-SHA-256$" + params + "$" + server + ":" + stored, "pencil"},
	} {
		if db.ScramSecretMatches(bad.secret, bad.password) {
			t.Errorf("%q matches %q", bad.secret, bad.password)
		}
	}
}

func TestContractFailsForATableWithoutRowLevelSecurity(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, "CREATE TABLE open_to_all (x int)"); err != nil {
		t.Fatal(err)
	}
	err := db.CheckContract(ctx, d.Owner, d.Readonly)
	if err == nil || !strings.Contains(err.Error(), "open_to_all") {
		t.Fatalf("err = %v, want a failure naming the table without row-level security", err)
	}
}

func TestContractFailsForAViewThatReadsAsItsOwner(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, "CREATE VIEW every_host AS SELECT name FROM hosts"); err != nil {
		t.Fatal(err)
	}
	err := db.CheckContract(ctx, d.Owner, d.Readonly)
	if err == nil || !strings.Contains(err.Error(), "every_host") {
		t.Fatalf("err = %v, want a failure naming the view that bypasses row-level security", err)
	}
}

func TestContractFailsForAnAccountRoleThatCanWrite(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	roles, _, _ := twoAccounts(t, d)
	role, _ := roles.RoleName(2)
	if _, err := d.Owner.Exec(ctx, "ALTER ROLE "+role+" SET default_transaction_read_only = off"); err != nil {
		t.Fatal(err)
	}
	err := db.CheckContract(ctx, d.Owner, d.Readonly)
	if err == nil || !strings.Contains(err.Error(), role) {
		t.Fatalf("err = %v, want a failure naming the writable account role", err)
	}
}

// TestAnAccountCannotChangeItsOwnRole: Postgres lets a role change its own password and its own
// setting defaults. Through the SQL API (one statement, in a read-only transaction) an account
// must do neither: a role made writable by default would stop the server at its next start.
func TestAnAccountCannotChangeItsOwnRole(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	roles, ann, _ := twoAccounts(t, d)
	role, _ := roles.RoleName(1)
	for _, q := range []string{
		"ALTER ROLE " + role + " SET default_transaction_read_only = off",
		"ALTER ROLE " + role + " RESET ALL",
		"ALTER ROLE " + role + " PASSWORD 'mine now'",
		"ALTER ROLE CURRENT_USER SET statement_timeout = 0",
		"SELECT set_config('default_transaction_read_only', 'off', false)",
	} {
		tx, err := ann.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = tx.Exec(ctx, q)
		_ = tx.Commit(ctx)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Errorf("after ann's attempts: %v", err)
	}
	fresh := db.NewAccountRoles(d.Owner, d.Readonly)
	defer fresh.Close()
	p, err := fresh.Pool(ctx, role)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings1(t, p, "SELECT username FROM accounts"); len(got) != 1 {
		t.Errorf("ann's role no longer logs in: %v", got)
	}
}

// Enrolled machines are hosts: no table, view, column, constraint, index or policy says devbox or
// box, except the separate workspace entities (including the host capability and
// shell epoch link) and the on-demand burst autoscaler tables (devbox_proposals, devbox_instances,
// devbox_budget_alerts) introduced for ephemeral burst hosts, devbox_credential_leases (and its
// constraints and indexes): an ephemeral burst host's lease of broker credentials, and
// old_devbox_images: the root filesystem images those hosts install (now a kind in images), devbox_allowed_work: the work
// known to run on them without the account's logins, and devbox_spend_limit*: what they may cost. In settings
// it is the name of two scopes.
func TestTheSchemaSaysHostNotBox(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	rows, err := d.Owner.Query(ctx, `
		SELECT 'relation ' || relname FROM pg_class
			WHERE relnamespace = 'public'::regnamespace AND relname ~ 'box'
              AND relname NOT IN ('boxes','box_bookings','box_placements','box_containers','box_terminals','box_events',
                'box_history','box_host','box_epoch','box_live_epoch','box_terminal_generation','box_events_id_seq')
              AND NOT EXISTS (SELECT FROM pg_index i WHERE i.indexrelid=pg_class.oid AND i.indrelid IN
                ('boxes'::regclass,'box_placements'::regclass,'box_containers'::regclass,'box_terminals'::regclass,'box_events'::regclass))
			  AND relname !~ '^(old_)?devbox_(proposals|proposal_status|instances|instance_events|status|budget_alerts|credential_leases|images|quote_defaults|allowed_work|spend_limit)'
		UNION ALL SELECT 'column ' || c.relname || '.' || a.attname FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
			WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'v') AND a.attnum > 0 AND a.attname ~ 'box'
              AND NOT (a.attname='box_id' AND c.relname IN ('shell_sessions','box_placements','box_containers','box_terminals','box_events'))
              AND NOT (c.relname='hosts' AND a.attname='box_ready_at')
			  AND c.relname NOT IN ('devbox_proposals', 'devbox_proposal_status', 'devbox_instances', 'devbox_instance_events', 'devbox_status', 'devbox_budget_alerts', 'old_devbox_images', 'devbox_quote_defaults', 'devbox_allowed_work', 'devbox_spend_limits', 'devbox_spend_limit_changes', 'devbox_spend_limit_server', 'devbox_spend_limit_history')
		UNION ALL SELECT 'constraint ' || conname FROM pg_constraint
			WHERE connamespace = 'public'::regnamespace AND conname ~ 'box'
              AND conrelid NOT IN ('boxes'::regclass,'box_placements'::regclass,'box_containers'::regclass,'box_terminals'::regclass,'box_events'::regclass)
              AND NOT (conrelid='shell_sessions'::regclass AND conname='shell_sessions_account_id_box_id_fkey')
			  AND conname !~ '^devbox_(proposals|instances|instance_events|budget_alerts|credential_leases|images|quote_defaults|allowed_work|spend_limits|spend_limit_changes|spend_limit_server)_'
		UNION ALL SELECT 'policy ' || polname || ': ' || pg_get_expr(polqual, polrelid) FROM pg_policy
			WHERE (polname ~ 'box' OR pg_get_expr(polqual, polrelid) ~ 'box') AND polrelid <> 'settings'::regclass
		UNION ALL SELECT 'comment ' || d.description FROM pg_description d JOIN pg_class c ON c.oid = d.objoid
			WHERE c.relnamespace = 'public'::regnamespace AND d.description ~ 'box'
			  AND c.relname NOT IN ('settings', 'notices', 'images', 'ephemeral_host_device_ids', 'devbox_proposals', 'devbox_proposal_status', 'devbox_instances', 'devbox_instance_events', 'devbox_status', 'devbox_budget_alerts', 'old_devbox_images', 'devbox_quote_defaults', 'devbox_allowed_work', 'devbox_spend_limits', 'devbox_spend_limit_changes', 'devbox_spend_limit_server', 'devbox_spend_limit_history')`)
	if err != nil {
		t.Fatal(err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	// nor does devbox_listing_refusals: the orders for burst hosts that were refused
	found = slices.DeleteFunc(found, func(s string) bool { return strings.Contains(s, " devbox_listing_refusals") })
	if len(found) > 0 {
		t.Errorf("still box:\n%s", strings.Join(found, "\n"))
	}
}

func TestPermissionAuditIsAccountScopedAndReadOnly(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	for _, host := range []string{"ann-host", "bob-host"} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO permission_resolutions
 (host,agent_id,permission_id,provider,mode,tool,status,message,attempted_at,received_at)
 VALUES($1,'a','p','claude','bypassPermissions','Bash','denied','rewrite',now(),now())`, host); err != nil {
			t.Fatal(err)
		}
	}
	for name, p := range map[string]*pgxpool.Pool{"ann": ann, "bob": bob} {
		got := strings1(t, p, "SELECT host FROM permission_resolutions")
		if len(got) != 1 || got[0] != name+"-host" {
			t.Fatal(name, got)
		}
		if _, err := p.Exec(ctx, "DELETE FROM permission_resolutions"); err == nil {
			t.Fatal("audit writable")
		}
	}
}

func TestDevboxReadinessReposSSHAndAvailability(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	var acct int64
	if err := d.Owner.QueryRow(ctx, `SELECT id FROM accounts WHERE username = 'ann'`).Scan(&acct); err != nil {
		t.Fatal(err)
	}

	// Insert an ephemeral host in verifying state: host_status must report availability='provisioning', available=false.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen, stream_id, connected, ephemeral, ssh_public_key, ssh_host_key, ssh_fingerprint, tailscale_ip)
		VALUES ('ephem-verify', now(), gen_random_uuid(), true, true, 'ssh-ed25519 AAAA', 'ssh-ed25519 BBBB', 'SHA256:abc', '192.0.2.1')`); err != nil {
		t.Fatalf("insert ephemeral host: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('ephem-verify', $1, 'h1', now())`, acct); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO devbox_instances
		(account_id, host_name, provider, hourly_usd, state, step, repos, ssh_host_key, ssh_fingerprint, readiness_json, hard_expires_at)
		VALUES ($1, 'ephem-verify', 'hetzner_auction', 0.2, 'verifying', 'verify', '[{"repo":"org/app"}]'::jsonb, 'ssh-ed25519 BBBB', 'SHA256:abc', '{"ok":false}'::jsonb, now() + interval '8 hours')`, acct); err != nil {
		t.Fatalf("insert verifying devbox: %v", err)
	}
	var avail bool
	var availability string
	if err := ann.QueryRow(ctx, `SELECT available, availability FROM host_status WHERE name = 'ephem-verify'`).Scan(&avail, &availability); err != nil {
		t.Fatalf("query host_status: %v", err)
	}
	if avail || availability != "provisioning" {
		t.Fatalf("verifying ephemeral host: available=%v availability=%q, want false provisioning", avail, availability)
	}

	// Once ready, host_status reports available=true, availability='available'.
	if _, err := d.Owner.Exec(ctx, `UPDATE devbox_instances SET state = 'ready', ready_at = now() WHERE host_name = 'ephem-verify'`); err != nil {
		t.Fatal(err)
	}
	if err := ann.QueryRow(ctx, `SELECT available, availability FROM host_status WHERE name = 'ephem-verify'`).Scan(&avail, &availability); err != nil {
		t.Fatal(err)
	}
	if !avail || availability != "available" {
		t.Fatalf("ready ephemeral host: available=%v availability=%q, want true available", avail, availability)
	}

	// Failed/deleted ephemeral devbox reports archived, not available.
	if _, err := d.Owner.Exec(ctx, `UPDATE devbox_instances SET state = 'failed' WHERE host_name = 'ephem-verify'`); err != nil {
		t.Fatal(err)
	}
	if err := ann.QueryRow(ctx, `SELECT available, availability FROM host_status WHERE name = 'ephem-verify'`).Scan(&avail, &availability); err != nil {
		t.Fatal(err)
	}
	if avail || availability != "archived" {
		t.Fatalf("failed ephemeral host: available=%v availability=%q, want false archived", avail, availability)
	}

	// host_repositories exposes origin_url from hosts.projects and deduplicates with workspaces.
	wantOrigin := "git@" + "github.com:org-b/my-repo.git"
	if _, err := d.Owner.Exec(ctx, `UPDATE hosts SET projects = jsonb_build_array(jsonb_build_object(
		'id','p1','name','my-repo','kind','git','directory','/home/someone/dev/org-a/my-repo','originUrl',$1::text
	)) WHERE name = 'ephem-verify'`, wantOrigin); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workspaces (host, id, name, kind, status, directory, project, project_root)
		VALUES ('ephem-verify', 'ws-1', 'my-repo', 'worktree', 'running', '/home/someone/dev/org-a/my-repo-wt', 'my-repo', '/home/someone/dev/org-a/my-repo')`); err != nil {
		t.Fatal(err)
	}
	var count int
	var originURL string
	if err := ann.QueryRow(ctx, `SELECT count(*), coalesce(max(origin_url), '') FROM host_repositories WHERE host = 'ephem-verify' AND directory = '/home/someone/dev/org-a/my-repo'`).Scan(&count, &originURL); err != nil {
		t.Fatalf("query host_repositories: %v", err)
	}
	if count != 1 || originURL != wantOrigin {
		t.Fatalf("host_repositories: count=%d origin_url=%q, want 1 and %q", count, originURL, wantOrigin)
	}
}

// ownPools are d's account pools outside dbtest's cache, as the server's are.
func ownPools(t *testing.T, d dbtest.DB) (*db.AccountRoles, string) {
	t.Helper()
	seed, _, _ := twoAccounts(t, d)
	role, err := seed.RoleName(1)
	if err != nil {
		t.Fatal(err)
	}
	d2 := dbtest.Reconnect(t, d)
	roles := db.NewAccountRoles(d2.Owner, d2.Readonly)
	t.Cleanup(roles.Close)
	return roles, role
}

func bothPools(t *testing.T, roles *db.AccountRoles, role string) (page, sql *pgxpool.Pool) {
	t.Helper()
	page, err := roles.Pool(ctx, role)
	if err != nil {
		t.Fatal(err)
	}
	if sql, err = roles.SQLPool(ctx, role); err != nil {
		t.Fatal(err)
	}
	return page, sql
}

func TestAnAccountHasAPagePoolAndASQLPool(t *testing.T) {
	t.Parallel()
	roles, role := ownPools(t, dbtest.New(t))
	page, sql := bothPools(t, roles, role)
	if page == sql {
		t.Fatal("pages and SQL share one pool")
	}
	if got := page.Config().MaxConns; got != 4 {
		t.Errorf("page pool has %d connections, want 4", got)
	}
	if got := sql.Config().MaxConns; got != 3 {
		t.Errorf("SQL pool has %d connections, want 3", got)
	}
	for name, p := range map[string]*pgxpool.Pool{"intelligence-page": page, "intelligence-sql": sql} {
		var user, app, readonly, timeout string
		if err := p.QueryRow(ctx, `SELECT session_user, current_setting('application_name'),
			current_setting('default_transaction_read_only'), current_setting('statement_timeout')`).Scan(&user, &app, &readonly, &timeout); err != nil {
			t.Fatal(err)
		}
		if user != role || app != name || readonly != "on" || timeout != "10s" {
			t.Errorf("%s: user %q, application_name %q, read-only %q, statement_timeout %q", name, user, app, readonly, timeout)
		}
		if got := strings1(t, p, "SELECT username FROM accounts"); len(got) != 1 || got[0] != "ann" {
			t.Errorf("%s reads accounts %v, want its own", name, got)
		}
	}
	if again, err := roles.SQLPool(ctx, role); err != nil || again != sql {
		t.Errorf("a second SQLPool = %p, %v, want the same pool", again, err)
	}
}

func TestClosingAccountRolesClosesBothPools(t *testing.T) {
	t.Parallel()
	roles, role := ownPools(t, dbtest.New(t))
	page, sql := bothPools(t, roles, role)
	roles.Close()
	for name, p := range map[string]*pgxpool.Pool{"page": page, "SQL": sql} {
		if err := p.Ping(ctx); err == nil {
			t.Errorf("the %s pool still answers after Close", name)
		}
	}
}

func TestALongWaitForAConnectionIsLoggedWithItsPool(t *testing.T) {
	t.Parallel()
	roles, role := ownPools(t, dbtest.New(t))
	var mu sync.Mutex
	var lines []string
	roles.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	logged := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(lines, "\n")
	}
	page, sql := bothPools(t, roles, role)
	for name, p := range map[string]*pgxpool.Pool{"page": page, "sql": sql} {
		mu.Lock()
		lines = nil
		mu.Unlock()
		var held []*pgxpool.Conn
		for range p.Config().MaxConns {
			c, err := p.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, c)
		}
		// a request that gives up waiting is logged as much as one that is served late
		waiting, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		_, err := p.Acquire(waiting)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("acquire from a full %s pool: %v", name, err)
		}
		if got := logged(); !strings.Contains(got, name+" pool") || !strings.Contains(got, "waited") || !strings.Contains(got, "gave up") {
			t.Errorf("a request that gave up on the %s pool logged %q", name, got)
		}
		mu.Lock()
		lines = nil
		mu.Unlock()
		release := time.AfterFunc(time.Second, held[0].Release)
		c, err := p.Acquire(ctx)
		release.Stop()
		if err != nil {
			t.Fatal(err)
		}
		if got := logged(); strings.Count(got, name+" pool") != 1 || strings.Contains(got, "gave up") {
			t.Errorf("a request served late by the %s pool logged %q", name, got)
		}
		c.Release()
		for _, c := range held[1:] {
			c.Release()
		}
	}
}
