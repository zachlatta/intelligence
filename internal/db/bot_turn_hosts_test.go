package db_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Where bots already are may go on running them after the upgrade, and nowhere else: not a host that only took a
// few turns while the usual one was away, not one that never ran any, and not another account's. No bot moves by it.
func TestBotsStayWhereTheyAreAcrossTheHostChoiceUpgrade(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "20261227T0553_bot_turn_hosts.sql")); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'one', 'x', 'one_reader'), (2, 'two', 'x', 'two_reader') ON CONFLICT (id) DO NOTHING`)
	exec(`INSERT INTO hosts (name, last_seen) SELECT name, now() FROM unnest(ARRAY['host-main', 'host-spare', 'host-idle', 'host-pinned', 'host-was-pinned', 'host-routine', 'host-old-routine', 'host-two', 'host-gone']) name`)
	exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) SELECT name, CASE WHEN name = 'host-two' THEN 2 ELSE 1 END, name || '-h', now() FROM hosts WHERE name <> 'host-gone'`)
	exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, host, deleted_at, status) VALUES
		(1, 'alpha', 'Alpha', 'claude', 'm', 'claude', 'm', '', NULL, 'active'), (1, 'beta', 'Beta', 'claude', 'm', 'claude', 'm', 'host-pinned', NULL, 'active'),
		(1, 'old', 'Old', 'claude', 'm', 'claude', 'm', 'host-was-pinned', now(), 'archived'), (2, 'gamma', 'Gamma', 'claude', 'm', 'claude', 'm', '', NULL, 'active')`)
	exec(`INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT account_id, id, true FROM bots`)
	turns := func(slug, host, n string) {
		t.Helper()
		exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, finished_at)
			SELECT b.account_id, b.id, t.id, 'message', 'succeeded', '` + host + `', now() FROM bots b JOIN bot_threads t ON t.bot_id = b.id, generate_series(1, ` + n + `) WHERE b.slug = '` + slug + `'`)
	}
	turns("alpha", "host-main", "5")
	turns("alpha", "host-spare", "2")
	turns("alpha", "host-gone", "9") // no host of the account's any more
	turns("gamma", "host-two", "1")
	exec(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, every_seconds, host, status) SELECT 1, id, r.name, 'Look', 86400, r.host, r.status
		FROM bots, (VALUES ('Look', 'host-routine', 'active'), ('Looked', 'host-old-routine', 'ended')) r (name, host, status) WHERE slug = 'alpha'`)

	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	rows, err := d.Owner.Query(ctx, `SELECT name FROM hosts WHERE bot_turns_allowed ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if got := strings.Join(allowed, " "); err != nil || got != "host-main host-pinned host-routine host-two" {
		t.Errorf("allowed: %s (%v)", got, err)
	}
	var moving int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM bots WHERE NOT keep_host`).Scan(&moving); err != nil || moving != 0 {
		t.Errorf("%d bots may be moved (%v)", moving, err)
	}
	// what comes after it: a new host waits to be allowed, and a new bot goes where there is room
	exec(`INSERT INTO hosts (name, last_seen) VALUES ('host-new', now())`)
	exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'new', 'New', 'claude', 'm', 'claude', 'm')`)
	var ok bool
	if err := d.Owner.QueryRow(ctx, `SELECT NOT (SELECT bot_turns_allowed FROM hosts WHERE name = 'host-new') AND NOT (SELECT keep_host FROM bots WHERE slug = 'new')`).Scan(&ok); err != nil || !ok {
		t.Errorf("a new host is allowed, or a new bot stays (%v)", err)
	}
}
