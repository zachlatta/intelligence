package web

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// hostWideRunAgentsSQL is runAgents' query before it was scoped to the run: it read every agent
// the host ever had, through recorded_agents, then kept the run's. The new query must return
// exactly what it returned.
const hostWideRunAgentsSQL = `WITH RECURSIVE members AS (
        SELECT a.* FROM recorded_agents a WHERE a.host=$1 AND ($3::boolean OR
            (NOT EXISTS (SELECT 1 FROM workflow_run_agents h WHERE h.run_id=$4)
                AND EXISTS (SELECT 1 FROM agents live WHERE live.host=a.host AND live.id=a.id)
                AND (a.created_at IS NULL OR a.created_at <= $5::timestamptz OR a.id=ANY($2))) OR EXISTS
            (SELECT 1 FROM workflow_run_agents h WHERE h.run_id=$4 AND h.host=a.host AND h.agent_id=a.id))
    ), tree AS (
		SELECT a.id, a.title, a.provider, a.model, a.status, a.parent_id, 0 AS depth,
			ARRAY[lpad(array_position($2::text[], a.id)::text, 3, '0')] AS path
		FROM members a WHERE a.host = $1 AND a.id = ANY($2)
		UNION ALL
		SELECT a.id, a.title, a.provider, a.model, a.status, a.parent_id, t.depth + 1,
			t.path || (coalesce(to_char(a.created_at AT TIME ZONE 'UTC', 'YYYYMMDDHH24MISSUS'), '') || a.id)
		FROM members a JOIN tree t ON a.parent_id = t.id WHERE a.host = $1 AND t.depth < 6)
		SELECT id, title, provider, model, status, parent_id, depth FROM tree ORDER BY path`

// noiseSnapshots is how many snapshots other runs left on the host: about production's count.
const noiseSnapshots = 6000

type runAgentsFixture struct {
	t      *testing.T
	h      *testServer
	b      *rawHost
	rep    hostclient.Report
	run    string
	other  string
	reader *pgxpool.Pool
}

// newRunAgentsFixture is a running run on host-1 whose orchestrator has two live sub-agents and,
// remembered only in snapshots, a closed child and grandchild. Another, finished run on the host
// holds a newer snapshot of that child and noiseSnapshots snapshots of unrelated agents.
func newRunAgentsFixture(t *testing.T) *runAgentsFixture {
	t.Helper()
	hh, d := dbServer(t)
	h := hh.(*testServer)
	rep := wfReport()
	rep.Paseo.Agents = append([]hostclient.Agent{}, rep.Paseo.Agents...)
	rep.Paseo.Agents[1].ParentID = agentA1
	rep.Paseo.Agents[2].ParentID = agentA1
	sendReport(t, h, rep)
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "run agents")
	succeed(t, b, b.command(), `{"workspaceId":"w-app","agentId":"`+agentA1+`"}`)
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	ctx := t.Context()
	var other string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs
		SELECT (jsonb_populate_record(NULL::workflow_runs, to_jsonb(r) || jsonb_build_object(
			'id', gen_random_uuid(), 'status', 'succeeded', 'finished_at', now(), 'workspace_id', 'w-other',
			'orchestrator_id', 'other-orchestrator', 'project_agent_id', ''))).*
		FROM workflow_runs r WHERE r.id = $1 RETURNING id::text`, run).Scan(&other); err != nil {
		t.Fatal(err)
	}
	snapshot := `INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at)
		VALUES ($1, 'host-1', $2, jsonb_build_object('host', 'host-1', 'id', $2::text, 'workspace_id', 'w-app',
			'parent_id', $3::text, 'title', $4::text, 'provider', 'claude', 'model', 'claude-opus-5-5', 'status', 'running',
			'requires_attention', true, 'created_at', $5::timestamptz), '{"id":"w-app"}', $6)`
	at := t0.Add(-30 * time.Minute)
	a3 := rep.Paseo.Agents[2].ID
	for _, s := range []struct {
		run, id, parent, title string
		created, captured      time.Time
	}{
		{run, "gone-child", a3, "Old title", at, at},
		{run, "gone-grandchild", "gone-child", "Grandchild", at.Add(time.Minute), at},
		{other, "gone-child", a3, "Newer title", at, at.Add(time.Hour)},
	} {
		if _, err := d.Owner.Exec(ctx, snapshot, s.run, s.id, s.parent, s.title, s.created, s.captured); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at)
		SELECT $1, 'host-1', 'noise-' || i, jsonb_build_object('host', 'host-1', 'id', 'noise-' || i, 'workspace_id', 'w-other',
			'parent_id', CASE WHEN i % 2 = 0 THEN 'other-orchestrator' ELSE '' END, 'title', 'noise', 'status', 'idle'),
			'{"id":"w-other"}', now()
		FROM generate_series(1, $2::int) i`, other, noiseSnapshots); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, "ANALYZE workflow_run_agents"); err != nil {
		t.Fatal(err)
	}
	reader, err := h.store.Reader(ctx, h.acct)
	if err != nil {
		t.Fatal(err)
	}
	return &runAgentsFixture{t: t, h: h, b: b, rep: rep, run: run, other: other, reader: reader}
}

func (f *runAgentsFixture) owner(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.h.d.Owner.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *runAgentsFixture) report(agents ...hostclient.Agent) {
	f.t.Helper()
	rep := f.rep
	rep.Paseo.Agents = agents
	if ack := f.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		f.t.Fatal(ack.Error)
	}
}

func (f *runAgentsFixture) runRow() runRow {
	f.t.Helper()
	rows, err := f.reader.Query(f.t.Context(), runRowSelect+"WHERE r.id = $1", f.run)
	if err != nil {
		f.t.Fatal(err)
	}
	r, err := pgx.CollectExactlyOneRow(rows, scanRunRow)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// check reads the run's agents, checks they are what the host-wide query read, and returns them.
func (f *runAgentsFixture) check() []agentRow {
	f.t.Helper()
	r := f.runRow()
	got, err := runAgents(f.t.Context(), f.reader, r)
	if err != nil {
		f.t.Fatal(err)
	}
	rows, err := f.reader.Query(f.t.Context(), hostWideRunAgentsSQL, r.Host, []string{r.Orchestrator}, r.Live(), r.ID, r.FinishedAt)
	if err != nil {
		f.t.Fatal(err)
	}
	want, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentRow, error) {
		a := agentRow{Host: r.Host}
		err := row.Scan(&a.ID, &a.Title, &a.Provider, &a.Model, &a.Status, &a.Parent, &a.Depth)
		return a, err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	if r.ProjectAgent != "" {
		f.t.Fatalf("fixture run has a project agent %q", r.ProjectAgent)
	}
	if !slices.Equal(got, want) {
		f.t.Fatalf("run agents differ from the host-wide query:\n got %+v\nwant %+v", got, want)
	}
	return got
}

// scanned is how many workflow_run_agents rows reading the run's agents touched.
func (f *runAgentsFixture) scanned() float64 {
	f.t.Helper()
	r := f.runRow()
	var plan []struct {
		Plan json.RawMessage `json:"Plan"`
	}
	var raw []byte
	if err := f.reader.QueryRow(f.t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+runAgentsSQL,
		r.Host, []string{r.Orchestrator}, r.Live(), r.ID, r.FinishedAt).Scan(&raw); err != nil {
		f.t.Fatal(err)
	}
	if testing.Verbose() {
		rows, err := f.reader.Query(f.t.Context(), "EXPLAIN (ANALYZE, BUFFERS) "+runAgentsSQL,
			r.Host, []string{r.Orchestrator}, r.Live(), r.ID, r.FinishedAt)
		if err != nil {
			f.t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			f.t.Fatal(err)
		}
		f.t.Logf("plan (live=%v):\n%s", r.Live(), strings.Join(lines, "\n"))
	}
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
		f.t.Fatalf("plan %s: %v", raw, err)
	}
	var walk func(json.RawMessage) float64
	walk = func(m json.RawMessage) float64 {
		var n struct {
			Relation string            `json:"Relation Name"`
			Rows     float64           `json:"Actual Rows"`
			Loops    float64           `json:"Actual Loops"`
			Removed  float64           `json:"Rows Removed by Filter"`
			Plans    []json.RawMessage `json:"Plans"`
		}
		if err := json.Unmarshal(m, &n); err != nil {
			f.t.Fatal(err)
		}
		total := 0.0
		if n.Relation == "workflow_run_agents" {
			total += (n.Rows + n.Removed) * n.Loops
		}
		for _, c := range n.Plans {
			total += walk(c)
		}
		return total
	}
	return walk(plan[0].Plan)
}

func ids(agents []agentRow) []string {
	out := make([]string, len(agents))
	for i, a := range agents {
		out[i] = a.ID
	}
	return out
}

func TestRunAgentsMatchTheHostWideReadForEveryKindOfRun(t *testing.T) {
	t.Parallel()
	f := newRunAgentsFixture(t)
	a2, a3 := f.rep.Paseo.Agents[1].ID, f.rep.Paseo.Agents[2].ID
	// A live run: live agents as reported, and the closed child from its newest snapshot.
	got := f.check()
	if want := []string{agentA1, a3, "gone-child", "gone-grandchild", a2}; !slices.Equal(ids(got), want) {
		t.Fatalf("live run agents %v, want %v", ids(got), want)
	}
	if got[0].Status != "running" || got[2].Title != "Newer title" || got[2].Status != "closed" || got[3].Depth != 3 {
		t.Fatalf("live run agents %+v", got)
	}

	// A finished run with snapshots: a3 is no longer live, so its snapshot stands in, closed;
	// agentA1 is both live and remembered, and its live row wins. Later work is not the run's.
	f.owner("UPDATE workflow_runs SET status='succeeded', finished_at=now() WHERE id=$1", f.run)
	later := hostclient.Agent{ID: "later-agent", WorkspaceID: "w-app", ParentID: agentA1, Title: "Later", CreatedAt: time.Now().Add(time.Hour)}
	f.report(f.rep.Paseo.Agents[0], f.rep.Paseo.Agents[1], later)
	got = f.check()
	if want := []string{agentA1, a3, "gone-child", "gone-grandchild", a2}; !slices.Equal(ids(got), want) {
		t.Fatalf("finished run agents %v, want %v", ids(got), want)
	}
	if got[0].Status != "running" || got[1].Status != "closed" || got[1].Title != "Audit" {
		t.Fatalf("finished run agents %+v", got)
	}

	// A legacy run, finished before snapshots existed: the live agents started before it ended.
	f.owner("DELETE FROM workflow_run_agents WHERE run_id=$1", f.run)
	got = f.check()
	if want := []string{agentA1, a2}; !slices.Equal(ids(got), want) {
		t.Fatalf("legacy run agents %v, want %v", ids(got), want)
	}

	// A live run without snapshots (its workspace was never listed) reads the live tree.
	f.owner("UPDATE workflow_runs SET status='running', finished_at=NULL WHERE id=$1", f.run)
	got = f.check()
	if want := []string{agentA1, a2, "later-agent"}; !slices.Equal(ids(got), want) {
		t.Fatalf("unsnapshotted live run agents %v, want %v", ids(got), want)
	}
}

func TestRunAgentsReadOnlyTheRunsSnapshots(t *testing.T) {
	t.Parallel()
	f := newRunAgentsFixture(t)
	if n := f.scanned(); n > 100 {
		t.Errorf("live run read %v workflow_run_agents rows; other runs left %d", n, noiseSnapshots)
	}
	f.owner("UPDATE workflow_runs SET status='succeeded', finished_at=now() WHERE id=$1", f.run)
	if n := f.scanned(); n > 100 {
		t.Errorf("finished run read %v workflow_run_agents rows; other runs left %d", n, noiseSnapshots)
	}
}
