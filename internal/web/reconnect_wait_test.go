package web

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// reconnectWaitRun starts a run whose start fails on a dropped Paseo connection before any agent
// has started, with host-1's daemon then reported disconnected. It returns the server, the host's
// stream, the host's report, the run, the failed command, when its retry is due, and an engine on
// clock.
func reconnectWaitRun(t *testing.T) (http.Handler, *rawHost, hostclient.Report, string, hostclient.Command, time.Time, *workflow.Engine, *fakeClock) {
	t.Helper()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC()}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour; c.Now = clock.Now })
	rep := wfReport()
	b := sendReport(t, h, rep)
	run := startRun(t, h, fixedWorkflow(t, h), "admitted just before the daemon link dropped")
	cmd := b.command()
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandFailed,
		Error: "workspace.create.request: paseo connection closed: use of closed network connection"}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rep.Paseo.Connected = false
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	var due time.Time
	if err := d.Owner.QueryRow(t.Context(), "SELECT start_retry_at FROM workflow_runs WHERE id=$1", run).Scan(&due); err != nil {
		t.Fatal(err)
	}
	return h, b, rep, run, cmd, due, workflow.NewEngine(d.Owner, clock.Now), clock
}

// tickUntil runs the start retry worker every 30 seconds of clock until it reaches until.
func tickUntil(t *testing.T, e *workflow.Engine, clock *fakeClock, until time.Time) {
	t.Helper()
	for clock.Now().Before(until) {
		step := min(30*time.Second, until.Sub(clock.Now()))
		clock.Add(step)
		if err := e.RetryStarts(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// On 2026-12-01 a host's Paseo daemon link dropped for a little over RetryWaitLimit while the host
// stayed up, and runs that had only just been admitted, with no agent started, failed and had to be
// filed again by hand. Such a run waits in its place in the queue for its host to reconnect, saying
// so, and starts once it does: no failure, and no retry spent on the wait.
func TestAStartRetryWaitsInTheQueueForItsHostToReconnect(t *testing.T) {
	t.Parallel()
	if workflow.ReconnectWaitLimit <= workflow.RetryWaitLimit {
		t.Fatalf("ReconnectWaitLimit = %v, want longer than RetryWaitLimit (%v)", workflow.ReconnectWaitLimit, workflow.RetryWaitLimit)
	}
	h, b, rep, run, cmd, due, e, clock := reconnectWaitRun(t)
	tickUntil(t, e, clock, due.Add(workflow.RetryWaitLimit+2*time.Minute))
	check := func() {
		t.Helper()
		if got := runField(t, h, run, "status"); got != "starting" {
			t.Fatalf("status = %v (%v), want still starting while the daemon reconnects", got, runField(t, h, run, "error"))
		}
		if got := runField(t, h, run, "start_retries"); got != float64(0) {
			t.Fatalf("start_retries = %v, want 0: the wait spends no retry", got)
		}
		if got := runField(t, h, run, "queue_reason"); got != "waiting for host-1 to reconnect" {
			t.Fatalf("queue_reason = %q", got)
		}
		code, r := sqlPost(t, h, q(`SELECT position, queue_reason FROM workflow_run_queue WHERE run_id = '`+run+`'`))
		if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != float64(1) {
			t.Fatalf("not back in its place in the queue: %d %+v", code, r)
		}
	}
	check()
	// hostwatch alerts on a daemon disconnected for long: the reports record since when
	if code, r := sqlPost(t, h, q(`SELECT disconnected_since IS NOT NULL FROM hosts WHERE name = 'host-1'`)); code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != true {
		t.Fatalf("disconnected_since not recorded: %d %+v", code, r)
	}
	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	if !strings.Contains(page, "waiting for host-1 to reconnect") || !strings.Contains(page, "If host-1 has not reconnected by") {
		t.Fatal("run page does not say it waits for host-1 to reconnect")
	}
	tickUntil(t, e, clock, due.Add(30*time.Minute))
	check()

	// The daemon reconnects: the retry goes at once, as retry 1 of 3, and the run starts.
	rep.Paseo.Connected = true
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	if code, r := sqlPost(t, h, q(`SELECT disconnected_since IS NULL FROM hosts WHERE name = 'host-1'`)); code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != true {
		t.Fatalf("disconnected_since not cleared on reconnect: %d %+v", code, r)
	}
	hostMinute(t, b, clock.Now().Truncate(time.Minute), 10, 0.2)
	clock.Add(5 * time.Second)
	if err := e.RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := runField(t, h, run, "start_retries"); got != float64(1) {
		t.Fatalf("start_retries = %v, want 1 (the one retry, sent on reconnect): %v", got, runField(t, h, run, "queue_reason"))
	}
	next := b.command()
	if next.ID == cmd.ID {
		t.Fatal("no new start command sent on reconnect")
	}
	succeed(t, b, next, `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if r := readRun(t, h, run); r["status"] != "running" {
		t.Fatalf("run = %+v, want running", r)
	}
	if got := runField(t, h, run, "reconnect_wait_due_at"); got != nil {
		t.Fatalf("reconnect_wait_due_at = %v, want cleared once the retry is sent", got)
	}
}

// A host that stays disconnected past ReconnectWaitLimit still fails the run, saying why.
func TestAStartRetryFailsWhenItsHostDoesNotReconnectInTime(t *testing.T) {
	t.Parallel()
	h, _, _, run, _, due, e, clock := reconnectWaitRun(t)
	tickUntil(t, e, clock, due.Add(workflow.ReconnectWaitLimit-time.Minute))
	if r := readRun(t, h, run); r["status"] != "starting" {
		t.Fatalf("failed before ReconnectWaitLimit: %+v", r)
	}
	tickUntil(t, e, clock, due.Add(workflow.ReconnectWaitLimit+time.Minute))
	r := readRun(t, h, run)
	msg, _ := r["error"].(string)
	limit := "Paseo daemon was still not connected 60 minutes after it was due"
	if workflow.ReconnectWaitLimit != time.Hour {
		t.Fatalf("ReconnectWaitLimit = %v; update this test's message", workflow.ReconnectWaitLimit)
	}
	for _, w := range []string{"Start retry 1 of 3 was due at " + due.UTC().Format(time.RFC3339), limit, "use of closed network connection"} {
		if r["status"] != "failed" || !strings.Contains(msg, w) {
			t.Fatalf("status %v, error %q lacks %q", r["status"], msg, w)
		}
	}
	if got := runField(t, h, run, "start_retries"); got != float64(0) {
		t.Fatalf("start_retries = %v, want 0", got)
	}
}
