package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// TestBotsSchemaIsSiloedAndSelfDocumented checks the bot tables: every one is account-scoped by
// row-level security and commented, the views read as the caller, the constraints refuse bad
// slugs, runtimes, statuses, kinds, origin classes, notify policies, paths and oversize files,
// slugs and default threads are unique, scheduled firings are one per slot, a bot runs one turn
// at a time, and file revisions are append-only.
func TestBotsSchemaIsSiloedAndSelfDocumented(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("CheckContract: %v", err)
	}
	_, annPool, bobPool := twoAccounts(t, d)

	tables := []string{"bots", "bot_files", "bot_file_revisions", "bot_threads", "bot_messages", "bot_turns", "bot_routines", "bot_routine_firings", "bot_file_conflicts", "bot_unsaved_files"}
	for _, tbl := range append(tables, "bot_status", "bot_routine_status", "bot_thread_status") {
		var comment *string
		if err := d.Owner.QueryRow(ctx, `SELECT obj_description(('public.' || $1)::regclass, 'pg_class')`, tbl).Scan(&comment); err != nil {
			t.Fatalf("%s: %v", tbl, err)
		}
		if comment == nil || *comment == "" {
			t.Errorf("%s has no COMMENT", tbl)
		}
	}
	for _, tbl := range tables {
		var rls bool
		if err := d.Owner.QueryRow(ctx, `SELECT relrowsecurity FROM pg_class WHERE oid = ('public.' || $1)::regclass`, tbl).Scan(&rls); err != nil || !rls {
			t.Errorf("%s: row-level security %v (%v)", tbl, rls, err)
		}
	}
	for _, v := range []string{"bot_status", "bot_routine_status", "bot_thread_status"} {
		var opts []string
		if err := d.Owner.QueryRow(ctx, `SELECT coalesce(reloptions, '{}') FROM pg_class WHERE oid = ('public.' || $1)::regclass`, v).Scan(&opts); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(opts, ","), "security_invoker=true") {
			t.Errorf("%s options %v, want security_invoker=true", v, opts)
		}
	}

	exec := func(q string, args ...any) error {
		_, err := d.Owner.Exec(ctx, q, args...)
		return err
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	newBot := func(account int64, slug string) (string, error) {
		var id string
		err := d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model)
			VALUES ($1, $2, 'Bot', 'claude', 'opus', 'claude', 'haiku') RETURNING id::text`, account, slug).Scan(&id)
		return id, err
	}
	annBot, err := newBot(1, "chief")
	if err != nil {
		t.Fatal(err)
	}
	bobBot, err := newBot(2, "chief")
	if err != nil {
		t.Fatalf("another account's bot may share a slug: %v", err)
	}
	if _, err := newBot(1, "chief"); err == nil {
		t.Error("a second live bot with the same slug was accepted")
	}
	for _, slug := range []string{"", "-x", "Chief", "a_b", strings.Repeat("a", 49), "a/b"} {
		if _, err := newBot(1, slug); err == nil {
			t.Errorf("slug %q accepted", slug)
		}
	}
	var quiet string
	if err := d.Owner.QueryRow(ctx, `SELECT quiet_hours::text FROM bots WHERE id = $1`, annBot).Scan(&quiet); err != nil {
		t.Fatal(err)
	}
	if quiet != "{}" {
		t.Errorf("defaults: quiet hours %s", quiet)
	}
	for _, bad := range []string{
		`UPDATE bots SET runtime = 'docker' WHERE id = $1`,
		`UPDATE bots SET status = 'sleeping' WHERE id = $1`,
		`UPDATE bots SET notify_policy = 'sometimes' WHERE id = $1`,
		`UPDATE bots SET deleted_at = now() WHERE id = $1`, // a deleted bot is archived
	} {
		if err := exec(bad, annBot); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
	// One primary per account.
	other, err := newBot(1, "monitor")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(`UPDATE bots SET is_primary = true WHERE id = $1`, annBot)
	if err := exec(`UPDATE bots SET is_primary = true WHERE id = $1`, other); err == nil {
		t.Error("a second primary bot was accepted")
	}

	// Files: unique per bot, bounded, safe paths only, known provenance.
	putFile := func(bot string, account int64, path, content, origin string) error {
		return exec(`INSERT INTO bot_files (account_id, bot_id, path, content, sha256, origin_class)
			VALUES ($1, $2, $3, $4, encode(sha256(convert_to($4, 'UTF8')), 'hex'), $5)`, account, bot, path, content, origin)
	}
	if err := putFile(annBot, 1, "SOUL.md", "You are calm.", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := putFile(bobBot, 2, "SOUL.md", "You are loud.", "owner"); err != nil {
		t.Fatalf("each bot has its own SOUL.md: %v", err)
	}
	if err := putFile(annBot, 1, "SOUL.md", "again", "owner"); err == nil {
		t.Error("a second SOUL.md for one bot was accepted")
	}
	for _, p := range []string{"/etc/passwd", "../x.md", "a/../b.md", "a/./b.md", "a//b.md", "a\\b.md", "dir/", "nul\x01.md", ""} {
		if err := putFile(annBot, 1, p, "x", "owner"); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
	if err := putFile(annBot, 1, "big.md", strings.Repeat("x", 256<<10+1), "owner"); err == nil {
		t.Error("a file over 256 KiB was accepted")
	}
	if err := putFile(annBot, 1, "ok.md", "x", "stranger"); err == nil {
		t.Error("an unknown origin class was accepted")
	}
	var size int
	if err := d.Owner.QueryRow(ctx, `SELECT size_bytes FROM bot_files WHERE bot_id = $1 AND path = 'SOUL.md'`, annBot).Scan(&size); err != nil || size != len("You are calm.") {
		t.Errorf("size_bytes = %d (%v)", size, err)
	}
	// The full-text index is there and used for a search scoped to one bot.
	var idx int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE tablename = 'bot_files' AND indexdef ILIKE '%gin%to_tsvector%'`).Scan(&idx); err != nil || idx != 1 {
		t.Errorf("bot_files full-text GIN index: %d (%v)", idx, err)
	}

	// Revisions are append-only.
	mustExec(`INSERT INTO bot_file_revisions (account_id, bot_id, file_id, path, revision, op, content, origin_class)
		VALUES (1, $1, gen_random_uuid(), 'SOUL.md', 1, 'write', 'You are calm.', 'owner')`, annBot)
	if err := exec(`UPDATE bot_file_revisions SET content = 'forged'`); err == nil {
		t.Error("a revision was updated")
	}
	if err := exec(`DELETE FROM bot_file_revisions`); err == nil {
		t.Error("a revision was deleted")
	}
	if err := exec(`TRUNCATE bot_file_revisions`); err == nil {
		t.Error("revisions were truncated")
	}

	// Threads, messages and turns.
	var thread string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, annBot).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	if err := exec(`INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true)`, annBot); err == nil {
		t.Error("a second default thread was accepted")
	}
	if err := exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body) VALUES (1, $1, $2, 'robot', 'owner', 'hi')`, annBot, thread); err == nil {
		t.Error("an unknown message role was accepted")
	}
	mustExec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body) VALUES (1, $1, $2, 'user', 'owner', 'hi')`, annBot, thread)
	turn := func(status, host string) error {
		return exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, finished_at)
			VALUES (1, $1, $2, 'message', $3, $4, CASE WHEN $3 IN ('succeeded', 'failed', 'canceled') THEN now() END)`, annBot, thread, status, host)
	}
	if err := turn("queued", ""); err != nil {
		t.Fatal(err)
	}
	if err := turn("running", ""); err == nil {
		t.Error("a running turn without a host was accepted")
	}
	if err := turn("dreaming", "h"); err == nil {
		t.Error("an unknown turn status was accepted")
	}
	if err := turn("running", "h"); err != nil {
		t.Fatal(err)
	}
	if err := turn("starting", "h"); err == nil {
		t.Error("a second active turn in one thread was accepted")
	}
	if err := exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind) VALUES (1, $1, $2, 'nap')`, annBot, thread); err == nil {
		t.Error("an unknown turn kind was accepted")
	}

	// Routines: one cadence, and one scheduled firing per slot.
	var routine string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_routines (account_id, bot_id, name, instructions, cron) VALUES (1, $1, 'Morning', 'Brief me', '0 7 * * *') RETURNING id::text`, annBot).Scan(&routine); err != nil {
		t.Fatal(err)
	}
	if err := exec(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, cron, every_seconds) VALUES (1, $1, 'x', 'y', '@daily', 3600)`, annBot); err == nil {
		t.Error("a routine with two cadences was accepted")
	}
	if err := exec(`INSERT INTO bot_routines (account_id, bot_id, name, instructions) VALUES (1, $1, 'x', 'y')`, annBot); err == nil {
		t.Error("a routine with no cadence was accepted")
	}
	if err := exec(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, every_seconds, overlap_policy) VALUES (1, $1, 'x', 'y', 3600, 'pile')`, annBot); err == nil {
		t.Error("an unknown overlap policy was accepted")
	}
	slot := `INSERT INTO bot_routine_firings (account_id, bot_id, routine_id, kind, slot, status, reason) VALUES (1, $1, $2, $3, $4::timestamptz, 'skipped', 'test')`
	mustExec(slot, annBot, routine, "scheduled", "2026-12-21T07:00:00Z")
	if err := exec(slot, annBot, routine, "scheduled", "2026-12-21T07:00:00Z"); err == nil {
		t.Error("a second firing of one scheduled slot was accepted")
	}
	mustExec(slot, annBot, routine, "manual", "2026-12-21T07:00:00Z")
	if err := exec(slot, annBot, routine, "hourly", "2026-12-21T08:00:00Z"); err == nil {
		t.Error("an unknown firing kind was accepted")
	}

	// Each account reads only its own.
	for _, rel := range append(tables, "bot_status", "bot_routine_status") {
		var ann, bob int
		if err := annPool.QueryRow(ctx, `SELECT count(*) FROM `+rel+` WHERE account_id <> 1`).Scan(&ann); err != nil {
			t.Fatalf("%s as ann: %v", rel, err)
		}
		if err := bobPool.QueryRow(ctx, `SELECT count(*) FROM `+rel+` WHERE account_id <> 2`).Scan(&bob); err != nil {
			t.Fatalf("%s as bob: %v", rel, err)
		}
		if ann != 0 || bob != 0 {
			t.Errorf("%s leaks another account's rows: ann sees %d, bob sees %d", rel, ann, bob)
		}
	}
	var files, queued int64
	var active *string
	if err := annPool.QueryRow(ctx, `SELECT files, queued_turns, active_turn_status FROM bot_status WHERE id = $1`, annBot).Scan(&files, &queued, &active); err != nil {
		t.Fatal(err)
	}
	if files != 1 || queued != 1 || active == nil || *active != "running" {
		t.Errorf("bot_status: files %d, queued %d, active %v", files, queued, active)
	}
	var skipped int64
	if err := annPool.QueryRow(ctx, `SELECT skipped FROM bot_routine_status WHERE id = $1`, routine).Scan(&skipped); err != nil || skipped != 2 {
		t.Errorf("bot_routine_status skipped = %d (%v)", skipped, err)
	}
	// The read-only role cannot write.
	if _, err := annPool.Exec(ctx, `UPDATE bots SET name = 'x'`); err == nil {
		t.Error("an account role wrote bots")
	}
}

// TestBotGoalsSchemaAndRLS verifies bot_goals, bot_goal_events, bot_turns goal columns,
// bot_status goal summary columns, unique active/auditing constraint, and cross-account RLS.
func TestBotGoalsSchemaAndRLS(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("CheckContract: %v", err)
	}
	_, annPool, bobPool := twoAccounts(t, d)

	for _, tbl := range []string{"bot_goals", "bot_goal_events"} {
		var comment *string
		if err := d.Owner.QueryRow(ctx, `SELECT obj_description(('public.' || $1)::regclass, 'pg_class')`, tbl).Scan(&comment); err != nil {
			t.Fatalf("%s: %v", tbl, err)
		}
		if comment == nil || *comment == "" {
			t.Errorf("%s has no COMMENT", tbl)
		}
		var rls bool
		if err := d.Owner.QueryRow(ctx, `SELECT relrowsecurity FROM pg_class WHERE oid = ('public.' || $1)::regclass`, tbl).Scan(&rls); err != nil || !rls {
			t.Errorf("%s: row-level security %v (%v)", tbl, rls, err)
		}
	}

	newBot := func(account int64, slug string) (botID, threadID string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model)
			VALUES ($1, $2, 'Bot', 'claude', 'opus', 'claude', 'haiku') RETURNING id::text`, account, slug).Scan(&botID); err != nil {
			t.Fatal(err)
		}
		if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, is_default)
			VALUES ($1, $2, true) RETURNING id::text`, account, botID).Scan(&threadID); err != nil {
			t.Fatal(err)
		}
		return botID, threadID
	}
	annBot, annThread := newBot(1, "chief")
	bobBot, bobThread := newBot(2, "chief")

	// Insert an active goal for ann and a needs_input goal for ann.
	var g1, g2, bobGoal string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, round_count, max_rounds)
		VALUES (1, $1, $2, 'Ship docs', 'Refresh docs end to end', 'active', 2, 10) RETURNING id::text`, annBot, annThread).Scan(&g1); err != nil {
		t.Fatal(err)
	}
	// A second active or auditing goal on a bot that works on one at a time must fail.
	if _, err := d.Owner.Exec(ctx, `UPDATE bots SET max_goals = 1 WHERE id = $1`, annBot); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status)
		VALUES (1, $1, $2, 'Second active', 'Conflict', 'auditing')`, annBot, annThread); err == nil {
		t.Error("a second active/auditing goal on the same bot was accepted")
	}
	// Queued and needs_input goals are allowed alongside an active goal.
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status)
		VALUES (1, $1, $2, 'Needs input goal', 'Clarify scope', 'needs_input') RETURNING id::text`, annBot, annThread).Scan(&g2); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status)
		VALUES (1, $1, $2, 'Queued goal', 'Wait in line', 'queued')`, annBot, annThread); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status)
		VALUES (2, $1, $2, 'Bob goal', 'Private to bob', 'active') RETURNING id::text`, bobBot, bobThread).Scan(&bobGoal); err != nil {
		t.Fatal(err)
	}

	// Goal events & goal turn columns.
	var turnID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, goal_id, goal_round, goal_phase)
		VALUES (1, $1, $2, 'goal', $3, 3, 'work') RETURNING id::text`, annBot, annThread, g1).Scan(&turnID); err != nil {
		t.Fatalf("insert goal turn: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, goal_id, goal_phase)
		VALUES (1, $1, $2, 'goal', $3, 'bogus')`, annBot, annThread, g1); err == nil {
		t.Error("invalid goal_phase was accepted")
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_goal_events (account_id, goal_id, bot_id, turn_id, round, kind, decision, summary)
		VALUES (1, $1, $2, $3, 2, 'checkpoint', 'continue', 'Drafted outline')`, g1, annBot, turnID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_goal_events (account_id, goal_id, bot_id, round, kind, summary)
		VALUES (2, $1, $2, 0, 'created', 'Bob created')`, bobGoal, bobBot); err != nil {
		t.Fatal(err)
	}

	// bot_status prefers active/auditing over needs_input and counts all open goals.
	var activeID, activeTitle, activeStatus *string
	var activeRound, activeMax *int
	var openGoals int64
	if err := annPool.QueryRow(ctx, `SELECT active_goal_id::text, active_goal_title, active_goal_status, active_goal_round, active_goal_max_rounds, open_goals
		FROM bot_status WHERE id = $1`, annBot).Scan(&activeID, &activeTitle, &activeStatus, &activeRound, &activeMax, &openGoals); err != nil {
		t.Fatal(err)
	}
	if activeID == nil || *activeID != g1 || activeTitle == nil || *activeTitle != "Ship docs" ||
		activeStatus == nil || *activeStatus != "active" || activeRound == nil || *activeRound != 2 ||
		activeMax == nil || *activeMax != 10 || openGoals != 3 {
		t.Errorf("bot_status goal summary = (%v, %v, %v, %v, %v, %d)", activeID, activeTitle, activeStatus, activeRound, activeMax, openGoals)
	}

	// When g1 completes, bot_status falls back to needs_input goal g2.
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_goals SET status = 'completed', completed_at = now() WHERE id = $1`, g1); err != nil {
		t.Fatal(err)
	}
	if err := annPool.QueryRow(ctx, `SELECT active_goal_id::text, active_goal_status, open_goals FROM bot_status WHERE id = $1`, annBot).
		Scan(&activeID, &activeStatus, &openGoals); err != nil {
		t.Fatal(err)
	}
	if activeID == nil || *activeID != g2 || activeStatus == nil || *activeStatus != "needs_input" || openGoals != 2 {
		t.Errorf("bot_status fallback = (%v, %v, %d), want (%s, needs_input, 2)", activeID, activeStatus, openGoals, g2)
	}

	// RLS isolation on bot_goals and bot_goal_events.
	for _, tbl := range []string{"bot_goals", "bot_goal_events"} {
		var annLeak, bobLeak int
		if err := annPool.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` WHERE account_id <> 1`).Scan(&annLeak); err != nil {
			t.Fatalf("%s ann: %v", tbl, err)
		}
		if err := bobPool.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` WHERE account_id <> 2`).Scan(&bobLeak); err != nil {
			t.Fatalf("%s bob: %v", tbl, err)
		}
		if annLeak != 0 || bobLeak != 0 {
			t.Errorf("%s RLS leak: ann=%d bob=%d", tbl, annLeak, bobLeak)
		}
	}
}
