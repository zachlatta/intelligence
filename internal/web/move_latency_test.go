package web

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// deferredWork holds the follow-up work a server hands to its background runner, so a test can
// answer a request first and run that work after.
type deferredWork struct {
	mu   sync.Mutex
	jobs []func(context.Context)
}

func (d *deferredWork) add(job func(context.Context)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.jobs = append(d.jobs, job)
}

func (d *deferredWork) run(ctx context.Context) int {
	d.mu.Lock()
	jobs := d.jobs
	d.jobs = nil
	d.mu.Unlock()
	for _, j := range jobs {
		j(ctx)
	}
	return len(jobs)
}

// A move answers once its own transaction commits. What follows it (a queue pass, dependency
// releases, which may read a Git outline from a host and wait for the answer, failure alerts
// through PDW and phone pushes) runs after the response, off the request: in production,
// moves took 0.98 s at the median and 5.5 s at p95 on 2026-12-01, mostly in that work.
func TestAMoveAnswersBeforeItsFollowUpWorkRuns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	rec := &noticeRecorder{}
	ts := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.HostAlerts = rec
		c.PDWAccount = "someone"
	})
	var h http.Handler = ts
	_ = sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerTask
	def.Project.Mode = workflow.ProjectFixed
	def.Project.Directory = "/w/app"
	def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do work", Instructions: "Work."}}
	wfID := createWorkflow(t, h, def)

	propose := func(input string, dependsOn ...string) string {
		t.Helper()
		body := map[string]any{"operation": "run", "workflowId": wfID, "input": input, "summary": input}
		if len(dependsOn) > 0 {
			body["dependsOn"], body["dependencyCondition"] = dependsOn, "on_success"
		}
		b, _ := json.Marshal(body)
		w := call(t, anon(h), "POST", "/api/workflow-proposals", string(b), map[string]string{"Authorization": "Bearer " + key})
		if w.Code != http.StatusCreated {
			t.Fatalf("propose %q: %d %s", input, w.Code, w.Body.String())
		}
		var p struct{ ID string }
		_ = json.Unmarshal(w.Body.Bytes(), &p)
		if w := call(t, h, "POST", "/api/workflow-proposals/"+p.ID+"/approve", "{}", nil); w.Code != http.StatusOK {
			t.Fatalf("approve %q: %d %s", input, w.Code, w.Body.String())
		}
		var run string
		_ = d.Owner.QueryRow(t.Context(), "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", p.ID).Scan(&run)
		return run
	}
	var propA string
	runA := propose("Set up repo")
	_ = d.Owner.QueryRow(t.Context(), "SELECT id::text FROM workflow_proposals WHERE started_run_id=$1", runA).Scan(&propA)
	runB := propose("Run tests after setup", propA)

	var cmdID string
	_ = d.Owner.QueryRow(t.Context(), "SELECT pending_command::text FROM workflow_runs WHERE id=$1", runA).Scan(&cmdID)
	resBytes, _ := json.Marshal(hostclient.CommandResult{WorkspaceID: "ws-a", AgentID: "orch-a"})
	_, _ = d.Owner.Exec(t.Context(), "UPDATE commands SET status='succeeded', result=$2, finished_at=now() WHERE id=$1", cmdID, resBytes)
	if err := workflow.NewEngine(d.Owner, nil).CommandUpdated(t.Context(), cmdID); err != nil {
		t.Fatalf("CommandUpdated: %v", err)
	}

	// From here on the server runs follow-up work as production does: in the background.
	later := &deferredWork{}
	ts.srv.wf.Deferred = later.add
	ts.srv.queueKicks = make(chan struct{}, 1)

	status := func(run string) string {
		t.Helper()
		var s string
		if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_runs WHERE id=$1", run).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	failBody, _ := json.Marshal(workflow.Move{Move: "fail", Why: "setup failed"})
	w := call(t, anon(h), "POST", "/api/workflow-runs/"+runA+"/moves", string(failBody), map[string]string{"Authorization": "Bearer " + key})
	if w.Code != http.StatusOK {
		t.Fatalf("fail A: %d %s", w.Code, w.Body.String())
	}
	if got := status(runA); got != workflow.Failed {
		t.Fatalf("run A is %q after its move answered, want failed: the move's own change commits before the answer", got)
	}
	if got := status(runB); got != workflow.WaitingDependency {
		t.Fatalf("run B is %q when the move answered: the dependency pass ran on the request", got)
	}
	if len(ts.srv.queueKicks) != 1 {
		t.Fatalf("the move did not ask the queue for a pass")
	}
	// another kick while a pass is pending asks for no second one: the next pass sees both changes
	ts.srv.kickQueue(t.Context())
	if len(ts.srv.queueKicks) != 1 {
		t.Fatalf("queue kicks = %d, want them coalesced into 1", len(ts.srv.queueKicks))
	}

	if n := later.run(t.Context()); n != 1 {
		t.Fatalf("ran %d deferred jobs, want the one the successful move left", n)
	}
	if got := status(runB); got != workflow.DependencyBlocked {
		t.Fatalf("run B is %q after the follow-up work ran, want dependency_blocked", got)
	}
}

// The queue's background runner takes kicks one pass at a time and stops with the server.
func TestQueueKicksRunPassesInTheBackground(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ts := newServer(t, d, d.Owner, "v")
	passes := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	ts.srv.queueKicks = make(chan struct{}, 1)
	go func() {
		ts.srv.runQueueKicks(ctx, func(context.Context) { passes <- struct{}{} })
		close(done)
	}()
	ts.srv.kickQueue(t.Context())
	<-passes
	ts.srv.kickQueue(t.Context())
	<-passes
	cancel()
	<-done
}

// A host's frame is acked once it is stored: the queue pass it asks for runs in the background.
// Before, every command update and host minute ran a whole queue pass before its ack, and a host
// sends each frame only after the last one's ack, so command results queued behind it: in
// production a read_git_file reached its host in 4 ms and was marked started 9.9 s later
// (p50, 2026-12-01), while an approval waited on it.
func TestAHostFrameIsAckedWithoutWaitingForAQueuePass(t *testing.T) {
	t.Parallel()
	ts, _ := dbServer(t)
	srv := ts.(*testServer).srv
	sendReport(t, ts, wfReport())
	b := openStream(t, ts, "host-1")
	srv.queueKicks = make(chan struct{}, 1)
	hostMinuteWithSize(t, b, t0, 8, 10, 32<<30, 16<<30)
	if len(srv.queueKicks) != 1 {
		t.Fatalf("the host minute asked for %d queue passes, want 1 left for the background", len(srv.queueKicks))
	}
}

// Approving a proposal answers once the decision and its run's start have committed; failure
// alerts, dependency releases and pushes follow it in the background.
func TestAnApprovalAnswersBeforeItsFollowUpWorkRuns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ts := newServer(t, d, d.Owner, "v")
	var h http.Handler = ts
	_ = sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerTask
	def.Project.Mode = workflow.ProjectFixed
	def.Project.Directory = "/w/app"
	def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do work", Instructions: "Work."}}
	wfID := createWorkflow(t, h, def)
	b, _ := json.Marshal(map[string]any{"operation": "run", "workflowId": wfID, "input": "Set up repo", "summary": "Set up repo"})
	w := call(t, anon(h), "POST", "/api/workflow-proposals", string(b), map[string]string{"Authorization": "Bearer " + key})
	if w.Code != http.StatusCreated {
		t.Fatalf("propose: %d %s", w.Code, w.Body.String())
	}
	var p struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &p)

	later := &deferredWork{}
	ts.srv.wf.Deferred = later.add
	if w := call(t, h, "POST", "/api/workflow-proposals/"+p.ID+"/approve", "{}", nil); w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	var run string
	if err := d.Owner.QueryRow(t.Context(), "SELECT coalesce(started_run_id::text, '') FROM workflow_proposals WHERE id=$1", p.ID).Scan(&run); err != nil || run == "" {
		t.Fatalf("approved proposal started run %q (%v); the start commits with the decision", run, err)
	}
	if n := later.run(t.Context()); n != 1 {
		t.Fatalf("approval left %d deferred jobs, want 1", n)
	}
}
