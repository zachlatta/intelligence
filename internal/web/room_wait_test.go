package web

import (
	"cmp"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// roomWaitRun starts a run, then a second one behind it, on a full host-1 that stays ready; the
// first run's start fails on a dropped Paseo connection before any agent has started. It returns
// the server, the host's stream, both runs, the failed command, when its retry is due, and an
// engine on clock.
func roomWaitRun(t *testing.T) (http.Handler, *rawHost, string, string, hostclient.Command, time.Time, *workflow.Engine, *fakeClock, dbtest.DB) {
	t.Helper()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC()}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour; c.Now = clock.Now })
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	run := startRun(t, h, wf, "player coach section")
	cmd := b.command()
	hostMinute(t, b, clock.Now().Truncate(time.Minute), 97, 0.5)
	clock.Add(time.Second) // queue order is by created_at, from this clock
	behind := startRun(t, h, wf, "behind it")
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandFailed,
		Error: "workspace.create.request: paseo connection closed: use of closed network connection"}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	var due time.Time
	if err := d.Owner.QueryRow(t.Context(), "SELECT start_retry_at FROM workflow_runs WHERE id=$1", run).Scan(&due); err != nil {
		t.Fatal(err)
	}
	return h, b, run, behind, cmd, due, workflow.NewEngine(d.Owner, clock.Now), clock, d
}

// tickFull runs the start retry worker every step of clock until it reaches until, with host-1
// near capacity (CPU 97%) all along: it reports itself and a minute before each run of the worker.
// Its report keeps it seen at clock's time: whether a host is online for a retry is read on the
// database's own clock (host_status), so without one a slow minute of real time took it offline.
func tickFull(t *testing.T, e *workflow.Engine, b *rawHost, clock *fakeClock, until time.Time, step time.Duration) {
	t.Helper()
	for clock.Now().Before(until) {
		clock.Add(min(step, until.Sub(clock.Now())))
		rep := wfReport()
		if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		hostMinute(t, b, clock.Now().Truncate(time.Minute), 97, 0.5)
		if err := e.RetryStarts(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// startedRunOf is the run whose agent c, a create_workspace or create_agent command, starts.
func startedRunOf(t *testing.T, c hostclient.Command) string {
	t.Helper()
	var a struct {
		Labels map[string]string `json:"labels"`
		Agent  struct {
			Labels map[string]string `json:"labels"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(c.Args, &a); err != nil {
		t.Fatal(err)
	}
	return cmp.Or(a.Agent.Labels["intelligence.run"], a.Labels["intelligence.run"])
}

// On 2026-12-02 runs Zach started from the Workflows page queued, were admitted, lost their
// project finder to a Paseo connection close, and failed 5 minutes after the retry was due because
// their host, ready, still had no room. Nothing had run, so such a run goes back in its host's queue
// at its original place, its retry unspent, and starts when room returns.
func TestAnOverdueStartRetryWithNoRoomWaitsInItsPlaceInTheQueue(t *testing.T) {
	t.Parallel()
	h, b, run, behind, cmd, due, e, clock, _ := roomWaitRun(t)
	check := func() {
		t.Helper()
		if got := runField(t, h, run, "status"); got != "starting" {
			t.Fatalf("status = %v (%v), want still starting while host-1 has no room", got, runField(t, h, run, "error"))
		}
		if got := runField(t, h, run, "start_retries"); got != float64(0) {
			t.Fatalf("start_retries = %v, want 0: waiting for room spends no retry", got)
		}
		if got := runField(t, h, run, "start_retry_queued"); got != true {
			t.Fatalf("start_retry_queued = %v, want back in the queue", got)
		}
		code, r := sqlPost(t, h, q(`SELECT run_id::text FROM workflow_run_queue WHERE host = 'host-1' ORDER BY position`))
		if code != http.StatusOK || len(r.Rows) != 2 || r.Rows[0][0] != run || r.Rows[1][0] != behind {
			t.Fatalf("queue = %d %+v, want the retry first, at its original place, then %s", code, r, behind)
		}
	}
	tickFull(t, e, b, clock, due.Add(workflow.RetryWaitLimit+time.Minute), 30*time.Second)
	check()
	// However long the host stays full: three hours, every ten minutes (every 30 seconds took 360
	// ticks and 15 s, the web package's slowest test by far).
	tickFull(t, e, b, clock, due.Add(3*time.Hour), 10*time.Minute)
	check()

	// Room returns: the retry goes, as retry 1 of 3, ahead of the run behind it, and the run starts.
	hostMinute(t, b, clock.Now().Truncate(time.Minute), 10, 0.2)
	clock.Add(5 * time.Second)
	if err := e.RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := runField(t, h, run, "start_retries"); got != float64(1) {
		t.Fatalf("start_retries = %v, want 1 once room returns (%v)", got, runField(t, h, run, "queue_reason"))
	}
	// The run behind may start with it, at the same time on this clock, and then either command comes first.
	next := b.command()
	if startedRunOf(t, next) == behind {
		next = b.command()
	}
	if got := startedRunOf(t, next); got != run {
		t.Fatalf("a start command for run %q, want the retry of %s", got, run)
	}
	if next.ID == cmd.ID {
		t.Fatal("no new start command sent once room returned")
	}
	succeed(t, b, next, `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if r := readRun(t, h, run); r["status"] != "running" {
		t.Fatalf("run = %+v, want running", r)
	}
}

// A run that has started an agent is not a run where nothing ran: an overdue retry with no room
// still fails it, saying why.
func TestAnOverdueStartRetryWithNoRoomStillFailsARunWhoseAgentStarted(t *testing.T) {
	t.Parallel()
	h, b, run, _, _, due, e, clock, d := roomWaitRun(t)
	if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET project_agent_id='proj-1' WHERE id=$1", run); err != nil {
		t.Fatal(err)
	}
	tickFull(t, e, b, clock, due.Add(workflow.RetryWaitLimit+time.Minute), 30*time.Second)
	r := readRun(t, h, run)
	msg, _ := r["error"].(string)
	for _, w := range []string{"still had no room", "was due at", "paseo connection closed"} {
		if r["status"] != "failed" || !strings.Contains(msg, w) {
			t.Fatalf("status %v, error %q lacks %q", r["status"], msg, w)
		}
	}
}

// When a run fails before any agent ran, its page says in plain words that nothing ran and offers
// Retry; a run whose agents ran does not say so.
func TestTheRunPageSaysNothingRanWhenARunFailedBeforeAnyAgent(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	nothing := startRun(t, h, wf, "nothing ran")
	_ = host.command()
	ran := startRun(t, h, wf, "agents ran")
	_ = host.command()
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='failed', pending_command=NULL, finished_at=now(),
		error='host-1 still had no room (host-1 is near capacity: CPU 97%)' WHERE id=$1`, nothing); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='failed', pending_command=NULL, finished_at=now(),
		orchestrator_id='orch-1', error='tests broke' WHERE id=$1`, ran); err != nil {
		t.Fatal(err)
	}
	page := get(t, h, "/workflow-runs/"+nothing, nil).Body.String()
	for _, w := range []string{`id="nothing-ran"`, "Nothing ran", "before any agent started", `id="retry"`} {
		if !strings.Contains(page, w) {
			t.Fatalf("run page lacks %q", w)
		}
	}
	if page := get(t, h, "/workflow-runs/"+ran, nil).Body.String(); strings.Contains(page, `id="nothing-ran"`) {
		t.Fatal("run page says nothing ran for a run whose orchestrator started")
	}
}
