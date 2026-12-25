package db_test

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// firstPreferredModelMigration is the first of the migrations that came with preferred models.
const firstPreferredModelMigration = "20261222T2316_model_group_reserve.sql"

// Upgrading a database that already has the waiting goals, senders and unread messages in bot_status
// adds prefer_model and bg_prefer_model at its end: no column is lost, moved or of another type. A
// bot there keeps every setting, with its group first. bot_message_senders keeps its columns.
func TestPreferredModelMigrationsOnlyAppendToBotStatus(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, firstPreferredModelMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING;
		INSERT INTO model_groups (id, account_id, name, token) VALUES ('00000000-0000-4000-8000-000000000001', 1, 'Main', 'main_model');
		INSERT INTO bots (account_id, slug, name, provider, model, thinking, bg_provider, bg_model, model_group_id)
			VALUES (1, 'chief', 'Chief', 'claude', 'opus', 'high', 'claude', 'haiku', '00000000-0000-4000-8000-000000000001');
		INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT 1, id, true FROM bots;
		INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT 1, bot_id, id, 'bot', 'bot', 'x', 'News' FROM bot_threads`); err != nil {
		t.Fatal(err)
	}
	columns := func(view string) []string {
		t.Helper()
		rows, err := d.Owner.Query(ctx, `SELECT attname || ' ' || format_type(atttypid, atttypmod) FROM pg_attribute
			WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped ORDER BY attnum`, view)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	rowsNow := func() (out string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, `SELECT (to_jsonb(b) - '{prefer_model,bg_prefer_model,model_changed_at,bg_model_changed_at,owner_main,stall_told_at,legacy_prompt,comms_wakes_enabled,allow_emergency_notices,avatar_shape,avatar_color,reflect_enabled,reflect_every_hours,last_reflected_at}'::text[])::text
				|| (to_jsonb(s) - '{prefer_model,bg_prefer_model,owner_main,background_thread_id,background_turns,main_queued_turns,main_turn_status,legacy_prompt,allow_emergency_notices,avatar_shape,avatar_color,reflect_enabled,reflect_every_hours,last_reflected_at,last_reflect_turn_id,last_reflect_status,last_reflect_summary,last_reflect_at}'::text[])::text FROM bots b JOIN bot_status s ON s.id = b.id`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before, senders, row := columns("bot_status"), columns("bot_message_senders"), rowsNow()
	if !slices.Contains(before, "waiting_goal_question text") || slices.Contains(before, "prefer_model boolean") {
		t.Fatalf("the previous bot_status = %v", before)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if got, want := columns("bot_status"), append(before, "prefer_model boolean", "bg_prefer_model boolean"); len(got) < len(want) || !slices.Equal(got[:len(want)], want) { // later ones append theirs
		t.Errorf("bot_status = %v\nwant %v", got, want)
	}
	if got := columns("bot_message_senders"); len(senders) == 0 || !slices.Equal(got, senders) {
		t.Errorf("bot_message_senders = %v\nwant %v", got, senders)
	}
	if got := rowsNow(); got != row {
		t.Errorf("the bot changed: %s\nwas %s", got, row)
	}
	var groupFirst bool
	if err := d.Owner.QueryRow(ctx, `SELECT NOT prefer_model AND NOT bg_prefer_model AND model_changed_at IS NULL AND bg_model_changed_at IS NULL FROM bots`).Scan(&groupFirst); err != nil || !groupFirst {
		t.Errorf("the bot prefers its model, or its settings count as changed (%v)", err)
	}
}
