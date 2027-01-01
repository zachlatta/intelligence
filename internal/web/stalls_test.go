package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestStallRecoveryIsBoundedAndResumable(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	d, clock, h := f.d, f.clock, f.h
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "recover safely")
	succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	engine := workflow.NewEngine(d.Owner, clock.Now)
	rep := wfReport()
	rep.Paseo.Agents = []hostclient.Agent{{ID: "orch-1", WorkspaceID: "w-run", Status: "idle", RequiresAttention: true, AttentionReason: "finished"}, {ID: "child", WorkspaceID: "w-run", ParentID: "orch-1", Status: "idle", RequiresAttention: true, AttentionReason: "finished"}}
	reconcile := func() {
		t.Helper()
		if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		if err := engine.ReconcileStalls(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int) {
		t.Helper()
		code, r := sqlPost(t, h, q("SELECT count(*) FROM workflow_run_continuations"))
		if code != 200 || r.Rows[0][0] != float64(want) {
			t.Fatalf("continuations: %d %+v", code, r)
		}
	}
	reconcile()
	count(0)
	clock.Add(2 * time.Minute)
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, e := range []*workflow.Engine{engine, workflow.NewEngine(dbtest.Pool(t, d), clock.Now)} {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- e.ReconcileStalls(t.Context()) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	count(1)
	c := b.command()
	if c.Kind != "send_message" || !strings.Contains(string(c.Args), fmt.Sprintf("Step 1 of %d", len(def.Steps))) {
		t.Fatalf("continuation: %+v", c)
	}
	succeed(t, b, c, `{}`)
	// A second instance and a restart cannot duplicate the first attempt.
	other := workflow.NewEngine(dbtest.Pool(t, d), clock.Now)
	if err := other.ReconcileStalls(t.Context()); err != nil {
		t.Fatal(err)
	}
	count(1)
	clock.Add(8 * time.Minute)
	reconcile()
	count(2)
	succeed(t, b, b.command(), `{}`)
	// Main can update a label independently of the lifecycle. It must not reset recovery.
	if code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": "summarize", "summary": "A clearer label"}); code != 200 {
		t.Fatalf("summarize: %d %s", code, msg)
	}
	clock.Add(2 * time.Minute)
	reconcile()
	count(2)
	if r := readRun(t, h, run); r["status"] != "stalled" || r["error"] == "" {
		t.Fatalf("run: %v", r)
	}
	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	if !strings.Contains(page, "Stalled") || !strings.Contains(page, `id="resume"`) {
		t.Fatal("no stalled Resume UI")
	}
	path := "/api/workflow-runs/" + run + "/resume"
	bob := extraAccountFor(t, h, "bob")
	if r := call(t, h, http.MethodPost, path, `{}`, sameOriginFetch, sessionFor(t, h.store, bob)); r.Code != 404 {
		t.Fatalf("other account: %d", r.Code)
	}
	if r := call(t, h, http.MethodPost, path, `{}`, map[string]string{"Origin": "https://other.example"}); r.Code != 403 {
		t.Fatalf("cross origin: %d", r.Code)
	}
	if r := call(t, h, http.MethodPost, path, `{"extra":true}`, sameOriginFetch); r.Code != 400 {
		t.Fatalf("bad resume body: %d", r.Code)
	}

	if r := call(t, anon(h), http.MethodPost, path, `{}`, sameOriginFetch); r.Code != 401 {
		t.Fatalf("anonymous resume: %d", r.Code)
	}
	if r := call(t, h, http.MethodPost, path, `{}`, sameOriginFetch); r.Code != 204 {
		t.Fatalf("resume: %d %s", r.Code, r.Body)
	}
	count(3)
	succeed(t, b, b.command(), `{}`)
	if r := call(t, h, http.MethodPost, path, `{}`, sameOriginFetch); r.Code != 409 {
		t.Fatalf("double resume: %d", r.Code)
	}
	if r := readRun(t, h, run); r["status"] != "running" || r["step"] != float64(0) {
		t.Fatalf("resume moved run: %v", r)
	}
	if rec := call(t, h, http.MethodDelete, "/api/hosts/host-1", "", sameOriginFetch); rec.Code != 204 {
		t.Fatalf("remove recovered host: %d %s", rec.Code, rec.Body)
	}
}

func TestStoppedOrchestratorStallsAndResumes(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	for _, tc := range []struct{ status, attention string }{{"closed", ""}, {"closed", "finished"}, {"error", ""}} {
		t.Run(tc.status+tc.attention, func(t *testing.T) {
			b := f.reset(t)
			run := startRun(t, f.h, fixedWorkflow(t, f.h), "finish the current step")
			succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
			rep := wfReport()
			rep.Paseo.Agents = []hostclient.Agent{
				{ID: "orch-1", WorkspaceID: "w-run", Status: tc.status, RequiresAttention: tc.attention != "", AttentionReason: tc.attention},
				{ID: "child", WorkspaceID: "w-run", ParentID: "orch-1", Status: "closed"},
			}
			start := f.clock.Now()
			check := func(minute, want int, status string) {
				t.Helper()
				f.clock.Add(start.Add(time.Duration(minute) * time.Minute).Sub(f.clock.Now()))
				if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
					t.Fatal(ack.Error)
				}
				if err := workflow.NewEngine(f.d.Owner, f.clock.Now).ReconcileStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
				var n int
				if err := f.d.Owner.QueryRow(t.Context(), "SELECT count(*) FROM workflow_run_continuations WHERE run_id=$1", run).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if got := runField(t, f.h, run, "status"); n != want || got != status {
					t.Fatalf("minute %d: %d continuations, %v; want %d, %s", minute, n, got, want, status)
				}
			}
			checkText := func(text string) {
				t.Helper()
				if !strings.Contains(text, tc.status) || !strings.Contains(text, "Inspect worker outcomes") || strings.Contains(text, "remained idle") {
					t.Errorf("wrong recovery text for %s: %s", tc.status, text)
				}
			}
			deliver := func(attempt int) {
				t.Helper()
				c := b.command()
				var a hostclient.AgentArgs
				if err := json.Unmarshal(c.Args, &a); err != nil {
					t.Fatal(err)
				}
				if c.Kind != hostclient.SendMessageKind || a.AgentID != "orch-1" || a.Behavior != hostclient.Queue || len(a.UnparkAgents) != 0 {
					t.Fatalf("unexpected continuation: %+v", c)
				}
				checkText(a.Text)
				var note string
				if err := f.d.Owner.QueryRow(t.Context(), "SELECT text FROM workflow_run_events WHERE run_id=$1 AND kind='continuation' ORDER BY id DESC LIMIT 1", run).Scan(&note); err != nil {
					t.Fatal(err)
				}
				checkText(note)
				if !strings.Contains(note, fmt.Sprintf("Continuation %d of 2", attempt)) {
					t.Errorf("wrong attempt: %s", note)
				}
				succeed(t, b, c, `{}`)
			}
			check(0, 0, workflow.Running)
			check(1, 0, workflow.Running)
			check(2, 1, workflow.Running)
			deliver(1)
			check(9, 1, workflow.Running)
			check(10, 2, workflow.Running)
			deliver(2)
			check(11, 2, workflow.Running)
			check(12, 2, workflow.Stalled)
			checkText(readRun(t, f.h, run)["error"].(string))
			if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/resume", `{}`, sameOriginFetch); rec.Code != 204 {
				t.Fatalf("resume: %d %s", rec.Code, rec.Body)
			}
			deliver(1)
			if r := readRun(t, f.h, run); r["status"] != workflow.Running || r["error"] != "" || r["step"] != float64(0) {
				t.Fatalf("resume: %v", r)
			}
		})
	}
}

func TestWatchdogExcludesUnsafeContinuations(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	checkUnsafeContinuations(t, f, "idle")
	t.Run("closed", func(t *testing.T) { checkUnsafeContinuations(t, f, "closed") })
}

func checkUnsafeContinuations(t *testing.T, f *stallFixture, status string) {
	for _, why := range []string{"worker", "initializing", "permission", "pending", "waiting", "parked_signoff", "queued", "offline", "stale", "canceled", "missing", "busy", "draining", "live run"} {
		t.Run(why, func(t *testing.T) {
			b := f.reset(t)
			d, clock, h := f.d, f.clock, f.h
			def := workflow.Starting
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			run := startRun(t, h, createWorkflow(t, h, def), "safe recovery")
			succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
			engine := workflow.NewEngine(d.Owner, clock.Now)
			rep := wfReport()
			rep.Paseo.Agents = []hostclient.Agent{{ID: "orch-1", WorkspaceID: "w-run", Status: status}}
			if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
				t.Fatal(ack.Error)
			}
			if err := engine.ReconcileStalls(t.Context()); err != nil {
				t.Fatal(err)
			}
			clock.Add(3 * time.Minute)
			switch why {
			case "worker", "initializing":
				child := "running"
				if why == "initializing" {
					child = why
				}
				rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "child", ParentID: "orch-1", WorkspaceID: "other-workspace", Status: child})
			case "permission":
				rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "child", ParentID: "orch-1", WorkspaceID: "w-run", Status: "idle", RequiresAttention: true, AttentionReason: "permission"})
			case "missing":
				rep.Paseo.Agents = nil
			case "busy":
				rep.Paseo.Agents[0].Status = "running"
			}
			if why != "stale" {
				if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
					t.Fatal(ack.Error)
				}
			}
			var other string
			switch why {
			case "pending":
				call(t, h, http.MethodPost, "/api/hosts/host-1/commands", `{"kind":"send_message","args":{"agentId":"orch-1","text":"reply"}}`, sameOriginFetch)
			case "live run":
				other = startRun(t, h, fixedWorkflow(t, h), "hold a claim")
				succeed(t, b, b.command(), `{"workspaceId":"other","agentId":"holder"}`)
				if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET activity_waiting_on=$2,paused_at=$3 WHERE id=$1", run, other, clock.Now()); err != nil {
					t.Fatal(err)
				}
			case "draining":
				if _, err := d.Owner.Exec(t.Context(), "UPDATE hosts SET ephemeral=true,lifecycle='draining' WHERE name='host-1'"); err != nil {
					t.Fatal(err)
				}
			case "waiting", "parked_signoff", "queued", "canceled":
				if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status=$2 WHERE id=$1", run, why); err != nil {
					t.Fatal(err)
				}
			case "offline":
				if _, err := d.Owner.Exec(t.Context(), "UPDATE hosts SET stream_id=NULL WHERE name='host-1'"); err != nil {
					t.Fatal(err)
				}
			}
			if err := engine.ReconcileStalls(t.Context()); err != nil {
				t.Fatal(err)
			}
			code, r := sqlPost(t, h, q("SELECT count(*) FROM workflow_run_continuations"))
			if code != 200 || r.Rows[0][0] != float64(0) {
				t.Fatalf("unsafe continuation: %+v", r)
			}
			switch why {
			case "live run":
				// Simulate the holder finishing without a wake-up.
				if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status='succeeded',finished_at=$2 WHERE id=$1", other, clock.Now()); err != nil {
					t.Fatal(err)
				}
				if err := engine.ReconcileStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := b.command(); got.Kind != hostclient.SendMessageKind || !strings.Contains(string(got.Args), "orch-1") {
					t.Fatalf("missed wake: %+v", got)
				}
				if runField(t, h, run, "paused_at") != nil {
					t.Fatal("still paused after the run it waited for ended")
				}
			case "worker", "initializing", "permission", "missing", "busy", "offline", "stale", "pending":
				if why != "pending" && runField(t, h, run, "idle_since") != nil {
					t.Fatal("unsafe snapshot started or retained a recovery window")
				}
				if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status='stalled' WHERE id=$1", run); err != nil {
					t.Fatal(err)
				}
				if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/resume", `{}`, sameOriginFetch); rec.Code != 409 {
					t.Fatalf("unsafe Resume: %d %s", rec.Code, rec.Body)
				}
			}
			// A finished child gets the full grace period, then the existing parent resumes.
			if why == "worker" {
				if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status='running' WHERE id=$1", run); err != nil {
					t.Fatal(err)
				}
				rep.Paseo.Agents[1].Status = "idle"
				if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
					t.Fatal(ack.Error)
				}
				if err := engine.ReconcileStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
				clock.Add(2 * time.Minute)
				if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
					t.Fatal(ack.Error)
				}
				if err := engine.ReconcileStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
				_, r = sqlPost(t, h, q("SELECT count(*) FROM workflow_run_continuations"))
				if r.Rows[0][0] != float64(1) {
					t.Fatal("did not resume after child completion grace")
				}
			}
		})
	}
}

func TestErrorOrchestratorDefersToLoginRecovery(t *testing.T) {
	t.Parallel()
	g := newLoginRig(t)
	g.rep.Paseo.Agents[0].Status = "error"
	g.report(t)
	g.fail(t, "orch-1", 2)
	for range 2 {
		g.clock.Add(3 * time.Minute)
		g.report(t)
		if err := g.engine.ReconcileStalls(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if s := g.status(t, "orch-1"); s != "waiting" {
		t.Fatalf("login interruption = %q", s)
	}
	if n := g.sql(t, "SELECT count(*) FROM workflow_run_continuations")[0][0]; n != float64(0) {
		t.Fatalf("continuations: %v", n)
	}
	if _, err := g.d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status='stalled' WHERE id=$1", g.run); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+g.run+"/resume", `{}`, sameOriginFetch); rec.Code != 409 {
		t.Fatalf("Resume during login recovery: %d %s", rec.Code, rec.Body)
	}
}

func TestContinuationIsNotDeliveredAfterProgress(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	for _, ending := range []string{"next", "ask", "fail", "cancel"} {
		t.Run(ending, func(t *testing.T) {
			b := f.reset(t)
			d, clock, h := f.d, f.clock, f.h
			def := workflow.Starting
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			run := startRun(t, h, createWorkflow(t, h, def), "invalidate continuation")
			succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
			// The test controls exactly when this continuation is claimed.
			var command string
			err := d.Owner.QueryRow(t.Context(), `INSERT INTO commands(host,kind,args,created_at,expires_at) VALUES('host-1','send_message','{"agentId":"orch-1","text":"continue"}',$1,$1::timestamptz+interval '1 minute') RETURNING id::text`, clock.Now()).Scan(&command)
			if err != nil {
				t.Fatal(err)
			}
			_, err = d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_continuations(run_id,account_id,event_id,attempt,command_id,created_at) SELECT id,account_id,(SELECT max(id) FROM workflow_run_events WHERE run_id=$1),1,$2,$3 FROM workflow_runs WHERE id=$1`, run, command, clock.Now())
			if err != nil {
				t.Fatal(err)
			}
			if ending == "cancel" {
				if r := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); r.Code != 204 {
					t.Fatal(r.Code)
				}
			} else {
				if code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": ending, "why": "reason", "note": "question"}); code != 200 {
					t.Fatalf("move: %d %s", code, msg)
				}
			}
			claimed, err := fleet.New(d.Owner).Claim(t.Context(), "host-1", fleet.ClaimOptions{Replay: true}, clock.Now())
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range claimed {
				if c.ID == command {
					t.Fatal("stale continuation delivered")
				}
			}
		})
	}
}

// Admission landed after this worktree branched; recovery must preserve its queued status.
func TestStallMigrationPreservesAdmissionState(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	f.reset(t)
	h, d := f.h, f.d
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "preserve admission")
	if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status='queued' WHERE id=$1", run); err != nil {
		t.Fatal(err)
	}
	if err := workflow.NewEngine(d.Owner, f.clock.Now).ReconcileStalls(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r := readRun(t, h, run); r["status"] != "queued" {
		t.Fatal("watchdog changed admission state")
	}
}
