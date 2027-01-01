package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// oldNotices is rows of each of the twelve tables that notices takes over, with the odd values they can have.
const oldNotices = `
INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader'), (2, 'bob', 'x', 'bob_reader') ON CONFLICT (id) DO NOTHING;
INSERT INTO hosts (name, last_seen) VALUES ('host-1', now()), ('host-2', now()), ('host-3', now());
INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', 1, 'k1', now()), ('host-2', 2, 'k2', now());
INSERT INTO bots (id, account_id, slug, name, provider, model, bg_provider, bg_model) VALUES ('00000000-0000-4000-8000-00000000000b', 1, 'chief', 'Chief', 'claude', 'm', 'claude', 'm');
INSERT INTO bot_threads (id, account_id, bot_id, is_default) VALUES ('00000000-0000-4000-8000-00000000000c', 1, '00000000-0000-4000-8000-00000000000b', true);
INSERT INTO bot_messages (id, account_id, bot_id, thread_id, role, origin_class, body, created_at)
	SELECT n, 1, '00000000-0000-4000-8000-00000000000b', '00000000-0000-4000-8000-00000000000c', 'bot', 'bot', 'words', '2024-01-02 10:00Z' FROM generate_series(1, 2) n;
INSERT INTO bot_reads (account_id, bot_id, last_read_message_id, updated_at) VALUES (1, '00000000-0000-4000-8000-00000000000b', 1, '2024-01-02 10:30Z');
INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ('00000000-0000-4000-8000-00000000000a', 1, 'Tend', 1, now(), now());
INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ('00000000-0000-4000-8000-00000000000a', 1, 1, '{}', now());
INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
	SELECT ('00000000-0000-4000-8000-0000000000f' || n)::uuid, 1, '00000000-0000-4000-8000-00000000000a', 1, 'host-1', 'Beds', 'x', 'failed', now(), now() FROM generate_series(1, 3) n;
INSERT INTO notification_events (id, account_id, kind, conversation_id, conversation_title, title, body, url, tag, actions, urgency, alert_level, message_id,
		card_kind, card_id, card_revision, card_closed_at, ask_event_id, ask_escalated, created_at) VALUES
	(11, 1, 'bot_reply', 'bot-00000000-0000-4000-8000-00000000000b', 'Chief', 'T', 'read', '/', 'bot', '[]', 'normal', '', 1, NULL, NULL, NULL, NULL, NULL, false, '2024-01-02 10:00Z'),
	(12, 1, 'bot_alert', 'bot-00000000-0000-4000-8000-00000000000b', 'Chief', 'T', 'unread', '/', '', '[]', 'urgent', 'emergency', 2, NULL, NULL, NULL, NULL, NULL, false, '2024-01-02 10:00Z'),
	(13, 1, 'workflow_ask', 'workflow-00000000-0000-4000-8000-0000000000f1', 'Beds', 'T', 'b', '/', '', '[{"url": "/api/x"}]', 'low', '', 0, 'run', '00000000-0000-4000-8000-0000000000f1', 7, now(), 7, false, now()),
	(14, 1, 'workflow_ask', 'workflow-00000000-0000-4000-8000-0000000000f1', 'Beds', 'T', 'b', '/', '', '[]', 'normal', '', 0, NULL, NULL, NULL, NULL, 7, true, now()),
	(15, 1, 'workflow_failed', 'workflow-gone', '', '', '', '', '', '[]', 'normal', '', 0, NULL, NULL, NULL, NULL, NULL, false, now()),
	(16, 1, 'bot_alert', 'bot-00000000-0000-4000-8000-00000000000b', 'Chief', 'Chief: box: Power', 'out', '/', '', '[]', 'urgent', '', 0, NULL, NULL, NULL, NULL, NULL, false, '2024-01-03 10:00Z'),
	(17, 2, 'host_alert', 'host-silent-host-2', 'host-2', 'T', 'b', '/bots', '', '[]', 'normal', '', 0, NULL, NULL, NULL, NULL, NULL, false, now());
INSERT INTO bot_alert_keys (id, account_id, bot_id, device_name, key_prefix, key_hash, created_at, expires_at)
	VALUES ('00000000-0000-4000-8000-0000000000c1', 1, '00000000-0000-4000-8000-00000000000b', 'box', 'p', repeat('a', 64), now(), now() + interval '1 day');
INSERT INTO bot_alert_deliveries (account_id, key_id, bot_id, idempotency_key, notification_event_id, urgency, title, body, created_at) VALUES
	(1, '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-00000000000b', 'a:b%_1', 16, 'urgent', 'Power', 'out', '2024-01-03 10:00Z'),
	(1, '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-00000000000b', 'lost', NULL, 'normal', 'T', 'b', '2024-01-03 11:00Z');
INSERT INTO devbox_budget_alerts VALUES (1, '2026-12', 50, 0.1::float8 + 0.2::float8, 1e-300, now()), (1, '2026-12', 80, 'Infinity', 'NaN', now());
INSERT INTO ended_run_digests (account_id, day, checked_at, event_id, dropped_run_ids) VALUES (1, '2026-12-30', now(), 15, '{00000000-0000-4000-8000-0000000000f1}'),
	(1, '2026-12-29', now(), NULL, '{}'), (1, '2026-12-28', now(), NULL, NULL);
INSERT INTO gateway_health_alerts (account_id, last_heartbeat_at, live_tokens, opened_at, recovered_at, notify_error) VALUES (1, now(), 3, now(), now(), 'refused'), (1, now(), 0, now(), NULL, '');
INSERT INTO host_silence_alerts (host, kind, last_seen, opened_at, active_runs, notify, alert_text, alert_sent_at, alert_attempts, next_attempt_at, recovered_at, recovery_text, recovery_sent_at, alert_event_id) VALUES
	('host-1', 'silent', '2024-01-02 10:00:00.123456Z', now(), 3, true, E'Host down\nIt is silent.\nStill.', now(), 2, NULL, now(), E'Back\nNow.', now(), NULL),
	('host-1', 'daemon', now(), now(), 0, true, '', NULL, 1, now(), NULL, '', NULL, NULL),
	('host-2', 'silent', now(), now(), 0, false, '', NULL, 0, NULL, NULL, '', NULL, 17),
	('host-3', 'silent', now(), now(), 0, false, '', NULL, 0, NULL, NULL, '', NULL, NULL);
INSERT INTO model_quota_alerts (account_id, host, since, opened_at, tokens, blocked_runs, run_ids, notify, recovered_at) VALUES
	(1, 'host-1', now(), now(), '{a,"b\"c,d"}', 1, '{00000000-0000-4000-8000-0000000000f1}', true, NULL), (1, 'host-1', now(), now(), '{}', 0, '{}', false, now());
INSERT INTO signoff_digests (id, account_id, sent_at, run_ids, closed_at) VALUES (40, 1, now(), '{00000000-0000-4000-8000-0000000000f1}', NULL);
INSERT INTO workflow_run_dependency_alerts (run_id, account_id, workflow_id, title, reason, notify) VALUES
	('00000000-0000-4000-8000-0000000000f1', 1, '00000000-0000-4000-8000-00000000000a', 'Beds', 'It waits.', true);
INSERT INTO workflow_run_failure_alerts (run_id, account_id, workflow_id, title, error, notify, alert_text, alert_sent_at) VALUES
	('00000000-0000-4000-8000-0000000000f1', 1, '00000000-0000-4000-8000-00000000000a', 'Beds', 'No hose', true, E'T\nB', now()),
	('00000000-0000-4000-8000-0000000000f2', 1, '00000000-0000-4000-8000-00000000000a', 'Beds', 'Stalled, still open: no hose', false, '', NULL);
INSERT INTO whats_new (id, released_on, title, summary, position, published_at) VALUES ('pear', '2026-01-02', 'Pear', 'It is.', 0, '2026-01-03 04:05Z');
INSERT INTO whats_new_seen (account_id, entry_id, seen_at) VALUES (1, 'pear', '2026-01-04 05:06Z');`

// What the twelve tables said is in notices, each row with its kind, its key and its state, and a device goes on
// from where it was. The migration compares every field itself.
func TestNoticesTakeOverTheOldTables(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "20270101T1022_notices.sql")
	if _, err := d.Owner.Exec(ctx, oldNotices); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(concat_ws(' ', account_id, CASE WHEN stream_id = id THEN '#' || id END, kind, status, coalesce(dedupe_key, '-'), coalesce(incident_key, '-'),
			host, nullif(title, ''), CASE WHEN bot_id IS NOT NULL THEN 'bot' END, CASE WHEN run_id IS NOT NULL THEN 'run' END, CASE WHEN read_at IS NOT NULL THEN 'read' END, CASE WHEN cleared_at IS NOT NULL THEN 'over' END),
			E'\n' ORDER BY kind COLLATE "C", id) FROM notices`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	const key, run = "00000000-0000-4000-8000-0000000000c1", "00000000-0000-4000-8000-0000000000f"
	want := strings.Join([]string{
		"1 #12 bot_alert sent - - T bot",
		"1 #16 bot_alert sent device:" + key + ":a:b%_1 - Chief: box: Power bot",
		"1 bot_alert sent device:" + key + ":lost - bot",
		"1 #11 bot_reply sent - - T bot read",
		"1 devbox_budget sent devbox_budget:2026-12:50 -",
		"1 devbox_budget sent devbox_budget:2026-12:80 -",
		"1 gateway_down sent - gateway-down over",
		"1 gateway_down sent - gateway-down",
		"2 #17 host_alert sent - - T",
		"1 host_engine_down held - host_engine_down:host-1 host-1",
		"1 host_silent sent - host_silent:host-1 host-1 Host down over",
		"2 host_silent suppressed - host_silent:host-2 host-2",
		"1 model_quota held - quota:host-1 host-1",
		"1 model_quota suppressed - quota:host-1 host-1 over",
		"1 release_note in_app release_note:pear - Pear read",
		"2 release_note in_app release_note:pear - Pear",
		"1 run.blocked held run.blocked:" + run + "1 - run",
		"1 run.failed sent run.failed:" + run + "1 - T run",
		"1 run.stalled suppressed run.failed:" + run + "2 - run",
		"1 runs.ended moot runs.ended:2026-12-28 -",
		"1 runs.ended moot runs.ended:2026-12-29 -",
		"1 runs.ended sent runs.ended:2026-12-30 -",
		"1 signoff_digest sent - -",
		"1 #13 workflow_ask sent ask:7 - T run over",
		"1 #14 workflow_ask sent - - T run",
		"1 #15 workflow_failed sent - -",
	}, "\n")
	if got != want {
		t.Errorf("notices:\n%s\nwant:\n%s", got, want)
	}

	// The next one comes after every id a phone, or a digest's notice on screen, can have.
	var next int64
	if err := d.Owner.QueryRow(ctx, `SELECT min(id) FROM notices WHERE stream_id IS NULL`).Scan(&next); err != nil || next <= 40 {
		t.Errorf("the first new id is %d (%v), want one over 40", next, err)
	}
}

// A row that would come out different stops the migration, and leaves the old tables as they are.
func TestNoticesStopOnARowThatDiffers(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "20270101T1022_notices.sql")
	if _, err := d.Owner.Exec(ctx, oldNotices+`UPDATE bot_alert_deliveries SET body = 'something else' WHERE notification_event_id = 16;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, d.Owner); err == nil || !strings.Contains(err.Error(), "2 of bot_alert_deliveries differ") {
		t.Fatalf("migration: %v, want it to stop on the delivery that differs", err)
	}
	var made bool
	if err := d.Owner.QueryRow(ctx, `SELECT to_regclass('notices') IS NOT NULL OR (SELECT count(*) FROM notification_events) <> 7`).Scan(&made); err != nil || made {
		t.Fatalf("the migration that stopped left something (%v)", err)
	}
}
