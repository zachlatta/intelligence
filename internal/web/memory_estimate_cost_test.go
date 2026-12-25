package web

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// agentMinutesRead is how many agent_minutes rows a query's plan read, from EXPLAIN ANALYZE.
func agentMinutesRead(t *testing.T, d dbtest.DB, query string, args ...any) float64 {
	t.Helper()
	var plan []byte
	if err := d.Owner.QueryRow(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	var nodes []struct{ Plan map[string]any }
	if err := json.Unmarshal(plan, &nodes); err != nil {
		t.Fatal(err)
	}
	var walk func(map[string]any) float64
	walk = func(n map[string]any) float64 {
		var rows float64
		if n["Relation Name"] == "agent_minutes" {
			rows += n["Actual Rows"].(float64) * n["Actual Loops"].(float64)
		}
		children, _ := n["Plans"].([]any)
		for _, c := range children {
			rows += walk(c.(map[string]any))
		}
		return rows
	}
	return walk(nodes[0].Plan)
}

// A run's memory estimate reads the estimate views filtered to one host, workflow and repository.
// Those reads must not aggregate every other run's agent minutes first: in production that took
// 2.6 s for each run start, inside the host's queue lock.
func TestMemoryEstimateViewsReadOnlyTheMatchingRuns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	sendReport(t, h, wfReport())
	second := wfReport()
	second.Name = "host-2"
	sendReport(t, h, second)
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/srv/a"}
	wf := createWorkflow(t, h, def)
	other := createWorkflow(t, h, def)
	hostRuns(t, d, wf, "host-1", "/srv/a", 2*gib, 3*gib)
	hostRuns(t, d, other, "host-2", "/srv/b", 5*gib, 5*gib, 5*gib, 5*gib, 5*gib, 5*gib, 5*gib, 5*gib)
	// The minutes of agents of no run, as most are: with only the runs' few, reading the whole table is
	// the cheapest plan there is.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max)
		SELECT m.host, 'other-' || a, m.minute - n * interval '1 minute', m.mem_max
		FROM (SELECT * FROM agent_minutes LIMIT 1) m, generate_series(1, 50) a, generate_series(1, 100) n`); err != nil {
		t.Fatal(err)
	}
	// dbtest empties a reused database with DELETE, which keeps the planner's statistics: these reads
	// would be planned for whatever rows the test before had, or with no statistics at all, by chance.
	// Statistics of this test's own rows, as autovacuum would gather in production.
	if _, err := d.Owner.Exec(t.Context(), "ANALYZE workflow_run_agents, agent_minutes, workflow_runs"); err != nil {
		t.Fatal(err)
	}
	var account int64
	var run string
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id, id::text FROM workflow_runs WHERE workflow_id=$1 AND repo='/srv/a' LIMIT 1`, wf).Scan(&account, &run); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		query string
		args  []any
		want  float64 // the matching runs' minutes
	}{
		{"SELECT * FROM workflow_run_memory WHERE run_id=$1", []any{run}, 1},
		{"SELECT * FROM workflow_memory_estimate WHERE account_id=$1 AND host=$2 AND workflow_id=$3 AND repo=$4", []any{account, "host-1", wf, "/srv/a"}, 2},
		{"SELECT * FROM workflow_memory_estimate_history WHERE account_id=$1 AND host=$2 AND workflow_id=$3 AND repo=$4", []any{account, "host-1", wf, "/srv/a"}, 2},
		{"SELECT * FROM workflow_memory_estimate WHERE account_id=$1 AND host=$2 AND workflow_id=$3 AND repo IS NULL", []any{account, "host-1", wf}, 2},
		{"SELECT * FROM workflow_memory_estimate_history WHERE account_id=$1 AND host=$2 AND workflow_id IS NULL AND repo=$3", []any{account, "host-1", "/srv/a"}, 2},
	} {
		if got := agentMinutesRead(t, d, c.query, c.args...); got > c.want {
			t.Errorf("%s read %v agent minutes, want at most the matching runs' %v", c.query, got, c.want)
		}
	}
	// and they still answer what they did
	var est, hist, observed int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT e.estimated_memory_bytes, e.observed_runs, h.estimated_memory_bytes
		FROM workflow_memory_estimate e JOIN workflow_memory_estimate_history h USING (account_id, host, workflow_id, repo)
		WHERE e.host='host-1' AND e.workflow_id=$1 AND e.repo='/srv/a'`, wf).Scan(&est, &observed, &hist); err != nil {
		t.Fatal(err)
	}
	p85 := int64(math.Ceil(float64(2*gib) + 0.85*float64(gib))) // continuous p85 of 2 and 3 GiB
	if observed != 2 || est != p85 || hist != p85 {
		t.Fatalf("estimate %d over %d runs, history %d; want %d over 2", est, observed, hist, p85)
	}
	var rows int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_memory_estimate_history`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 6 { // per host: the workflow in the repository, the repository, the workflow
		t.Fatalf("history has %d groupings, want 6", rows)
	}
}

// memoryReads counts the statements a pool sends that read the memory estimate views.
type memoryReads struct{ n atomic.Int64 }

func (c *memoryReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	c.n.Add(int64(strings.Count(d.SQL, "workflow_memory_estimate")))
	return ctx
}

func (c *memoryReads) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A run with history of its own workflow and repository on its host takes that estimate without
// reading the fallbacks (other hosts, the workflow's other repositories), which are the costly ones.
func TestRunStartReadsOnlyTheMemoryEstimateItUses(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	cfg, err := pgxpool.ParseConfig(d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	reads := &memoryReads{}
	cfg.ConnConfig.Tracer = reads
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h := newServer(t, d, pool, "v", func(c *Config) { c.QueueInterval = time.Hour })
	sendReport(t, h, wfReport())
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/srv/a"}
	wf := createWorkflow(t, h, def)
	hostRuns(t, d, wf, "host-1", "/srv/a", 2*gib)
	before := reads.n.Load()
	id := startRun(t, h, wf, "with history")
	if n := reads.n.Load() - before; n != 1 {
		t.Fatalf("starting the run read the memory estimate views %d times, want 1", n)
	}
	if got := runField(t, h, id, "estimated_memory_source"); got != "from this host's history" {
		t.Fatalf("source = %v", got)
	}
}
