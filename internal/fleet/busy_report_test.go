package fleet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// busyHost is host-1 with active runs of 12 agents each (an orchestrator, its workers in the run's
// workspace and in their own, and theirs), and history: each of past finished runs left 12 archived
// captures, and every agent ever has a saved chat. It returns the host's report.
func busyHost(t testing.TB, d dbtest.DB, active, past int) hostclient.Report {
	t.Helper()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const wf = "00000000-0000-4000-8000-0000000000f1"
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'r1')`)
	exec(`INSERT INTO hosts (name, last_seen) VALUES ('host-1', now())`)
	exec(`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ($1, 1, 'wf', 1, now(), now())`, wf)
	exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at) VALUES ($1, 1, 1, '{}', now())`, wf)
	exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, workspace_id, orchestrator_id, created_at, updated_at, finished_at)
		SELECT 1, $1, 1, 'host-1', 'run', 'in', CASE WHEN n <= $2 THEN 'running' ELSE 'succeeded' END, 'paseo', 'w-' || n, 'a-' || n || '-1', now(), now(),
			CASE WHEN n > $2 THEN now() END
		FROM generate_series(1, $2::int + $3::int) n`, wf, active, past)
	exec(`INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at, archived)
		SELECT r.id, 'host-1', a.id, jsonb_build_object('host', 'host-1', 'id', a.id, 'workspace_id', r.workspace_id, 'parent_id', '', 'title', repeat('title ', 10), 'provider', 'claude', 'status', 'idle'),
			jsonb_build_object('host', 'host-1', 'id', r.workspace_id, 'name', repeat('name ', 10), 'directory', '/w/' || r.workspace_id), now(), true
		FROM workflow_runs r CROSS JOIN LATERAL (SELECT 'old-' || r.workspace_id || '-' || k AS id FROM generate_series(1, 12) k) a`)
	exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) SELECT DISTINCT host, agent_id, 'e', now() FROM workflow_run_agents`)
	rep := hostclient.Report{Name: "host-1", CollectedAt: t1, Paseo: hostclient.PaseoStatus{Connected: true}}
	for run := 1; run <= active; run++ {
		w := fmt.Sprintf("w-%d", run)
		rep.Paseo.Workspaces = append(rep.Paseo.Workspaces, hostclient.Workspace{ID: w, Name: w, Directory: "/w/" + w},
			hostclient.Workspace{ID: w + "-side", Name: w + " side", Directory: "/w/" + w + "-side"})
		for k := 1; k <= 12; k++ {
			a := hostclient.Agent{ID: fmt.Sprintf("a-%d-%d", run, k), WorkspaceID: w, Title: "worker", Provider: "claude", Status: "running", CreatedAt: t1}
			if k > 1 {
				a.ParentID = fmt.Sprintf("a-%d-%d", run, k/2)
			}
			if k > 6 {
				a.WorkspaceID = w + "-side"
			}
			rep.Paseo.Agents = append(rep.Paseo.Agents, a)
		}
	}
	exec(`ANALYZE`)
	return rep
}

// BenchmarkBusyHostReport times the transaction that stores a host's report, which holds the host's
// 25 active runs locked, as the history of its finished runs grows.
func BenchmarkBusyHostReport(b *testing.B) {
	for _, past := range []int{0, 500, 1500} {
		b.Run(fmt.Sprintf("past=%d", past), func(b *testing.B) {
			d := dbtest.New(b)
			rep := busyHost(b, d, 25, past)
			r := New(d.Owner)
			b.ResetTimer()
			for range b.N {
				if err := r.Record(ctx, rep, time.Now()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Looking for chats to remove reads the captures' index, not recorded_agents: that view rebuilds
// the host's whole history from JSON, once for each chat.
func TestReportDoesNotRebuildHistoryForEachChat(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	busyHost(t, d, 2, 20)
	rows, err := d.Owner.Query(ctx, `EXPLAIN SELECT EXISTS (SELECT 1 `+goneChats+`)`, "host-1")
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if plan := strings.Join(lines, "\n"); strings.Contains(plan, "jsonb_populate_record") || strings.Contains(plan, "Unique") {
		t.Errorf("the chats' check rebuilds captures:\n%s", plan)
	}
}

// A report removes the chats of agents that are neither live nor captured by a run, and no others.
func TestReportKeepsChatsOfLiveAndCapturedAgents(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	rep := busyHost(t, d, 1, 1)
	for _, q := range []string{
		`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', 1, 'k', now())`,
		`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'a-1-1', 'e', now()), ('host-1', 'gone', 'e', now())`,
	} {
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := New(d.Owner).Record(ctx, rep, time.Now()); err != nil {
		t.Fatal(err)
	}
	var live, captured, gone int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE agent_id = 'a-1-1'), count(*) FILTER (WHERE agent_id LIKE 'old-%'),
		count(*) FILTER (WHERE agent_id = 'gone') FROM transcripts`).Scan(&live, &captured, &gone); err != nil {
		t.Fatal(err)
	}
	if live != 1 || captured != 24 || gone != 0 {
		t.Errorf("chats kept: %d live, %d captured, %d gone; want 1, 24, 0", live, captured, gone)
	}
}

// begin opens a transaction that ends with the test at the latest.
func begin(t *testing.T, d dbtest.DB) pgx.Tx {
	t.Helper()
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback(context.WithoutCancel(ctx)) }) //nolint:errcheck
	return tx
}

// While a report has captured a run, a change that leaves the run unfinished can lock it, and a
// terminal move cannot.
func TestReportLocksOutOnlyTerminalMoves(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	rep := busyHost(t, d, 1, 0)
	if err := New(d.Owner).Record(ctx, rep, time.Now()); err != nil {
		t.Fatal(err)
	}
	report := begin(t, d)
	if err := CaptureWorkflowAgents(ctx, report, "host-1", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	sweep := begin(t, d)
	if _, err := sweep.Exec(ctx, `SELECT 1 FROM workflow_runs FOR NO KEY UPDATE NOWAIT`); err != nil {
		t.Errorf("a watchdog cannot lock the run during a report: %v", err)
	}
	if err := sweep.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var run string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM workflow_runs`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	move := begin(t, d)
	if _, err := move.Exec(ctx, `SET LOCAL lock_timeout = '50ms'`); err != nil {
		t.Fatal(err)
	}
	var pg *pgconn.PgError
	if err := CaptureWorkflowAgents(ctx, move, "host-1", run, time.Now()); !errors.As(err, &pg) || pg.Code != "55P03" {
		t.Errorf("a terminal move's snapshot during a report: %v, want it to wait for the report", err)
	}
}

// A report that arrives while a terminal move is under way waits for it, then leaves the ended
// run's agents as the move recorded them.
func TestReportDuringATerminalMoveCapturesNothingMore(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	rep := busyHost(t, d, 1, 0)
	if err := r.Record(ctx, rep, time.Now()); err != nil {
		t.Fatal(err)
	}
	var run string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM workflow_runs`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	move := begin(t, d)
	if _, err := move.Exec(ctx, `SELECT 1 FROM workflow_runs WHERE id = $1 FOR UPDATE`, run); err != nil {
		t.Fatal(err)
	}
	if err := CaptureWorkflowAgents(ctx, move, "host-1", run, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := move.Exec(ctx, `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "later", WorkspaceID: "w-1", ParentID: "a-1-1", Status: "running"})
	reported := make(chan error, 1)
	go func() { reported <- r.Record(ctx, rep, time.Now()) }()
	select {
	case err := <-reported:
		t.Fatalf("the report did not wait for the move: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := move.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-reported; err != nil {
		t.Fatal(err)
	}
	var later int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_agents WHERE agent_id = 'later'`).Scan(&later); err != nil {
		t.Fatal(err)
	}
	if later != 0 {
		t.Error("the ended run gained an agent")
	}
}
