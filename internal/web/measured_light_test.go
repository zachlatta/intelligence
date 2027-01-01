package web

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// cpuRun records one run of wf on host-1 that ended with status `ago`, whose two agents together
// used cores CPU cores in each of its two measured minutes and 200 MiB.
func cpuRun(t *testing.T, d dbtest.DB, wf, status string, ago time.Duration, cores float64) {
	t.Helper()
	end := time.Now().UTC().Truncate(time.Minute).Add(-ago)
	var id string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status,
		created_at, updated_at, finished_at, repo, project_selected)
		SELECT w.account_id, w.id, w.version, 'host-1', 'past', 'past', $2, $3::timestamptz - interval '10 minutes', $3, $3,
			coalesce(v.definition->'project'->>'directory', '/w/app'), true
		FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $1 RETURNING id::text`, wf, status, end).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for i, share := range []float64{0.25, 0.75} {
		agent := fmt.Sprintf("cpu-%s-%d", id, i)
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at)
			VALUES ($1, 'host-1', $2, '{}', '{}', $3)`, id, agent, end); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, cpu_seconds, mem_max)
			SELECT 'host-1', $1, $2::timestamptz - i * interval '1 minute', $3, $4 FROM generate_series(1, 2) i`,
			agent, end, 60*cores*share, int64(100<<20)); err != nil {
			t.Fatal(err)
		}
	}
}

func cpuRuns(t *testing.T, d dbtest.DB, wf string, cores ...float64) {
	t.Helper()
	for i, c := range cores {
		cpuRun(t, d, wf, "succeeded", time.Duration(i+1)*time.Hour, c)
	}
}

// loadedMinute records a minute of host-1 (8 CPUs, 100 GiB) with mem of its memory used.
func loadedMinute(t *testing.T, d dbtest.DB, at time.Time, cpu, load1, mem float64) {
	t.Helper()
	const total = 100 * gib
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('host-1', $1, 12, 8, $2, $3, $4, $5)`, at, cpu, load1, total, int64(float64(total)*(1-mem))); err != nil {
		t.Fatal(err)
	}
}

// workflow_cpu_estimate is each workflow's p95 and mean, across its runs that succeeded in the last fourteen
// days, of the cores a run's agents together used on average over its measured minutes.
func TestWorkflowCPUEstimateMeasuresTheWorkflowsRecentRuns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf, other := namedWorkflow(t, h, "measured", "/w/app"), namedWorkflow(t, h, "other", "/w/app")
	cpuRuns(t, d, wf, 0.1, 0.2, 0.3, 0.4, 0.5)
	cpuRuns(t, d, other, 3)
	// none of these measures it: a run too old, one that failed, one whose CPU is unknown
	cpuRun(t, d, wf, "succeeded", 15*24*time.Hour, 6)
	cpuRun(t, d, wf, "failed", time.Hour, 6)
	pastRuns(t, d, wf, gib)
	// nor does an agent's CPU outside its run, before it or after it
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, cpu_seconds)
		SELECT 'host-1', h.agent_id, m.minute, 600 FROM workflow_run_agents h JOIN workflow_runs r ON r.id = h.run_id,
			LATERAL (VALUES (r.created_at - interval '5 minutes'), (r.finished_at + interval '5 minutes')) m(minute)
		WHERE r.workflow_id = $1 AND h.agent_id LIKE 'cpu-%'`, wf); err != nil {
		t.Fatal(err)
	}
	code, r := sqlPost(t, h, q("SELECT observed_runs, p95_cores, mean_cores FROM workflow_cpu_estimate WHERE workflow_id = '"+wf+"'"))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != float64(5) || math.Abs(r.Rows[0][1].(float64)-0.48) > 1e-6 || math.Abs(r.Rows[0][2].(float64)-0.3) > 1e-6 {
		t.Fatalf("estimate = %d %+v, want p95 0.48 and mean 0.3 cores over 5 runs", code, r)
	}
}

// A cache miss reads the estimate inside its host's queue lock, so a filter on workflows must
// reach the runs: it reads no other workflow's agent minutes.
func TestWorkflowCPUEstimateReadsOnlyTheMatchingRuns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf, other := namedWorkflow(t, h, "measured", "/w/app"), namedWorkflow(t, h, "other", "/w/app")
	cpuRun(t, d, wf, "succeeded", 20*time.Hour, 1)
	cpuRuns(t, d, other, 1, 1, 1, 1, 1, 1, 1, 1)
	if _, err := d.Owner.Exec(t.Context(), "ANALYZE workflow_run_agents"); err != nil {
		t.Fatal(err)
	}
	if got := agentMinutesRead(t, d, "SELECT * FROM workflow_cpu_estimate WHERE workflow_id = ANY(ARRAY(SELECT $1::uuid) || $2::uuid)", wf, nil); got != 4 {
		t.Errorf("read %v agent minutes, want the run's 4", got)
	}
}

// On a host past the default CPU and load limits, a run starts when its workflow is measured light
// (p95 at most half a core over at least five runs in fourteen days), and otherwise queues, however
// little memory it is estimated to need.
func TestMeasuredLightRunStartsOnABusyHost(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	loadedMinute(t, d, time.Now().UTC().Truncate(time.Minute), 97, 24, 0.3)

	few := namedWorkflow(t, h, "four runs", "/w/few")
	cpuRuns(t, d, few, 0.1, 0.1, 0.1, 0.1)
	stale := namedWorkflow(t, h, "one run too old", "/w/stale")
	cpuRuns(t, d, stale, 0.1, 0.1, 0.1, 0.1)
	cpuRun(t, d, stale, "succeeded", 15*24*time.Hour, 0.1)
	heavy := namedWorkflow(t, h, "one heavy run", "/w/heavy")
	cpuRuns(t, d, heavy, 0.1, 0.1, 0.1, 0.1, 4)
	finder := createWorkflow(t, h, workflow.Starting)
	for name, wf := range map[string]string{"few": few, "stale": stale, "heavy": heavy, "finder": finder} {
		run := startRun(t, h, wf, name)
		if got := runField(t, h, run, "status"); got != "queued" {
			t.Errorf("%s run = %v, want queued", name, got)
		}
		if got := runField(t, h, run, "estimated_memory_bytes"); got != float64(gib) {
			t.Errorf("%s run's memory estimate = %v, want 1 GiB: a light run by memory alone", name, got)
		}
		if reason := runField(t, h, run, "queue_reason").(string); !strings.Contains(reason, "CPU 97% now") || !strings.Contains(reason, "load 3.00 per CPU now") {
			t.Errorf("%s run's queue reason = %q, want CPU and load", name, reason)
		}
	}

	light := namedWorkflow(t, h, "measured light", "/w/light")
	cpuRuns(t, d, light, 0.5, 0.5, 0.5, 0.5, 0.5)
	run := startRun(t, h, light, "small job")
	if got := runField(t, h, run, "status"); got != "starting" {
		t.Fatalf("measured-light run = %v (%v), want starting", got, runField(t, h, run, "queue_reason"))
	}
	if got := runField(t, h, run, "admission_reason").(string); !strings.HasPrefix(got, "measured light (0.50 cores p95) past default limits on CPU and load; ") {
		t.Errorf("admission reason = %q", got)
	}
	if got := runField(t, h, run, "queue_reason"); got != "" {
		t.Errorf("queue reason = %q, want none", got)
	}
}

// A measured-light run that queued for another limit leaves the queue, ahead of heavier runs CPU
// still holds, once that limit has room.
func TestQueuedMeasuredLightRunStartsPastRunsCPUHolds(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	hostMinute(t, b, clock.Now().Add(-time.Minute), 97, 0.9)
	light := namedWorkflow(t, h, "measured light", "/w/light")
	cpuRuns(t, d, light, 0.2, 0.2, 0.2, 0.2, 0.2)

	first := startRun(t, h, namedWorkflow(t, h, "unmeasured", "/w/app"), "unmeasured")
	clock.Add(time.Second)
	second := startRun(t, h, light, "small job")
	if reason := runField(t, h, second, "queue_reason").(string); !strings.HasPrefix(reason, "host-1 is near capacity: memory 90% used now") || strings.Contains(reason, "CPU") {
		t.Errorf("measured-light run's queue reason = %q, want memory alone", reason)
	}
	clock.Add(time.Minute)
	hostMinute(t, b, clock.Now().Truncate(time.Minute), 97, 0.3)
	if got := runField(t, h, first, "status"); got != "queued" {
		t.Errorf("unmeasured run = %v, want queued", got)
	}
	if got := runField(t, h, second, "status"); got != "starting" {
		t.Fatalf("measured-light run = %v (%v), want starting", got, runField(t, h, second, "queue_reason"))
	}
	if got := runField(t, h, second, "admission_reason").(string); !strings.HasPrefix(got, "measured light (0.20 cores p95) past default limits on CPU; ") {
		t.Errorf("admission reason = %q", got)
	}
}

// Every limit but the default CPU and load ones holds a measured-light run, a host's own CPU and
// load overrides included.
func TestMeasuredLightRunObeysTheHostsOtherLimits(t *testing.T) {
	t.Parallel()
	override := func(limit, value string) string {
		return `UPDATE hosts SET limits = '{"` + limit + `": ` + value + `}' WHERE name = 'host-1'`
	}
	for _, tc := range []struct{ name, sql, want string }{
		{"cpu override", override("cpuPct", "85"), "queues at 85%, host override"},
		{"load override", override("loadPerCpu", "1.5"), "queues at 1.50, host override"},
		{"reserved CPUs", override("reservedCpus", "2"), "host override reserves 2.0 CPUs"},
		{"reserved memory", override("reservedMemoryBytes", "85899345920"), "host override reserves 80.0 GiB"},
		{"concurrency", override("maxConcurrentRuns", "1"), "concurrency 1 of 1 active runs (host override)"},
		{"memory", `UPDATE host_minutes SET mem_available_min = mem_total / 10`, "memory 90% used now"},
		{"disk", `UPDATE hosts SET filesystems_at = now(), filesystems = '[{"mount": "/", "total": 107374182400, "available": 1073741824}]' WHERE name = 'host-1'`, "host-1 is low on disk: 1 GiB free"},
		{"stale", `UPDATE host_minutes SET minute = minute - interval '10 minutes'`, "waiting for a fresh measurement"},
		{"draining", `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'host-1'`, "takes no new work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			sendReport(t, h, wfReport())
			light := namedWorkflow(t, h, "measured light", "/w/light")
			cpuRuns(t, d, light, 0.2, 0.2, 0.2, 0.2, 0.2)
			loadedMinute(t, d, time.Now().UTC().Truncate(time.Minute), 97, 24, 0.3)
			if got := runField(t, h, startRun(t, h, light, "before"), "status"); got != "starting" {
				t.Fatalf("before the limit = %v, want starting", got)
			}
			if _, err := d.Owner.Exec(t.Context(), tc.sql); err != nil {
				t.Fatal(err)
			}
			run := startRun(t, h, light, "after")
			if got := runField(t, h, run, "status"); got != "queued" {
				t.Fatalf("status = %v, want queued", got)
			}
			if reason := runField(t, h, run, "queue_reason").(string); !strings.Contains(reason, tc.want) {
				t.Errorf("queue reason = %q, want %q", reason, tc.want)
			}
		})
	}
}
