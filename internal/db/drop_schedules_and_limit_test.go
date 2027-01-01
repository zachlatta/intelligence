package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The copy of Paseo's schedules and the limit on a repository's open runs go, with their rows. Should the limit have
// held a run after all, nothing is dropped. What a host's own daemon has and the index of landings stay.
func TestPaseosSchedulesAndTheRepositoryLimitAreDropped(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_drop_paseo_schedules_and_repository_limit.sql")
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING;
		INSERT INTO hosts (name, last_seen, engine_schedules) VALUES ('host-1', now(), '[{"id": "s", "status": "paused"}]');
		INSERT INTO schedules (host, id, prompt, received_at) VALUES ('host-1', 's', 'Water the trees', now());
		INSERT INTO schedule_runs (host, schedule_id, id, status, received_at) VALUES ('host-1', 's', 'r', 'succeeded', now());
		WITH w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'Task', 1, now(), now()) RETURNING id),
			v AS (INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) SELECT id, 1, 1, '{"host":"host-1"}', now() FROM w),
			r AS (INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
				SELECT 1, id, 1, 'host-1', 'Dig', 'Go', 'running', now(), now() FROM w RETURNING id)
		INSERT INTO repository_limit_holds (account_id, run_id, repository, enforced, reason, open_runs, run_limit, held_at)
			SELECT 1, id, 'acme/app', true, 'x', 4, 4, now() FROM r`)
	if err := db.Migrate(ctx, d.Owner); err == nil || !strings.Contains(err.Error(), "1 run") {
		t.Fatalf("with a run that the limit held: %v", err)
	}
	exec(`UPDATE repository_limit_holds SET enforced = false`) // which is still there

	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := d.Owner.QueryRow(ctx, `SELECT coalesce(string_agg(name, ', '), '') FROM (
			SELECT relname AS name FROM pg_class WHERE relname IN ('schedules', 'schedule_runs', 'schedule_status', 'repository_limit_holds')
			UNION ALL SELECT proname FROM pg_proc WHERE proname IN ('repository_open_runs_at', 'workflow_run_may_be_held', 'workflow_run_waits_for_run',
				'workflow_run_unbegun', 'workflow_run_carries', 'workflow_land_step', 'repository_name', 'git_remote_name')) x`).Scan(&left); err != nil || left != "" {
		t.Errorf("still there: %s (%v)", left, err)
	}
	var kept string
	if err := d.Owner.QueryRow(ctx, `SELECT concat_ws(' ', (SELECT engine_schedules->0->>'status' FROM hosts), to_regclass('workflow_run_events_landings'))`).Scan(&kept); err != nil || kept != "paused workflow_run_events_landings" {
		t.Errorf("kept %q (%v), want the host's schedule and the index", kept, err)
	}
}
