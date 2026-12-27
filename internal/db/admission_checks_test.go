package db_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The queue asks for a run's last check under a host's lock: by index, however many there are.
func TestARunsLastAdmissionCheckIsReadByIndex(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		SELECT 1, $1, 1, 'host-1', 'Run', 'in', 'queued', now(), now() FROM generate_series(1, 200)`, f.wf)
	f.exec(`INSERT INTO admission_checks (account_id, run_id, at, host, outcome, decided_by, static_admits, static_reason, dynamic_admits, dynamic_reason, basis, active_runs, starting_runs)
		SELECT 1, r.id, now(), 'host-1', 'waited', 'static', true, '', false, '', 'none', 0, 0 FROM workflow_runs r, generate_series(1, 50)`)
	f.exec(`ANALYZE workflow_runs, admission_checks`)
	rows, err := f.d.Owner.Query(ctx, `EXPLAIN SELECT (SELECT a.outcome FROM admission_checks a WHERE a.run_id = r.id ORDER BY a.id DESC LIMIT 1) FROM workflow_runs r`)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if plan := strings.Join(lines, "\n"); !strings.Contains(plan, "admission_checks_run") {
		t.Errorf("not by its index:\n%s", plan)
	}
}
