package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// roomFleet is placementFleet with the project on every host. Its workflow is on host-b, so neither
// the workflow's own machine nor the first by name is the other.
func roomFleet(t *testing.T) *placementFleet {
	t.Helper()
	f := newPlacementFleet(t)
	f.roots["host-c"] = "/w/app"
	f.wf = f.workflow(t, "")
	return f
}

func (f *placementFleet) workflow(t *testing.T, priority string) string {
	t.Helper()
	def := workflow.Starting
	def.Host, def.Priority = "host-b", priority
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	return createWorkflow(t, f.h, def)
}

// busy is the share of a host's processor and memory in use.
type busy struct{ cpu, mem float64 }

var full = busy{97, 0.5}

// loads sends the newest minute of host-a, host-b and host-c.
func (f *placementFleet) loads(t *testing.T, a, b, c busy) {
	t.Helper()
	for host, l := range map[string]busy{"host-a": a, "host-b": b, "host-c": c} {
		f.load(t, host, l.cpu, l.mem)
	}
}

// together gives the three hosts these loads before the queue looks again, so one pass of it sees all.
func (f *placementFleet) together(t *testing.T, a, b, c busy) {
	t.Helper()
	for host, l := range map[string]busy{"host-a": a, "host-b": b, "host-c": c} {
		ownerExec(t, f.d, `UPDATE host_minutes SET cpu_avg_pct = $2, mem_available_min = mem_total * (1 - $3::float8)
			WHERE host = $1`, host, l.cpu, l.mem)
	}
	f.load(t, "host-b", b.cpu, b.mem)
}

func (f *placementFleet) on(t *testing.T, run, host string, queued bool) {
	t.Helper()
	got, _ := runHost(t, f.h, run)
	if s := runField(t, f.h, run, "status"); got != host || (s == "queued") != queued {
		t.Fatalf("run is %v on %s (%v), want it on %s, queued %v", s, got, runField(t, f.h, run, "queue_reason"), host, queued)
	}
}

func (f *placementFleet) moveReason(t *testing.T, run string) string {
	t.Helper()
	s, _ := oneRow(t, f.h, `SELECT coalesce((SELECT reason FROM workflow_run_host_moves WHERE run_id = '`+run+`' ORDER BY id DESC LIMIT 1), '')`)[0].(string)
	return s
}

func (f *placementFleet) limits(t *testing.T, host, body string) {
	t.Helper()
	if rec := call(t, f.h, http.MethodPut, "/api/hosts/"+host+"/admission", body, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT admission = %d %s", rec.Code, rec.Body)
	}
}

// Every way a run nobody named a machine for gets one: it is the one with the most room left, not the
// workflow's own nor the first by name.
func TestTheMachineWithTheMostRoomTakesTheRun(t *testing.T) {
	t.Parallel()
	for name, place := range map[string]func(t *testing.T, f *placementFleet, a, b, c busy) string{
		"a new run": func(t *testing.T, f *placementFleet, a, b, c busy) string {
			f.loads(t, a, b, c)
			return startRun(t, f.h, f.wf, "Fix it")
		},
		"a new run on auto": func(t *testing.T, f *placementFleet, a, b, c busy) string {
			f.loads(t, a, b, c)
			code, run := startRunOn(t, f.h, f.wf, "Fix it", "auto")
			if code != http.StatusCreated {
				t.Fatalf("start = %d %s", code, run)
			}
			return run
		},
		"overflow": func(t *testing.T, f *placementFleet, a, _, c busy) string {
			f.loads(t, full, full, full)
			run := startRun(t, f.h, f.wf, "Fix it")
			f.on(t, run, "host-b", true)
			f.together(t, a, full, c)
			return run
		},
		"a queued run on auto": func(t *testing.T, f *placementFleet, a, _, c busy) string {
			f.loads(t, full, full, full)
			_, run := startRunOn(t, f.h, f.wf, "Fix it", "auto")
			f.on(t, run, "host-b", true)
			f.together(t, a, full, c)
			return run
		},
		"set to auto by hand": func(t *testing.T, f *placementFleet, a, _, c busy) string {
			f.loads(t, a, full, c)
			_, run := startRunOn(t, f.h, f.wf, "Fix it", "host-b")
			f.on(t, run, "host-b", true)
			if code, body := moveHost(t, f.h, run, "auto"); code != http.StatusOK {
				t.Fatalf("move = %d %s", code, body)
			}
			return run
		},
		"released from a dependency": func(t *testing.T, f *placementFleet, a, b, c busy) string {
			f.loads(t, full, full, full)
			_, up := startRunOn(t, f.h, f.wf, "First", "host-b")
			run := startDependent(t, f.h, f.wf, "Then this", "", "", up)
			ownerExec(t, f.d, `UPDATE host_minutes SET cpu_avg_pct = CASE host WHEN 'host-a' THEN $1::float8 WHEN 'host-b' THEN $2 ELSE $3 END,
				mem_available_min = mem_total * (1 - CASE host WHEN 'host-a' THEN $4::float8 WHEN 'host-b' THEN $5 ELSE $6 END)`, a.cpu, b.cpu, c.cpu, a.mem, b.mem, c.mem)
			if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+up+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
				t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
			}
			f.load(t, "host-b", b.cpu, b.mem)
			return run
		},
		"re-placed after a long wait": func(t *testing.T, f *placementFleet, a, _, c busy) string {
			f.loads(t, full, full, full)
			run := startRun(t, f.h, f.wf, "Fix it")
			ownerExec(t, f.d, `UPDATE workflow_runs SET host_named = NULL WHERE id = $1`, run)
			f.clock.Add(workflow.DefaultLimits().ReplaceAfter + time.Minute)
			f.loads(t, full, full, full)
			f.together(t, a, full, c)
			return run
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomFleet(t)
			run := place(t, f, busy{40, 0.2}, busy{30, 0.2}, busy{5, 0.2})
			f.on(t, run, "host-c", false)
			if m := f.moves(t, run); len(m) > 0 {
				if why := f.moveReason(t, run); !strings.Contains(why, "host-c has the most room left") {
					t.Errorf("move reason %q does not say why host-c", why)
				}
			}
		})
	}
}

// The tighter of memory and processor decides, with this run counted and the host's reserves kept.
// A tie goes to the workflow's own machine, then by name.
func TestTheTighterOfMemoryAndProcessorDecides(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		a, b, c busy
		limits  map[string]string
		want    string
	}{
		"memory is tight on the idle one":         {a: busy{2, 0.7}, b: busy{50, 0.3}, c: busy{30, 0.3}, want: "host-c"},
		"the processor is tight on the empty one": {a: busy{65, 0.02}, b: busy{40, 0.5}, c: busy{30, 0.4}, want: "host-c"},
		"all the same":                        {a: busy{20, 0.2}, b: busy{20, 0.2}, c: busy{20, 0.2}, want: "host-b"},
		"the same but for the workflow's own": {a: busy{20, 0.2}, b: full, c: busy{20, 0.2}, want: "host-a"},
		"less than a percent apart":           {a: busy{20.1, 0.2}, b: busy{20.3, 0.2}, c: busy{20.2, 0.2}, want: "host-b"},
		"memory kept for someone":             {a: busy{30, 0.2}, b: busy{40, 0.2}, c: busy{5, 0.2}, limits: map[string]string{"host-c": `{"reservedMemoryBytes":53687091200}`}, want: "host-a"},
		"processors kept for someone":         {a: busy{30, 0.2}, b: busy{40, 0.2}, c: busy{5, 0.2}, limits: map[string]string{"host-c": `{"reservedCpus":4}`}, want: "host-a"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomFleet(t)
			for host, body := range tc.limits {
				f.limits(t, host, body)
			}
			f.loads(t, tc.a, tc.b, tc.c)
			f.on(t, startRun(t, f.h, f.wf, "Fix it"), tc.want, false)
		})
	}
}

// A run that is starting counts where it went, before any minute shows it: the next goes elsewhere.
func TestRunsThatComeTogetherSpread(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	f.loads(t, busy{20, 0.2}, busy{20, 0.2}, busy{20, 0.2})
	for _, want := range []string{"host-b", "host-a", "host-c", "host-b"} {
		f.on(t, startRun(t, f.h, f.wf, "Fix it"), want, false)
	}
}

// A laptop and a burst devbox are never the choice, however empty.
func TestTheMostRoomIsNeverALaptopsOrABurstDevboxs(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]string{
		"laptop":       `UPDATE hosts SET intermittent = true, online_since = last_seen - interval '1 hour' WHERE name = 'host-c'`,
		"burst devbox": `UPDATE hosts SET ephemeral = true WHERE name = 'host-c'`,
	} {
		for _, host := range []string{"", "auto"} {
			t.Run(name+" "+host, func(t *testing.T) {
				t.Parallel()
				f := roomFleet(t)
				ownerExec(t, f.d, set)
				f.loads(t, busy{40, 0.4}, busy{60, 0.4}, busy{1, 0.01})
				code, run := startRunOn(t, f.h, f.wf, "Fix it", host)
				if code != http.StatusCreated {
					t.Fatalf("start = %d %s", code, run)
				}
				f.on(t, run, "host-a", false)
			})
		}
	}
}

// Immediate work stays on its workflow's own machine while that takes it, whatever its load, and goes
// to the one with the most room when it does not.
func TestImmediateWorkStaysOnItsOwnMachine(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"", "auto"} {
		t.Run("host "+host, func(t *testing.T) {
			t.Parallel()
			f := roomFleet(t)
			wf := f.workflow(t, workflow.PriorityImmediate)
			f.loads(t, busy{20, 0.2}, full, busy{5, 0.2})
			start := func() string {
				t.Helper()
				code, run := startRunOn(t, f.h, wf, "Answer it", host)
				if code != http.StatusCreated {
					t.Fatalf("start = %d %s", code, run)
				}
				return run
			}
			f.on(t, start(), "host-b", false)
			f.limits(t, "host-b", `{"reservedCpus":4}`)
			f.on(t, start(), "host-c", false)
			f.limits(t, "host-a", `{"maxConcurrentRuns":0,"reservedCpus":8}`)
			f.limits(t, "host-c", `{"reservedCpus":8}`)
			waits := start()
			f.on(t, waits, "host-b", true)
			f.limits(t, "host-a", `{"reservedCpus":0}`)
			f.load(t, "host-a", 20, 0.2)
			f.on(t, waits, "host-a", false)
		})
	}
}

// A machine someone named keeps its run, however much room the others have.
func TestANamedMachineKeepsItsRun(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	f.loads(t, full, busy{60, 0.2}, busy{5, 0.2})
	_, started := startRunOn(t, f.h, f.wf, "Fix it", "host-b")
	f.on(t, started, "host-b", false)
	_, waits := startRunOn(t, f.h, f.wf, "Fix it", "host-a")
	f.loads(t, full, busy{5, 0.2}, busy{5, 0.2})
	f.on(t, waits, "host-a", true)
	if why := runField(t, f.h, waits, "queue_reason").(string); strings.Contains(why, "nobody named a machine") {
		t.Errorf("queue_reason of a named run: %q", why)
	}
}

// A run that waits stays where it is until a machine can start it at once, and says so.
func TestAWaitingRunMovesOnlyToStart(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	f.loads(t, full, full, full)
	run := startRun(t, f.h, f.wf, "Fix it")
	const want = "nobody named a machine for it, so it waits on host-b, its workflow's own, and goes to the one with the most room once any can start it"
	for range 3 { // each less full than host-b, none with room
		if why := runField(t, f.h, run, "queue_reason").(string); !strings.HasPrefix(why, "host-b is near capacity") || !strings.HasSuffix(why, want) {
			t.Fatalf("queue_reason = %q, want host-b's load, then %q", why, want)
		}
		f.loads(t, busy{90, 0.2}, full, busy{88, 0.2})
		f.on(t, run, "host-b", true)
	}
	if m := f.moves(t, run); len(m) != 0 {
		t.Fatalf("it moved while no machine had room: %v", m)
	}
	f.together(t, busy{30, 0.2}, full, busy{50, 0.2})
	f.on(t, run, "host-a", false)
	if m := f.moves(t, run); len(m) != 1 {
		t.Fatalf("moves = %v, want one", m)
	}
}

// Runs placed at the same moment each see the ones before them, so no machine takes more than it admits.
func TestPlacementsAtOnceDoNotOverfillAMachine(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	for _, host := range []string{"host-a", "host-b", "host-c"} {
		f.limits(t, host, `{"maxConcurrentRuns":1}`)
	}
	f.loads(t, busy{5, 0.2}, busy{5, 0.2}, busy{5, 0.2})
	body, _ := json.Marshal(map[string]string{"workflowId": f.wf, "input": "Fix it"})
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for range cap(errs) {
		wg.Go(func() {
			if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch); rec.Code != http.StatusCreated {
				errs <- fmt.Sprintf("start = %d %s", rec.Code, rec.Body)
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	got := oneRow(t, f.h, `SELECT string_agg(host || ':' || n, ' ' ORDER BY host) FROM (SELECT host, count(*) n FROM workflow_runs WHERE status <> 'queued' GROUP BY host) x`)[0]
	if got != "host-a:1 host-b:1 host-c:1" {
		t.Fatalf("started runs by machine: %v, want one on each", got)
	}
}

// onHost is a workflow of the fleet's project set to host.
func (f *placementFleet) onHost(t *testing.T, host string) string {
	t.Helper()
	def := workflow.Starting
	def.Host = host
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	return createWorkflow(t, f.h, def)
}

// A start and the queue's passes take the same machines' queues at once. The workflow's own machine,
// first by name, takes no work now, so a start chooses among the others but waits on it: no deadlock.
func TestStartsAndQueuePassesDoNotDeadlock(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	wf := f.onHost(t, "host-a")
	f.loads(t, full, full, full)
	for range 6 {
		f.on(t, startRun(t, f.h, wf, "Wait"), "host-a", true)
	}
	ownerExec(t, f.d, `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'host-a'`)
	e := workflow.NewEngine(f.d.Owner, nil)
	e.Now = f.clock.Now
	stop := make(chan struct{})
	var passes, starts sync.WaitGroup
	passes.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				if err := e.StartQueued(t.Context()); err != nil {
					t.Errorf("queue pass: %v", err)
				}
			}
		}
	})
	for range 4 {
		starts.Go(func() {
			for range 8 {
				if code, body := startRunOn(t, f.h, wf, "Fix it", ""); code != http.StatusCreated {
					t.Errorf("start = %d %s", code, body)
				}
			}
		})
	}
	starts.Wait()
	close(stop)
	passes.Wait()
	if n := oneRow(t, f.h, `SELECT count(*) FROM workflow_runs WHERE host = 'host-a' AND status = 'queued'`)[0]; fmt.Sprint(n) != "38" {
		t.Errorf("%v runs wait on host-a, want all 38", n)
	}
}

// locksInNameOrder is what do answers, and fails t unless do waits for host-a's queue before it holds
// host-b's. While it waits, meanwhile runs.
func (f *placementFleet) locksInNameOrder(t *testing.T, do func() (int, string), meanwhile func()) string {
	t.Helper()
	const lock = "SELECT pg_advisory_xact_lock(hashtextextended('workflow-queue/' || $1, 0))"
	tx, err := f.d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(t.Context(), lock, "host-a"); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		code, body := do()
		done <- fmt.Sprintf("%d %s", code, body)
	}()
	for waits := false; !waits; time.Sleep(10 * time.Millisecond) {
		select {
		case s := <-done:
			t.Fatalf("it did not wait for host-a's queue: %s", s)
		default:
		}
		if err := f.d.Owner.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
	}
	meanwhile()
	if _, err := tx.Exec(t.Context(), lock, "host-b"); err != nil {
		t.Errorf("host-b's queue, after host-a's: %v", err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Error(err)
	}
	return <-done
}

// The queue a new run ends up waiting in is locked with those of the machines it chose among, in name
// order, also when its workflow's own is a burst devbox that sends it home: whoever holds the first by
// name can go on to the next.
func TestANewRunLocksQueuesInNameOrder(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ own, input string }{
		"its own takes no work":     {"host-a", "Fix it"},
		"its own is a burst devbox": {"host-c", "Fix it"},
		// host-c may take the work of /w/other, which it lacks, but no work without a repository: it sends it home.
		"its own is a burst devbox without the repository": {"host-c", "Repo: /w/other\n\nFix it"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomFleet(t)
			wf := f.onHost(t, tc.own)
			if tc.input != "Fix it" {
				def := workflow.Starting
				def.Host = tc.own
				wf = createWorkflow(t, f.h, def)
				f.roots["host-a"], f.roots["host-b"] = "/w/other", "/w/other"
			}
			f.loads(t, full, full, full)
			if tc.input != "Fix it" {
				allowOnBoxes(t, f.d, wf, "host-a", "/w/other")
				allowOnBoxes(t, f.d, wf, "host-b", "/w/other")
			}
			ownerExec(t, f.d, `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'host-a'`)
			if tc.own == "host-c" {
				ownerExec(t, f.d, `UPDATE hosts SET ephemeral = true WHERE name = 'host-c'`)
			}
			s := f.locksInNameOrder(t, func() (int, string) { return startRunOn(t, f.h, wf, tc.input, "") }, func() {})
			run, ok := strings.CutPrefix(s, "201 ")
			if !ok {
				t.Fatalf("start = %s", s)
			}
			f.on(t, run, "host-a", true)
			if why := fmt.Sprint(runField(t, f.h, run, "queue_reason")); strings.Contains(why, "waits on host-c") {
				t.Errorf("it waits on host-a, but queue_reason = %q", why)
			}
		})
	}
}

// A run that asks for a repository only one machine has stays on that machine while it takes no
// new work: it does not start on another without it. One that no machine has is still for the finder.
func TestARepositoryOnAMachineThatIsDownIsWaitedFor(t *testing.T) {
	t.Parallel()
	for name, down := range map[string]string{
		"draining":     `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'host-c'`,
		"disconnected": `UPDATE hosts SET stream_id = NULL, connected = false WHERE name = 'host-c'`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t) // host-c alone has /w/other
			def := workflow.Starting
			def.Host = "host-c"
			wf := createWorkflow(t, f.h, def)
			f.loads(t, busy{5, 0.2}, busy{5, 0.2}, busy{5, 0.2})
			ownerExec(t, f.d, down)
			run := startRun(t, f.h, wf, "Repo: /w/other\n\nFix it")
			f.on(t, run, "host-c", name == "draining") // one that just lost its connection still takes its own
			if sel, repo := runField(t, f.h, run, "project_selected"), runField(t, f.h, run, "repo"); sel != true || repo != "/w/other" {
				t.Errorf("project selected %v, repo %v, want /w/other", sel, repo)
			}
			if code, body := startRunOn(t, f.h, wf, "Repo: /w/other\n\nFix it", "auto"); code != http.StatusBadRequest || !strings.Contains(body, "reports /w/other") {
				t.Errorf("on auto = %d %s, want it refused, naming the repository", code, body)
			}
			def.Host = "host-a"
			wf = createWorkflow(t, f.h, def)
			for _, host := range []string{"", "auto"} {
				code, run := startRunOn(t, f.h, wf, "Repo: /w/nowhere\n\nFix it", host)
				if code != http.StatusCreated {
					t.Fatalf("start = %d %s", code, run)
				}
				f.on(t, run, map[string]string{"": "host-a", "auto": "host-b"}[host], false) // spread by room
			}
		})
	}
}

// matched is a workflow on host whose project finder picks the repository, unless a run names one.
func (f *placementFleet) matched(t *testing.T, host string) string {
	t.Helper()
	def := workflow.Starting
	def.Host = host
	return createWorkflow(t, f.h, def)
}

// startOn is a run started on host ("": nobody named one).
func (f *placementFleet) startOn(t *testing.T, wf, input, host string) string {
	t.Helper()
	code, run := startRunOn(t, f.h, wf, input, host)
	if code != http.StatusCreated {
		t.Fatalf("start = %d %s", code, run)
	}
	return run
}

// released is a run that nobody named a machine for, released from its dependency once the three hosts
// have these loads and ready has run.
func (f *placementFleet) released(t *testing.T, wf, input string, a, b, c busy, ready func()) string {
	t.Helper()
	f.loads(t, full, full, full)
	up := f.startOn(t, wf, "First", "host-b")
	run := startDependent(t, f.h, wf, input, "", "", up)
	for host, l := range map[string]busy{"host-a": a, "host-b": b, "host-c": c} {
		ownerExec(t, f.d, `UPDATE host_minutes SET cpu_avg_pct = $2, mem_available_min = mem_total * (1 - $3::float8) WHERE host = $1`, host, l.cpu, l.mem)
	}
	ready()
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+up+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	return run
}

// Immediate work whose own machine only lost its connection stays with it, as that is brief: it starts
// there, or waits and overflows from there. It moves at once from one that takes no work.
func TestImmediateWorkStaysOnItsOwnMachineWhileThatIsDisconnected(t *testing.T) {
	t.Parallel()
	const off = `UPDATE hosts SET stream_id = NULL, connected = false WHERE name = 'host-b'`
	fleet := func(t *testing.T) (*placementFleet, string) {
		t.Parallel()
		f := roomFleet(t)
		return f, f.workflow(t, workflow.PriorityImmediate)
	}
	t.Run("starts", func(t *testing.T) {
		f, wf := fleet(t)
		f.loads(t, busy{5, 0.2}, busy{60, 0.4}, busy{5, 0.2})
		ownerExec(t, f.d, off)
		f.on(t, startRun(t, f.h, wf, "Answer it"), "host-b", false)
	})
	t.Run("released from a dependency", func(t *testing.T) {
		f, wf := fleet(t)
		run := f.released(t, wf, "Answer it", busy{5, 0.2}, busy{60, 0.4}, busy{5, 0.2}, func() { ownerExec(t, f.d, off) })
		f.on(t, run, "host-b", false)
	})
	t.Run("waits, then overflows", func(t *testing.T) {
		f, wf := fleet(t)
		f.limits(t, "host-b", `{"reservedCpus":8}`)
		f.limits(t, "host-c", `{"reservedCpus":8}`)
		f.loads(t, busy{5, 0.2}, busy{60, 0.4}, busy{5, 0.2})
		ownerExec(t, f.d, off)
		run := startRun(t, f.h, wf, "Answer it")
		f.on(t, run, "host-b", true)
		f.load(t, "host-a", 5, 0.2)
		f.on(t, run, "host-a", false)
	})
	t.Run("draining", func(t *testing.T) {
		f, wf := fleet(t)
		f.loads(t, busy{40, 0.2}, busy{5, 0.2}, busy{5, 0.2})
		ownerExec(t, f.d, `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'host-b'`)
		f.on(t, startRun(t, f.h, wf, "Answer it"), "host-c", false)
	})
}

// Only a run that waits says that it does: not one its own machine, which only lost its connection, starts
// because the other with its repository is full.
func TestOnlyAQueuedRunSaysItWaits(t *testing.T) {
	t.Parallel()
	f := newPlacementFleet(t) // host-a and host-b have /w/app
	wf := f.matched(t, "host-b")
	f.loads(t, full, full, full)
	ownerExec(t, f.d, `UPDATE hosts SET stream_id = NULL, connected = false WHERE name = 'host-b'`)
	why := func(b busy, queued bool) string {
		ownerExec(t, f.d, `UPDATE host_minutes SET cpu_avg_pct = $1, mem_available_min = mem_total * (1 - $2::float8) WHERE host = 'host-b'`, b.cpu, b.mem)
		run := startRun(t, f.h, wf, "Repo: /w/app\n\nFix it")
		f.on(t, run, "host-b", queued)
		return fmt.Sprint(runField(t, f.h, run, "admission_reason"), "|", runField(t, f.h, run, "queue_reason"))
	}
	if got := why(busy{5, 0.2}, false); strings.Contains(got, "wait") || strings.Contains(got, "nobody named a machine") {
		t.Errorf("a run that started says %q", got)
	}
	if got := why(full, true); !strings.HasPrefix(got, "|") || strings.Count(got, "so it waits on host-b, its workflow's own") != 1 {
		t.Errorf("a run that waits says %q", got)
	}
}

// A run that names no repository, for a finder to pick one, goes only to a machine with every
// repository its workflow's own reports. It starts or waits on its own otherwise, however it is placed.
func TestAFinderRunGoesOnlyWhereItsRepositoriesAre(t *testing.T) {
	t.Parallel()
	idle, some := busy{5, 0.2}, busy{50, 0.4}
	for name, input := range map[string]string{"none": "Fix it", "one no machine has": "Repo: /w/nowhere\n\nFix it"} {
		t.Run("names "+name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t) // host-a and host-b have /w/app, host-c alone /w/other
			f.loads(t, idle, idle, some)
			wf := f.matched(t, "host-c")
			for _, host := range []string{"", "auto"} {
				f.on(t, f.startOn(t, wf, input, host), "host-c", false)
			}
			f.loads(t, full, full, full)
			waiting := []string{f.startOn(t, wf, input, ""), f.startOn(t, wf, input, "auto"), f.startOn(t, wf, input, "host-c")}
			if code, body := moveHost(t, f.h, waiting[2], "auto"); code != http.StatusOK {
				t.Fatalf("move = %d %s", code, body)
			}
			ownerExec(t, f.d, `UPDATE workflow_runs SET host_named = NULL WHERE id = $1`, f.startOn(t, wf, input, ""))
			f.clock.Add(workflow.DefaultLimits().ReplaceAfter + time.Minute)
			f.loads(t, idle, idle, full)
			for _, run := range waiting {
				f.on(t, run, "host-c", true)
			}
			if got := oneRow(t, f.h, `SELECT count(*) FROM workflow_run_host_moves`)[0]; fmt.Sprint(got) != "0" {
				t.Errorf("%v moves, want none", got)
			}
			ownerExec(t, f.d, `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'host-c'`)
			for _, host := range []string{"", "auto"} {
				f.on(t, f.startOn(t, wf, input, host), "host-c", true)
			}
		})
	}
	t.Run("released from a dependency", func(t *testing.T) {
		t.Parallel()
		f := newPlacementFleet(t)
		f.on(t, f.released(t, f.matched(t, "host-c"), "Then this", idle, idle, some, func() {}), "host-c", false)
	})
	t.Run("another has them all", func(t *testing.T) {
		t.Parallel()
		f := newPlacementFleet(t)
		wf := f.matched(t, "host-b")
		f.loads(t, some, full, idle)
		f.on(t, startRun(t, f.h, wf, "Fix it"), "host-a", false)
		f.loads(t, full, full, full)
		run := startRun(t, f.h, wf, "Fix it")
		f.on(t, run, "host-b", true)
		f.together(t, some, full, idle)
		f.on(t, run, "host-a", false)
	})
}

// The machine with the most room never takes a run for a repository it does not report.
func TestTheMostRoomIsNoUseWithoutTheRepository(t *testing.T) {
	t.Parallel()
	idle, some := busy{1, 0.05}, busy{50, 0.4}
	for name, place := range map[string]func(t *testing.T, f *placementFleet, wf, input string) string{
		"new": func(t *testing.T, f *placementFleet, wf, input string) string {
			f.loads(t, full, some, idle)
			return f.startOn(t, wf, input, "")
		},
		"new on auto": func(t *testing.T, f *placementFleet, wf, input string) string {
			f.loads(t, full, some, idle)
			return f.startOn(t, wf, input, "auto")
		},
		"overflow": func(t *testing.T, f *placementFleet, wf, input string) string {
			f.loads(t, full, full, idle)
			run := f.startOn(t, wf, input, "")
			f.on(t, run, "host-a", true)
			f.loads(t, full, full, idle)
			f.on(t, run, "host-a", true)
			f.together(t, full, some, idle)
			return run
		},
		"queued on auto": func(t *testing.T, f *placementFleet, wf, input string) string {
			f.loads(t, full, full, idle)
			run := f.startOn(t, wf, input, "auto")
			f.on(t, run, "host-a", true)
			f.together(t, full, some, idle)
			return run
		},
		"released from a dependency": func(t *testing.T, f *placementFleet, wf, input string) string {
			return f.released(t, wf, input, full, some, idle, func() {})
		},
	} {
		for _, input := range []string{"Fix it", "Repo: /w/app\n\nFix it"} {
			t.Run(name+": "+input[:4], func(t *testing.T) {
				t.Parallel()
				f := newPlacementFleet(t) // host-c alone lacks /w/app
				wf := f.wf
				if input != "Fix it" {
					wf = f.matched(t, "host-a")
				}
				f.on(t, place(t, f, wf, input), "host-b", false)
			})
		}
	}
	t.Run("its own lacks it too", func(t *testing.T) {
		t.Parallel()
		f := newPlacementFleet(t) // host-c alone has /w/other
		f.loads(t, idle, full, full)
		wf := f.matched(t, "host-b")
		var runs []string
		for range 2 {
			runs = append(runs, startRun(t, f.h, wf, "Repo: /w/other\n\nFix it"))
		}
		if code, body := moveHost(t, f.h, runs[1], "auto"); code != http.StatusOK {
			t.Fatalf("move = %d %s", code, body)
		}
		f.together(t, idle, full, full)
		for _, run := range runs {
			f.on(t, run, "host-c", true)
		}
		f.together(t, idle, full, busy{5, 0.2})
		f.together(t, idle, full, busy{5, 0.2}) // the queue moves one a pass to a machine
		for _, run := range runs {
			f.on(t, run, "host-c", false)
		}
	})
}

// With no permanent host, a workflow's own burst devbox that lacks the repository may not have the run.
// It is not refused for that: another box that may take it does, at once or when it has room.
func TestARefusedWaitingHostRefusesNoRunAnotherBoxMayTake(t *testing.T) {
	t.Parallel()
	for name, b := range map[string]busy{"another has room": {5, 0.2}, "none has room": full} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomFleet(t)
			wf := f.matched(t, "host-c")
			f.roots["host-b"] = "/w/other"
			f.loads(t, full, b, full)
			allowOnBoxes(t, f.d, wf, "host-b", "/w/other")
			ownerExec(t, f.d, `UPDATE hosts SET ephemeral = true`)
			code, body := startRunOn(t, f.h, wf, "Repo: /w/other\n\nFix it", "")
			if code != http.StatusCreated {
				t.Fatalf("start = %d %s", code, body)
			}
			f.on(t, body, "host-b", b == full)
		})
	}
}

// A finder run set to auto while it waits on a machine without its workflow's own machine's
// repositories goes to that one at once, and starts there, not where it was.
func TestAFinderRunSetToAutoLeavesAMachineWithoutItsRepositories(t *testing.T) {
	t.Parallel()
	idle := busy{5, 0.2}
	toAuto := func(t *testing.T, f *placementFleet, run string) {
		t.Helper()
		if code, body := moveHost(t, f.h, run, "auto"); code != http.StatusOK {
			t.Fatalf("move = %d %s", code, body)
		}
	}
	// waiting is a run on a full host, which was named for it.
	waiting := func(t *testing.T, f *placementFleet, wf, host string) string {
		t.Helper()
		f.loads(t, full, full, full)
		run := f.startOn(t, wf, "Fix it", host)
		f.on(t, run, host, true)
		return run
	}
	t.Run("queued", func(t *testing.T) {
		t.Parallel()
		f := newPlacementFleet(t) // host-c alone has /w/other
		run := waiting(t, f, f.matched(t, "host-c"), "host-a")
		toAuto(t, f, run)
		f.on(t, run, "host-c", true)
		if why := f.moveReason(t, run); !strings.Contains(why, "host-a lacks a repository that host-c") {
			t.Errorf("reason = %q", why)
		}
		f.loads(t, idle, full, full)
		f.on(t, run, "host-c", true)
		f.loads(t, full, full, idle)
		f.on(t, run, "host-c", false)
	})
	t.Run("already on auto", func(t *testing.T) {
		t.Parallel()
		f := newPlacementFleet(t)
		run := waiting(t, f, f.matched(t, "host-c"), "host-a")
		ownerExec(t, f.d, `UPDATE workflow_runs SET host_auto = true, host_named = false WHERE id = $1`, run)
		f.together(t, idle, full, full)
		f.on(t, run, "host-c", true)
	})
	t.Run("waits on a dependency", func(t *testing.T) {
		t.Parallel()
		f := newPlacementFleet(t)
		wf := f.matched(t, "host-c")
		run := startDependent(t, f.h, wf, "Then this", "host-a", "", waiting(t, f, wf, "host-b"))
		ownerExec(t, f.d, `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'host-c'`)
		toAuto(t, f, run)
		if host, _ := runHost(t, f.h, run); host != "host-c" {
			t.Errorf("it waits on %s, want host-c", host)
		}
	})
	t.Run("another has them all", func(t *testing.T) {
		t.Parallel()
		f := newPlacementFleet(t) // host-a and host-b have /w/app
		run := waiting(t, f, f.matched(t, "host-a"), "host-c")
		f.together(t, full, idle, full)
		toAuto(t, f, run)
		f.on(t, run, "host-b", false)
	})
	t.Run("its own is a burst devbox it may not use", func(t *testing.T) {
		t.Parallel()
		f := newPlacementFleet(t)
		run := waiting(t, f, f.matched(t, "host-c"), "host-b")
		ownerExec(t, f.d, `UPDATE hosts SET ephemeral = true WHERE name = 'host-c'`)
		toAuto(t, f, run)
		for range 2 { // it stays there
			f.on(t, run, "host-a", true)
			f.loads(t, full, full, full)
		}
	})
	t.Run("locks the queues in name order", func(t *testing.T) {
		t.Parallel()
		f := newPlacementFleet(t)
		f.roots["host-a"] = "/w/other"
		run := waiting(t, f, f.matched(t, "host-a"), "host-b")
		ownerExec(t, f.d, `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'host-a'`)
		if s := f.locksInNameOrder(t, func() (int, string) { return moveHost(t, f.h, run, "auto") }, func() {}); !strings.HasPrefix(s, "200 ") {
			t.Fatalf("move = %s", s)
		}
		f.on(t, run, "host-a", true)
	})
}

// A workflow set to a burst devbox its run may not use sends that home to a machine with the devbox's
// repositories when there is one, and the run never starts on one without them while there is.
func TestAFinderRunOfABurstDevboxGoesHomeToItsRepositories(t *testing.T) {
	t.Parallel()
	idle := busy{5, 0.2}
	fleet := func(t *testing.T) (*placementFleet, string) {
		t.Helper()
		t.Parallel()
		f := newPlacementFleet(t)
		f.roots["host-b"], f.roots["host-d"] = "/w/other", "/w/app" // host-c, the devbox, has /w/other
		f.streams["host-d"] = sendReport(t, f.h, hostReport("host-d", "/w/app"))
		f.loads(t, full, full, full)
		f.load(t, "host-d", full.cpu, full.mem)
		return f, f.matched(t, "host-c")
	}
	box := func(t *testing.T, f *placementFleet) {
		t.Helper()
		ownerExec(t, f.d, `UPDATE hosts SET ephemeral = true WHERE name = 'host-c'`)
	}
	t.Run("set to auto", func(t *testing.T) {
		f, wf := fleet(t)
		run := f.startOn(t, wf, "Fix it", "host-d")
		box(t, f)
		if code, body := moveHost(t, f.h, run, "auto"); code != http.StatusOK {
			t.Fatalf("move = %d %s", code, body)
		}
		f.on(t, run, "host-b", true)
		f.loads(t, idle, full, full)
		f.on(t, run, "host-b", true)
		f.together(t, idle, idle, full)
		f.on(t, run, "host-b", false)
	})
	for name, auto := range map[string]bool{"on auto": true, "nobody named one": false} {
		t.Run("already on one without them, "+name, func(t *testing.T) {
			f, wf := fleet(t)
			run := f.startOn(t, wf, "Fix it", "host-a")
			box(t, f)
			ownerExec(t, f.d, `UPDATE workflow_runs SET host_auto = $2, host_named = false WHERE id = $1`, run, auto)
			f.together(t, idle, idle, full)
			f.on(t, run, "host-b", false)
		})
	}
	t.Run("a new run", func(t *testing.T) {
		f, wf := fleet(t)
		box(t, f)
		run := startRun(t, f.h, wf, "Fix it")
		f.on(t, run, "host-b", true)
		f.loads(t, idle, full, full)
		f.on(t, run, "host-b", true)
	})
}

// A run that another move takes elsewhere while one to auto waits for the queues is placed from where
// it is then, not from where it was.
func TestAMoveToAutoSeesWhereTheRunWentMeanwhile(t *testing.T) {
	t.Parallel()
	f := newPlacementFleet(t)
	f.roots = map[string]string{"host-a": "/w/other", "host-b": "/w/other", "host-c": "/w/app"}
	f.loads(t, full, full, full)
	run := f.startOn(t, f.matched(t, "host-a"), "Fix it", "host-c")
	f.on(t, run, "host-c", true)
	s := f.locksInNameOrder(t, func() (int, string) { return moveHost(t, f.h, run, "auto") }, func() {
		if code, body := moveHost(t, f.h, run, "host-b"); code != http.StatusOK {
			t.Errorf("move meanwhile = %d %s", code, body)
		}
	})
	if !strings.HasPrefix(s, "200 ") || strings.Contains(s, "lacks") {
		t.Errorf("move to auto = %s", s)
	}
	f.on(t, run, "host-b", true)
	if got := f.moves(t, run); len(got) != 1 || got[0][1] != "host-b" {
		t.Errorf("moves = %v, want only the one to host-b", got)
	}
	if auto := runField(t, f.h, run, "host_auto"); auto != true {
		t.Errorf("host_auto = %v", auto)
	}
}

// Choosing among machines holds all their queue locks, so it adds no reads of the CPU history there:
// none with the queue's estimates at hand, and without them one for the workflow, not one a machine.
func TestChoosingAMachineReadsTheCPUHistoryOnce(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	sendReport(t, f.h, hostReport("host-1", "/w/none")) // where cpuRuns ran; it lacks the project
	cpuRuns(t, f.d, f.wf, 2, 2, 2, 2, 2)
	var account int64
	if err := f.d.Owner.QueryRow(t.Context(), "SELECT account_id FROM workflows WHERE id = $1", f.wf).Scan(&account); err != nil {
		t.Fatal(err)
	}
	trace := &sentQueries{}
	e := workflow.NewEngine(tracedPool(t, f.d, trace), f.clock.Now)
	reads := func(what string, want int, do func() error) {
		t.Helper()
		trace.sent = nil
		if err := do(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		n, locks := 0, map[any]bool{}
		for _, q := range trace.sent {
			if strings.Contains(q.SQL, "workflow-queue/") {
				locks[q.Args[0]] = true
			} else if len(locks) > 0 && strings.Contains(q.SQL, "workflow_cpu_estimate") {
				n++
			}
		}
		if n != want || len(locks) < 3 {
			t.Errorf("%s: %d reads under %d machines' locks, want %d under 3", what, n, len(locks), want)
		}
	}
	var run string
	start := func() (err error) {
		run, err = e.StartRun(t.Context(), account, f.wf, "Fix it", "")
		return err
	}
	pass := func() error { return e.StartQueued(t.Context()) }
	f.loads(t, busy{60, 0.4}, full, busy{30, 0.2})
	reads("a new run without estimates", 1, start)
	f.on(t, run, "host-c", false)
	f.loads(t, full, full, full)
	reads("one that waits, without estimates", 1, start)
	f.on(t, run, "host-b", true)
	if err := pass(); err != nil {
		t.Fatal(err)
	}
	reads("a new run", 0, start)
	reads("a move to auto", 0, func() error {
		_, err := e.MoveRunHost(t.Context(), account, run, "auto")
		return err
	})
	ownerExec(t, f.d, `UPDATE host_minutes SET cpu_avg_pct = 20, mem_available_min = mem_total * 0.8 WHERE host = 'host-a'`)
	reads("an overflow", 0, pass)
	if got := oneRow(t, f.h, `SELECT count(*) FROM workflow_runs WHERE host = 'host-a' AND status <> 'queued'`)[0]; fmt.Sprint(got) == "0" {
		t.Error("nothing overflowed to host-a")
	}
}
