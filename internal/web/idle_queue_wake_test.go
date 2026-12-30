package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The last report goes stale after another run takes the place.
func TestIdleQueueStaleWake(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"input", "chat"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := newBurstHost(t)
			wf := fixedWorkflow(t, f.h)
			run := f.going(wf, "idle")
			f.pauseRun(run)
			f.showAgents(map[string]string{"idle": "idle"})
			f.report(64*gib, 4*gib, nil)
			f.capRuns(1)
			f.going(wf, "taker")
			f.clock.Add(70 * time.Second)
			// Keep the stream live but the agent report stale. Only the cap should block the wake.
			f.report(64*gib, 4*gib, nil)
			if how == "input" {
				if _, err := workflow.NewEngine(f.d.Owner, f.clock.Now).AddInput(t.Context(), f.h.acct.ID, run, "note"); err != nil {
					t.Fatal(err)
				}
			} else if code, _, msg := enqueue(t, f.h, "host-1", "op", `{"kind":"send_message","args":{"agentId":"idle","text":"note"}}`); code != http.StatusAccepted {
				t.Fatal(msg)
			}
			if f.status(run) != workflow.Queued || !strings.Contains(f.reason(run), "concurrency") {
				t.Fatalf("wanted a wake queued by the cap, got %s %q", f.status(run), f.reason(run))
			}
		})
	}
}

// An idle report between enqueue and delivery cannot show the new turn.
func TestIdleQueueDeliveredAfterReport(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"land notice", "input to a live wait"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := newBurstHost(t)
			wf := fixedWorkflow(t, f.h)
			run, other := f.going(wf, "idle"), f.going(wf, "other")
			f.showAgents(map[string]string{"idle": "idle", "other": "running"})
			f.report(64*gib, 4*gib, nil)
			f.capRuns(2)
			f.clock.Add(time.Second)
			if how == "land notice" {
				f.pauseRun(run)
				setRun(t, f.d, run, "activity_waiting_on=$2", other)
				if code, msg := moveAny(t, f.h, keyOf(t, f.h, "host-1"), other, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}}); code != http.StatusOK {
					t.Fatal(msg)
				}
			} else {
				setRun(t, f.d, run, "activity_waiting_on=$2", other)
				if _, err := workflow.NewEngine(f.d.Owner, f.clock.Now).AddInput(t.Context(), f.h.acct.ID, run, "note"); err != nil {
					t.Fatal(err)
				}
			}
			f.clock.Add(time.Second)
			f.showAgents(map[string]string{"idle": "idle", "other": "running"}) // before the host ran the command
			f.clock.Add(time.Second)
			f.message("idle") // delivered: its turn has begun, and no report shows it yet
			if how == "land notice" {
				f.pauseRun(run)
			}
			next := startRun(t, f.h, wf, "next")
			if f.status(next) != workflow.Queued {
				t.Fatal("the woken run's place was given away")
			}
		})
	}
}

func TestIdleQueueHeldChatLifetime(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	run := f.going(wf, "orch")
	f.going(wf, "other")
	f.showAgents(map[string]string{"orch": "idle", "other": "running"})
	f.pauseRun(run)
	f.capRuns(1)
	code, cmd, msg := enqueue(t, f.h, "host-1", "op", `{"kind":"send_message","args":{"agentId":"orch","text":"hello","behavior":"steer"}}`)
	if code != http.StatusAccepted {
		t.Fatal(msg)
	}
	f.clock.Add(11 * time.Minute)
	if err := fleet.New(f.d.Owner).ExpireCommands(t.Context(), []string{cmd.ID}, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if countRows(t, f.d, "SELECT count(*) FROM commands WHERE id=$1 AND status='queued'", cmd.ID) != 1 {
		t.Fatal("held chat expired")
	}
	f.showAgents(map[string]string{"orch": "idle", "other": "running"})
	f.capRuns(2)
	if err := workflow.NewEngine(f.d.Owner, f.clock.Now).StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, f.d, "SELECT count(*) FROM commands WHERE id=$1 AND expires_at=$2", cmd.ID, f.clock.Now().Add(10*time.Minute)); n != 1 {
		t.Fatalf("run is %s, %d messages with their full delivery time", f.status(run), n)
	}
	if got := f.message("orch"); got != "hello" {
		t.Fatal(got)
	}
}

func TestIdleQueueStoppedOrchestrator(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"live wait", "stalled", "error"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := newBurstHost(t)
			wf := fixedWorkflow(t, f.h)
			run, other := f.going(wf, "gone"), f.going(wf, "other")
			state := "closed"
			if how == "error" {
				state = "error"
			}
			f.showAgents(map[string]string{"gone": state, "other": "running"})
			f.report(64*gib, 4*gib, nil)
			if how == "live wait" {
				setRun(t, f.d, run, "activity_waiting_on=$2", other)
			} else {
				setRun(t, f.d, run, "status='stalled'")
			}
			f.capRuns(2)
			next := startRun(t, f.h, wf, "next")
			if f.status(next) == workflow.Queued {
				t.Fatalf("stopped orchestrator kept a place: %s", f.reason(next))
			}
			e := workflow.NewEngine(f.d.Owner, f.clock.Now)
			if how == "live wait" {
				if _, err := e.AddInput(t.Context(), f.h.acct.ID, run, "resume"); err != nil {
					t.Fatal(err)
				}
			} else if err := e.Resume(t.Context(), f.h.acct.ID, run); err != nil {
				t.Fatal(err)
			}
			if f.status(run) != workflow.Queued {
				t.Fatal("stopped orchestrator woke without room")
			}
			for range 3 {
				if err := e.ReconcileStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message'") != 0 {
				t.Fatal("watchdog sent a queued wake")
			}
			f.capRuns(3)
			if err := e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if f.status(run) != workflow.Running || countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message'") != 1 {
				t.Fatal("stopped orchestrator was not woken once")
			}
		})
	}
}

func TestIdleQueueWorkerChat(t *testing.T) {
	t.Parallel()
	testIdleQueueWorker(t, false)
}

func TestIdleQueueWorkerDecision(t *testing.T) {
	t.Parallel()
	testIdleQueueWorker(t, true)
}

func testIdleQueueWorker(t *testing.T, decision bool) {
	t.Helper()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	run := f.going(wf, "orch")
	f.pauseRun(run)
	rep := wfReport()
	rep.Paseo.Agents = []hostclient.Agent{{ID: "orch", WorkspaceID: "w-orch", Status: "idle"}, {ID: "child", ParentID: "orch", WorkspaceID: "w-orch", Status: "idle"}}
	if ack := f.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	f.report(64*gib, 4*gib, nil)
	f.capRuns(1)
	f.going(wf, "taker")
	e := workflow.NewEngine(f.d.Owner, f.clock.Now)
	if decision {
		prop := needsProposal(t, f.h, keyOf(t, f.h, "host-1"), wf, "Add a shelf", nil, map[string]string{workflow.AgentHeader: "child"})
		if rec := call(t, f.h, http.MethodPost, "/api/workflow-proposals/"+prop+"/reject", `{"reason":"worker-note"}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatal(rec.Body.String())
		}
		if err := e.TellAskers(t.Context()); err != nil {
			t.Fatal(err)
		}
	} else if code, _, msg := enqueue(t, f.h, "host-1", "op", `{"kind":"send_message","args":{"agentId":"child","text":"worker-note"}}`); code != http.StatusAccepted {
		t.Fatal(msg)
	}
	if f.status(run) != workflow.Queued || countRows(t, f.d, "SELECT count(*) FROM workflow_run_held_commands") != 1 {
		t.Fatal("worker message skipped admission")
	}
	f.capRuns(2)
	if err := e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if text := f.message("child"); strings.Count(text, "worker-note") != 1 {
		t.Fatal(text)
	}
	if countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message'") != 1 {
		t.Fatal("repeated worker message")
	}
}

func TestIdleQueueInterruptedReport(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"stale", "disconnected", "missing agent", "missing report"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := newBurstHost(t)
			wf := fixedWorkflow(t, f.h)
			agents := map[string]string{}
			var ids []string
			for i := range 4 {
				name := fmt.Sprintf("agent-%d", i)
				id := f.going(wf, name)
				f.pauseRun(id)
				ids = append(ids, id)
				agents[name] = "idle"
			}
			f.showAgents(agents)
			f.capRuns(1)
			taker := f.going(wf, "taker")
			switch how {
			case "disconnected":
				ownerExec(t, f.d, "UPDATE hosts SET connected=false")
			case "stale":
				// No pong from the original stream can refresh this silent one.
				ownerExec(t, f.d, "UPDATE hosts SET stream_id=gen_random_uuid()")
				f.clock.Add(70 * time.Second)
			case "missing agent":
				f.showAgents(nil)
			case "missing report":
				ownerExec(t, f.d, "UPDATE hosts SET report_received_at=NULL")
			}
			ctx := t.Context()
			results := make(chan error, len(ids))
			start := make(chan struct{})
			for _, id := range ids {
				go func() {
					<-start
					_, err := workflow.NewEngine(f.d.Owner, f.clock.Now).AddInput(ctx, f.h.acct.ID, id, "note-"+id)
					results <- err
				}()
			}
			close(start)
			for range ids {
				if err := <-results; err != nil {
					t.Error(err)
				}
			}
			if n := countRows(t, f.d, "SELECT count(*) FROM workflow_runs WHERE status='queued'"); n != len(ids) {
				t.Fatalf("%d queued while full", n)
			}
			e := workflow.NewEngine(f.d.Owner, f.clock.Now)
			setRun(t, f.d, taker, "status='succeeded',finished_at=now()")
			for range 3 {
				if how == "disconnected" || how == "stale" {
					f.clock.Add(5 * time.Minute)
				}
				if err := e.ReconcileStalls(ctx); err != nil {
					t.Fatal(err)
				}
				if err := e.StartQueued(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if how == "disconnected" || how == "stale" {
				if n := countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message'"); n != 0 {
					t.Fatal("sent while offline")
				}
				f.clock.Add(time.Minute)
				if how == "stale" {
					f.b = openStream(t, f.h, "host-1")
				}
				f.showAgents(agents)
			}
			for range ids {
				if err := e.StartQueued(ctx); err != nil {
					t.Fatal(err)
				}
				if n := countRows(t, f.d, "SELECT count(*) FROM workflow_runs WHERE status='running'"); n != 1 {
					t.Fatalf("%d active", n)
				}
				var agent, id string
				if err := f.d.Owner.QueryRow(ctx, "SELECT orchestrator_id,id::text FROM workflow_runs WHERE status='running'").Scan(&agent, &id); err != nil {
					t.Fatal(err)
				}
				if text := f.message(agent); strings.Count(text, "note-"+id) != 1 {
					t.Fatal("wrong delivery")
				}
				ownerExec(t, f.d, "UPDATE workflow_runs SET status='succeeded',finished_at=now() WHERE status='running'")
			}
			for _, id := range ids {
				if countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message' AND args->>'text' LIKE $1", "%note-"+id+"%") != 1 {
					t.Error("lost or repeated message")
				}
			}
		})
	}
}

func TestIdleQueueUndeliverableChat(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"canceled", "ended", "moved", "failed message"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := newBurstHost(t)
			wf := fixedWorkflow(t, f.h)
			run := f.going(wf, "orch")
			f.going(wf, "other")
			f.showAgents(map[string]string{"orch": "idle", "other": "running"})
			f.pauseRun(run)
			f.capRuns(1)
			code, cmd, msg := enqueue(t, f.h, "host-1", "op", `{"kind":"send_message","args":{"agentId":"orch","text":"hello"}}`)
			if code != http.StatusAccepted {
				t.Fatal(msg)
			}
			e := workflow.NewEngine(f.d.Owner, f.clock.Now)
			switch how {
			case "canceled":
				if err := e.Cancel(t.Context(), f.h.acct.ID, run); err != nil {
					t.Fatal(err)
				}
			case "ended":
				setRun(t, f.d, run, "status='failed',finished_at=now(),resume_queued_at=NULL")
			case "moved":
				setRun(t, f.d, run, "host='other-host',resume_queued_at=NULL,orchestrator_id=''")
			case "failed message":
				ownerExec(t, f.d, "UPDATE commands SET status='failed',error='failed message',finished_at=now() WHERE id=$1", cmd.ID)
				f.capRuns(2)
				if err := e.StartQueued(t.Context()); err != nil {
					t.Fatal(err)
				}
				if f.status(run) != workflow.Stalled || countRows(t, f.d, "SELECT count(*) FROM workflow_runs WHERE id=$1 AND dequeued_at IS NOT NULL", run) != 0 {
					t.Fatal("empty wake took a place")
				}
				if next := startRun(t, f.h, wf, "next"); f.status(next) == workflow.Queued {
					t.Fatal("empty wake left a reservation")
				}
			}
			got, err := fleet.New(f.d.Owner).Command(t.Context(), cmd.ID)
			if err != nil || got.Status != "failed" || !strings.Contains(got.Error, how) {
				t.Fatalf("status %q error %q (%v)", got.Status, got.Error, err)
			}
			if countRows(t, f.d, "SELECT count(*) FROM workflow_run_held_commands") != 0 {
				t.Fatal("chat still held")
			}
		})
	}
}
