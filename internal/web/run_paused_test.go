package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// pausedRig is a run on host-1, with its orchestrator, that can say it is paused.
type pausedRig struct {
	t        *testing.T
	h        http.Handler
	d        dbtest.DB
	b        *rawHost
	key, run string
}

func newPausedRig(t *testing.T) pausedRig {
	t.Helper()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "Water the seedlings")
	startedOrchestrator(t, b, "orch-1")
	return pausedRig{t, h, d, b, keyOf(t, h, "host-1"), run}
}

func (g pausedRig) must(m map[string]any) string {
	g.t.Helper()
	code, msg := moveAny(g.t, g.h, g.key, g.run, m)
	if code != http.StatusOK {
		g.t.Fatalf("%v: %d %s", m, code, msg)
	}
	return msg
}

func (g pausedRig) exec(sql string, args ...any) {
	g.t.Helper()
	if _, err := g.d.Owner.Exec(g.t.Context(), sql, args...); err != nil {
		g.t.Fatalf("%s: %v", sql, err)
	}
}

func (g pausedRig) pause() *time.Time {
	g.t.Helper()
	g.must(map[string]any{"move": "status", "now": "Stopped to make room on the host", "paused": true, "waitingOn": "room on the host"})
	at := g.pausedAt()
	if at == nil {
		g.t.Fatal("status with paused did not say that the run is paused")
	}
	return at
}

func (g pausedRig) pausedAt() (at *time.Time) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT paused_at FROM workflow_runs WHERE id = $1`, g.run).Scan(&at); err != nil {
		g.t.Fatal(err)
	}
	return at
}

// A run says that it is paused with a flag of its own, not only in its words. Nothing else of the run
// changes: it keeps its status, step and place.
func TestARunSaysThatItIsPaused(t *testing.T) {
	t.Parallel()
	g := newPausedRig(t)
	if g.pausedAt() != nil {
		t.Fatal("a new run is paused")
	}
	before := readRun(t, g.h, g.run)
	first := g.pause()
	after := readRun(t, g.h, g.run)
	if before["status"] != workflow.Running || after["status"] != before["status"] || after["step"] != before["step"] {
		t.Errorf("pausing moved the run from %v at %v to %v at %v", before["status"], before["step"], after["status"], after["step"])
	}
	var eta *time.Time
	var event string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT activity_eta, (SELECT text FROM workflow_run_events WHERE run_id = r.id AND kind = 'status' ORDER BY id DESC LIMIT 1)
		FROM workflow_runs r WHERE id = $1`, g.run).Scan(&eta, &event); err != nil {
		t.Fatal(err)
	}
	if eta != nil || !strings.Contains(event, "paused") {
		t.Errorf("paused, it is due at %v and its event says %q", eta, event)
	}
	// Said again, it is paused since the first time.
	g.must(map[string]any{"move": "status", "now": "Still stopped to make room", "paused": true, "waitingOn": "room on the host"})
	if again := g.pausedAt(); again == nil || !again.Equal(*first) {
		t.Errorf("paused since %v, want %v", again, first)
	}
	page := call(t, g.h, http.MethodGet, "/workflow-runs/"+g.run, "", nil).Body.String()
	if !strings.Contains(page, `>paused</span>`) || strings.Contains(page, `>running</span>`) {
		t.Error("the run's page does not say that it is paused")
	}
	if list := call(t, g.h, http.MethodGet, "/workflows", "", nil).Body.String(); !strings.Contains(list, `>paused</span>`) {
		t.Error("the list of runs does not say that it is paused")
	}
}

// Nobody has to clear the flag: whatever makes the run go on does.
func TestThePausedFlagEndsWhenTheRunGoesOn(t *testing.T) {
	t.Parallel()
	g := newPausedRig(t)
	ok := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code/100 != 2 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	for _, tc := range []struct {
		name string
		do   func()
	}{
		{"it reports what it does", func() { g.must(map[string]any{"move": "status", "now": "Running the checks"}) }},
		{"it claims its work", func() { g.must(map[string]any{"move": "claim", "deliverable": "app-page"}) }},
		{"it goes to its next step", func() { g.must(map[string]any{"move": "next", "summary": "built"}) }},
		{"it is sent back", func() {
			g.must(map[string]any{"move": "back", "step": workflow.Starting.Steps[0].ID, "why": "a test is missing"})
		}},
		{"someone tells it to go on", func() {
			ok(call(t, g.h, http.MethodPost, "/api/workflow-runs/"+g.run+"/input", `{"text":"There is room: go on."}`, sameOriginFetch))
		}},
		{"its status changes, whatever changed it", func() {
			g.exec(`UPDATE workflow_runs SET status = 'waiting_quota' WHERE id = $1`, g.run)
			g.exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, g.run)
		}},
		{"it asks", func() { g.must(map[string]any{"move": "ask", "note": "Which colour?"}) }},
	} {
		g.pause()
		tc.do()
		if at := g.pausedAt(); at != nil {
			t.Errorf("%s: still paused", tc.name)
		}
	}
}

// What does not make it go on leaves the flag: its label, and the notice that another run landed,
// which every run of the repository gets.
func TestAPausedRunStaysPausedThroughANotice(t *testing.T) {
	t.Parallel()
	g := newPausedRig(t)
	other := startRun(t, g.h, createWorkflow(t, g.h, func() workflow.Definition {
		def := workflow.Starting
		def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
		return def
	}()), "Paint the fence")
	startedOrchestrator(t, g.b, "orch-2")
	lands := func() {
		t.Helper()
		if code, msg := moveAny(t, g.h, g.key, other, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}}); code != http.StatusOK || !strings.Contains(msg, "Told 1 other live run") {
			t.Fatalf("landed: %d %s", code, msg)
		}
	}
	g.pause()
	g.must(map[string]any{"move": "summarize", "summary": "Water the seedlings by hand"})
	lands()
	if g.pausedAt() == nil {
		t.Error("a label or another run's land ended the pause")
	}
	const sends = "SELECT count(*) FROM commands WHERE kind='send_message' AND args->>'agentId'='orch-1'"
	if n := countRows(t, g.d, sends); n != 0 {
		t.Errorf("the pause flag survived but Paseo got %d wakeups", n)
	}
	// Paused for that very run, it goes on when it lands.
	g.must(map[string]any{"move": "status", "now": "Stopped until the fence is painted", "paused": true, "waitingOn": other})
	lands()
	if g.pausedAt() != nil {
		t.Error("the run it was paused for landed, and it is still paused")
	}
	if n := countRows(t, g.d, sends); n != 1 {
		t.Errorf("got %d wakeups, want just the land it waited for", n)
	}
}

// Only a run at work can be paused: one that waits for an answer or in the queue has its own state.
func TestOnlyARunningRunIsPaused(t *testing.T) {
	t.Parallel()
	g := newPausedRig(t)
	if code, msg := moveAny(t, g.h, g.key, g.run, map[string]any{"move": "claim", "deliverable": "x", "paused": true}); code != http.StatusBadRequest || !strings.Contains(msg, "status") {
		t.Errorf("paused with another move: %d %s", code, msg)
	}
	g.must(map[string]any{"move": "ask", "note": "Which colour?"})
	if code, msg := moveAny(t, g.h, g.key, g.run, map[string]any{"move": "status", "now": "Stopped", "paused": true}); code != http.StatusConflict || !strings.Contains(msg, "waiting") {
		t.Errorf("paused while it waits: %d %s", code, msg)
	}
	if g.pausedAt() != nil {
		t.Error("a waiting run is paused")
	}
}

// Paseo can unload an idle orchestrator during a long pause. Only an error needs a nudge here.
func TestIdlePauseSurvivesWatchdog(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, f.h, createWorkflow(t, f.h, def), "Water the seedlings")
	succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
	g := pausedRig{t, f.h, f.d, b, keyOf(t, f.h, "host-1"), run}
	g.pause()
	rep := wfReport()
	rep.Paseo.Agents = []hostclient.Agent{{ID: "orch-1", WorkspaceID: "w-1", Status: "idle", RequiresAttention: true, AttentionReason: "finished"}}
	engine := workflow.NewEngine(f.d.Owner, f.clock.Now)
	check := func() {
		if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		if err := engine.ReconcileStalls(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(15 * time.Minute)
	}
	check()
	check()
	if n := countRows(t, f.d, "SELECT count(*) FROM workflow_run_continuations"); n != 0 || g.pausedAt() == nil {
		t.Fatalf("idle pause interrupted, %d continuations", n)
	}
	rep.Paseo.Agents[0].Status = "closed"
	check()
	check()
	if n := countRows(t, f.d, "SELECT count(*) FROM workflow_run_continuations"); n != 0 || g.pausedAt() == nil || runField(t, f.h, run, "idle_since") != nil {
		t.Fatalf("closed pause interrupted, %d continuations", n)
	}
	rep.Paseo.Agents[0].Status = "error"
	check()
	check()
	if n := countRows(t, f.d, `SELECT count(*) FROM workflow_run_continuations WHERE run_id = $1`, run); n != 1 {
		t.Fatalf("%d continuations, want 1", n)
	}
	if g.pausedAt() != nil {
		t.Error("told to go on, it is still paused")
	}
}

func TestPausedClosedOrchestratorRetriesFailedWake(t *testing.T) {
	t.Parallel()
	p := newParkedWake(t, newStallFixture(t), false)
	failCommand(t, p.b, p.wake, "not connected to the Paseo daemon")
	p.exec(t, "UPDATE workflow_runs SET paused_at=$2 WHERE id=$1", p.run, p.f.clock.Now())
	p.rep.Paseo.Agents = []hostclient.Agent{{ID: "orch-1", WorkspaceID: "w-run", Status: "closed"}}
	p.tick(t, 0)
	p.tick(t, 2*time.Minute)
	p.wantRetry(t, parkedReply)
	if n := p.continuations(t); n != 1 {
		t.Fatalf("got %d continuations, want one retry", n)
	}
}
