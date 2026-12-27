package web

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// awayFleet is two hosts on a fake clock: host-a reports /w/app, and host-b reports bRoot. Its
// workflow works in /w/app on wfHost. Its engine runs the start retry worker on the clock.
type awayFleet struct {
	h       http.Handler
	d       dbtest.DB
	clock   *fakeClock
	e       *workflow.Engine
	streams map[string]*rawHost
	reports map[string]hostclient.Report
	wf      string
}

func newAwayFleet(t *testing.T, bRoot, wfHost string) *awayFleet {
	t.Helper()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	f := &awayFleet{h: h, d: d, clock: clock, e: workflow.NewEngine(d.Owner, clock.Now), streams: map[string]*rawHost{},
		reports: map[string]hostclient.Report{"host-a": hostReport("host-a", "/w/app"), "host-b": hostReport("host-b", bRoot)}}
	for _, host := range []string{"host-a", "host-b"} {
		rep := f.reports[host]
		f.streams[host] = sendReport(t, h, rep)
		hostMinute(t, f.streams[host], clock.Now().Add(-time.Minute), 10, 0.2)
	}
	def := workflow.Starting
	def.Host = wfHost
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	f.wf = createWorkflow(t, h, def)
	return f
}

// report sends host's report again, as a host does while it is up.
func (f *awayFleet) report(t *testing.T, host string) {
	t.Helper()
	rep := f.reports[host]
	if ack := f.streams[host].call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

// dropA fails run's start on host-a on a dropped Paseo connection, before any agent has started,
// and host-a then reports its daemon disconnected. It returns when the run's retry is due.
func (f *awayFleet) dropA(t *testing.T, run string) time.Time {
	t.Helper()
	cmd := f.streams["host-a"].command()
	if ack := f.streams["host-a"].call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandFailed,
		Error: "workspace.create.request: paseo connection closed: use of closed network connection"}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rep := f.reports["host-a"]
	rep.Paseo.Connected = false
	f.reports["host-a"] = rep
	f.report(t, "host-a")
	var due time.Time
	if err := f.d.Owner.QueryRow(t.Context(), "SELECT start_retry_at FROM workflow_runs WHERE id=$1", run).Scan(&due); err != nil {
		t.Fatal(err)
	}
	return due
}

// tick runs the start retry worker until until, stepping by 1 minute near boundaries and by
// up to 5 minutes across long interior stretches while still reporting every measured minute on
// host-b in one frame so placement always sees fresh measurements.
func (f *awayFleet) tick(t *testing.T, until time.Time) {
	t.Helper()
	const total = 100 << 30
	cpu, mem := 10.0, 0.2
	for f.clock.Now().Before(until) {
		prev := f.clock.Now()
		rem := until.Sub(prev)
		step := time.Minute
		if rem > 3*time.Minute {
			step = min(5*time.Minute, rem-2*time.Minute)
			if step < time.Minute {
				step = time.Minute
			}
		}
		f.clock.Add(min(step, rem))
		now := f.clock.Now()
		f.report(t, "host-a")
		f.report(t, "host-b")
		var mins []resources.Minute
		lastMin := now.Truncate(time.Minute).Add(-time.Minute)
		firstMin := prev.Truncate(time.Minute)
		if firstMin.After(lastMin) {
			firstMin = lastMin
		}
		for m := firstMin; !m.After(lastMin); m = m.Add(time.Minute) {
			mins = append(mins, resources.Minute{Minute: m, Samples: 12, CPUs: 8, CPUAvgPct: &cpu, CPUMaxPct: &cpu, Load1: 1,
				MemTotal: total, MemAvailableMin: uint64(total * (1 - mem))})
		}
		if ack := f.streams["host-b"].call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{Minutes: mins}}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		if err := f.e.RetryStarts(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *awayFleet) moves(t *testing.T, run string) [][]any {
	t.Helper()
	code, r := sqlPost(t, f.h, q(`SELECT from_host, to_host, kind, reason FROM workflow_run_host_moves WHERE run_id = '`+run+`' ORDER BY id`))
	if code != http.StatusOK {
		t.Fatalf("moves: %d %+v", code, r)
	}
	return r.Rows
}

// stays checks run is still on host-a, never moved, and fails once ReconnectWaitLimit has passed
// since its retry was due, as a run with nowhere else to go does.
func (f *awayFleet) stays(t *testing.T, run string, due time.Time) {
	t.Helper()
	f.tick(t, due.Add(workflow.StartReplaceGrace+2*time.Minute))
	if host, _ := runHost(t, f.h, run); host != "host-a" {
		t.Fatalf("run moved to %s", host)
	}
	if m := f.moves(t, run); len(m) != 0 {
		t.Fatalf("moves = %+v, want none", m)
	}
	if s := runField(t, f.h, run, "status"); s != "starting" {
		t.Fatalf("status = %v (%v), want still starting", s, runField(t, f.h, run, "error"))
	}
	f.tick(t, due.Add(workflow.ReconnectWaitLimit+time.Minute))
	r := readRun(t, f.h, run)
	if msg, _ := r["error"].(string); r["status"] != "failed" || !strings.Contains(msg, "host-a's Paseo daemon was still not connected 60 minutes after it was due") {
		t.Fatalf("run = %v %q, want failed after ReconnectWaitLimit", r["status"], r["error"])
	}
	if m := f.moves(t, run); len(m) != 0 {
		t.Fatalf("moves = %+v, want none", m)
	}
}

// When a host's Paseo daemon stopped talking to Intelligence, runs made in that window waited an
// hour for it and failed, while another host with the same repository was connected and idle. A
// start retry waiting for its host to reconnect, with nothing started, moves once, after
// StartReplaceGrace, to another connected host with its repository and room, and starts there; the
// run page says why it moved.
func TestAStartRetryWaitingForAnAwayHostIsRePlacedOnAnotherHost(t *testing.T) {
	t.Parallel()
	if workflow.StartReplaceGrace >= workflow.ReconnectWaitLimit {
		t.Fatalf("StartReplaceGrace = %v, want well under ReconnectWaitLimit (%v)", workflow.StartReplaceGrace, workflow.ReconnectWaitLimit)
	}
	f := newAwayFleet(t, "/w/app", "host-a")
	run := startRun(t, f.h, f.wf, "Fix the login page")
	if host, _ := runHost(t, f.h, run); host != "host-a" {
		t.Fatalf("run on %s, want host-a (the workflow's, with room)", host)
	}
	due := f.dropA(t, run)

	f.tick(t, due.Add(workflow.StartReplaceGrace-time.Minute))
	if host, _ := runHost(t, f.h, run); host != "host-a" {
		t.Fatalf("run moved to %s before the grace period", host)
	}
	if s := runField(t, f.h, run, "status"); s != "starting" {
		t.Fatalf("status = %v (%v), want starting", s, runField(t, f.h, run, "error"))
	}

	f.tick(t, due.Add(workflow.StartReplaceGrace+time.Minute))
	if host, chosen := runHost(t, f.h, run); host != "host-b" || !chosen {
		t.Fatalf("run on %s (chosen %v), want re-placed on host-b", host, chosen)
	}
	if runField(t, f.h, run, "replaced_at") == nil {
		t.Fatal("re-placed run has no replaced_at")
	}
	if got := runField(t, f.h, run, "host_moves"); got != float64(1) {
		t.Fatalf("host_moves = %v, want 1", got)
	}
	m := f.moves(t, run)
	if len(m) != 1 || m[0][0] != "host-a" || m[0][1] != "host-b" || m[0][2] != "replace" {
		t.Fatalf("moves = %+v", m)
	}
	reason, _ := m[0][3].(string)
	for _, w := range []string{"host-a's Paseo daemon was not connected", "host-b", "/w/app"} {
		if !strings.Contains(reason, w) {
			t.Fatalf("move reason %q lacks %q", reason, w)
		}
	}
	if got := runField(t, f.h, run, "start_retries"); got != float64(1) {
		t.Fatalf("start_retries = %v, want 1 (the retry, sent to host-b)", got)
	}
	next := f.streams["host-b"].command()
	if next.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("host-b got %s, want the run's workspace", next.Kind)
	}
	succeed(t, f.streams["host-b"], next, `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if r := readRun(t, f.h, run); r["status"] != "running" {
		t.Fatalf("run = %+v, want running on host-b", r)
	}
	page := get(t, f.h, "/workflow-runs/"+run, nil).Body.String()
	if !strings.Contains(page, "Host moved from host-a to host-b") || !strings.Contains(page, "host-a's Paseo daemon was not connected 5 minutes after its start retry was due") {
		t.Fatal("run page does not say why the run moved from host-a to host-b")
	}
}

// With no other host that reports the repository, the run waits for host-a and fails after
// ReconnectWaitLimit, as before.
func TestAnAwayHostsStartRetryWithNoOtherHostStillFailsAfterTheReconnectWait(t *testing.T) {
	t.Parallel()
	f := newAwayFleet(t, "/w/other", "host-a")
	run := startRun(t, f.h, f.wf, "Fix the login page")
	f.stays(t, run, f.dropA(t, run))
}

// A run its person pinned to host-a stays there.
func TestAPinnedRunsStartRetryIsNotRePlaced(t *testing.T) {
	t.Parallel()
	f := newAwayFleet(t, "/w/app", "host-b")
	code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "host-a")
	if code != http.StatusCreated {
		t.Fatalf("POST on host-a = %d %s", code, run)
	}
	if host, chosen := runHost(t, f.h, run); host != "host-a" || !chosen {
		t.Fatalf("run on %s (chosen %v), want pinned to host-a", host, chosen)
	}
	f.stays(t, run, f.dropA(t, run))
}

// A run that has a workspace on host-a already is not moved away from it.
func TestAStartedRunsStartRetryIsNotRePlaced(t *testing.T) {
	t.Parallel()
	f := newAwayFleet(t, "/w/app", "host-a")
	run := startRun(t, f.h, f.wf, "Fix the login page")
	due := f.dropA(t, run)
	if _, err := f.d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET workspace_id = 'w-made' WHERE id = $1", run); err != nil {
		t.Fatal(err)
	}
	f.stays(t, run, due)
}

// A run re-placed once already is not moved again.
func TestAStartRetryIsRePlacedOnlyOnce(t *testing.T) {
	t.Parallel()
	f := newAwayFleet(t, "/w/app", "host-a")
	run := startRun(t, f.h, f.wf, "Fix the login page")
	due := f.dropA(t, run)
	if _, err := f.d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET replaced_at = $2 WHERE id = $1", run, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.stays(t, run, due)
}
