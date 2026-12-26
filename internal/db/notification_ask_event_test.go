package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The asks told of before a notice named its ask are linked to it, so that one still open as the server is
// updated does not alert again, and one that had alerted twice does not stop the migration.
func TestNotificationAskMigrationLinksPastAlertsToTheirAsks(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "20261227T1031_notification_ask_event.sql")); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING;
		INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ('00000000-0000-4000-8000-00000000000a', 1, 'Tend', 1, now(), now());
		INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ('00000000-0000-4000-8000-00000000000a', 1, 1, '{}', now());
		INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
			VALUES ('00000000-0000-4000-8000-00000000000b', 1, '00000000-0000-4000-8000-00000000000a', 1, 'host-1', 'Beds', 'x', 'waiting', now(), now());
		INSERT INTO workflow_run_events (id, run_id, account_id, at, kind, text) OVERRIDING SYSTEM VALUE
			SELECT x.id, '00000000-0000-4000-8000-00000000000b', 1, x.at::timestamptz, x.kind, 'words'
			FROM (VALUES (1, 'ask', '2024-01-02 10:00Z'), (2, 'reply', '2024-01-02 11:00Z'), (3, 'ask', '2024-01-02 12:00Z')) x (id, kind, at);
		INSERT INTO notification_events (id, account_id, kind, conversation_id, conversation_title, title, body, url, created_at)
			SELECT x.id, 1, x.kind, x.conv, 'Beds', 'T', 'b', '/', x.at::timestamptz
			FROM (VALUES (11, 'workflow_ask', 'workflow-00000000-0000-4000-8000-00000000000b', '2024-01-02 10:00Z'),
			             (12, 'workflow_ask', 'workflow-00000000-0000-4000-8000-00000000000b', '2024-01-02 10:30Z'), -- the same ask again
			             (13, 'workflow_ask', 'workflow-00000000-0000-4000-8000-00000000000b', '2024-01-02 12:00:01Z'),
			             (14, 'workflow_ask', 'workflow-gone', '2024-01-02 12:30Z'),
			             (15, 'workflow_failed', 'workflow-00000000-0000-4000-8000-00000000000b', '2024-01-02 13:00Z')) x (id, kind, conv, at)`)
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatalf("migration: %v", err)
	}
	var links string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(id || ':' || coalesce(ask_event_id::text, '-'), ' ' ORDER BY id) FROM notification_events WHERE NOT ask_escalated`).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if want := "11:1 12:- 13:3 14:- 15:-"; links != want {
		t.Errorf("asks of the notices = %s, want %s", links, want)
	}
}
