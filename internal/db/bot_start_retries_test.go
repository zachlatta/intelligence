package db_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// TestBotStartRetriesMigrationRepairsPastStartFailures: the migration's data changes mark turns
// that failed to start before it, reactivate a routine paused by nothing but those, leave one that
// paused for a failure of its own, and say that a one-time routine that never started did not run.
func TestBotStartRetriesMigrationRepairsPastStartFailures(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	twoAccounts(t, d)
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'chief', 'Bot', 'claude', 'opus', 'claude', 'haiku')`)
	exec(`INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT 1, id, true FROM bots`)
	exec(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, every_seconds, run_at, status, status_reason, consecutive_failures)
		SELECT 1, id, v.name, 'x', v.every, CASE WHEN v.every IS NULL THEN now() - interval '1 day' END, v.status, 'why', v.failures FROM bots,
			(VALUES ('platform', 3600, 'auto_paused', 2), ('own', 3600, 'auto_paused', 2), ('once', NULL, 'ended', 0), ('ran', NULL, 'ended', 0)) v(name, every, status, failures)`)
	exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, status, outcome, error, agent_id, created_at, finished_at)
		SELECT 1, r.bot_id, t.id, 'routine', r.id, 'failed', 'failed', v.error, v.agent, now() - v.ago, now() - v.ago
		FROM (VALUES ('platform', 'its agent error', 'a0', interval '3 hours'),
			('platform', 'could not start: refused', '', interval '2 hours'), ('platform', 'could not start: refused', '', interval '1 hour'),
			('own', 'could not start: refused', '', interval '2 hours'), ('own', 'its agent error', 'a1', interval '1 hour'),
			('once', 'could not start: expired with no result from the host', '', interval '1 hour'),
			('ran', 'its agent error', 'a2', interval '1 hour')) v(name, error, agent, ago)
		JOIN bot_routines r ON r.name = v.name JOIN bot_threads t ON t.bot_id = r.bot_id`)

	files, err := filepath.Glob("migrations/*_bot_turn_start_retries.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("migration files = %v (%v)", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	_, data, ok := strings.Cut(string(b), "-- Turns that failed to start before this")
	if !ok {
		t.Fatal("the migration has no data part")
	}
	exec("--" + data)

	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(name || ' ' || status || ' ' || consecutive_failures, ', ' ORDER BY name) FROM bot_routines`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "once paused 0, own auto_paused 2, platform active 0, ran ended 0"; got != want {
		t.Errorf("routines = %s, want %s", got, want)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE start_failed) || ' ' || count(*) FILTER (WHERE start_uncertain) FROM bot_turns`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "4 1" {
		t.Errorf("start_failed and start_uncertain turns = %s, want 4 1", got)
	}
}
