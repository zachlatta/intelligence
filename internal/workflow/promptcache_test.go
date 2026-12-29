package workflow

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Upgrade runs whose firing records still exist, then delete the schedules
// either before launch or before the next start. Both runtimes must use the
// original firing and saved workflow version even after the workflow gains a step.
func TestOrchestratorCacheLaunch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := dbtest.NewBeforeMigration(t, "_automatic_schedule.sql").Owner
	e := NewEngine(p, time.Now)
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'owner', 'x', 'reader')`)
	exec(`INSERT INTO hosts (name, last_seen) VALUES ('worker', now())`)
	exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('worker', 1, 'key', now())`)
	exec(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'Review', 2, now(), now())`)
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		SELECT id, 1, 1, '{"orchestrator":{"provider":"claude"},"steps":[{"id":"read"}]}', now() FROM workflows`)
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		SELECT id, 1, 2, '{"orchestrator":{"provider":"claude"},"steps":[{"id":"read"},{"id":"check"}]}', now() FROM workflows`)
	type scenario struct {
		id, runtime, kind, want string
		deleteBeforeStart       bool
		version                 int
	}
	var cases []scenario
	for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
		for _, tc := range []struct {
			version           int
			kind              string
			deleteBeforeStart bool
			want              string
		}{
			{1, "scheduled", false, "true"}, {2, "scheduled", false, ""},
			{1, "manual", false, ""}, {2, "manual", false, ""},
			{1, "scheduled", true, "true"}, {2, "scheduled", true, ""},
			{1, "manual", true, ""}, {2, "manual", true, ""},
			{1, "", false, ""}, {2, "", false, ""},
			{1, "unknown", false, ""}, {1, "ambiguous", false, ""},
		} {
			var id string
			err := tx.QueryRow(ctx, `WITH s AS (
				INSERT INTO workflow_schedules (account_id, workflow_id, name, input, every_seconds, queue_priority)
				SELECT 1, id, 'Recurring', 'review', 3600, 'normal' FROM workflows RETURNING id, workflow_id
			) INSERT INTO workflow_runs
				(account_id, workflow_id, version, host, title, input, status, runtime, schedule_id, project_selected, created_at, updated_at)
				SELECT 1, workflow_id, $1, 'worker', 'Review', 'read', 'queued', $2, CASE WHEN $3 THEN id END, true, now(), now()
				FROM s RETURNING id::text`, tc.version, runtime, tc.kind != "").Scan(&id)
			if err != nil {
				t.Fatal(err)
			}
			addFiring := func(kind string) {
				exec(`INSERT INTO workflow_schedule_firings (schedule_id, account_id, slot, kind, outcome, run_id)
					SELECT schedule_id, 1, now(), $1, 'started', id FROM workflow_runs WHERE id=$2`, kind, id)
			}
			switch tc.kind {
			case "scheduled", "manual":
				addFiring(tc.kind)
			case "ambiguous":
				addFiring("scheduled")
				addFiring("manual")
			}
			cases = append(cases, scenario{id, runtime, tc.kind, tc.want, tc.deleteBeforeStart, tc.version})
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	tx, err = p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, tc := range cases {
		id, runtime := tc.id, tc.runtime
		deleteSchedule := func() {
			exec(`DELETE FROM workflow_schedules WHERE id=(SELECT schedule_id FROM workflow_runs WHERE id=$1)`, id)
		}
		if tc.deleteBeforeStart {
			deleteSchedule()
		}
		load := func() run {
			t.Helper()
			r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		check := func(stage string) {
			t.Helper()
			var args json.RawMessage
			var container string
			if err := tx.QueryRow(ctx, `SELECT args, coalesce(args->>'runContainer','') FROM commands c
					JOIN workflow_runs r ON r.pending_command=c.id WHERE r.id=$1`, id).Scan(&args, &container); err != nil {
				t.Fatal(err)
			}
			cmd, err := hostclient.ParseCommand(hostclient.CreateWorkspaceKind, args)
			if err != nil {
				t.Fatal(err)
			}
			labels := cmd.(hostclient.CreateWorkspaceArgs).Agent.Labels
			if labels["intelligence.run"] != id || labels["intelligence.role"] != "orchestrator" ||
				labels["intelligence.singleStepSchedule"] != tc.want || (container == id) != (runtime == RuntimeContainer) {
				t.Errorf("%s %s version %d kind %q deleted before start %t: label %q, want %q", runtime, stage, tc.version, tc.kind, tc.deleteBeforeStart, labels["intelligence.singleStepSchedule"], tc.want)
			}
		}
		start := e.startFirst
		if runtime == RuntimeContainer {
			start = e.startInContainer
		}
		if err := start(ctx, tx, load()); err != nil {
			t.Fatal(err)
		}
		check("start")
		if !tc.deleteBeforeStart {
			deleteSchedule()
		}
		if runtime == RuntimeContainer {
			exec(`UPDATE workflow_runs SET pending_command=NULL, step=version-1 WHERE id=$1`, id)
			if err := start(ctx, tx, load()); err != nil {
				t.Fatal(err)
			}
			check("restore")
			continue
		}
		exec(`UPDATE commands SET status='failed' WHERE id=(SELECT pending_command FROM workflow_runs WHERE id=$1)`, id)
		if ok, err := e.launchRetry(ctx, tx, load(), "start", "", "", ""); err != nil || !ok {
			t.Fatalf("retry: %v, %v", ok, err)
		}
		check("retry")
		// A replacement must consider the current run, not the earlier agent's run.
		exec(`WITH earlier AS (INSERT INTO workflow_runs
				(account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
				SELECT 1, workflow_id, version, host, title, input, 'succeeded', now(), now() FROM workflow_runs WHERE id=$1 RETURNING id)
				UPDATE workflow_runs SET continued_run_id=(SELECT id FROM earlier), pending_command=NULL WHERE id=$1`, id)
		exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind) VALUES ($1, 1, now(), 'orchestrator_lost')`, id)
		if err := e.startFirst(ctx, tx, load()); err != nil {
			t.Fatal(err)
		}
		check("replacement")
		exec(`INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
				VALUES ($1, 1, now(), 'previous', 'worker', 'reschedule', 'move')`, id)
		exec(`UPDATE workflow_runs SET continued_run_id=NULL, pending_command=NULL, step=version-1, resume_prompt='continue' WHERE id=$1`, id)
		if err := e.startFirst(ctx, tx, load()); err != nil {
			t.Fatal(err)
		}
		check("move")
	}
}

func TestOrchestratorCacheMissingSteps(t *testing.T) {
	t.Parallel()
	r := run{AutomaticSchedule: true}
	if _, err := new(Engine).orchestratorStartArgs(t.Context(), nil, r); err == nil {
		t.Fatal("launched a workflow without steps")
	}
}
