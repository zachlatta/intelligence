package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// burstHost is host-1 with a queue a test drives minute by minute, the checks of heavy starts on.
type burstHost struct {
	t     *testing.T
	d     dbtest.DB
	h     *testServer
	b     *rawHost
	clock *fakeClock
}

func newBurstHost(t *testing.T, opts ...func(*Config)) burstHost {
	t.Helper()
	limits := workflow.DefaultLimits()
	limits.HeavyStartChecks = true
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now, c.QueueInterval, c.QueueLimits = clock.Now, time.Hour, &limits
		for _, o := range opts {
			o(c)
		}
	})
	return burstHost{t: t, d: d, h: h, b: sendReport(t, h, wfReport()), clock: clock}
}

// minute reports the next minute: what the host's memory is, what each agent uses, and which
// agents wait in the line for the full-suite lock.
func (f burstHost) minute(total, used int64, agents map[string]int64, inTestLine ...string) {
	f.t.Helper()
	f.clock.Add(time.Minute)
	f.report(total, used, agents, inTestLine...)
}

func (f burstHost) report(total, used int64, agents map[string]int64, inTestLine ...string) {
	f.t.Helper()
	cpu, now := 8.0, f.clock.Now()
	rep := resources.Report{Minutes: []resources.Minute{{Minute: now, Samples: 12, CPUs: 8, CPUAvgPct: &cpu, Load1: 0.64,
		MemTotal: uint64(total), MemAvailableMin: uint64(total - used)}}}
	for id, mem := range agents {
		rep.Agents = append(rep.Agents, resources.AgentMinute{AgentID: id, Minute: now, MemMax: uint64(mem), WaitsForTests: slices.Contains(inTestLine, id)})
	}
	if ack := f.b.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
		f.t.Fatal(ack.Error)
	}
}

// going starts a run on an empty host, and its orchestrator (agent). Not with Start now: a run
// started by hand skips the queue for good.
func (f burstHost) going(wf, agent string) string {
	f.t.Helper()
	id := startRun(f.t, f.h, wf, "going: "+agent)
	if f.status(id) == workflow.Queued {
		f.t.Fatalf("%s queued: %s", agent, f.reason(id))
	}
	startedOrchestrator(f.t, f.b, agent)
	return id
}

func (f burstHost) status(run string) string {
	f.t.Helper()
	return runField(f.t, f.h, run, "status").(string)
}

func (f burstHost) reason(run string) string {
	f.t.Helper()
	why, _ := runField(f.t, f.h, run, "queue_reason").(string)
	return why
}

func (f burstHost) waitOn(run, on string) {
	f.t.Helper()
	if code, msg := move(f.t, f.h, keyOf(f.t, f.h, "host-1"), run, map[string]string{"move": "status", "now": "Waiting for the other run to land", "waitingOn": on}); code != http.StatusOK {
		f.t.Fatalf("status: %d %s", code, msg)
	}
}

func (f burstHost) done(run string) {
	f.t.Helper()
	if code, msg := move(f.t, f.h, keyOf(f.t, f.h, "host-1"), run, map[string]string{"move": "done", "summary": "Finished."}); code != http.StatusOK {
		f.t.Fatalf("done: %d %s", code, msg)
	}
}

// showAgents reports the host's agents with their status.
func (f burstHost) showAgents(status map[string]string) {
	f.t.Helper()
	rep := wfReport()
	rep.Paseo.Agents = nil
	for id, s := range status {
		rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: id, WorkspaceID: "w-" + id, Status: s})
	}
	if ack := f.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		f.t.Fatal(ack.Error)
	}
}

// message reads commands until the message for agent, and returns it.
func (f burstHost) message(agent string) string {
	f.t.Helper()
	for {
		c := f.b.command()
		if c.Kind != hostclient.SendMessageKind {
			succeed(f.t, f.b, c, `{}`)
			continue
		}
		var args hostclient.AgentArgs
		if err := json.Unmarshal(c.Args, &args); err != nil || args.AgentID != agent {
			f.t.Fatalf("message = %s, want one for %s (%v)", c.Args, agent, err)
		}
		succeed(f.t, f.b, c, `{}`)
		return args.Text
	}
}

// Seven heavy runs and three scheduled ones come within ten seconds, on a host where two runs are
// going and that looks half empty. The scheduled ones start as they come. Of the heavy ones, one
// starts in a minute, and only while its peak and the two largest to come still fit. So when every
// run then does grow to its peak, the memory is there, and all ten start in the end.
func TestTenRunsArrivingTogether(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h) // no history: 4 GiB each
	const total, other = 32 * gib, 12 * gib
	f.report(total, 0, nil)
	f.going(wf, "orch-1")
	f.going(wf, "orch-2")
	f.minute(total, other+2*gib, map[string]int64{"orch-1": gib, "orch-2": gib})

	heavy, scheduled := map[string]string{}, map[string]string{}
	come := func(i int) {
		f.clock.Add(time.Second)
		if i%3 != 2 {
			heavy[startRun(t, f.h, wf, fmt.Sprintf("task %d", i))] = fmt.Sprintf("task %d", i)
			return
		}
		code, _, id := createSchedule(t, f.h, sameOriginFetch, fmt.Sprintf(`{"workflowId":%q,"name":"Job %d","input":"Run it.","cron":"0 2 * * *","overlap":"allow"}`, wf, i))
		if code != http.StatusCreated {
			t.Fatalf("create schedule = %d", code)
		}
		scheduled[runScheduleNowAPI(t, f.h, id)] = fmt.Sprintf("job %d", i)
	}
	for i := range 10 {
		come(i)
	}
	for id, name := range scheduled {
		if got := f.status(id); got == workflow.Queued {
			t.Errorf("%s, scheduled, waits: %s", name, f.reason(id))
		}
	}
	for id := range heavy {
		if why := f.reason(id); f.status(id) == workflow.Queued && !strings.Contains(why, "heavy runs start one at a time") {
			t.Errorf("a heavy run beside one that just started waits because %q", why)
		}
	}

	// A heavy run uses 1 GiB for five minutes, its whole 4 GiB for two, and ends. A job stays small.
	started := map[string]int{} // by run, the minute it started in
	agentOf := map[string]string{}
	uses := func(id string, age int) int64 {
		switch {
		case age <= 5 && heavy[id] != "":
			return gib
		case age <= 5:
			return gib / 2
		case age <= 7 && heavy[id] != "":
			return 4 * gib
		}
		return 0
	}
	for m := range 60 {
		var ids []string
		rows, err := f.d.Owner.Query(t.Context(), `SELECT id::text FROM workflow_runs WHERE status = 'starting' AND orchestrator_id = '' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		rows.Close()
		n := 0
		for range ids {
			c := f.b.command()
			for c.Kind != hostclient.CreateWorkspaceKind {
				succeed(t, f.b, c, `{}`)
				c = f.b.command()
			}
			var id string
			if err := f.d.Owner.QueryRow(t.Context(), `SELECT id::text FROM workflow_runs WHERE launch_command = $1`, c.ID).Scan(&id); err != nil {
				t.Fatal(err)
			}
			agentOf[id] = fmt.Sprintf("orch-run-%d", len(agentOf))
			succeed(t, f.b, c, `{"workspaceId":"w-`+agentOf[id]+`","agentId":"`+agentOf[id]+`"}`)
			started[id] = m
			if heavy[id] != "" {
				n++
				for s, name := range scheduled {
					if f.status(s) == workflow.Queued {
						t.Errorf("minute %d: a heavy run started while %s, scheduled, waited", m, name)
					}
				}
			}
		}
		if n > 1 {
			t.Errorf("minute %d: %d heavy runs started at once", m, n)
		}
		used, agents := int64(other+2*gib), map[string]int64{"orch-1": gib, "orch-2": gib}
		going := 0
		for id, at := range started {
			mem := uses(id, m+1-at)
			if mem == 0 {
				if f.status(id) != workflow.Succeeded {
					f.done(id)
				}
				continue
			}
			going++
			used += mem
			agents[agentOf[id]] = mem
		}
		if free := total - used; free < gib {
			t.Errorf("minute %d: %d runs going, and %.1f GiB free", m, going, float64(free)/float64(gib))
		}
		if going == 0 && len(started) == 10 {
			return
		}
		f.minute(total, used, agents)
	}
	t.Errorf("only %d of the 10 runs started", len(started))
	for id, name := range heavy {
		if f.status(id) == workflow.Queued {
			t.Logf("%s waits: %s", name, f.reason(id))
		}
	}
}

// With the server's own limits the checks of heavy starts are off: runs that come together start
// together, whatever peaks are to come and though the host is short of memory, as they did before
// there were any. The log says which they would have held, both of a run that starts as it comes and
// of one that leaves the queue.
func TestHeavyRunsStartTogetherUnlessTheirChecksAreOn(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var logged []string
	f := newBurstHost(t, func(c *Config) {
		c.QueueLimits = nil
		c.AdmissionLogf = func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, fmt.Sprintf(format, args...))
		}
	})
	wouldHold := func(run, why string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if !slices.ContainsFunc(logged, func(l string) bool {
			return strings.Contains(l, "run="+run+" decision=would_hold") && strings.Contains(l, why)
		}) {
			t.Errorf("the log does not say that %s would have been held, %s:\n%s", run, why, strings.Join(logged, "\n"))
		}
	}
	wf := fixedWorkflow(t, f.h) // no history: 4 GiB each
	const total = 16 * gib
	f.report(total, 0, nil)
	f.going(wf, "orch-a")
	f.going(wf, "orch-b")
	begun := map[string]int64{"orch-a": gib, "orch-b": gib}
	f.minute(total, 8*gib, begun)
	if next := startRun(t, f.h, wf, "comes third"); f.status(next) != workflow.StartingOrchestrator {
		t.Fatalf("off, a heavy run waits: %s", f.reason(next))
	}
	wouldHold("(new)", "the 2 largest to come")
	startedOrchestrator(t, f.b, "orch-c")

	begun["orch-c"] = gib
	f.minute(total, 14*gib, begun)
	queued := startRun(t, f.h, wf, "comes to a full host")
	if f.status(queued) != workflow.Queued {
		t.Fatal("a full host started a run")
	}
	for range 2 {
		f.minute(total, 14*gib, begun)
		if _, err := f.d.Owner.Exec(t.Context(), `UPDATE host_minutes SET psi_mem_some = 25 WHERE minute = $1`, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	f.minute(total, 7*gib, begun)
	if got := f.status(queued); got == workflow.Queued {
		t.Fatalf("off, a heavy run waits on a host with room: %s", f.reason(queued))
	}
	wouldHold(queued, "short of memory")
}

// A run that says it waits on another (status --waiting-on) keeps no room for its peak meanwhile, so
// a heavy run starts in it. When the run it waits on ends, the host is full: the waiting run goes in
// the queue, first of the runs that already began, says so, and once there is room it is told what
// ended, goes on and finishes.
func TestAWaitingRunGivesItsRoomBackWakesAndFinishes(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h) // no history: 4 GiB each
	const total = 16 * gib
	f.report(total, 0, nil)
	holder := f.going(wf, "orch-holder")
	waiter := f.going(wf, "orch-waiter")
	begun := map[string]int64{"orch-holder": gib, "orch-waiter": gib}
	f.minute(total, 8*gib, begun)
	next := startRun(t, f.h, wf, "comes third")
	if got, why := f.status(next), f.reason(next); got != workflow.Queued || !strings.Contains(why, "the 2 largest to come") {
		t.Fatalf("a third run while two still have their peaks to come = %s %q", got, why)
	}

	f.waitOn(waiter, holder)
	f.clock.Add(time.Minute)
	f.showAgents(map[string]string{"orch-holder": "running", "orch-waiter": "idle"})
	f.report(total, 8*gib, begun)
	if got := f.status(next); got != workflow.StartingOrchestrator {
		t.Fatalf("the waiting run still keeps its room: %s %s", got, f.reason(next))
	}
	startedOrchestrator(t, f.b, "orch-next")
	if got := f.status(waiter); got != workflow.Running {
		t.Fatalf("the waiting run = %s: nothing may stop it", got)
	}

	// The new run is at its peak when the holder ends.
	full := map[string]int64{"orch-holder": gib, "orch-waiter": gib, "orch-next": 4 * gib}
	f.minute(total, 14*gib, full)
	f.showAgents(map[string]string{"orch-holder": "running", "orch-waiter": "idle", "orch-next": "running"})
	f.done(holder)
	if got := f.status(waiter); got != workflow.Queued {
		t.Fatalf("woken on a full host, the waiting run = %s", got)
	}
	if page := get(t, f.h, "/workflow-runs/"+waiter, nil).Body.String(); !strings.Contains(page, "Woken by the run it waited on — first in queue") || strings.Contains(page, "Answered — ") {
		t.Error("its page does not say it was woken")
	}
	if page := get(t, f.h, "/workflows", nil).Body.String(); !strings.Contains(page, "Woken — first in queue for host-1") {
		t.Error("the workflows page does not say it was woken")
	}

	f.done(next)
	f.minute(total, 7*gib, map[string]int64{"orch-waiter": gib})
	if got := f.status(waiter); got != workflow.Running {
		t.Fatalf("with room again the waiting run = %s: %s", got, f.reason(waiter))
	}
	if text := f.message("orch-waiter"); !strings.Contains(text, holder) || !strings.Contains(text, "ended") {
		t.Errorf("it is told %q", text)
	}
	f.done(waiter)
	if got := f.status(waiter); got != workflow.Succeeded {
		t.Errorf("the waiting run = %s, want it finished", got)
	}
}

// With room, a woken run goes on at once, and counts as a run that is starting: the next heavy run
// waits until a minute shows it.
func TestAWokenRunTakesItsRoomAgain(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	const total = 32 * gib
	f.report(total, 0, nil)
	holder := f.going(wf, "orch-holder")
	waiter := f.going(wf, "orch-waiter")
	f.going(wf, "orch-3")
	f.going(wf, "orch-4")
	f.waitOn(waiter, holder)
	f.minute(total, 14*gib, map[string]int64{"orch-holder": gib, "orch-waiter": gib, "orch-3": gib, "orch-4": gib})
	f.showAgents(map[string]string{"orch-holder": "running", "orch-waiter": "idle", "orch-3": "running", "orch-4": "running"})
	f.done(holder)
	if got := f.status(waiter); got != workflow.Running {
		t.Fatalf("with room the waiting run = %s: %s", got, f.reason(waiter))
	}
	if text := f.message("orch-waiter"); !strings.Contains(text, holder) {
		t.Errorf("it is told %q", text)
	}
	next := startRun(t, f.h, wf, "comes right after")
	if got, why := f.status(next), f.reason(next); got != workflow.Queued || !strings.Contains(why, "heavy runs start one at a time") {
		t.Errorf("a heavy run right behind one just woken = %s %q", got, why)
	}
	f.minute(total, 14*gib, map[string]int64{"orch-waiter": gib, "orch-3": gib, "orch-4": gib})
	if got := f.status(next); got == workflow.Queued {
		t.Errorf("a minute shows the woken run, and the next one still waits: %s", f.reason(next))
	}
}

// A run that waits on another and is not idle all the same is only told, however full the host is:
// queued, its moves would be refused, and its work would go on beside the queue. So is one with a
// command in the line for the full-suite lock, and one a schedule started, which this never holds.
func TestAWokenRunAtWorkIsOnlyTold(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		orchestrator string
		inTestLine   []string
		scheduled    bool
	}{
		"its orchestrator is at work":               {orchestrator: "running"},
		"its command is in the line for the suites": {orchestrator: "idle", inTestLine: []string{"orch-waiter"}},
		"a schedule started it":                     {orchestrator: "idle", scheduled: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBurstHost(t)
			wf := fixedWorkflow(t, f.h)
			f.report(16*gib, 0, nil)
			holder := f.going(wf, "orch-holder")
			waiter := f.going(wf, "orch-waiter")
			if c.scheduled {
				code, _, job := createSchedule(t, f.h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Job","input":"Run it.","cron":"0 2 * * *"}`)
				if code != http.StatusCreated {
					t.Fatalf("create schedule = %d", code)
				}
				if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET schedule_id = $2 WHERE id = $1`, waiter, job); err != nil {
					t.Fatal(err)
				}
			}
			f.waitOn(waiter, holder)
			f.minute(16*gib, 15*gib, map[string]int64{"orch-holder": gib, "orch-waiter": gib}, c.inTestLine...)
			f.showAgents(map[string]string{"orch-holder": "running", "orch-waiter": c.orchestrator})
			f.done(holder)
			if got := f.status(waiter); got != workflow.Running {
				t.Fatalf("the run = %s: %s", got, f.reason(waiter))
			}
			if text := f.message("orch-waiter"); !strings.Contains(text, holder) {
				t.Errorf("it is told %q", text)
			}
		})
	}
}

// One full suite runs at a time on a host, so of the runs in its line one peak comes next.
func TestRunsInTheTestLineKeepRoomForOnePeak(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	const total = 16 * gib
	f.report(total, 0, nil)
	f.going(wf, "orch-a")
	f.going(wf, "orch-b")
	begun := map[string]int64{"orch-a": gib, "orch-b": gib}
	f.minute(total, 8*gib, begun)
	next := startRun(t, f.h, wf, "comes third")
	if got := f.status(next); got != workflow.Queued {
		t.Fatalf("a third run while two still have their peaks to come = %s", got)
	}
	f.minute(total, 8*gib, begun, "orch-a", "orch-b")
	if got := f.status(next); got != workflow.StartingOrchestrator {
		t.Errorf("both wait in the line for the one full-suite lock, and it is %s: %s", got, f.reason(next))
	}
	code, r := sqlPost(t, f.h, q(`SELECT agent_id, count(*) FILTER (WHERE waits_for_tests), count(*) FROM agent_minutes GROUP BY 1 ORDER BY 1`))
	if want := `[["orch-a",1,2],["orch-b",1,2]]`; code != http.StatusOK || fmt.Sprint(jsonText(t, r.Rows)) != want {
		t.Errorf("agent_minutes = %s, want %s", jsonText(t, r.Rows), want)
	}
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Programs waiting for memory in two of the last five minutes hold a heavy run, and nothing else;
// a scheduled run starts all the same.
func TestAHostShortOfMemoryHoldsOnlyHeavyRuns(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	const total = 64 * gib
	f.report(total, 0, nil)
	f.going(wf, "orch-a")
	used := map[string]int64{"orch-a": gib}
	pressure := func(pct float64) {
		t.Helper()
		if _, err := f.d.Owner.Exec(t.Context(), `UPDATE host_minutes SET psi_mem_some = $2 WHERE minute = $1`, f.clock.Now(), pct); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		f.minute(total, 48*gib, used)
		pressure(25)
	}
	next := startRun(t, f.h, wf, "comes while memory is short")
	if got, why := f.status(next), f.reason(next); got != workflow.Queued || !strings.Contains(why, "short of memory") {
		t.Fatalf("heavy run = %s %q", got, why)
	}
	code, _, job := createSchedule(t, f.h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Job","input":"Run it.","cron":"0 2 * * *","overlap":"allow"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d", code)
	}
	if id := runScheduleNowAPI(t, f.h, job); f.status(id) == workflow.Queued {
		t.Errorf("a scheduled run waits: %s", f.reason(id))
	}
	for m := 1; m <= 5; m++ {
		if got := f.status(next); got != workflow.Queued {
			t.Fatalf("it started after %d minutes without pressure", m-1)
		}
		f.minute(total, 8*gib, used)
	}
	if got := f.status(next); got == workflow.Queued {
		t.Errorf("five minutes without pressure and it still waits: %s", f.reason(next))
	}
}

// A run whose change waits for a sign-off has nothing going on: it keeps no room.
func TestARunParkedForItsSignoffKeepsNoRoom(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	const total = 16 * gib
	f.report(total, 0, nil)
	f.going(wf, "orch-a")
	parked := f.going(wf, "orch-b")
	begun := map[string]int64{"orch-a": gib, "orch-b": gib}
	f.minute(total, 8*gib, begun)
	next := startRun(t, f.h, wf, "comes third")
	if got := f.status(next); got != workflow.Queued {
		t.Fatalf("a third run while two still have their peaks to come = %s", got)
	}
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'parked_signoff' WHERE id = $1`, parked); err != nil {
		t.Fatal(err)
	}
	f.minute(total, 8*gib, begun)
	if got := f.status(next); got != workflow.StartingOrchestrator {
		t.Errorf("a run parked for its sign-off keeps room: %s %s", got, f.reason(next))
	}
}
