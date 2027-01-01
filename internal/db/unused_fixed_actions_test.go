package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The tables of the kinds of fixed action that nobody was let use go. Should somebody have used one after all,
// nothing is dropped, and the error says what is there. The CI retries made before stay.
func TestUnusedFixedActionTablesAreDroppedOnlyWhenEmpty(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_drop_unused_fixed_action_tables.sql")
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	exec(`INSERT INTO hosts (name, last_seen) VALUES ('host-1', now())`)
	exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'helper', 'Helper', 'claude', 'm', 'claude', 'm')`)
	exec(`WITH w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'Task', 1, now(), now()) RETURNING id),
		v AS (INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) SELECT id, 1, 1, '{"host":"host-1"}', now() FROM w),
		r AS (INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, fixed_action)
			SELECT 1, id, 1, 'host-1', k, 'Go', 'succeeded', now(), now(), k FROM w, unnest('{ci_retry,skill_edit}'::text[]) k RETURNING id, fixed_action)
		INSERT INTO workflow_fixed_actions (run_id, account_id, kind, dedupe_key, request, reason, host, state, outcome, requested_at, ended_at)
			SELECT id, 1, fixed_action, fixed_action, '{}', 'x', 'host-1', 'ended', 'succeeded', now(), now() FROM r`)

	sha, id := strings.Repeat("1", 40), strings.Repeat("a", 24)
	for _, c := range []struct{ what, used, gone string }{
		{"1 in workflow_fixed_actions", "", `DELETE FROM workflow_fixed_actions WHERE kind = 'skill_edit'`},
		{"1 in skill_maintainers", `INSERT INTO skill_maintainers SELECT 1, 'example-skill', id, now() FROM bots`, `DELETE FROM skill_maintainers`},
		{"1 in startable_workflows", `INSERT INTO startable_workflows SELECT 1, 'acme/app', 'test.yml', id, '{}', now() FROM bots`, `DELETE FROM startable_workflows`},
		{"1 in production_apps", `INSERT INTO production_apps SELECT 1, 'example-app', '` + id + `', 'acme/app', 'main', 'https://example.com', 'deploy', 30, id, now() FROM bots`, `DELETE FROM production_apps`},
		{"1 in production_clearances", `INSERT INTO production_clearances (account_id, app, release, commit_sha, deployment, release_owner_bot_id, cleared_by_bot_id, cleared_in_turn, reason, cleared_at, expires_at)
			SELECT 1, 'example-app', 'r', '` + sha + `', '` + id + `', id, id, id, 'x', now(), now() FROM bots`, `DELETE FROM production_clearances`},
	} {
		if c.used != "" {
			exec(c.used)
		}
		if err := db.Migrate(ctx, d.Owner); err == nil || !strings.Contains(err.Error(), c.what) {
			t.Fatalf("with %s: %v", c.what, err)
		}
		exec(c.gone) // which is still there to delete
	}

	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	var left, retries int
	if err := d.Owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_class WHERE relname IN ('skill_maintainers', 'startable_workflows', 'production_apps', 'production_clearances'))
		+ (SELECT count(*) FROM pg_attribute WHERE attrelid = 'workflow_fixed_actions'::regclass AND attname = 'live_at'),
		(SELECT count(*) FROM workflow_fixed_actions WHERE kind = 'ci_retry')`).Scan(&left, &retries); err != nil {
		t.Fatal(err)
	}
	if left != 0 || retries != 1 {
		t.Errorf("%d of the tables and the column are left, and %d CI retries, want 0 and 1", left, retries)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_fixed_actions SET kind = 'skill_edit'`); err == nil {
		t.Error("a removed kind can still be stored")
	}
}
