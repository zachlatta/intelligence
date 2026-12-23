package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Notices from before a notice knew its message get it from their link, so that the first replay to
// an updated phone has the unread ones and not the read ones.
func TestNotificationReadsMigrationLinksPastNoticesToTheirMessages(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "20261223T2153_notification_event_reads.sql")); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING;
		INSERT INTO bots (id, account_id, slug, name, provider, model, bg_provider, bg_model) VALUES ('00000000-0000-4000-8000-00000000000b', 1, 'chief', 'Chief', 'claude', 'opus', 'claude', 'haiku');
		INSERT INTO bot_threads (id, account_id, bot_id, is_default) SELECT '00000000-0000-4000-8000-00000000000c', 1, id, true FROM bots;
		INSERT INTO bot_messages (id, account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
			SELECT n, 1, bot_id, id, CASE n WHEN 1 THEN 'user' ELSE 'bot' END, CASE n WHEN 1 THEN 'owner' ELSE 'bot' END, 'x', 'words', timestamptz '2024-01-02 10:00Z' + n * interval '1 minute'
			FROM bot_threads, generate_series(1, 4) n;
		INSERT INTO bot_turns (id, account_id, bot_id, thread_id, lane_id, kind, status, created_by, host, trigger_message_id, created_at, finished_at)
			SELECT '00000000-0000-4000-8000-00000000000d', 1, bot_id, id, id, 'message', 'succeeded', 'owner', 'host-1', 1, '2024-01-02 10:01Z', '2024-01-02 10:02Z' FROM bot_threads;
		UPDATE bot_messages SET turn_id = '00000000-0000-4000-8000-00000000000d' WHERE id = 2;
		INSERT INTO bot_reads (account_id, bot_id, last_read_message_id, updated_at) SELECT 1, id, 3, '2024-01-02 10:30Z' FROM bots;
		INSERT INTO notification_events (id, account_id, kind, conversation_id, conversation_title, title, body, url, created_at)
			SELECT x.id, 1, x.kind, 'bot-00000000-0000-4000-8000-00000000000b', 'Chief', 'T', 'b', x.url, x.at::timestamptz
			FROM (VALUES (11, 'bot_alert', '/bots/chief?message=1', '2024-01-02 10:01:30Z'),       -- sent in the turn: its message 2 is read
			             (12, 'bot_reply', '/bots/chief?message=3', '2024-01-02 10:03:01Z'),       -- a read reply
			             (13, 'bot_reply', '/bots/chief?thread=x&message=4', '2024-01-02 10:04:01Z'), -- an unread reply
			             (14, 'bot_alert', '/bots/chief?message=2', '2024-01-02 10:02:30Z'),       -- about something later than its link
			             (15, 'bot_alert', '/bots/chief', '2024-01-02 10:03:30Z')) x(id, kind, url, at)`)
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	var links, read string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(id || ':' || message_id || CASE WHEN turn_id IS NULL THEN '' ELSE '+turn' END, ' ' ORDER BY id),
		(SELECT string_agg(event_id::text, ' ' ORDER BY event_id) FROM notification_event_reads) FROM notification_events`).Scan(&links, &read); err != nil {
		t.Fatal(err)
	}
	if want := "11:0+turn 12:3 13:4 14:0+turn 15:0"; links != want {
		t.Errorf("links = %s, want %s", links, want)
	}
	if want := "11 12"; read != want {
		t.Errorf("read = %s, want %s", read, want)
	}
}
