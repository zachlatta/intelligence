package grimm

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestQueueReasonCategory(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		reason string
		want   string
	}{
		{"empty", "", ""},
		{"memory_peak", "host-1 is near capacity: memory 47% used now, over 100% should its peak meet the largest to come of the runs going (queues at 95%); needs ~4.0 GiB for /w/app; 3.2 GiB free (2.1 GiB held for active runs' starts and peaks)", "memory"},
		{"memory_steady", "host-1 is near capacity: memory 82% used now, about 88% with this one (queues at 80%); needs ~2.0 GiB for this run; 3.0 GiB free", "memory"},
		{"memory_generic", "Waiting for memory headroom on host-1", "memory"},
		{"cpu", "host-1 is near capacity: CPU 88% now, about 96% with this one (queues at 85%)", "cpu"},
		{"load", "host-1 is near capacity: load 1.60 per CPU now, about 1.85 with this one (queues at 1.50)", "load"},
		{"memory_and_load", "host-1 is near capacity: memory 78% used now, about 86% with this one (queues at 80%); load 1.55 per CPU now, about 1.80 with this one (queues at 1.50)", "load+memory"},
		{"queue_ahead", "2 runs queued on host-1 ahead of it; the queue holds for \"Task A\", which needs the room runs started after it are using", "queue_ahead"},
		{"queue_ahead_simple", "1 run queued on host-1 ahead of it", "queue_ahead"},
		{"host_away", "laptop comes and goes and is away (last seen 2026-11-29T03:00:00Z): waiting for it to come back", "host_away"},
		{"host_returning", "laptop comes and goes and has just come back: waiting until it has been up a minute and measured itself", "host_returning"},
		{"measurement_stale", "host-1 has no room yet: waiting for a fresh measurement from host-1 (its newest is from 2026-11-29T03:00:00Z)", "measurement"},
		{"measurement_report", "host-1 has no room yet: waiting for host-1 to report again (last measured 2026-11-29T03:00:00Z)", "measurement"},
		{"other", "custom hold reason", "other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := queueReasonCategory(tc.reason); got != tc.want {
				t.Fatalf("queueReasonCategory(%q) = %q, want %q", tc.reason, got, tc.want)
			}
		})
	}
}

func TestWorkflowQueueWakeupFilteringAndFolding(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "work", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Work"},
		{ID: "verify", Kind: workflow.KindGate, Title: "Verify", Instructions: "Verify"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Sign off", RequireHumanSignoff: true},
	}
	if _, err := wf.CreateWorkflow(ctx, r.acct, "Factory", "Factory pipeline", def); err != nil {
		t.Fatal(err)
	}
	sid := r.ready()
	r.setAgent("mgr", "idle")

	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory", Text: "Build feature A",
	}); err != nil {
		t.Fatal(err)
	}
	var propID string
	_ = r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, sid).Scan(&propID)
	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatal(err)
	}
	var runID string
	_ = r.d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, propID).Scan(&runID)

	// Clear workflow launch commands from Decide so we only observe manager wakeups.
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'create_workspace'`)

	// Run starts queued for memory -> wakes manager once (approved & started).
	r.exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = 'host-1 is near capacity: memory 78% used now, about 85% with this one (queues at 80%)' WHERE id = $1`, runID)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	up := r.take("send_message")
	if text, _ := up.Args["text"].(string); !strings.Contains(text, "approved and started") || !strings.Contains(text, "memory 78%") {
		t.Fatalf("initial started+queued wakeup = %q", text)
	}
	// Clear delivered send_message command so manager is idle again.
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// Repeated queue re-checks with different memory percentages must NOT wake the manager.
	for _, reason := range []string{
		"host-1 is near capacity: memory 47% used now, over 100% should its peak meet the largest to come of the runs going (queues at 95%)",
		"host-1 is near capacity: memory 50% used now, over 100% should its peak meet the largest to come of the runs going (queues at 95%)",
		"host-1 is near capacity: memory 61% used now, over 100% should its peak meet the largest to come of the runs going (queues at 95%)",
	} {
		r.later(30 * time.Second)
		r.exec(`UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1`, runID, reason)
		r.reconcile(sid)
		r.later(5 * time.Second)
		r.reconcile(sid)
		if cmds := r.commands(); len(cmds) != 0 {
			t.Fatalf("repeated memory queue re-check woke manager: %+v", cmds)
		}
	}
	// pending_updates in grimm_session_status must be 0 (folded rows don't count as pending wakeups).
	if got := r.one(`SELECT pending_updates FROM grimm_session_status WHERE id = $1`, sid); got != int32(0) {
		t.Fatalf("pending_updates = %v, want 0", got)
	}
	// Exactly one pending folded row should exist for this run.
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL AND NOT wakes_manager`, sid); got != int64(1) {
		t.Fatalf("pending folded rows = %v, want 1", got)
	}
	// Activity feed (grimm_events) must still record the queue checks.
	if got := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'workflow_queued'`, sid); got != int64(3) {
		t.Fatalf("grimm_events workflow_queued = %v, want 3", got)
	}

	// Queue reason changes category (memory -> queue_ahead) -> MUST wake manager once.
	r.later(1 * time.Minute)
	r.exec(`UPDATE workflow_runs SET queue_reason = '2 runs queued on host-1 ahead of it' WHERE id = $1`, runID)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	up = r.take("send_message")
	if text, _ := up.Args["text"].(string); !strings.Contains(text, "2 runs queued on host-1 ahead of it") {
		t.Fatalf("category change wakeup = %q", text)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// Another queue_ahead re-check (3 runs ahead) -> same category, must NOT wake.
	r.later(1 * time.Minute)
	r.exec(`UPDATE workflow_runs SET queue_reason = '3 runs queued on host-1 ahead of it' WHERE id = $1`, runID)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("repeated queue_ahead re-check woke manager: %+v", cmds)
	}

	// Advance clock by 2 hours (QueueRenotifyAfter) with NO change in queue_reason -> MUST re-notify!
	r.later(QueueRenotifyAfter)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	up = r.take("send_message")
	if text, _ := up.Args["text"].(string); !strings.Contains(text, "still **queued**") {
		t.Fatalf("long-wait re-notification = %q", text)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// Dequeue -> MUST wake manager once, and not include stale "still queued" folded line.
	r.later(1 * time.Minute)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, queue_reason = '' WHERE id = $1`, runID)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	up = r.take("send_message")
	text, _ := up.Args["text"].(string)
	if !strings.Contains(text, "dequeued") {
		t.Fatalf("dequeue wakeup = %q", text)
	}
	if strings.Contains(text, "still queued") {
		t.Fatalf("dequeue wakeup leaked stale folded queue line: %q", text)
	}
}

func TestWorkflowRoutineTransitionsFoldedAndSignoffWakes(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "work", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Work"},
		{ID: "verify", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Verify"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Sign off", RequireHumanSignoff: true},
	}
	if _, err := wf.CreateWorkflow(ctx, r.acct, "Factory", "Factory pipeline", def); err != nil {
		t.Fatal(err)
	}
	sid := r.ready()
	r.setAgent("mgr", "idle")

	// Request and approve two runs: runA (goes through routine transitions) and runB (stays queued, folded).
	for _, task := range []string{"Task A", "Task B"} {
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
			Verb: "workflow", Args: []string{"request"}, Workflow: "Factory", Text: task,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := r.d.Owner.Query(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 ORDER BY created_at`, sid)
	if err != nil {
		t.Fatal(err)
	}
	var propIDs []string
	for rows.Next() {
		var p string
		_ = rows.Scan(&p)
		propIDs = append(propIDs, p)
	}
	rows.Close()
	var runIDs []string
	for _, p := range propIDs {
		if err := wf.Decide(ctx, r.acct, p, "approve"); err != nil {
			t.Fatal(err)
		}
		var rid string
		_ = r.d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, p).Scan(&rid)
		runIDs = append(runIDs, rid)
	}
	runA, runB := runIDs[0], runIDs[1]

	// Clear workflow launch commands from Decide so we only observe manager wakeups.
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'create_workspace'`)

	// Initial start: runA is starting, runB is queued for memory.
	r.exec(`UPDATE workflow_runs SET status = 'starting', step = 0 WHERE id = $1`, runA)
	r.exec(`UPDATE workflow_runs SET status = 'queued', step = 0, queue_reason = 'host-1 is near capacity: memory 80% used now' WHERE id = $1`, runB)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	_ = r.take("send_message")
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// 1. runA transitions starting -> running -> MUST NOT wake manager.
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0 WHERE id = $1`, runA)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("running transition woke manager: %+v", cmds)
	}

	// 2. runA advances to routine step 2/3 (Meets the request) -> MUST NOT wake manager.
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, runA)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("routine step advance woke manager: %+v", cmds)
	}
	// Activity feed must still show the routine step advance.
	if got := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'workflow_step'`, sid); got != int64(1) {
		t.Fatalf("grimm_events workflow_step = %v, want 1", got)
	}

	// 3. runB gets a repeated memory queue re-check -> MUST NOT wake manager, records folded summary.
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET queue_reason = 'host-1 is near capacity: memory 52% used now' WHERE id = $1`, runB)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("repeated queue re-check woke manager: %+v", cmds)
	}

	// 4. runA reaches step 3/3 (signoff) -> MUST wake manager AND fold runB's queued status into the wakeup!
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 2 WHERE id = $1`, runA)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	up := r.take("send_message")
	text, _ := up.Args["text"].(string)
	if !strings.Contains(text, "Human sign-off") {
		t.Fatalf("signoff step wakeup missing step title: %q", text)
	}
	if !strings.Contains(text, shortID(runB)) || !strings.Contains(text, "still queued for memory") {
		t.Fatalf("signoff wakeup did not fold runB's queued summary: %q", text)
	}
}
