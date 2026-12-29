package workflow

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Both runtimes must use the run's saved version even after the workflow gains a step.
func TestOrchestratorCacheLaunch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := dbtest.New(t).Owner
	e := NewEngine(p, time.Now)
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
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
	exec(`INSERT INTO workflow_schedules (account_id, workflow_id, name, input, every_seconds, queue_priority)
		SELECT 1, id, 'Recurring', 'review', 3600, 'normal' FROM workflows`)

	for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
		for _, tc := range []struct {
			version   int
			scheduled bool
			want      string
		}{{1, true, "true"}, {2, true, ""}, {1, false, ""}, {2, false, ""}} {
			var id string
			err := tx.QueryRow(ctx, `INSERT INTO workflow_runs
				(account_id, workflow_id, version, host, title, input, status, runtime, schedule_id, project_selected, created_at, updated_at)
				SELECT 1, workflow_id, $1, 'worker', 'Review', 'read', 'queued', $2, CASE WHEN $3 THEN id END, true, now(), now()
				FROM workflow_schedules RETURNING id::text`, tc.version, runtime, tc.scheduled).Scan(&id)
			if err != nil {
				t.Fatal(err)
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
					t.Errorf("%s %s version %d scheduled %v: labels %v, container %q", runtime, stage, tc.version, tc.scheduled, labels, container)
				}
			}
			if runtime == RuntimeContainer {
				for _, stage := range []string{"start", "restore"} {
					if err := e.startInContainer(ctx, tx, load()); err != nil {
						t.Fatal(err)
					}
					check(stage)
					exec(`UPDATE workflow_runs SET pending_command=NULL, step=version-1 WHERE id=$1`, id)
				}
				continue
			}
			if err := e.startFirst(ctx, tx, load()); err != nil {
				t.Fatal(err)
			}
			check("start")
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
}

func TestOrchestratorCacheMissingSteps(t *testing.T) {
	t.Parallel()
	r := run{Scheduled: true}
	if _, err := new(Engine).orchestratorStartArgs(t.Context(), nil, r); err == nil {
		t.Fatal("launched a workflow without steps")
	}
}
