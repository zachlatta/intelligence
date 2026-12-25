package db_test

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const followupsMigration = "20261227T1956_bot_followups.sql"

// The table of promises only adds. Every relation the server before it knows has the columns, defaults, constraints,
// indexes and triggers it had, so what that server writes goes in as before, also with a promise open beside it.
func TestFollowupsMigrationOnlyAdds(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	one := func(sql string) (v string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, sql).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, followupsMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	const schema = `SELECT string_agg(x, E'\n' ORDER BY x) FROM (
		SELECT table_name || '.' || column_name || ' ' || data_type || ' ' || is_nullable || ' ' || coalesce(column_default, '') AS x FROM information_schema.columns WHERE table_schema = 'public' AND table_name <> 'bot_followups'
		UNION ALL SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND tablename <> 'bot_followups'
		UNION ALL SELECT conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace = 'public'::regnamespace AND conrelid::regclass::text <> 'bot_followups'
		UNION ALL SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal AND tgrelid::regclass::text <> 'bot_followups') s`
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'helper', 'Helper', 'claude', 'm', 'claude', 'm')`)
	exec(`INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT 1, id, true FROM bots`)
	was := one(schema)
	upTo := shippedMigrations(t, followupsMigration) // and this one, not what later ones change
	sql, err := fs.ReadFile(db.MigrationDir(), followupsMigration)
	if err != nil {
		t.Fatal(err)
	}
	upTo[followupsMigration] = &fstest.MapFile{Data: sql}
	if err := db.MigrateFrom(ctx, d.Owner, upTo); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if got := one(schema); got != was {
		t.Errorf("the migration changed what was there:\n%s\nwas:\n%s", got, was)
	}
	message := `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT 1, bot_id, id, 'user', 'owner', 'x', 'Book the picnic' FROM bot_threads`
	exec(message)
	exec(`INSERT INTO bot_followups (account_id, bot_id, asked_message_id, promise_message_id, due_at) SELECT 1, bot_id, id, id, now() FROM bot_messages`)
	exec(message) // the server before it goes on, and may delete what a promise is about
	exec(`UPDATE bots SET status = 'archived', deleted_at = now()`)
	exec(`DELETE FROM bot_messages`)
	if n := one(`SELECT count(*)::text FROM bot_followups`); n != "0" {
		t.Errorf("%s promises are left about nothing", n)
	}
	if one(`SELECT (SELECT relrowsecurity FROM pg_class WHERE oid = 'bot_followups'::regclass)::text`) != "true" {
		t.Error("bot_followups has no row-level security")
	}
}

// Each account reads its own promises alone, and writes none.
func TestFollowupsShowOnlyTheAccountsOwn(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	seedTopic(t, d, 1)
	for _, sql := range []string{
		`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT account_id, bot_id, id, 'user', 'owner', 'x', 'Book the picnic' FROM bot_threads LIMIT 1`,
		`INSERT INTO bot_followups (account_id, bot_id, asked_message_id, promise_message_id, due_at) SELECT account_id, bot_id, id, id, now() FROM bot_messages`,
	} {
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	var a, b int
	if err := ann.QueryRow(ctx, `SELECT count(*) FROM bot_followups`).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err := bob.QueryRow(ctx, `SELECT count(*) FROM bot_followups`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	if a != 1 || b != 0 {
		t.Errorf("the accounts read %d and %d promises, want 1 and 0", a, b)
	}
	if _, err := ann.Exec(ctx, `UPDATE bot_followups SET due_at = now()`); err == nil {
		t.Error("the read-only role can write")
	}
}
