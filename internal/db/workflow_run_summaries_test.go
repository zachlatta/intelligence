package db_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestWorkflowRunSummariesMigrationAndViews(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)

	var wfID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows(account_id, name, version, created_at, updated_at)
		VALUES(1, 'Factory Task', 1, now(), now()) RETURNING id::text`).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_versions(workflow_id, version, account_id, definition, created_at)
		VALUES($1, 1, 1, '{"host":"ann-host","steps":[{"id":"do","title":"Do the work","kind":"step"}]}'::jsonb, now())`, wfID); err != nil {
		t.Fatal(err)
	}

	// Run 1: started from a proposal with a multi-line summary > 280 chars and empty task_summary.
	var run1 string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs(account_id, workflow_id, version, host, title, task_summary, input, status, created_at, updated_at)
		VALUES(1, $1, 1, 'ann-host', 'Raw prompt prefix for run 1...', '', 'Long prompt 1', 'queued', now(), now()) RETURNING id::text`, wfID).Scan(&run1); err != nil {
		t.Fatal(err)
	}
	longProposalSummary := "Add readable summaries across workflows\n\nand DAG map cards " + strings.Repeat("with clear context ", 20)
	var prop1 string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_proposals(account_id, workflow_id, operation, status, summary, input, before_state, proposed_state, proposed_by, proposer, started_run_id, created_at, expires_at)
		VALUES(1, $1, 'run', 'applied', $2, 'Long prompt 1', '{}'::jsonb, '{}'::jsonb, 'agent', 'ann-host', $3, now(), now() + interval '7 days') RETURNING id::text`,
		wfID, longProposalSummary, run1).Scan(&prop1); err != nil {
		t.Fatal(err)
	}

	// Run 2: already has its own task_summary; backfill must preserve it.
	var run2 string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs(account_id, workflow_id, version, host, title, task_summary, input, status, created_at, updated_at)
		VALUES(1, $1, 1, 'ann-host', 'Raw prompt prefix for run 2...', 'Keep existing summary', 'Long prompt 2', 'waiting_dependency', now(), now()) RETURNING id::text`, wfID).Scan(&run2); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_proposals(account_id, workflow_id, operation, status, summary, input, before_state, proposed_state, proposed_by, proposer, started_run_id, created_at, expires_at)
		VALUES(1, $1, 'run', 'applied', 'Should not overwrite existing', 'Long prompt 2', '{}'::jsonb, '{}'::jsonb, 'agent', 'ann-host', $2, now(), now() + interval '7 days')`,
		wfID, run2); err != nil {
		t.Fatal(err)
	}

	// Run 2 depends on Run 1 (via prop1) to verify dependency status views.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_run_dependencies(account_id, run_id, depends_on_run_id, depends_on_proposal_id, condition, created_at)
		VALUES(1, $1, $2, $3, 'on_success', now())`, run2, run1, prop1); err != nil {
		t.Fatal(err)
	}

	// Pending proposal depending on prop1/run1.
	var prop2 string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_proposals(account_id, workflow_id, operation, status, summary, input, before_state, proposed_state, proposed_by, proposer, created_at, expires_at)
		VALUES(1, $1, 'run', 'pending', 'Pending downstream proposal summary', 'Downstream input', '{}'::jsonb, '{}'::jsonb, 'agent', 'ann-host', now(), now() + interval '7 days') RETURNING id::text`,
		wfID).Scan(&prop2); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_proposal_dependencies(account_id, proposal_id, depends_on_proposal_id, condition, created_at)
		VALUES(1, $1, $2, 'on_success', now())`, prop2, prop1); err != nil {
		t.Fatal(err)
	}

	// Link run1 to a Grimm session so grimm_workflow_run_status is exercised.
	var sessID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO grimm_sessions(account_id, title, host, repo, branch, status, created_at)
		VALUES(1, 'Summary test session', 'ann-host', '/w/app', 'grimm/summary-test', 'active', now()) RETURNING id::text`).Scan(&sessID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO grimm_workflow_runs(account_id, session_id, proposal_id, run_id, requested_by, created_at)
		VALUES(1, $1, $2, $3, 'grimm', now())`, sessID, prop1, run1); err != nil {
		t.Fatal(err)
	}

	// Re-run our migration to verify the backfill runs cleanly and idempotently.
	if _, err := d.Owner.Exec(ctx, `DELETE FROM schema_migrations WHERE version = '20261202T0226_workflow_run_summaries'`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}

	var got1, got2 string
	if err := ann.QueryRow(ctx, `SELECT task_summary FROM workflow_runs WHERE id = $1`, run1).Scan(&got1); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got1, "Add readable summaries across workflows and DAG map cards") || utf8.RuneCountInString(got1) != 280 || !strings.HasSuffix(got1, "…") {
		t.Fatalf("backfilled run1 task_summary = %q (len %d), want normalized 280-rune summary ending with ellipsis", got1, utf8.RuneCountInString(got1))
	}
	if err := ann.QueryRow(ctx, `SELECT task_summary FROM workflow_runs WHERE id = $1`, run2).Scan(&got2); err != nil {
		t.Fatal(err)
	}
	if got2 != "Keep existing summary" {
		t.Fatalf("run2 task_summary = %q, want existing summary preserved", got2)
	}

	// Verify all updated views expose the readable summary ahead of raw title.
	var qTitle string
	if err := ann.QueryRow(ctx, `SELECT title FROM workflow_run_queue WHERE run_id = $1`, run1).Scan(&qTitle); err != nil {
		t.Fatal(err)
	}
	if qTitle != got1 {
		t.Fatalf("workflow_run_queue.title = %q, want %q", qTitle, got1)
	}

	var gTitle, gSummary string
	if err := ann.QueryRow(ctx, `SELECT title, summary FROM workflow_graph_nodes WHERE kind = 'run' AND id = $1`, run1).Scan(&gTitle, &gSummary); err != nil {
		t.Fatal(err)
	}
	if gTitle != got1 || gSummary != got1 {
		t.Fatalf("workflow_graph_nodes = (%q, %q), want (%q, %q)", gTitle, gSummary, got1, got1)
	}

	var depRunTitle, depPropTitle string
	if err := ann.QueryRow(ctx, `SELECT target_title FROM workflow_run_dependency_status WHERE run_id = $1`, run2).Scan(&depRunTitle); err != nil {
		t.Fatal(err)
	}
	if depRunTitle != got1 {
		t.Fatalf("workflow_run_dependency_status.target_title = %q, want %q", depRunTitle, got1)
	}
	if err := ann.QueryRow(ctx, `SELECT target_title FROM workflow_proposal_dependency_status WHERE proposal_id = $1`, prop2).Scan(&depPropTitle); err != nil {
		t.Fatal(err)
	}
	if depPropTitle != got1 {
		t.Fatalf("workflow_proposal_dependency_status.target_title = %q, want %q", depPropTitle, got1)
	}

	var grimmSummary, grimmRunTitle string
	if err := ann.QueryRow(ctx, `SELECT summary, run_title FROM grimm_workflow_run_status WHERE run_id = $1`, run1).Scan(&grimmSummary, &grimmRunTitle); err != nil {
		t.Fatal(err)
	}
	if grimmSummary != got1 || grimmRunTitle != got1 {
		t.Fatalf("grimm_workflow_run_status = (%q, %q), want (%q, %q)", grimmSummary, grimmRunTitle, got1, got1)
	}

	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
}
