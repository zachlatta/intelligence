package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The files that are near the limit when the server is upgraded are noted, so their bots are told before they
// pass it; not a copy under conflicts/, a smaller file or an archived bot's.
func TestBotUnsavedFilesMigrationNotesFilesNearTheLimit(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	must := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	must(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "20261226T0413_bot_unsaved_files.sql")); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	must(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	for slug, deleted := range map[string]bool{"live": false, "archived": true} {
		must(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, status, deleted_at) VALUES (1, $1, 'Helper', 'claude', 'm', 'claude', 'm', CASE WHEN $2 THEN 'archived' ELSE 'active' END, CASE WHEN $2 THEN now() END)`, slug, deleted)
		for path, size := range map[string]int{"MEMORY.md": 200 << 10, "USER.md": 200<<10 - 1, "conflicts/a.md": 250 << 10} {
			must(`INSERT INTO bot_files (account_id, bot_id, path, content, sha256, origin_class) SELECT 1, id, $2, $3, repeat('a', 64), 'bot' FROM bots WHERE slug = $1`, slug, path, strings.Repeat("x", size))
		}
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT coalesce(string_agg(b.slug || ' ' || u.path || ' ' || u.reason || ' ' || u.size_bytes, ', '), '') FROM bot_unsaved_files u JOIN bots b ON b.id = u.bot_id`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "live MEMORY.md near_limit 204800" {
		t.Errorf("noted %q, want the live bot's large file only", got)
	}
}
