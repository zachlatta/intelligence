package db_test

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const goalsAtOnceMigration = "20261227T1957_bot_goals_at_once.sql"

// The migration that lets a bot run two goals changes no goal and no view, the check of the database
// contract holds after it, and a server from before it, which knows nothing of the places goals take,
// goes on writing bots and goals as it did.
func TestGoalsAtOnceKeepsTheServerFromBeforeWorking(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	str := func(q string, args ...any) (s string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	upgrade := shippedMigrations(t, goalsAtOnceMigration)
	if err := db.MigrateFrom(ctx, d.Owner, upgrade); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	// what a server from before writes
	const (
		newBot = `INSERT INTO bots (account_id, slug, name, role, provider, model, bg_provider, bg_model, max_turns, repo) VALUES (1, $1, $1, '', 'claude', 'm', 'claude', 'm', 2, $2)`
		thread = `INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT 1, id, true FROM bots WHERE slug = $1`
		goal   = `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, created_at)
			SELECT 1, h.bot_id, h.id, $2, 'x', $3, now() + $4 * interval '1 second' FROM bot_threads h JOIN bots b ON b.id = h.bot_id WHERE b.slug = $1`
		promote = `UPDATE bot_goals SET status = 'active', updated_at = now() WHERE title = $1`
		settle  = `UPDATE bot_goals SET status = $2, updated_at = now() WHERE title = $1`
	)
	for slug, repo := range map[string]string{"alpha-bot": "", "repo-bot": "/srv/example"} {
		exec(newBot, slug, repo)
		exec(thread, slug)
		for i, g := range [][2]string{{"runs", "auditing"}, {"next", "queued"}, {"last", "queued"}, {"asks", "needs_input"}, {"rests", "paused"}, {"over", "completed"}} {
			exec(goal, slug, slug+" "+g[0], g[1], i)
		}
	}
	goals := func() string {
		return str(`SELECT string_agg((to_jsonb(g) - 'running_slot')::text, E'\n' ORDER BY title) FROM bot_goals g`)
	}
	views := func() string {
		return str(`SELECT string_agg(c.relname || ': ' || pg_get_viewdef(c.oid), E'\n' ORDER BY c.relname) FROM pg_class c WHERE c.relkind = 'v' AND c.relnamespace = 'public'::regnamespace`)
	}
	columns := func() string {
		return str(`SELECT string_agg(table_name || '.' || column_name || ' ' || data_type || ' ' || is_nullable || ' ' || coalesce(column_default, ''), E'\n' ORDER BY table_name, ordinal_position)
			FROM information_schema.columns WHERE table_schema = 'public' AND (table_name, column_name) NOT IN (('bots', 'max_goals'), ('bot_goals', 'running_slot'))`)
	}
	goalsBefore, viewsBefore, columnsBefore := goals(), views(), columns()

	// Compare this migration alone. Later migrations can add columns or change views.
	sql, err := fs.ReadFile(db.MigrationDir(), goalsAtOnceMigration)
	if err != nil {
		t.Fatal(err)
	}
	upgrade[goalsAtOnceMigration] = &fstest.MapFile{Data: sql}
	if err := db.MigrateFrom(ctx, d.Owner, upgrade); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if goals() != goalsBefore {
		t.Error("the migration changed a goal: a queued one starts in the server's own pass, not here")
	}
	if !strings.Contains(viewsBefore, "bot_status: ") || views() != viewsBefore {
		t.Error("the migration changed a view")
	}
	if columns() != columnsBefore {
		t.Error("the migration changed a column that was there")
	}
	if got := str(`SELECT string_agg(title || ' ' || running_slot, ', ' ORDER BY title) FROM bot_goals WHERE running_slot IS NOT NULL`); got != "alpha-bot runs 1, repo-bot runs 1" {
		t.Errorf("places = %q", got)
	}
	if n := str(`SELECT count(*)::text FROM bots WHERE max_goals IS NOT NULL`); n != "0" {
		t.Errorf("%s bots have a setting nobody made", n)
	}

	// the server from before goes on: one goal ends, it starts the next, and makes bots and goals
	exec(settle, "alpha-bot runs", "completed")
	exec(promote, "alpha-bot next")
	exec(settle, "alpha-bot next", "auditing")
	exec(newBot, "beta-bot", "")
	exec(thread, "beta-bot")
	exec(goal, "beta-bot", "beta-bot runs", "active", 1)
	exec(goal, "beta-bot", "beta-bot next", "queued", 2)
	if got := str(`SELECT string_agg(title || ' ' || running_slot, ', ' ORDER BY title) FROM bot_goals WHERE running_slot IS NOT NULL`); got != "alpha-bot next 1, beta-bot runs 1, repo-bot runs 1" {
		t.Errorf("places = %q", got)
	}

	// and the limit is the database's: two for a bot without a repository, one for a bot with one
	exec(promote, "beta-bot next")
	exec(goal, "beta-bot", "beta-bot third", "queued", 3)
	for _, title := range []string{"beta-bot third", "repo-bot next"} {
		if _, err := d.Owner.Exec(ctx, promote, title); err == nil {
			t.Errorf("%s runs past the limit", title)
		}
	}
}

// The contract holds with the setting, and who may only read sees each bot's limit.
func TestTheReadOnlyRoleReadsTheGoalLimit(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("CheckContract: %v", err)
	}
	_, ann, _ := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, max_goals) VALUES (1, 'alpha-bot', 'Alpha', 'claude', 'm', 'claude', 'm', 4)`); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, ann, func(tx pgx.Tx) error {
		var set, limit int
		if err := tx.QueryRow(ctx, `SELECT max_goals, bot_goal_limit(b) FROM bots b`).Scan(&set, &limit); err != nil || set != 4 || limit != 4 {
			t.Errorf("max_goals %d, limit %d (%v), want 4 and 4", set, limit, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ann.Exec(ctx, `UPDATE bots SET max_goals = 5`); err == nil {
		t.Error("a reader wrote the setting")
	}
}

// What a proposal's card says of a bot's character and of its goals at once. Each migration that adds a setting makes
// both functions anew, whole, so one made from an older text drops what another added, with no conflict and no error.
func TestACardSaysTheCharacterAndTheGoalsOfABot(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for _, c := range []struct{ key, val, want string }{
		{"avatarShape", `"heart"`, "heart"}, {"avatarShape", `""`, "(from its slug)"},
		{"avatarColor", `"teal"`, "teal"}, {"avatarColor", `""`, "(from its slug)"},
		{"maxGoals", `3`, "3"}, {"maxGoals", `0`, "2 (default)"}, {"maxGoals", `null`, "2 (default)"},
	} {
		var got string
		if err := d.Owner.QueryRow(ctx, `SELECT bot_setting_value_text($1, $2::jsonb)`, c.key, c.val).Scan(&got); err != nil || got != c.want {
			t.Errorf("bot_setting_value_text(%s, %s) = %q (%v), want %q", c.key, c.val, got, err, c.want)
		}
	}
	for _, c := range []struct{ key, was, is, want string }{
		{"avatarShape", `""`, `"heart"`, "Shape|Changes the shape of this bot's character.|(from its slug)|heart|false"},
		{"avatarColor", `"teal"`, `""`, "Colour|Changes the colour of this bot's character.|teal|(from its slug)|false"},
		{"maxGoals", `0`, `1`, "Goals at once|Works on one goal at a time; the others wait, oldest first.|2 (default)|1|false"},
		{"maxGoals", `1`, `4`, "Goals at once|Works on up to 4 goals at once; the others wait, oldest first. One whose turns share a checkout still keeps to one.|1|4|false"},
	} {
		var got string
		if err := d.Owner.QueryRow(ctx, `SELECT concat_ws('|', label, effect, old_text, new_text, owner_only::text) FROM bot_setting_effect($1, $2::jsonb, $3::jsonb)`, c.key, c.was, c.is).Scan(&got); err != nil || got != c.want {
			t.Errorf("bot_setting_effect(%s, %s, %s) =\n%q (%v), want\n%q", c.key, c.was, c.is, got, err, c.want)
		}
	}
}
