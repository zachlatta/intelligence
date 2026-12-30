package db_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// planText is query's plan for reader, with a scan of a whole table only where nothing else can answer.
func planText(t *testing.T, reader *pgxpool.Pool, query string) string {
	t.Helper()
	tx, err := reader.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN (VERBOSE, COSTS OFF) "+query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan.String()
}

// Each token's use comes from its own requests, by an index: the view read every request of the
// gateway once for each token.
func TestGatewayBudgetsReadOnlyTheirOwnRequests(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	for _, view := range []string{"gateway_token_budgets", "run_gateway_budgets"} {
		plan := planText(t, ann, "SELECT * FROM "+view)
		if !strings.Contains(plan, "Index Cond: (g.run_id = rc.run_id)") || !strings.Contains(plan, "Index Cond: (g_1.credential_id = d.id)") {
			t.Errorf("%s reads every gateway request:\n%s", view, plan)
		}
	}
}

// workflow_run_step_times keeps one row a step, with the title from the run's own version, and
// neither sorts by the whole workflow definition nor reads the moves of runs that are not asked for.
func TestStepTimesAreCheapForSomeRuns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var wf, run, bare string
	if err := d.Owner.QueryRow(ctx, "INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'w', 3, now(), now()) RETURNING id::text").Scan(&wf); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at) VALUES
		($1, 1, 1, '{"steps":[{"id":"old","title":"Old"}]}', now()),
		($1, 1, 2, '{"steps":[{"id":"build","title":"Build"},{"id":"check","title":"Check"}]}', now()),
		($1, 1, 3, '{}', now())`, wf)
	for version, id := range map[int]*string{2: &run, 3: &bare} {
		if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
			VALUES (1, $1, $2, 'ann-host', 'r', '', 'running', now(), now()) RETURNING id::text`, wf, version).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workflow_run_events (account_id, run_id, kind, to_step, at) VALUES
		(1, $1, 'workspace', NULL, '2026-01-01T00:00Z'),
		(1, $1, 'next', 1, '2026-01-01T00:10Z'),
		(1, $1, 'back', 0, '2026-01-01T00:15Z'),
		(1, $1, 'next', 1, '2026-01-01T00:16Z'),
		(1, $2, 'workspace', NULL, '2026-01-01T00:00Z'),
		(1, $2, 'fail', NULL, '2026-01-01T00:03Z')`, run, bare)
	const read = `SELECT concat_ws('|', step, step_id, title, visits, CASE WHEN current THEN 'now' ELSE time_spent::text END)
		FROM workflow_run_step_times WHERE run_id = '`
	if got := strings.Join(strings1(t, ann, read+run+"' ORDER BY step"), " "); got != "0|build|Build|2|00:11:00 1|check|Check|2|now" {
		t.Errorf("steps = %s", got)
	}
	if got := strings.Join(strings1(t, ann, read+bare+"'"), " "); got != "0|||1|00:03:00" {
		t.Errorf("steps of a version with none = %q", got)
	}
	if got := strings1(t, bob, read+run+"'"); len(got) != 0 {
		t.Errorf("bob reads ann's steps %v", got)
	}

	plan := planText(t, ann, "SELECT t.* FROM workflow_run_step_times t JOIN workflow_runs r ON r.id = t.run_id WHERE r.created_at > now() - interval '7 days'")
	for line := range strings.Lines(plan) {
		if l := strings.TrimSpace(line); strings.Contains(l, "definition") && (strings.HasPrefix(l, "Group Key") || strings.HasPrefix(l, "Sort Key")) {
			t.Errorf("it groups by the whole definition: %s", l)
		}
	}
	// The view's own workflow_runs is the caller's, so the runs not asked for are left out before
	// their moves are read.
	if !strings.Contains(plan, "Index Cond: (workflow_run_events.run_id = r.id)") || strings.Count(plan, " on public.workflow_runs ") != 1 {
		t.Errorf("it reads the moves of every run:\n%s", plan)
	}
	if plan := planText(t, ann, "SELECT * FROM workflow_run_step_times WHERE run_id = '"+run+"'"); !strings.Contains(plan, "(r.id = '"+run+"'::uuid)") || strings.Contains(plan, "One-Time Filter") {
		t.Errorf("it goes through every run for one:\n%s", plan)
	}
}
