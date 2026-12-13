package web

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A run refused an ask about a claim holder waits on it with status --waiting-on and stays
// running. At its land step, where the deploy claim matters, the land notice still reaches it when
// the holder lands, and its wait on the holder ends with the notice.
func TestALandTellsALandStepRunWaitingOnTheClaimHolder(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := createWorkflow(t, h, def)
	land := def.Index(workflow.LandStepID)
	var runs []string
	for _, name := range []string{"holder", "waiter"} {
		run := startRun(t, h, wf, "Change: "+name)
		startedOrchestrator(t, b, "orch-"+name)
		runs = append(runs, run)
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step = $2 WHERE id = $1`, run, land); err != nil {
			t.Fatal(err)
		}
	}
	holder, waiter := runs[0], runs[1]
	if code, msg := moveAny(t, h, key, holder, map[string]any{"move": "claim", "deliverable": "x-deploy"}); code != http.StatusOK {
		t.Fatalf("claim: %d %s", code, msg)
	}
	if code, msg := moveAny(t, h, key, holder, map[string]any{"move": "ask", "note": "Deploy now?"}); code != http.StatusOK {
		t.Fatalf("holder's ask: %d %s", code, msg)
	}
	if code, msg := moveAny(t, h, key, waiter, map[string]any{"move": "ask", "note": "x-deploy is held by " + holder + ". Wait?"}); code != http.StatusBadRequest {
		t.Fatalf("waiter's ask: %d %s, want 400", code, msg)
	}
	if code, msg := moveAny(t, h, key, waiter, map[string]any{"move": "status", "now": "Waiting on the deploy claim", "waitingOn": holder}); code != http.StatusOK {
		t.Fatalf("status: %d %s", code, msg)
	}
	if r := call(t, h, http.MethodPost, "/api/workflow-runs/"+holder+"/reply", `{"text":"Yes, deploy."}`, sameOriginFetch); r.Code != http.StatusNoContent {
		t.Fatalf("reply: %d %s", r.Code, r.Body)
	}

	code, msg := moveAny(t, h, key, holder, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}})
	if code != http.StatusOK || !strings.Contains(msg, "Told 1 other live run") {
		t.Fatalf("landed: %d %s", code, msg)
	}
	var told int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'agentId' = 'orch-waiter'
		AND args->>'text' LIKE '%Another run landed on this repository''s main%'`).Scan(&told); err != nil || told != 1 {
		t.Fatalf("the waiting run's orchestrator heard the land notice %d times (%v), want 1", told, err)
	}
	var waitingOn string
	if err := d.Owner.QueryRow(t.Context(), `SELECT activity_waiting_on FROM workflow_runs WHERE id = $1`, waiter).Scan(&waitingOn); err != nil || waitingOn != "" {
		t.Fatalf("after the notice the waiting run still waits on %q (%v)", waitingOn, err)
	}
}

// The stall watchdog leaves a running run alone while it waits (status --waiting-on) on another
// live run of its account, and wakes it as usual once that run is over.
func TestWatchdogLeavesARunWaitingOnALiveClaimHolder(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	d, clock, h := f.d, f.clock, f.h
	key := keyOf(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := createWorkflow(t, h, def)
	holder := startRun(t, h, wf, "hold the deploy claim")
	succeed(t, b, b.command(), `{"workspaceId":"w-h","agentId":"orch-h"}`)
	waiter := startRun(t, h, wf, "wait on the claim holder")
	succeed(t, b, b.command(), `{"workspaceId":"w-w","agentId":"orch-w"}`)
	if code, msg := move(t, h, key, holder, map[string]string{"move": "claim", "deliverable": "x-deploy"}); code != http.StatusOK {
		t.Fatalf("claim: %d %s", code, msg)
	}
	if code, msg := move(t, h, key, holder, map[string]string{"move": "ask", "note": "Deploy now?"}); code != http.StatusOK {
		t.Fatalf("holder's ask: %d %s", code, msg)
	}
	if code, msg := move(t, h, key, waiter, map[string]string{"move": "status", "now": "Waiting on the deploy claim", "waitingOn": holder}); code != http.StatusOK {
		t.Fatalf("status: %d %s", code, msg)
	}
	engine := workflow.NewEngine(d.Owner, clock.Now)
	rep := wfReport()
	rep.Paseo.Agents = []hostclient.Agent{
		{ID: "orch-h", WorkspaceID: "w-h", Status: "idle", RequiresAttention: true, AttentionReason: "finished"},
		{ID: "orch-w", WorkspaceID: "w-w", Status: "idle", RequiresAttention: true, AttentionReason: "finished"},
	}
	continuations := func() int {
		t.Helper()
		var n int
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_continuations WHERE run_id = $1`, waiter).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for range 4 {
		if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		if err := engine.ReconcileStalls(t.Context()); err != nil {
			t.Fatal(err)
		}
		clock.Add(13 * time.Minute)
	}
	if n := continuations(); n != 0 {
		t.Fatalf("the watchdog woke a run waiting on a live claim holder %d times", n)
	}
	if r := readRun(t, h, waiter); r["status"] != workflow.Running {
		t.Fatalf("a run waiting on a live claim holder is %v, want running", r["status"])
	}

	// Once the holder is over, the waiting run is watched again.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'canceled' WHERE id = $1`, holder); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		if err := engine.ReconcileStalls(t.Context()); err != nil {
			t.Fatal(err)
		}
		clock.Add(3 * time.Minute)
	}
	if n := continuations(); n == 0 {
		t.Fatal("the watchdog never woke a run whose claim holder is over")
	}
}
