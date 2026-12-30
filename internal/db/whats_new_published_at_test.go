package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Notes already listed get the time they first reached main, those of the first list keep their day,
// and one the migration does not know is new now, whatever its typed day. Who has seen what stays, and the server before it can still sync.
func TestWhatsNewPublishedAtMigration(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_whats_new_published_at.sql")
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
	// what the server before the migration writes when it starts
	const sync = `INSERT INTO whats_new (id, released_on, title, summary, media_url, media_alt, position) VALUES
		('unknown-b', '2026-11-20', 'B', 'b', '', '', 3), ('unknown-a', '2026-11-20', 'A', 'a', '', '', 4),
		('bots-one-tap-signoff', '2026-12-29', 'S', 's', '', '', 1), ('bots-review-panel', '2026-12-29', 'R', 'r', '', '', 2),
		('whats-new', '2026-11-10', 'W', 'w', '', '', 5), ('mcp', '2026-11-10', 'M', 'm', '', '', 6)
		ON CONFLICT (id) DO UPDATE SET released_on = excluded.released_on, title = excluded.title, position = excluded.position`
	exec(sync)
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	exec(`INSERT INTO whats_new_seen (account_id, entry_id, seen_at) SELECT 1, id, '2026-12-29 20:00+00' FROM whats_new`)
	const seen = `SELECT string_agg(s::text, ' ' ORDER BY entry_id) FROM whats_new_seen s`
	was := one(seen)

	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	if got := one(seen); got != was {
		t.Errorf("seen rows changed:\n%s\nwas:\n%s", got, was)
	}
	const order = `SELECT string_agg(id || ' ' || CASE WHEN published_at > now() - interval '1 hour' THEN 'now'
		ELSE to_char(published_at AT TIME ZONE 'utc', 'YYYY-MM-DD HH24:MI:SS') END, ', ' ORDER BY published_at DESC, position, id) FROM whats_new`
	want := "unknown-b now, unknown-a now, bots-one-tap-signoff 2026-12-29 19:17:16, bots-review-panel 2026-12-29 15:35:16, whats-new 2026-11-10 10:00:00, mcp 2026-11-10 10:00:00"
	if got := one(order); got != want {
		t.Errorf("order:\n%s\nwant:\n%s", got, want)
	}

	// after a rollback the server before it syncs again, with a note of its own
	exec(sync)
	exec(`INSERT INTO whats_new (id, released_on, title, summary, media_url, media_alt, position) VALUES ('fresh', '2026-01-01', 'F', 'f', '', '', 9)`)
	if got := one(order); !strings.HasPrefix(got, "fresh now, ") || !strings.HasSuffix(got, want) {
		t.Errorf("order after the old server's sync:\n%s", got)
	}
	// the unseen list has the time too, and still reads as the account that asks
	if got := one(`SELECT string_agg(id, ' ') FROM whats_new_unseen WHERE published_at > now() - interval '1 hour'`); !strings.Contains(got, "fresh") {
		t.Errorf("unseen: %q", got)
	}
	if got := one(`SELECT reloptions::text FROM pg_class WHERE relname = 'whats_new_unseen'`); got != "{security_invoker=true}" {
		t.Errorf("whats_new_unseen has the options %s", got)
	}
}
