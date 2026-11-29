package web

import (
	"fmt"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestMemoryPercentileAndWorkflowFallback(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "estimate", "/w/history")
	pastRuns(t, d, wf, 2*gib, 4*gib)
	id := startRun(t, h, wf, "sparse history")
	want := float64(3972844749) // ceil(3.7 GiB): continuous p85, no multiplier
	if got := runField(t, h, id, "estimated_memory_bytes"); got != want {
		t.Fatalf("estimate %v, want %v", got, want)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET repo='/w/other' WHERE status='succeeded'`); err != nil {
		t.Fatal(err)
	}
	id = startRun(t, h, wf, "workflow fallback")
	if got := runField(t, h, id, "estimated_memory_bytes"); got != want {
		t.Fatalf("workflow fallback %v, want %v", got, want)
	}
}

func TestOlderMemoryHistoryPrecedesUnknownFallback(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "infrequent", "/w/infrequent")
	pastRuns(t, d, wf, 2*gib)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET created_at=created_at-interval '20 days',finished_at=finished_at-interval '20 days' WHERE workflow_id=$1`, wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_minutes SET minute=minute-interval '20 days' WHERE agent_id LIKE $1`, "past-"+wf+"-%"); err != nil {
		t.Fatal(err)
	}
	id := startRun(t, h, wf, "infrequent repo")
	if got := runField(t, h, id, "estimated_memory_bytes"); got != float64(2*gib) {
		t.Fatalf("older history replaced by fallback: %v", got)
	}
}

func TestOversizedHeadStillAllowsLightBackfill(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	wf := repositoryHistory(t, h, d, "/w/oversized")
	b.command()
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_minutes SET mem_max=$1`, int64(10*gib)); err != nil {
		t.Fatal(err)
	}
	repositoryMinute(t, b, 16<<30)
	head := startRun(t, h, wf, "cannot fit even alone")
	if got := runField(t, h, head, "status"); got != "queued" {
		t.Fatalf("unbounded solo start: %v", got)
	}
	light := startRun(t, h, namedWorkflow(t, h, "small", "/w/small"), "fits beside an oversized head")
	if got := runField(t, h, light, "status"); got != "starting" {
		t.Fatalf("oversized head held lighter work: %v", got)
	}
}

func insertCompletedRun(t *testing.T, d dbtest.DB, wf, status string, finishedAt time.Time, peak int64, tag string) {
	t.Helper()
	var runID string
	err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs
		(account_id, workflow_id, version, host, title, input, repo, project_selected, status, created_at, updated_at, finished_at)
		SELECT w.account_id, w.id, w.version, 'host-1', 'past', 'past', v.definition->'project'->>'directory', true, $2, $3, $3, $3
		FROM workflows w JOIN workflow_versions v ON v.workflow_id=w.id AND v.version=w.version
		WHERE w.id=$1 RETURNING id::text`, wf, status, finishedAt).Scan(&runID)
	if err != nil {
		t.Fatal(err)
	}
	agent := "hist-" + wf + "-" + tag
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at)
		VALUES ($1, 'host-1', $2, '{}', '{}', $3)`, runID, agent, finishedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', $1, $2, $3)`,
		agent, finishedAt.UTC().Truncate(time.Minute), peak); err != nil {
		t.Fatal(err)
	}
}

func TestRecentSuccessesLowerStaleMemoryEstimate(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "ramfix", "/w/ramfix")
	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	for i := range 15 {
		insertCompletedRun(t, d, wf, "succeeded", base.Add(time.Duration(i)*time.Minute), 10*gib, fmt.Sprintf("old-%d", i))
	}
	if got := runField(t, h, startRun(t, h, wf, "before fix"), "estimated_memory_bytes"); got != float64(10*gib) {
		t.Fatalf("before fix estimate = %v, want %v", got, float64(10*gib))
	}
	// Failed and canceled tiny runs must not lower the estimate.
	insertCompletedRun(t, d, wf, "failed", base.Add(20*time.Minute), 1*gib, "fail-1")
	insertCompletedRun(t, d, wf, "canceled", base.Add(21*time.Minute), 1*gib, "cancel-1")
	// 1..2 tiny succeeded runs must not drop the estimate prematurely either.
	for i := range 2 {
		insertCompletedRun(t, d, wf, "succeeded", base.Add(time.Duration(30+i)*time.Minute), 2*gib, fmt.Sprintf("new-%d", i))
	}
	if got := runField(t, h, startRun(t, h, wf, "after 2 low runs"), "estimated_memory_bytes"); got != float64(10*gib) {
		t.Fatalf("after 2 low runs estimate = %v, want %v", got, float64(10*gib))
	}
	// Once 3 of the last 5 succeeded runs are low (a majority), the median cap drops the estimate.
	insertCompletedRun(t, d, wf, "succeeded", base.Add(32*time.Minute), 2*gib, "new-2")
	if got := runField(t, h, startRun(t, h, wf, "after 3 low runs"), "estimated_memory_bytes"); got != float64(2*gib) {
		t.Fatalf("after 3 low runs estimate = %v, want %v", got, float64(2*gib))
	}
}

func TestHighFixRunSampleDoesNotHoldEstimateHigh(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "fixrun", "/w/fixrun")
	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	for i := range 10 {
		insertCompletedRun(t, d, wf, "succeeded", base.Add(time.Duration(i)*time.Minute), 10*gib, fmt.Sprintf("old-%d", i))
	}
	// The fix run itself benchmarks the old code and peaks at 12 GiB.
	insertCompletedRun(t, d, wf, "succeeded", base.Add(20*time.Minute), 12*gib, "fix-run")
	// Two post-fix runs are low (3.1 GiB, 3.3 GiB), but 2 of 5 is not yet a majority.
	insertCompletedRun(t, d, wf, "succeeded", base.Add(30*time.Minute), 3100<<20, "post-1")
	insertCompletedRun(t, d, wf, "succeeded", base.Add(31*time.Minute), 3300<<20, "post-2")
	if got := runField(t, h, startRun(t, h, wf, "after 2 post-fix runs"), "estimated_memory_bytes"); got != float64(10*gib) {
		t.Fatalf("after 2 post-fix runs estimate = %v, want %v", got, float64(10*gib))
	}
	// A third post-fix run (3.5 GiB) makes low runs the majority of the last 5:
	// [3.1, 3.3, 3.5, 10, 12] -> median 3.5 GiB, not held at 10 GiB by the 12 GiB fix run.
	insertCompletedRun(t, d, wf, "succeeded", base.Add(32*time.Minute), 3500<<20, "post-3")
	if got := runField(t, h, startRun(t, h, wf, "after 3 post-fix runs"), "estimated_memory_bytes"); got != float64(3500<<20) {
		t.Fatalf("after 3 post-fix runs estimate = %v, want %v", got, float64(3500<<20))
	}
}

func TestHeavyRepoProtectionWithOccasionalLightRuns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "heavy", "/w/heavy")
	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	peaks := []int64{9 * gib, 10 * gib, 11 * gib, 10 * gib, 9500 << 20}
	for i, p := range peaks {
		insertCompletedRun(t, d, wf, "succeeded", base.Add(time.Duration(i)*time.Minute), p, fmt.Sprintf("heavy-%d", i))
	}
	// Consistently heavy repo keeps its high median (10 GiB).
	if got := runField(t, h, startRun(t, h, wf, "steady heavy"), "estimated_memory_bytes"); got != float64(10*gib) {
		t.Fatalf("steady heavy estimate = %v, want %v", got, float64(10*gib))
	}
	// Two occasional light runs (2 GiB each) leave [2, 2, 9.5, 10, 11] -> median 9.5 GiB.
	insertCompletedRun(t, d, wf, "succeeded", base.Add(10*time.Minute), 2*gib, "light-1")
	insertCompletedRun(t, d, wf, "succeeded", base.Add(11*time.Minute), 2*gib, "light-2")
	if got := runField(t, h, startRun(t, h, wf, "heavy with 2 light runs"), "estimated_memory_bytes"); got != float64(9500<<20) {
		t.Fatalf("heavy with 2 light runs estimate = %v, want %v", got, float64(9500<<20))
	}
}

func TestSmallSampleHistoryUsesP85WithoutMedianCap(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "sparse-bimodal", "/w/sparse-bimodal")
	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	// Four runs: two light (1 GiB) and two heavy (4 GiB). With fewer than 5 runs,
	// p85 (4 GiB) stands instead of dropping to the median (2.5 GiB).
	insertCompletedRun(t, d, wf, "succeeded", base.Add(1*time.Minute), 4*gib, "r1")
	insertCompletedRun(t, d, wf, "succeeded", base.Add(2*time.Minute), 1*gib, "r2")
	insertCompletedRun(t, d, wf, "succeeded", base.Add(3*time.Minute), 4*gib, "r3")
	insertCompletedRun(t, d, wf, "succeeded", base.Add(4*time.Minute), 1*gib, "r4")
	if got := runField(t, h, startRun(t, h, wf, "4 bimodal runs"), "estimated_memory_bytes"); got != float64(4*gib) {
		t.Fatalf("4 bimodal runs estimate = %v, want %v", got, float64(4*gib))
	}
}

func TestSingleHighOutlierDoesNotSpikeMemoryEstimate(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "steady", "/w/steady")
	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	for i := range 14 {
		insertCompletedRun(t, d, wf, "succeeded", base.Add(time.Duration(i)*time.Minute), 1200<<20, fmt.Sprintf("norm-%d", i))
	}
	insertCompletedRun(t, d, wf, "succeeded", base.Add(20*time.Minute), 7*gib, "outlier")
	if got := runField(t, h, startRun(t, h, wf, "after outlier"), "estimated_memory_bytes"); got != float64(1200<<20) {
		t.Fatalf("estimate after single outlier = %v, want %v", got, float64(1200<<20))
	}
}

func TestQueuedRunRefreshesEstimateWhenHistoryDrops(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "refresh", "/w/refresh")
	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	for i := range 15 {
		insertCompletedRun(t, d, wf, "succeeded", base.Add(time.Duration(i)*time.Minute), 10*gib, fmt.Sprintf("old-%d", i))
	}
	now := time.Now().UTC().Truncate(time.Minute)
	// 19 GiB host with 10 GiB free (9 GiB used): a 10 GiB estimate reaches 100% >= 95% peak ceiling, so it queues.
	memMinute(t, b, now.Add(-time.Minute), 19*gib, 10*gib)
	queued := startRun(t, h, wf, "queued at old estimate")
	if got := runField(t, h, queued, "status"); got != "queued" {
		t.Fatalf("status = %v, want queued", got)
	}
	if got := runField(t, h, queued, "estimated_memory_bytes"); got != float64(10*gib) {
		t.Fatalf("initial estimate = %v, want %v", got, float64(10*gib))
	}
	// A high fix run (12 GiB) followed by three low succeeded runs drops the estimate to 2 GiB.
	insertCompletedRun(t, d, wf, "succeeded", base.Add(25*time.Minute), 12*gib, "fix-run")
	for i := range 3 {
		insertCompletedRun(t, d, wf, "succeeded", base.Add(time.Duration(30+i)*time.Minute), 2*gib, fmt.Sprintf("new-%d", i))
	}
	// Fresh host minute triggers StartQueued: the queued run refreshes its estimate and starts.
	memMinute(t, b, now, 19*gib, 10*gib)
	if got := runField(t, h, queued, "status"); got != "starting" {
		t.Fatalf("after estimate drop status = %v, want starting (reason=%v)", got, runField(t, h, queued, "queue_reason"))
	}
	if got := runField(t, h, queued, "estimated_memory_bytes"); got != float64(2*gib) {
		t.Fatalf("refreshed estimate = %v, want %v", got, float64(2*gib))
	}
}
