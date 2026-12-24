package web

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// peakHistory records one succeeded run of repo for each peak (one agent each, at that peak) and
// returns the fixed workflow for repo. It leaves the first run's start command for b to drain.
func peakHistory(t *testing.T, h http.Handler, d dbtest.DB, repo string, peaks []int64) string {
	t.Helper()
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: repo}
	wf := createWorkflow(t, h, def)
	first := startRun(t, h, wf, "past job")
	for i, peak := range peaks {
		id := first
		if i > 0 {
			if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status,
				created_at, updated_at, repo, project_selected)
				SELECT account_id, workflow_id, version, host, title, input, 'succeeded', created_at, updated_at, repo, true
				FROM workflow_runs WHERE id=$1 RETURNING id::text`, first).Scan(&id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='succeeded', created_at=now()-interval '2 hours',
			finished_at=now()-interval '1 hour' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		agent := fmt.Sprintf("past-%s-%d", repo, i)
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at)
			VALUES ($1, 'host-1', $2, '{}', '{}', now())`, id, agent); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max)
			VALUES ('host-1', $1, date_trunc('minute',now()-interval '90 minutes'), $2)`, agent, peak); err != nil {
			t.Fatal(err)
		}
	}
	return wf
}

// One unusually heavy run must not make every later run of its repository reserve its peak, or
// a nearly idle host holds its queue behind estimates its runs never reach. The estimate is what nine runs in ten stayed under.
func TestOneHeavyRunDoesNotSizeEveryRunOfItsRepository(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	peaks := []int64{6 << 30}
	for range 19 {
		peaks = append(peaks, 256<<20)
	}
	wf := peakHistory(t, h, d, "/w/busy", peaks)
	b.command()
	// 9 GiB of 16 used: a 7.5 GiB estimate would pass 90%; a small one fits.
	repositoryMinute(t, b, 7<<30)
	id := startRun(t, h, wf, "answer an email")
	if got := runField(t, h, id, "estimated_memory_bytes"); got != float64(1<<30) {
		t.Fatalf("estimate = %v, want the 1 GiB floor (most runs peak at 256 MiB)", got)
	}
	if got := runField(t, h, id, "status"); got != "starting" {
		t.Fatalf("status = %v, want starting: %v", got, runField(t, h, id, "queue_reason"))
	}
	// Sparse histories interpolate p85 rather than charging maximum plus a multiplier.
	few := peakHistory(t, h, d, "/w/few", []int64{6 << 30, 256 << 20, 256 << 20})
	b.command()
	if got := runField(t, h, startRun(t, h, few, "few runs"), "estimated_memory_bytes"); got != float64(4590246298) {
		t.Fatalf("few-run estimate = %v, want interpolated p85", got)
	}
}

// A run waiting for Zach's reply can wait for days with its agents idle. It must not hold its
// memory estimate against the queue meanwhile.
func TestAWaitingRunHoldsNoMemoryForTheQueue(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h) // no history: 4 GiB estimate
	repositoryMinute(t, b, 12<<30)
	waiting := startRun(t, h, wf, "asks Zach")
	succeed(t, b, b.command(), `{"workspaceId":"w-ask","agentId":"orchestrator-ask"}`)
	if code, msg := move(t, h, keyOf(t, h, "host-1"), waiting, map[string]string{"move": "ask", "note": "Which one?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	if got := runField(t, h, waiting, "status"); got != "waiting" {
		t.Fatalf("status = %v", got)
	}
	// 7 GiB of 16 used (44%) and 4 GiB for the new run: 69%. Charging the waiting run's 4 GiB
	// as well would make it 94%, past the 90% limit.
	repositoryMinute(t, b, 9<<30)
	next := startRun(t, h, wf, "next task")
	if got := runField(t, h, next, "status"); got != "starting" {
		t.Fatalf("status = %v, want starting: %v", got, runField(t, h, next, "queue_reason"))
	}
}

// Start now starts a run whatever its host's load. A run that finds its project first must not
// then fall back behind the queue it was started ahead of.
func TestStartNowCarriesThroughProjectSelection(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	repositoryHistory(t, h, d, "/w/app")
	b.command()
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute), 97, 0.5)
	older := startRun(t, h, fixedWorkflow(t, h), "older queued build")
	newer := startRun(t, h, createWorkflow(t, h, workflow.Starting), "newer matched build")
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+newer+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body)
	}
	if got := runField(t, h, newer, "started_by_hand"); got != true {
		t.Fatalf("started_by_hand = %v", got)
	}
	succeed(t, b, b.command(), `{"agentId":"finder"}`)
	if code, msg := move(t, h, keyOf(t, h, "host-1"), newer, map[string]string{"move": "project", "directory": "/w/app"}); code != http.StatusOK {
		t.Fatalf("move: %d %s", code, msg)
	}
	if got := runField(t, h, newer, "status"); got != "starting" {
		t.Fatalf("started by hand, then queued again behind %s: %v (%v)", older, got, runField(t, h, newer, "queue_reason"))
	}
	if got := runField(t, h, older, "status"); got != "queued" {
		t.Fatalf("older run = %v, want still queued", got)
	}
}

// A run started by hand whose start fails retries as soon as its host is ready, not after the
// queue it was started ahead of: only a free queue head would otherwise let it through.
func TestARetryOfAHandStartedRunSkipsTheQueue(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC()}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour; c.Now = clock.Now })
	b := sendReport(t, h, wfReport())
	hostMinute(t, b, clock.Now().Truncate(time.Minute), 97, 0.5)
	wf := fixedWorkflow(t, h)
	older := startRun(t, h, wf, "older queued build")
	newer := startRun(t, h, wf, "started by hand")
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+newer+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body)
	}
	cmd := b.command()
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandFailed, Error: "not connected to the Paseo daemon"}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	clock.Add(16 * time.Second)
	hostMinute(t, b, clock.Now().Truncate(time.Minute), 97, 0.5)
	if err := workflow.NewEngine(d.Owner, clock.Now).RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := runField(t, h, newer, "start_retries"); got != float64(1) {
		t.Fatalf("retry of a hand-started run waited in the queue: retries=%v queued=%v reason=%v",
			got, runField(t, h, newer, "start_retry_queued"), runField(t, h, newer, "queue_reason"))
	}
	if got := runField(t, h, older, "status"); got != "queued" {
		t.Fatalf("older run = %v, want still queued", got)
	}
}

// Before started_by_hand existed, a run started by hand that then chose its project went back into
// the queue. Marked started by hand, it starts on the next
// pass of the queue, ahead of older runs and whatever the load.
func TestARequeuedHandStartedRunStartsOnTheNextPass(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute), 20, 0.97)
	wf := fixedWorkflow(t, h)
	older := startRun(t, h, wf, "older queued build")
	requeued := startRun(t, h, wf, "started by hand, then requeued")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET started_by_hand=true WHERE id=$1`, requeued); err != nil {
		t.Fatal(err)
	}
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute), 20, 0.97)
	if got := runField(t, h, requeued, "status"); got != "starting" {
		t.Fatalf("status = %v (%v), want starting", got, runField(t, h, requeued, "queue_reason"))
	}
	if got := runField(t, h, older, "status"); got != "queued" {
		t.Fatalf("older run = %v, want still queued", got)
	}
}

// The solo exit keeps the peak ceiling even with no other active run. It progresses
// automatically once the host has enough measured room for that bounded estimate.
func TestTheQueueHeadStartsOnAnIdleHost(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	wf := repositoryHistory(t, h, d, "/w/app") // 8 GiB estimate
	b.command()
	repositoryMinute(t, b, 1<<30)
	head := startRun(t, h, wf, "build")
	if got := runField(t, h, head, "status"); got != "queued" {
		t.Fatalf("status = %v, want queued while memory is full", got)
	}
	// 9 GiB of 16 in use by other things: 8 GiB more is over the 95% peak ceiling, even alone.
	repositoryMinute(t, b, 7<<30)
	if got := runField(t, h, head, "status"); got != "queued" {
		t.Fatalf("solo bypass exceeded its bounded peak: %v", got)
	}
	repositoryMinute(t, b, 10<<30)
	if got := runField(t, h, head, "status"); got != "starting" {
		t.Fatalf("bounded head did not start with room: %v", got)
	}
	next := startRun(t, h, wf, "next build")
	if got := runField(t, h, next, "status"); got != "queued" {
		t.Fatalf("a second run must wait beside an active one: %v", got)
	}
}

// A run the queue started that then chooses its project still waits behind an older run that went
// back into the queue when it chose its own.
func TestProjectSelectionCannotSkipAnOlderRequeuedRun(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC()}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour; c.Now = clock.Now })
	b := sendReport(t, h, wfReport())
	repositoryHistory(t, h, d, "/w/app")
	b.command()
	repositoryMinute(t, b, 16<<30)
	older := startRun(t, h, createWorkflow(t, h, workflow.Starting), "older")
	succeed(t, b, b.command(), `{"agentId":"finder-older"}`)
	clock.Add(time.Second)
	newer := startRun(t, h, createWorkflow(t, h, workflow.Starting), "newer")
	succeed(t, b, b.command(), `{"agentId":"finder-newer"}`)
	key := keyOf(t, h, "host-1")
	// 7 GiB used plus this repository's 8 GiB estimate fits under 95% of
	// 16 GiB; the newer finder's extra 1 GiB alone holds the older run back.
	repositoryMinute(t, b, 9<<30)
	if code, msg := move(t, h, key, older, map[string]string{"move": "project", "directory": "/w/app"}); code != http.StatusOK {
		t.Fatalf("move: %d %s", code, msg)
	}
	if got := runField(t, h, older, "status"); got != "queued" {
		t.Fatalf("older = %v, want queued for memory", got)
	}
	if code, msg := move(t, h, key, newer, map[string]string{"move": "project", "directory": "none"}); code != http.StatusOK {
		t.Fatalf("move: %d %s", code, msg)
	}
	if got := runField(t, h, newer, "status"); got != "queued" {
		t.Fatalf("newer jumped the older requeued run: %v", got)
	}
}

// A run still choosing its project reserves 1 GiB, not 4: its finder is small, and the project's
// own estimate is checked again once it is chosen.
func TestAFinderReservesLittle(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	id := startRun(t, h, createWorkflow(t, h, workflow.Starting), "find it")
	if got := runField(t, h, id, "estimated_memory_bytes"); got != float64(1<<30) {
		t.Fatalf("finder estimate = %v, want 1 GiB", got)
	}
}

// otherRunActive keeps a tiny run active on host-1, so the queue's head cannot start alone and
// the memory limit applies. Its start command is drained from b.
func otherRunActive(t *testing.T, h http.Handler, d dbtest.DB, b *rawHost) string {
	t.Helper()
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/other"}
	id := startRun(t, h, createWorkflow(t, h, def), "other work")
	if runField(t, h, id, "status") == "queued" {
		if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+id+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatal(rec.Body)
		}
	}
	b.command()
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET estimated_memory_bytes=1 WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The upgrade lowers the estimate of runs still finding their project, stored as 4 GiB before,
// to what a finder now reserves; finished runs keep theirs.
func TestQueueProgressUpgradeReestimatesFinders(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	finding := startRun(t, h, createWorkflow(t, h, workflow.Starting), "still finding")
	b.command()
	done := startRun(t, h, createWorkflow(t, h, workflow.Starting), "finished")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET estimated_memory_bytes=4294967296;
		UPDATE workflow_runs SET status='canceled', finished_at=now() WHERE id='`+done+`';
		ALTER TABLE workflow_runs DROP COLUMN started_by_hand CASCADE; -- and the later views that read it
		DELETE FROM schema_migrations WHERE version='0043_workflow_queue_progress'`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(t.Context(), d.Owner); err != nil {
		t.Fatal(err)
	}
	if got := runField(t, h, finding, "estimated_memory_bytes"); got != float64(1<<30) {
		t.Fatalf("finder estimate after upgrade = %v, want 1 GiB", got)
	}
	if got := runField(t, h, done, "estimated_memory_bytes"); got != float64(4<<30) {
		t.Fatalf("finished run re-estimated: %v", got)
	}
}
