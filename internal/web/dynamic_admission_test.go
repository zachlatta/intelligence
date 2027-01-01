package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// newPressedHost is host-1 with the dynamic check deciding (on) or only recorded, whose minutes a
// test reports with a CPU pressure.
func newPressedHost(t *testing.T, on bool) burstHost {
	t.Helper()
	limits := workflow.DefaultLimits()
	limits.DynamicAdmission = on
	return newBurstHost(t, func(c *Config) { c.QueueLimits = &limits })
}

// pressed reports the next minute: 8 CPUs 8% busy with a peak of 75%, at which pressure counts, 64 GiB with
// 4 used, and this CPU pressure (none below 0, as on macOS).
func (f burstHost) pressed(pressure float64) {
	f.t.Helper()
	f.pressedAt(pressure, 8, 75)
}

// pressedAt is pressed at this CPU use, on average and at its peak.
func (f burstHost) pressedAt(pressure, cpu, peak float64) {
	f.t.Helper()
	f.clock.Add(time.Minute)
	none := 0.0
	m := resources.Minute{Minute: f.clock.Now(), Samples: 12, CPUs: 8, CPUAvgPct: &cpu, CPUMaxPct: &peak, Load1: 0.64, MemTotal: uint64(64 * gib), MemAvailableMin: uint64(60 * gib)}
	if pressure >= 0 {
		m.PSICPUSome, m.PSIMemSome = &pressure, &none
	}
	if ack := f.b.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{Minutes: []resources.Minute{m}}}); ack.Error != "" {
		f.t.Fatal(ack.Error)
	}
}

// checks is the record of run, read as anyone reads it.
func (f burstHost) checks(run string) string {
	f.t.Helper()
	return oneRow(f.t, f.h, `SELECT coalesce(string_agg(concat_ws(' ', outcome || ' by', decided_by || ':', 'static', static_admits, 'dynamic', dynamic_admits, 'on', basis), '; ' ORDER BY id), '')
		FROM admission_checks WHERE run_id = '`+run+`'`)[0].(string)
}

func (f burstHost) wantChecks(what, run, want string) {
	f.t.Helper()
	if got := f.checks(run); got != want {
		f.t.Errorf("%s: recorded %q, want %q", what, got, want)
	}
}

func (f burstHost) want(what, run, status string) {
	f.t.Helper()
	if got := f.status(run); got != status {
		f.t.Errorf("%s: %s (%s), want %s", what, got, f.reason(run), status)
	}
}

func (f burstHost) startNow(run string) {
	f.t.Helper()
	if rec := call(f.t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		f.t.Fatalf("start now = %d %s", rec.Code, rec.Body)
	}
}

func TestTheDynamicCheckOnlyRecordsUntilItIsSwitchedOn(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, false)
	wf := fixedWorkflow(t, f.h)
	f.pressed(1)
	first := f.going(wf, "orch-1")
	f.wantChecks("a calm host", first, "admitted by static: static t dynamic t on pressure")
	f.pressed(40)
	run := startRun(t, f.h, wf, "Fix the login page")
	f.want("under pressure, switched off", run, workflow.StartingOrchestrator)
	f.wantChecks("under pressure", run, "admitted by static: static t dynamic f on pressure")
	row := oneRow(t, f.h, `SELECT dynamic_reason, static_reason, score, round(cpu_pressure), active_runs, starting_runs, max_concurrent_runs, host FROM admission_checks WHERE run_id = '`+run+`'`)
	if why := fmt.Sprint(row[0]); !strings.Contains(why, "CPU pressure 40% now with the CPUs 8% busy, 75% at their peak (starts stop at 25%") {
		t.Errorf("why the dynamic check would hold it: %q", why)
	}
	if got := fmt.Sprint(row[2:]); got != "[0 40 1 0 <nil> host-1]" || row[1] == "" {
		t.Errorf("score, pressure, runs going, starting, cap, host = %s, static reason %q", got, row[1])
	}
}

func TestADynamicStopHoldsRunsUntilTheHostIsCalmAgain(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, true)
	wf := fixedWorkflow(t, f.h)
	f.pressed(1)
	f.going(wf, "orch-1")
	f.pressed(40)
	run := startRun(t, f.h, wf, "Fix the login page")
	f.want("under pressure", run, workflow.Queued)
	if why := f.reason(run); !strings.Contains(why, "host-1 is near capacity: CPU pressure 40% now with the CPUs 8% busy, 75% at their peak (starts stop at 25%, and go on after 2 minutes under 15%)") {
		t.Errorf("it waits because %q", why)
	}
	for _, p := range []float64{20, 10, 16, 10} { // up and down between the levels
		f.pressed(p)
		f.want(fmt.Sprintf("at %.0f%%", p), run, workflow.Queued)
	}
	f.wantChecks("five passes that all say the same", run, "waited by dynamic: static t dynamic f on pressure")
	f.pressed(12)
	f.want("two calm minutes", run, workflow.StartingOrchestrator)
	f.wantChecks("and then", run, "waited by dynamic: static t dynamic f on pressure; admitted by dynamic: static t dynamic t on pressure")
}

// The pressure of a container at its own CPU limit, on a host whose CPUs are idle, holds nothing, and is
// recorded as measured.
func TestPressureWithIdleCPUsHoldsNoRun(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, true)
	wf := fixedWorkflow(t, f.h)
	f.pressed(1)
	f.going(wf, "orch-1")
	f.pressedAt(70, 17, 22)
	first := startRun(t, f.h, wf, "Fix the login page")
	f.want("idle CPUs", first, workflow.StartingOrchestrator)
	f.wantChecks("idle CPUs", first, "admitted by dynamic: static t dynamic t on pressure")
	if got := oneRow(t, f.h, `SELECT round(cpu_pressure) FROM admission_checks WHERE run_id = '`+first+`'`)[0]; fmt.Sprint(got) != "70" {
		t.Errorf("recorded a CPU pressure of %v, want the 70 it measured", got)
	}
	f.pressedAt(70, 8, 75)
	second := startRun(t, f.h, wf, "Fix the sign-up page")
	f.want("a busy spell", second, workflow.Queued)
	if why := f.reason(second); !strings.Contains(why, "CPU pressure 70% now with the CPUs 8% busy, 75% at their peak (starts stop at 25%") {
		t.Errorf("it waits because %q", why)
	}
	f.pressedAt(70, 17, 22)
	f.want("one minute of idle CPUs", second, workflow.Queued)
	if why := f.reason(second); !strings.Contains(why, "CPU pressure 70% now with the CPUs 17% busy, 22% at their peak, which counts as calm") {
		t.Errorf("then it waits because %q", why)
	}
	f.pressedAt(70, 17, 22)
	f.want("two minutes of idle CPUs", second, workflow.StartingOrchestrator)
}

// Runs started by hand or of immediate priority go first, and whatever the dynamic check says.
func TestTheOwnersUrgentWorkGoesFirstOnAStoppedHost(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, true)
	wf := fixedWorkflow(t, f.h)
	def := workflow.Starting
	def.Priority = workflow.PriorityImmediate
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	urgent := createWorkflow(t, f.h, def)
	f.pressed(1)
	f.going(wf, "orch-1")
	f.pressed(60)
	first := startRun(t, f.h, wf, "First in line")
	f.clock.Add(time.Second)
	asked := startRun(t, f.h, wf, "Asked for by hand")
	f.clock.Add(time.Second)
	now := startRun(t, f.h, urgent, "At once")
	f.want("immediate priority", now, workflow.StartingOrchestrator)
	f.wantChecks("immediate priority", now, "admitted by priority: static t dynamic t on pressure")
	f.want("behind it", asked, workflow.Queued)
	f.startNow(asked)
	f.want("started by hand, from behind another", asked, workflow.StartingOrchestrator)
	f.want("the ordinary run", first, workflow.Queued)

	// Back in the queue, they are ahead of the ordinary run that came before them.
	ownerExec(t, f.d, `UPDATE workflow_runs SET status = 'queued', launched_at = NULL, launch_command = NULL, pending_command = NULL WHERE id = ANY($1::uuid[])`, []string{asked, now})
	line := oneRow(t, f.h, `SELECT string_agg(run_id::text, ' ' ORDER BY position) FROM workflow_run_queue WHERE host = 'host-1'`)[0]
	if line != asked+" "+now+" "+first {
		t.Errorf("the queue's order = %v, want by hand, immediate, ordinary", line)
	}
	f.pressed(60)
	f.want("by hand, from the queue", asked, workflow.StartingOrchestrator)
	f.want("immediate, from the queue", now, workflow.StartingOrchestrator)
	f.want("the ordinary run still", first, workflow.Queued)
}

// Until someone removes a cap set by hand, it decides, with the switch on.
func TestAHostsCapSetByHandDecidesWithTheDynamicCheckOn(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, true)
	wf := fixedWorkflow(t, f.h)
	const cap = `{"maxConcurrentRuns":2,"note":"set by hand"}`
	if rec := call(t, f.h, http.MethodPut, "/api/hosts/host-1/admission", cap, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT admission = %d %s", rec.Code, rec.Body)
	}
	f.pressed(1)
	f.going(wf, "orch-1")
	f.pressed(60)
	second := startRun(t, f.h, wf, "The second of two")
	f.want("under the cap, under pressure", second, workflow.StartingOrchestrator)
	f.wantChecks("under the cap", second, "admitted by host cap: static t dynamic f on pressure")
	startedOrchestrator(t, f.b, "orch-2")
	for range 3 {
		f.pressed(1)
	}
	third := startRun(t, f.h, wf, "The third")
	f.want("at the cap, on a calm host", third, workflow.Queued)
	if why := f.reason(third); !strings.Contains(why, "concurrency 2 of 2 active runs (host override)") {
		t.Errorf("it waits because %q", why)
	}
	f.pressed(1)
	f.wantChecks("at the cap", third, "waited by host cap: static f dynamic t on pressure")
	if got := fmt.Sprint(oneRow(t, f.h, `SELECT limits->'maxConcurrentRuns', limits->>'note' FROM hosts WHERE name = 'host-1'`)); got != "[2 set by hand]" {
		t.Errorf("the cap = %s", got)
	}
	if rec := call(t, f.h, http.MethodDelete, "/api/hosts/host-1/admission", "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE admission = %d %s", rec.Code, rec.Body)
	}
	f.want("the cap removed by hand, on a calm host", third, workflow.StartingOrchestrator)
}

func TestTwelveRunsInAMinuteDoNotAllStartOnOneReading(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, true)
	wf := fixedWorkflow(t, f.h) // no history: a tenth of the host's CPUs each
	f.pressed(1)
	started := func() (n int) {
		return int(oneRow(t, f.h, `SELECT count(*) FROM workflow_runs WHERE status = 'starting'`)[0].(float64))
	}
	for i := range 12 {
		startRun(t, f.h, wf, fmt.Sprintf("task %d", i))
		f.clock.Add(time.Second)
	}
	// 8% busy, and 10% for each: seven come to 78%, an eighth would pass 85%.
	if n := started(); n != 7 {
		t.Errorf("%d of 12 runs started on one reading, want 7", n)
	}
	f.pressed(1) // the host has not made any of them yet
	if n := started(); n != 7 {
		t.Errorf("%d started once a newer minute came that still shows none, want 7", n)
	}
}

// A host that stops reporting, or whose newest minute lacks its pressure, is judged as it always was.
func TestAStaleReadingFallsBackToTheStaticCheck(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, true)
	wf := fixedWorkflow(t, f.h)
	f.pressed(1)
	f.going(wf, "orch-1")
	f.pressed(60)
	f.pressed(-1)
	missing := startRun(t, f.h, wf, "No pressure in the newest minute")
	f.want("a minute without its pressure", missing, workflow.StartingOrchestrator)
	f.wantChecks("a minute without its pressure", missing, "admitted by static: static t dynamic t on none")
	f.clock.Add(5 * time.Minute)
	stale := startRun(t, f.h, wf, "An old minute")
	f.want("an old minute", stale, workflow.Queued)
	if why := f.reason(stale); !strings.Contains(why, "waiting for a fresh measurement from host-1") {
		t.Errorf("it waits because %q", why)
	}
}

func TestAHostWithoutPressureHasItsOwnCheck(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, true)
	wf := fixedWorkflow(t, f.h)
	f.pressed(-1)
	run := startRun(t, f.h, wf, "On a Mac")
	f.want("a calm host without pressure", run, workflow.StartingOrchestrator)
	f.wantChecks("without pressure", run, "admitted by dynamic: static t dynamic t on no pressure")
	startedOrchestrator(t, f.b, "orch-1")
	f.pressed(-1)
	ownerExec(t, f.d, `UPDATE host_minutes SET load1 = 8.4`)
	next := startRun(t, f.h, wf, "On a busy Mac")
	f.want("a load past one per CPU", next, workflow.Queued)
	if why := f.reason(next); !strings.Contains(why, "load 1.05 per CPU now (starts stop at 1.00") {
		t.Errorf("it waits because %q", why)
	}
}

// With the check on, a run nobody named a machine for goes to the one with the best score: here not the
// one with the most memory and processor free, whose load is high.
func TestTheBestScoreTakesTheRunWithTheDynamicCheckOn(t *testing.T) {
	t.Parallel()
	for on, want := range map[bool]string{false: "host-b", true: "host-a"} {
		limits := workflow.DefaultLimits()
		limits.DynamicAdmission = on
		f := newPlacementFleet(t, func(c *Config) { c.QueueLimits = &limits })
		f.load(t, "host-a", 30, 0.3)
		f.load(t, "host-b", 10, 0.1)
		f.load(t, "host-c", 1, 0.05)
		ownerExec(t, f.d, `UPDATE host_minutes SET load1 = cpus * 0.7 WHERE host = 'host-b'`)
		code, run := startRunOn(t, f.h, f.wf, "Fix it", "auto")
		if code != http.StatusCreated {
			t.Fatalf("start = %d %s", code, run)
		}
		if host, _ := runHost(t, f.h, run); host != want {
			t.Errorf("dynamic %v: on %s (%v), want %s", on, host, runField(t, f.h, run, "admission_reason"), want)
		}
	}
}

// The record is not worth a run: without its table, runs start and wait as before.
func TestARecordThatFailsNeverStopsAStart(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, false)
	wf := fixedWorkflow(t, f.h)
	ownerExec(t, f.d, `ALTER TABLE admission_checks RENAME TO gone`)
	f.pressed(1)
	f.going(wf, "orch-1")
	f.minute(64*gib, 62*gib, nil)
	run := startRun(t, f.h, wf, "Comes to a full host")
	f.want("a full host", run, workflow.Queued)
	f.pressed(1)
	f.want("a host with room", run, workflow.StartingOrchestrator)
}

// Approved work waits for a busy host's processors for ten minutes and then goes on, since it soon ends. It still
// waits for memory, and other runs wait as long as the host is busy.
func TestApprovedWorkDoesNotWaitForTheProcessorsForLong(t *testing.T) {
	t.Parallel()
	f := newPressedHost(t, true)
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := createWorkflow(t, f.h, def)
	f.pressed(1)
	f.going(wf, "orch-1")
	f.pressed(60)
	resumed := func(title string, approved bool) string {
		t.Helper()
		run := startRun(t, f.h, wf, title)
		ownerExec(t, f.d, `UPDATE workflow_runs SET step = 1, workspace_id = 'w-' || left(id::text, 8), orchestrator_id = 'orch-' || left(id::text, 8), resume_queued_at = $2, resume_prompt = 'go on' WHERE id = $1`, run, f.clock.Now())
		if approved {
			ownerExec(t, f.d, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text) SELECT id, account_id, $2, 'signoff_approved', 1, 'Approved' FROM workflow_runs WHERE id = $1`, run, f.clock.Now())
		}
		return run
	}
	yes, no := resumed("Approved", true), resumed("Not approved", false)
	for range 9 {
		f.pressed(60)
	}
	f.want("approved, nine minutes on", yes, workflow.Queued)
	// Short of memory too: it waits, however long that is.
	for range 4 {
		f.clock.Add(time.Minute)
		cpu, peak, pressure, none := 95.0, 99.0, 60.0, 0.0
		m := resources.Minute{Minute: f.clock.Now(), Samples: 12, CPUs: 8, CPUAvgPct: &cpu, CPUMaxPct: &peak, Load1: 9, MemTotal: uint64(64 * gib), MemAvailableMin: uint64(gib), PSICPUSome: &pressure, PSIMemSome: &none}
		if ack := f.b.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{Minutes: []resources.Minute{m}}}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
	}
	f.want("approved, and no memory left", yes, workflow.Queued)
	f.pressed(60)
	f.pressed(60)
	if got := f.status(yes); got == workflow.Queued {
		t.Errorf("approved, and short only of processors: still queued (%s)", f.reason(yes))
	}
	f.want("not approved", no, workflow.Queued)
}
