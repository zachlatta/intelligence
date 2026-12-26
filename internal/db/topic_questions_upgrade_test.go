package db_test

import (
	"io/fs"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// topicQuestionsMigration has a topic remember the messages that ask the owner.
const topicQuestionsMigration = "20261225T2243_topic_questions.sql"

// A topic that waits when the server is upgraded gets its question: the bot's message it has waited since, or,
// where none has that very time, the newest of a bot's before it.
func TestTopicsThatWaitGetTheirQuestion(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, topicQuestionsMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	b, err := fs.ReadFile(db.MigrationDir(), topicQuestionsMigration)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_ann') ON CONFLICT DO NOTHING`,
		`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'fern', 'Fern', 'claude', 'm', 'claude', 'm')`,
		`INSERT INTO comms_channels (account_id, slug, name) VALUES (1, 'garden', 'Garden')`,
		`INSERT INTO comms_topics (account_id, channel_id, title, status, waiting_since) SELECT 1, id, v.title, v.status, v.since::timestamptz FROM comms_channels,
			(VALUES ('exact', 'waiting_owner', '2026-01-01 10:00Z'), ('near', 'waiting_owner', '2026-01-01 10:30Z'), ('none', 'waiting_owner', '2026-01-01 08:00Z'), ('open', 'open', NULL)) v(title, status, since)`,
		`INSERT INTO comms_messages (account_id, topic_id, sender_type, sender_bot_id, body, created_at) SELECT 1, t.id, 'bot', b.id, v.body, v.at::timestamptz FROM comms_topics t, bots b,
			(VALUES ('Earlier', '2026-01-01 09:00Z'), ('Cedar or pine?', '2026-01-01 10:00Z'), ('Noted.', '2026-01-01 11:00Z')) v(body, at) ORDER BY t.id, v.at`,
		string(b),
	} {
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatalf("%.60s: %v", q, err)
		}
	}
	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(t.title || ': ' || coalesce((SELECT string_agg(m.body, ', ') FROM comms_messages m WHERE m.id = ANY(t.asking_message_ids)), '-'), '; ' ORDER BY t.title) FROM comms_topics t`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "exact: Cedar or pine?; near: Cedar or pine?; none: -; open: -"; got != want {
		t.Errorf("the questions are %q, want %q", got, want)
	}
}
