package db_test

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Upgrading a server whose bot is mid-turn, with a turn queued behind it, a routine waiting and an
// open goal: each turn gets its lane, the goal keeps its thread, and nothing read elsewhere (the
// personal data warehouse reads these tables by column) is dropped or retyped. Then a revert: the
// older server's inserts still work on the new schema, and its one-turn-per-bot index can come back
// only once no bot has two turns at work.
func TestBotLanesMigrationUpgradesALiveBotAndCanBeReverted(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "20261222T1527_bot_turn_lanes.sql")
	exec := func(sql string, args ...any) error {
		_, err := d.Owner.Exec(ctx, sql, args...)
		return err
	}
	must := func(sql string, args ...any) {
		t.Helper()
		if err := exec(sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	id := func(sql string, args ...any) (v string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	columns := func() map[string]string {
		t.Helper()
		rows, err := d.Owner.Query(ctx, `SELECT table_name || '.' || column_name, data_type FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name IN ('bots', 'bot_turns', 'bot_messages', 'transcript_entries', 'bot_status', 'bot_goals', 'bot_threads')`)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		var name, typ string
		if _, err := pgx.ForEachRow(rows, []any{&name, &typ}, func() error { out[name] = typ; return nil }); err != nil {
			t.Fatal(err)
		}
		return out
	}

	before := columns()
	for _, c := range []string{"host", "agent_id", "seq_start", "seq_end", "turn_id", "provider", "at", "item", "kind", "tool", "status", "text", "received_at"} {
		if before["transcript_entries."+c] == "" {
			t.Errorf("transcript_entries.%s is gone: the warehouse reads it", c)
		}
	}
	must(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	bot := id(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'helper', 'Helper', 'claude', 'm', 'claude', 'm') RETURNING id::text`)
	main := id(`INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, bot)
	routine := id(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, cron) VALUES (1, $1, 'Digest', 'Sum up', '0 9 * * *') RETURNING id::text`, bot)
	goal := id(`INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, created_by) VALUES (1, $1, $2, 'Plan', 'Plan it', 'active', 'owner') RETURNING id::text`, bot, main)
	running := id(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, goal_id, goal_round, status, host, agent_id, started_at)
		VALUES (1, $1, $2, 'goal', $3, 1, 'running', 'host-1', 'agent-1', now()) RETURNING id::text`, bot, main, goal)
	queued := id(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind) VALUES (1, $1, $2, 'message') RETURNING id::text`, bot, main)
	due := id(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id) VALUES (1, $1, $2, 'routine', $3) RETURNING id::text`, bot, main, routine)

	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	after := columns()
	for name, typ := range before {
		if after[name] != typ {
			t.Errorf("%s was %s and is now %q", name, typ, after[name])
		}
	}
	for turn, lane := range map[string]string{running: main, queued: main, due: routine} {
		if got := id(`SELECT lane_id::text FROM bot_turns WHERE id = $1 AND thread_id = $2 AND NOT own_folder`, turn, main); got != lane {
			t.Errorf("turn %s has lane %s, want %s", turn, got, lane)
		}
	}
	if got := id(`SELECT thread_id::text FROM bot_goals WHERE id = $1 AND status = 'active'`, goal); got != main {
		t.Errorf("the open goal moved to thread %s", got)
	}

	// Two turns at work, one of them started by the new server in a folder of its own.
	must(`UPDATE bot_turns SET status = 'running', host = 'host-1', agent_id = 'agent-2', own_folder = true, started_at = now() WHERE id = $1`, due)
	// Revert: the older server queues turns without knowing lanes, and can end them.
	old := id(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind) VALUES (1, $1, $2, 'message') RETURNING id::text`, bot, main)
	if got := id(`SELECT lane_id::text FROM bot_turns WHERE id = $1`, old); got != main {
		t.Errorf("an older server's turn has lane %s", got)
	}
	const oldIndex = `CREATE UNIQUE INDEX bot_turns_one_active_again ON bot_turns (bot_id) WHERE status IN ('starting', 'running')`
	if err := exec(oldIndex); err == nil {
		t.Fatal("the older index was made while the bot has two turns at work")
	}
	must(`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, due)
	must(oldIndex)
	if got := id(`SELECT count(*)::text FROM bot_turns WHERE bot_id = $1`, bot); got != "4" {
		t.Errorf("%s turns left of 4", got)
	}
}

// Another account reads none of a bot's conflicts, unsaved files or threads' status.
func TestBotLaneRelationsAreSiloed(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `WITH b AS (INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model)
			VALUES (1, 'helper', 'Helper', 'claude', 'm', 'claude', 'm') RETURNING id),
		th AS (INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT 1, id, true FROM b RETURNING id, bot_id),
		tu AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind) SELECT 1, bot_id, id, id, 'message' FROM th RETURNING id, bot_id),
		un AS (INSERT INTO bot_unsaved_files (account_id, bot_id, turn_id, path, reason) SELECT 1, bot_id, id, 'MEMORY.md', 'too_large' FROM tu)
		INSERT INTO bot_file_conflicts (account_id, bot_id, turn_id, path, kind) SELECT 1, bot_id, id, 'MEMORY.md', 'both_edited' FROM tu`); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"bot_file_conflicts", "bot_unsaved_files", "bot_thread_status"} {
		var a, b int
		if err := ann.QueryRow(ctx, "SELECT count(*) FROM "+rel).Scan(&a); err != nil || a != 1 {
			t.Errorf("ann reads %d of %s (%v), want their own", a, rel, err)
		}
		if err := bob.QueryRow(ctx, "SELECT count(*) FROM "+rel).Scan(&b); err != nil || b != 0 {
			t.Errorf("bob reads %d of ann's %s (%v)", b, rel, err)
		}
	}
}
