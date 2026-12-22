package db_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// TestBotProviderRetryMigrationKeepsPastPausesQuiet: a routine or goal that paused itself before the
// migration was alerted of then, so it is marked alerted and the engine does not tell the owner again.
func TestBotProviderRetryMigrationKeepsPastPausesQuiet(t *testing.T) {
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
	exec(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, every_seconds, status)
		SELECT 1, id, s, 'x', 3600, s FROM bots, unnest(ARRAY['active', 'auto_paused']) s`)
	exec(`INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, pause_reason)
		SELECT 1, bot_id, id, s, 'x', s, 'stalled' FROM bot_threads, unnest(ARRAY['completed', 'paused']) s`)

	files, err := filepath.Glob("migrations/*_bot_turn_provider_retry_and_gate_status.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("migration files = %v (%v)", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	_, data, ok := strings.Cut(string(b), "-- What paused itself before this")
	if !ok {
		t.Fatal("the migration has no data part")
	}
	data, _, _ = strings.Cut(data, "CREATE OR REPLACE VIEW")
	exec("--" + data)

	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(name, ', ' ORDER BY name) FROM (
		SELECT 'routine ' || name FROM bot_routines WHERE pause_alerted_at IS NOT NULL
		UNION ALL SELECT 'goal ' || title FROM bot_goals WHERE pause_alerted_at IS NOT NULL) x(name)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "goal paused, routine auto_paused"; got != want {
		t.Errorf("marked alerted = %s, want %s", got, want)
	}
}
