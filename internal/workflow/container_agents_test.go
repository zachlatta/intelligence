package workflow

import (
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The agents of a run's container are kept with the run (workflow_run_agents), and its host measures their
// processes as any agent's. They are none of the host's own Paseo: they count neither in the room its runs take, nor
// in what a workflow is estimated to need, nor as an agent on record that could approve a proposal.
func TestAContainersAgentsAreNotTheHosts(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	run, _, _, _ := g.addV2Run("worker-a", nil, "")
	at := g.now.Truncate(time.Minute)
	g.exec("UPDATE workflow_runs SET created_at = $2, orchestrator_id = 'top', status = 'running' WHERE id = $1", run, at.Add(-time.Hour))
	add := func(id, box string) {
		g.exec(`INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at, container_id)
			VALUES ($1, 'worker-a', $2::text, jsonb_build_object('host', 'worker-a', 'id', $2::text, 'parent_id', '', 'title', $2::text, 'status', 'running', 'created_at', $3::timestamptz), '{}', $3, $4)`, run, id, at, box)
		g.exec(`INSERT INTO agent_minutes (host, agent_id, minute, mem_max, cpu_seconds) VALUES ('worker-a', $1, $2, 1000, 60)`, id, at)
	}
	add("guest", "ir-x-g0")
	read := func() (resident int64, members []string, onRecord bool) {
		t.Helper()
		if err := pgx.BeginFunc(t.Context(), g.p, func(tx pgx.Tx) error {
			c, err := g.e.loadCapacity(t.Context(), tx, "worker-a", "")
			if err != nil {
				return err
			}
			for _, r := range c.runs {
				resident += r.Resident
			}
			rows, err := tx.Query(t.Context(), "SELECT m.id FROM workflow_runs r, LATERAL ("+runMembersSQL+" SELECT id FROM members) m WHERE r.id = $1", run)
			if err != nil {
				return err
			}
			if members, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return err
			}
			p, err := partyTx(t.Context(), tx, 1, "worker-a", "guest")
			onRecord = p.recorded
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return resident, members, onRecord
	}
	resident, members, onRecord := read()
	if resident != 0 || slices.Contains(members, "guest") || onRecord {
		t.Errorf("a container's agent: %d bytes of the host's runs, members %v, on record %v", resident, members, onRecord)
	}
	g.exec("UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1", run, at)
	estimates := "SELECT (SELECT count(*) FROM workflow_run_memory WHERE run_id = $1) || ' ' || (SELECT count(*) FROM workflow_cpu_estimate)"
	if got := g.one(estimates, run); got != "0 0" {
		t.Errorf("estimates from a container's agent: %s", got)
	}

	// The same agent in the host's own Paseo is all of these, so the fixture can tell.
	g.exec("UPDATE workflow_run_agents SET container_id = ''")
	if got := g.one(estimates, run); got != "1 1" {
		t.Errorf("estimates from a host's agent: %s", got)
	}
	g.exec("UPDATE workflow_runs SET status = 'running', finished_at = NULL WHERE id = $1", run)
	if resident, members, onRecord = read(); resident != 1000 || !slices.Contains(members, "guest") || !onRecord {
		t.Errorf("a host's agent: %d bytes, members %v, on record %v", resident, members, onRecord)
	}
}
