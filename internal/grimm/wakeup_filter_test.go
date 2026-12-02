package grimm

import (
	"fmt"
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
		{"concurrency", "host-1 is near capacity: concurrency 4 of 4 active runs", "concurrency"},
		{"concurrency_and_memory", "host-1 is near capacity: concurrency 4 of 4 active runs; memory 82% used now", "concurrency+memory"},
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

func TestQueueCategoryLabel(t *testing.T) {
	t.Parallel()
	cases := []struct {
		cat  string
		want string
	}{
		{"", "capacity"},
		{"memory", "memory"},
		{"cpu", "CPU"},
		{"load", "load"},
		{"concurrency", "concurrency"},
		{"queue_ahead", "runs ahead in queue"},
		{"host_away", "host away"},
		{"host_returning", "host returning"},
		{"measurement", "fresh host measurement"},
		{"other", "capacity"},
		{"load+memory", "load and memory"},
		{"concurrency+memory", "concurrency and memory"},
		{"cpu+load+memory", "CPU and load and memory"},
		{"unknown_dim", "unknown_dim"},
	}
	for _, tc := range cases {
		t.Run(tc.cat, func(t *testing.T) {
			if got := queueCategoryLabel(tc.cat); got != tc.want {
				t.Fatalf("queueCategoryLabel(%q) = %q, want %q", tc.cat, got, tc.want)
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

	// Run starts queued for memory -> folded (approved & started does not wake manager).
	r.exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = 'host-1 is near capacity: memory 78% used now, about 85% with this one (queues at 80%)' WHERE id = $1`, runID)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("initial approved+queued start woke manager: %+v", cmds)
	}
	var startFold string
	if err := r.d.Owner.QueryRow(ctx, `SELECT detail FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL AND NOT wakes_manager`, sid).Scan(&startFold); err != nil {
		t.Fatalf("expected folded approved+queued row: %v", err)
	}
	if !strings.Contains(startFold, "approved & started") || !strings.Contains(startFold, "memory 78%") {
		t.Fatalf("initial started+queued foldLine = %q", startFold)
	}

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
	up := r.take("send_message")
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

	// Dequeue -> folds silently (does not wake manager) and replaces any stale queued fold line.
	r.later(1 * time.Minute)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, queue_reason = '' WHERE id = $1`, runID)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("dequeue woke manager: %+v", cmds)
	}
	var dequeueFold string
	if err := r.d.Owner.QueryRow(ctx, `SELECT detail FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL AND NOT wakes_manager`, sid).Scan(&dequeueFold); err != nil {
		t.Fatalf("expected folded dequeue row: %v", err)
	}
	if !strings.Contains(dequeueFold, "dequeued") {
		t.Fatalf("dequeue foldLine = %q", dequeueFold)
	}
	if strings.Contains(dequeueFold, "still queued") {
		t.Fatalf("dequeue foldLine leaked stale queued text: %q", dequeueFold)
	}
	if got := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'workflow_dequeued'`, sid); got != int64(1) {
		t.Fatalf("grimm_events workflow_dequeued = %v, want 1", got)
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

	// Initial start: runA is starting, runB is queued for memory -> both fold (no wakeup).
	r.exec(`UPDATE workflow_runs SET status = 'starting', step = 0 WHERE id = $1`, runA)
	r.exec(`UPDATE workflow_runs SET status = 'queued', step = 0, queue_reason = 'host-1 is near capacity: memory 80% used now' WHERE id = $1`, runB)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("initial approved+started runs woke manager: %+v", cmds)
	}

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

	// 4. runA enters step 3/3 (signoff) while still running -> MUST NOT wake manager (folds).
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 2 WHERE id = $1`, runA)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("signoff step entry while running woke manager: %+v", cmds)
	}

	// 5. runA actually asks for human sign-off (status = waiting) -> MUST wake manager AND fold runB's queued status!
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'waiting', step = 2, note = 'Ready for sign-off?' WHERE id = $1`, runA)
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	up := r.take("send_message")
	text, _ := up.Args["text"].(string)
	if !strings.Contains(text, "Human sign-off") || !strings.Contains(text, "ask_kind=signoff") {
		t.Fatalf("waiting signoff wakeup missing step title or ask_kind: %q", text)
	}
	if !strings.Contains(text, shortID(runB)) || !strings.Contains(text, "still queued for memory") {
		t.Fatalf("signoff wakeup did not fold runB's queued summary: %q", text)
	}
}

// setupWakeupWorkflowRig sets up a synthetic Grimm session with a 4-step workflow (two routine
// steps, a gate, and a human sign-off step) and returns helpers to request/approve linked runs.
func setupWakeupWorkflowRig(t *testing.T) (*rig, *workflow.Engine, string) {
	t.Helper()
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
		{ID: "plan", Kind: workflow.KindStep, Title: "Plan", Instructions: "Plan"},
		{ID: "work", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Work"},
		{ID: "verify", Kind: workflow.KindGate, Title: "Verify", Instructions: "Verify"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Sign off", RequireHumanSignoff: true},
	}
	if _, err := wf.CreateWorkflow(ctx, r.acct, "Factory", "Factory pipeline", def); err != nil {
		t.Fatal(err)
	}
	sid := r.ready()
	r.setAgent("mgr", "idle")
	return r, wf, sid
}

// requestAndApproveRun requests a Factory workflow run from the manager, approves it, clears the
// synthetic launch commands, and returns the started run ID.
func requestAndApproveRun(t *testing.T, r *rig, wf *workflow.Engine, sid, task string) string {
	t.Helper()
	ctx := t.Context()
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory", Text: task,
	}); err != nil {
		t.Fatal(err)
	}
	var propID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 ORDER BY created_at DESC LIMIT 1`, sid).Scan(&propID); err != nil {
		t.Fatal(err)
	}
	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, propID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'create_workspace'`)
	return runID
}

// flushWakeups advances past the update debounce, reconciles, and returns the texts of any
// send_message commands enqueued to the manager (marking them succeeded so the manager stays idle).
func flushWakeups(t *testing.T, r *rig, sid string) []string {
	t.Helper()
	r.reconcile(sid)
	r.later(5 * time.Second)
	r.reconcile(sid)
	var texts []string
	for _, c := range r.commands() {
		if c.Kind == "send_message" && c.Args["agentId"] == "mgr" {
			text, _ := c.Args["text"].(string)
			texts = append(texts, text)
		}
	}
	if len(texts) > 0 {
		r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message' AND status = 'queued'`)
	}
	return texts
}

// TestWakeupRateBoundedUnderSustainedQueueSpam locks in the fix from commit 54ba419 against the
// 60 "queued" wakeups/hour incident: a sustained 6-hour stream of 1-minute queue re-checks with
// fluctuating capacity readings must produce at most one re-notification per QueueRenotifyAfter
// (2 hours), never unbounded wakeups or unbounded pending rows, and multi-run queue churn stays
// equally bounded.
func TestWakeupRateBoundedUnderSustainedQueueSpam(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	runID := requestAndApproveRun(t, r, wf, sid, "Long queued task")

	// Initial approved+queued state folds (does not wake manager).
	r.exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = 'host-1 is near capacity: memory 80% used now, about 86% with this one (queues at 80%)' WHERE id = $1`, runID)
	if initial := flushWakeups(t, r, sid); len(initial) != 0 {
		t.Fatalf("initial approved+queued wakeups = %d, want 0", len(initial))
	}

	// Simulate 6 hours of 1-minute queue re-checks (360 ticks) with fluctuating memory/GiB values.
	// Without folding, this produced 360 wakeups (60/hour).
	const totalMinutes = 6 * 60
	var renotifyWakeups int
	for minute := 1; minute <= totalMinutes; minute++ {
		r.later(55 * time.Second) // + 5s inside flushWakeups = 60s per tick
		memPct := 45 + (minute % 35)
		freeGiB := 1.5 + float64(minute%20)*0.1
		reason := fmt.Sprintf("host-1 is near capacity: memory %d%% used now, over 100%% should its peak meet the largest to come of the runs going (queues at 95%%); %.1f GiB free", memPct, freeGiB)
		r.exec(`UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1`, runID, reason)

		wakes := flushWakeups(t, r, sid)
		if len(wakes) > 1 {
			t.Fatalf("minute %d produced %d wakeups in a single tick, want <= 1", minute, len(wakes))
		}
		if len(wakes) == 1 {
			renotifyWakeups++
			if !strings.Contains(wakes[0], "still **queued**") {
				t.Fatalf("minute %d wakeup was not a long-wait re-notification: %q", minute, wakes[0])
			}
		} else {
			// On folded ticks, pending_updates must remain 0 and at most 1 folded row may exist.
			if got := r.one(`SELECT pending_updates FROM grimm_session_status WHERE id = $1`, sid); got != int32(0) {
				t.Fatalf("minute %d: pending_updates = %v, want 0", minute, got)
			}
			if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL AND NOT wakes_manager`, sid); got != int64(1) {
				t.Fatalf("minute %d: pending folded rows = %v, want 1", minute, got)
			}
		}
	}

	// Over 6 hours with QueueRenotifyAfter = 2h, at most 3 re-notifications may fire (<= 0.5/hour).
	wantMax := int((totalMinutes * time.Minute) / QueueRenotifyAfter)
	if renotifyWakeups != wantMax {
		t.Fatalf("6h sustained queue stream produced %d re-notify wakeups, want exactly %d (rate bounded by QueueRenotifyAfter=%v)", renotifyWakeups, wantMax, QueueRenotifyAfter)
	}
	// Activity feed must still record every queue re-check.
	if got := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'workflow_queued'`, sid); got != int64(totalMinutes) {
		t.Fatalf("grimm_events workflow_queued = %v, want %d", got, totalMinutes)
	}

	// Multi-run burst: add two more queued runs and send 30 concurrency/memory re-checks each
	// within 1 hour (90 total updates across 3 runs) -> 0 additional wakeups, <= 3 folded rows.
	run2 := requestAndApproveRun(t, r, wf, sid, "Queued task 2")
	run3 := requestAndApproveRun(t, r, wf, sid, "Queued task 3")
	r.exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = 'host-1 is near capacity: concurrency 4 of 4 active runs' WHERE id = $1`, run2)
	r.exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = 'host-1 is near capacity: load 1.60 per CPU now (queues at 1.50)' WHERE id = $1`, run3)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("multi-run initial start wakeups = %d, want 0 (folded)", len(wakes))
	}

	for tick := 1; tick <= 30; tick++ {
		r.later(55 * time.Second)
		r.exec(`UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1`, runID, fmt.Sprintf("host-1 is near capacity: memory %d%% used now", 50+tick%20))
		r.exec(`UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1`, run2, fmt.Sprintf("host-1 is near capacity: concurrency %d of 4 active runs", 4+tick%2))
		r.exec(`UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1`, run3, fmt.Sprintf("host-1 is near capacity: load %.2f per CPU now (queues at 1.50)", 1.55+float64(tick%10)*0.05))
		if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
			t.Fatalf("multi-run burst tick %d woke manager: %+v", tick, wakes)
		}
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL AND NOT wakes_manager`, sid); got != int64(3) {
		t.Fatalf("pending folded rows across 3 runs = %v, want 3 (1 per run)", got)
	}
}

// TestRepeatedQueueDequeueAndStatusFoldIntoOneWakeup verifies both sides of folding:
// (1) repeated queue/dequeue/status transitions while the manager is busy fold into one wakeup,
// and (2) repeated routine status/step updates while the manager is idle produce zero wakeups and
// keep only the latest single folded summary per run.
func TestRepeatedQueueDequeueAndStatusFoldIntoOneWakeup(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	runID := requestAndApproveRun(t, r, wf, sid, "Churning task")

	// Initial start folds.
	r.exec(`UPDATE workflow_runs SET status = 'queued', step = 0, queue_reason = 'host-1 is near capacity: memory 82% used now' WHERE id = $1`, runID)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("initial wakeups = %d, want 0", len(wakes))
	}

	// Part A: Manager is mid-turn (busy). Run goes through repeated queue -> re-check -> dequeue ->
	// starting -> running -> routine step -> re-queue -> re-check -> dequeue -> running -> step 2.
	r.setAgent("mgr", "running")
	transitions := []struct {
		status string
		step   int
		reason string
	}{
		{"queued", 0, "host-1 is near capacity: memory 60% used now"},
		{"queued", 0, "host-1 is near capacity: memory 64% used now"},
		{"starting", 0, ""},
		{"running", 0, ""},
		{"running", 1, ""},
		{"queued", 1, "host-1 is near capacity: cpu 90% now (queues at 85%)"},
		{"queued", 1, "host-1 is near capacity: cpu 93% now (queues at 85%)"},
		{"running", 1, ""},
		{"running", 2, ""},
	}
	for _, tr := range transitions {
		r.later(10 * time.Second)
		r.exec(`UPDATE workflow_runs SET status = $2, step = $3, queue_reason = $4 WHERE id = $1`, runID, tr.status, tr.step, tr.reason)
		r.reconcile(sid)
		if cmds := r.commands(); len(cmds) != 0 {
			t.Fatalf("busy manager received premature wakeup on %+v: %+v", tr, cmds)
		}
	}

	// Manager finishes its turn -> entire burst flushes into ONE single "[Grimm update]" message.
	r.setAgent("mgr", "idle")
	wakes := flushWakeups(t, r, sid)
	if len(wakes) != 1 {
		t.Fatalf("burst while busy produced %d wakeups, want 1", len(wakes))
	}
	// Actionable events for this run supersede its folded lines, so no stale folded section should
	// leak for the same run.
	if strings.Contains(wakes[0], "Background status (folded since last update):") {
		t.Fatalf("same-run folded lines leaked into Background status: %q", wakes[0])
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL`, sid); got != int64(0) {
		t.Fatalf("undelivered wakeups remaining after flush = %v, want 0", got)
	}

	// Part B: With manager idle, repeated routine status/step transitions on a second run must
	// produce 0 wakeups and fold in place to a single row containing only the latest transition.
	run2 := requestAndApproveRun(t, r, wf, sid, "Routine status task")
	r.exec(`UPDATE workflow_runs SET status = 'starting', step = 0 WHERE id = $1`, run2)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("run2 initial wakeups = %d, want 0", len(wakes))
	}

	for _, tr := range []struct {
		status string
		step   int
	}{
		{"running", 0},
		{"running", 1},
		{"running", 2},
	} {
		r.later(15 * time.Second)
		r.exec(`UPDATE workflow_runs SET status = $2, step = $3 WHERE id = $1`, run2, tr.status, tr.step)
		if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
			t.Fatalf("routine transition %+v woke idle manager: %+v", tr, wakes)
		}
	}
	// Waiting 30 minutes with only a folded status pending must still not wake the manager.
	r.later(30 * time.Minute)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("folded routine status woke manager after 30m: %+v", wakes)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL AND NOT wakes_manager`, sid); got != int64(1) {
		t.Fatalf("pending folded rows for run2 = %v, want 1", got)
	}
	var foldedDetail string
	if err := r.d.Owner.QueryRow(t.Context(), `SELECT detail FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL AND NOT wakes_manager`, sid).Scan(&foldedDetail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(foldedDetail, "step 3/4 (Verify)") {
		t.Fatalf("folded detail = %q, want latest step 3/4 (Verify)", foldedDetail)
	}
}

// TestResultsQuestionsAndAsksNeverFoldAway locks in that worker results, worker questions, worker
// blockers, and workflow asks (clarification, secret, sign-off) plus terminal outcomes are never
// folded away or swallowed by pending folded updates.
func TestResultsQuestionsAndAsksNeverFoldAway(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	ctx := t.Context()

	// Hire two workers for bus result/question/blocker coverage.
	r.started(sid, "alpha", "w1")
	r.started(sid, "beta", "w2")
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// 1. Multiple worker results, questions, and a blocker posted before flush must ALL be
	//    preserved and delivered in order — never folded into one another.
	r.setAgent("mgr", "running")
	posts := []struct {
		agent, kind, text string
	}{
		{"w1", "result", "ALPHA_RESULT_ONE: parser tests pass"},
		{"w1", "question", "ALPHA_QUESTION_ONE: keep legacy flag?"},
		{"w2", "result", "BETA_RESULT_ONE: migration verified"},
		{"w1", "result", "ALPHA_RESULT_TWO: updated docs"},
		{"w2", "question", "BETA_QUESTION_ONE: ship behind env var?"},
	}
	for _, p := range posts {
		r.later(1 * time.Second)
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", p.agent, Call{
			Verb: "bus-post", To: "grimm", Kind: p.kind, Text: p.text,
		}); err != nil {
			t.Fatalf("bus-post %+v: %v", p, err)
		}
	}
	r.later(1 * time.Second)
	r.exec(`INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, created_at, wakes_manager, kind)
		VALUES ($1, $2, 'beta', 'beta blocker', 'BETA_BLOCKER_ONE: missing staging creds', $3, true, 'blocker')`,
		sid, r.acct, r.s.now())

	r.setAgent("mgr", "idle")
	wakes := flushWakeups(t, r, sid)
	if len(wakes) != 1 {
		t.Fatalf("worker posts flush wakeups = %d, want 1", len(wakes))
	}
	msg := wakes[0]
	wantOrder := []string{
		"ALPHA_RESULT_ONE",
		"ALPHA_QUESTION_ONE",
		"BETA_RESULT_ONE",
		"ALPHA_RESULT_TWO",
		"BETA_QUESTION_ONE",
		"BETA_BLOCKER_ONE",
	}
	prevIdx := -1
	for _, needle := range wantOrder {
		idx := strings.Index(msg, needle)
		if idx < 0 {
			t.Fatalf("delivered wakeup dropped %q: %q", needle, msg)
		}
		if idx < prevIdx {
			t.Fatalf("delivered wakeup out of chronological order at %q: %q", needle, msg)
		}
		prevIdx = idx
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND dropped`, sid); got != int64(0) {
		t.Fatalf("dropped wakeups for results/questions/blockers = %v, want 0", got)
	}

	// 2. Workflow asks (clarification, secret, sign-off) and consecutive asks NEVER fold away,
	//    even immediately after folded routine transitions on the same run.
	runID := requestAndApproveRun(t, r, wf, sid, "Ask lifecycle task")
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-1' WHERE id = $1`, runID)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("run initial wakeups = %d, want 0", len(wakes))
	}

	// Routine step advance folds silently first.
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, runID)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("routine step advance woke manager: %+v", wakes)
	}

	// 2a. Clarification ask -> must wake immediately and drop the run's stale folded step line.
	r.later(10 * time.Second)
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "CLARIFY_ASK_1: prefer JSON or YAML?"}); err != nil {
		t.Fatalf("clarification ask: %v", err)
	}
	wakes = flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "CLARIFY_ASK_1") || !strings.Contains(wakes[0], "ask_kind=clarification") {
		t.Fatalf("clarification ask wakeup = %+v", wakes)
	}
	if strings.Contains(wakes[0], "Background status (folded since last update):") {
		t.Fatalf("clarification ask leaked stale folded line for same run: %q", wakes[0])
	}

	// 2b. Second clarification ask while still waiting (new ask_event_id) -> must also wake.
	r.later(10 * time.Second)
	r.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text) VALUES ($1, $2, $3, 'ask', 1, 'CLARIFY_ASK_2: also confirm timeout?')`, runID, r.acct, r.s.now())
	r.exec(`UPDATE workflow_runs SET note = 'CLARIFY_ASK_2: also confirm timeout?' WHERE id = $1`, runID)
	wakes = flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "CLARIFY_ASK_2") {
		t.Fatalf("second clarification ask wakeup = %+v", wakes)
	}

	// 2c. Secret ask -> must wake with ask_kind=secret.
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1, note = '' WHERE id = $1`, runID)
	_ = flushWakeups(t, r, sid) // running transition folds silently
	r.later(10 * time.Second)
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{
		Move:    "ask",
		Note:    "SECRET_ASK_1: need deploy token",
		Secrets: []workflow.SecretRequest{{Name: "Deploy token", Purpose: "Push release"}},
	}); err != nil {
		t.Fatalf("secret ask: %v", err)
	}
	wakes = flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "SECRET_ASK_1") || !strings.Contains(wakes[0], "ask_kind=secret") {
		t.Fatalf("secret ask wakeup = %+v", wakes)
	}

	// 2d. Sign-off step entry while running folds silently; sign-off ask wakes with ask_kind=signoff.
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 3, note = '' WHERE id = $1`, runID)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("entering signoff step while running woke manager: %+v", wakes)
	}
	r.later(10 * time.Second)
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "SIGNOFF_ASK_1: ready to merge?"}); err != nil {
		t.Fatalf("signoff ask: %v", err)
	}
	wakes = flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "SIGNOFF_ASK_1") || !strings.Contains(wakes[0], "ask_kind=signoff") {
		t.Fatalf("signoff ask wakeup = %+v", wakes)
	}

	// 2e. Terminal outcome (succeeded) after folded running transition -> must wake.
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 3, note = '' WHERE id = $1`, runID)
	_ = flushWakeups(t, r, sid)
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'succeeded' WHERE id = $1`, runID)
	wakes = flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "**succeeded**") {
		t.Fatalf("succeeded terminal wakeup = %+v", wakes)
	}
}

// TestInterleavedFoldableAndNonFoldableOrderingAndDeliveryInvariants tests a mixed sequence of
// foldable queue/status updates across multiple runs interleaved with non-foldable worker
// questions/results and workflow asks, asserting ordering, deduplication, stale-fold dropping,
// and post-delivery database invariants.
func TestInterleavedFoldableAndNonFoldableOrderingAndDeliveryInvariants(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	ctx := t.Context()

	r.started(sid, "alpha", "w1")
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	runA := requestAndApproveRun(t, r, wf, sid, "Queued background run")
	runB := requestAndApproveRun(t, r, wf, sid, "Routine progress run")
	runC := requestAndApproveRun(t, r, wf, sid, "Run that will ask")

	r.exec(`UPDATE workflow_runs SET status = 'queued', step = 0, queue_reason = 'host-1 is near capacity: memory 81% used now' WHERE id = $1`, runA)
	r.exec(`UPDATE workflow_runs SET status = 'starting', step = 0 WHERE id = $1`, runB)
	r.exec(`UPDATE workflow_runs SET status = 'queued', step = 0, queue_reason = 'host-1 is near capacity: memory 81% used now', orchestrator_id = 'orch-c' WHERE id = $1`, runC)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("initial start wakeups = %d, want 0", len(wakes))
	}

	// Hold manager busy while interleaved foldable and non-foldable events arrive.
	r.setAgent("mgr", "running")

	// 1. runA gets 5 repeated memory queue re-checks (all foldable -> 1 folded row).
	for i := 1; i <= 5; i++ {
		r.later(20 * time.Second)
		r.exec(`UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1`, runA, fmt.Sprintf("host-1 is near capacity: memory %d%% used now", 50+i*3))
		r.reconcile(sid)
	}

	// 2. runC gets 2 repeated memory queue re-checks (foldable -> 1 folded row, later superseded).
	for i := 1; i <= 2; i++ {
		r.later(20 * time.Second)
		r.exec(`UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1`, runC, fmt.Sprintf("host-1 is near capacity: memory %d%% used now", 60+i*2))
		r.reconcile(sid)
	}

	// 3. runB advances starting -> running -> step 1 (foldable -> 1 folded row).
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0 WHERE id = $1`, runB)
	r.reconcile(sid)
	r.later(10 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, runB)
	r.reconcile(sid)

	// 4. Worker posts a question (non-foldable #1).
	r.later(5 * time.Second)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "question", Text: "INTERLEAVED_QUESTION: use v2 schema?",
	}); err != nil {
		t.Fatal(err)
	}

	// 5. runC hits a clarification ask (non-foldable #2; must drop runC's stale folded queue line).
	r.later(5 * time.Second)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, queue_reason = '' WHERE id = $1`, runC)
	if _, err := wf.MoveRun(ctx, "host-1", runC, workflow.Move{Move: "ask", Note: "INTERLEAVED_ASK: confirm target region?"}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(sid)

	// 6. Worker posts a result (non-foldable #3).
	r.later(5 * time.Second)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "result", Text: "INTERLEAVED_RESULT: benchmark complete",
	}); err != nil {
		t.Fatal(err)
	}

	// Manager returns idle -> everything flushes in ONE wakeup with strict ordering & folding.
	r.setAgent("mgr", "idle")
	wakes := flushWakeups(t, r, sid)
	if len(wakes) != 1 {
		t.Fatalf("interleaved flush wakeups = %d, want 1", len(wakes))
	}
	text := wakes[0]

	foldedHeader := "Background status (folded since last update):"
	foldedIdx := strings.Index(text, foldedHeader)
	if foldedIdx < 0 {
		t.Fatalf("missing folded background section in wakeup: %q", text)
	}
	mainSection := text[:foldedIdx]
	bgSection := text[foldedIdx:]

	// All 3 non-foldable items must appear in mainSection in chronological order.
	idxQ := strings.Index(mainSection, "INTERLEAVED_QUESTION")
	idxA := strings.Index(mainSection, "INTERLEAVED_ASK")
	idxR := strings.Index(mainSection, "INTERLEAVED_RESULT")
	if idxQ < 0 || idxA < 0 || idxR < 0 {
		t.Fatalf("main section missing non-foldable item(s) (Q=%d A=%d R=%d): %q", idxQ, idxA, idxR, mainSection)
	}
	if !(idxQ < idxA && idxA < idxR) {
		t.Fatalf("non-foldable items out of chronological order (Q=%d A=%d R=%d): %q", idxQ, idxA, idxR, mainSection)
	}

	// Background section must contain exactly runA's latest folded queue line and runB's latest
	// folded step line, and must NOT contain runC's superseded folded queue line.
	if !strings.Contains(bgSection, shortID(runA)) || !strings.Contains(bgSection, "still queued for memory") {
		t.Fatalf("background section missing runA folded summary: %q", bgSection)
	}
	if !strings.Contains(bgSection, shortID(runB)) || !strings.Contains(bgSection, "step 2/4 (Do the work)") {
		t.Fatalf("background section missing runB latest folded step: %q", bgSection)
	}
	if strings.Contains(bgSection, shortID(runC)) {
		t.Fatalf("background section leaked superseded folded line for runC: %q", bgSection)
	}
	if got := strings.Count(bgSection, shortID(runA)); got != 1 {
		t.Fatalf("runA appeared %d times in background section, want 1: %q", got, bgSection)
	}
	if got := strings.Count(bgSection, shortID(runB)); got != 1 {
		t.Fatalf("runB appeared %d times in background section, want 1: %q", got, bgSection)
	}

	// Post-delivery DB invariants.
	if got := r.one(`SELECT pending_updates FROM grimm_session_status WHERE id = $1`, sid); got != int32(0) {
		t.Fatalf("pending_updates after flush = %v, want 0", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL`, sid); got != int64(0) {
		t.Fatalf("undelivered wakeups after flush = %v, want 0", got)
	}
	// runC's stale folded row must be marked dropped = true.
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND fold_key = $2 AND NOT wakes_manager AND dropped`, sid, "run:"+runC); got != int64(1) {
		t.Fatalf("runC dropped folded rows = %v, want 1", got)
	}
	// Reconciling again with no new events must be a no-op (0 wakeups).
	r.later(1 * time.Minute)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("idempotent reconcile produced unexpected wakeup: %+v", wakes)
	}
}

func TestWorkflowBackLoopFoldingAndThirdWakeup(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	ctx := t.Context()

	runID := requestAndApproveRun(t, r, wf, sid, "Review loop task")
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0 WHERE id = $1`, runID)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("initial start wakeups = %d, want 0", len(wakes))
	}

	// 1st send-back -> folds silently (wakes_manager = false, 0 manager wakeups).
	r.later(10 * time.Second)
	r.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text) VALUES ($1, $2, $3, 'back', 2, 1, 'First review nit')`, runID, r.acct, r.s.now())
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, runID)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("1st send-back woke manager: %+v", wakes)
	}
	var fold1 string
	if err := r.d.Owner.QueryRow(ctx, `SELECT detail FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL AND NOT wakes_manager`, sid).Scan(&fold1); err != nil {
		t.Fatalf("1st send-back missing folded row: %v", err)
	}
	if !strings.Contains(fold1, "sent back") || !strings.Contains(fold1, "First review nit") {
		t.Fatalf("1st send-back foldLine = %q", fold1)
	}

	// 2nd send-back -> still folds silently.
	r.later(10 * time.Second)
	r.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text) VALUES ($1, $2, $3, 'back', 2, 1, 'Second review fix')`, runID, r.acct, r.s.now())
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, runID)
	if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
		t.Fatalf("2nd send-back woke manager: %+v", wakes)
	}
	var fold2 string
	if err := r.d.Owner.QueryRow(ctx, `SELECT detail FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL AND NOT wakes_manager`, sid).Scan(&fold2); err != nil {
		t.Fatalf("2nd send-back missing folded row: %v", err)
	}
	if !strings.Contains(fold2, "sent back") || !strings.Contains(fold2, "Second review fix") {
		t.Fatalf("2nd send-back foldLine = %q", fold2)
	}

	// 3rd send-back (>=3) -> possible stuck loop, MUST wake manager!
	r.later(10 * time.Second)
	r.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text) VALUES ($1, $2, $3, 'back', 2, 1, 'Third review failure')`, runID, r.acct, r.s.now())
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, runID)
	wakes := flushWakeups(t, r, sid)
	if len(wakes) != 1 {
		t.Fatalf("3rd send-back wakeups = %d, want 1", len(wakes))
	}
	if !strings.Contains(wakes[0], "sent back") || !strings.Contains(wakes[0], "Third review failure") {
		t.Fatalf("3rd send-back wakeup = %q", wakes[0])
	}
	// Activity feed must record all 3 send-backs.
	if got := r.one(`SELECT count(*) FROM grimm_events WHERE session_id = $1 AND event = 'workflow_back'`, sid); got != int64(3) {
		t.Fatalf("grimm_events workflow_back = %v, want 3", got)
	}
}

func TestWorkflowApproveStartAndDequeueFoldWhileActionableWakes(t *testing.T) {
	t.Parallel()
	r, wf, sid := setupWakeupWorkflowRig(t)
	ctx := t.Context()

	// Every routine start status on approval must fold without waking manager.
	for _, status := range []string{"starting", "running", "queued", "finding_project", "waiting_dependency"} {
		runID := requestAndApproveRun(t, r, wf, sid, "Routine start "+status)
		r.exec(`UPDATE workflow_runs SET status = $2, step = 0 WHERE id = $1`, runID, status)
		if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
			t.Fatalf("approved & started (%s) woke manager: %+v", status, wakes)
		}
		if status == "queued" {
			// Dequeue from queued -> running must also fold.
			r.later(10 * time.Second)
			r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, queue_reason = '' WHERE id = $1`, runID)
			if wakes := flushWakeups(t, r, sid); len(wakes) != 0 {
				t.Fatalf("dequeue (%s -> running) woke manager: %+v", status, wakes)
			}
		}
	}

	// Proposal approved whose run is ALREADY failed on first reconcile MUST wake (not fold).
	failedOnStart := requestAndApproveRun(t, r, wf, sid, "Immediate fail")
	r.exec(`UPDATE workflow_runs SET status = 'failed', error = 'missing workspace' WHERE id = $1`, failedOnStart)
	wakes := flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "**failed**") || !strings.Contains(wakes[0], "missing workspace") {
		t.Fatalf("approved straight-to-failed wakeup = %+v", wakes)
	}

	// Rejected proposal MUST still wake.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory", Text: "To reject",
	}); err != nil {
		t.Fatal(err)
	}
	var rejProp string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 ORDER BY created_at DESC LIMIT 1`, sid).Scan(&rejProp); err != nil {
		t.Fatal(err)
	}
	if err := wf.DecideWithReason(ctx, r.acct, rejProp, "reject", "Out of scope"); err != nil {
		t.Fatal(err)
	}
	wakes = flushWakeups(t, r, sid)
	if len(wakes) != 1 || !strings.Contains(wakes[0], "rejected") || !strings.Contains(wakes[0], "Out of scope") {
		t.Fatalf("rejected proposal wakeup = %+v", wakes)
	}

	// Terminal/actionable states (failed, stalled, canceled, succeeded) MUST wake.
	for _, tc := range []struct {
		status string
		needle string
	}{
		{"failed", "**failed**"},
		{"stalled", "**stalled**"},
		{"canceled", "**canceled**"},
		{"succeeded", "**succeeded**"},
	} {
		runID := requestAndApproveRun(t, r, wf, sid, "Actionable "+tc.status)
		r.exec(`UPDATE workflow_runs SET status = 'running', step = 0 WHERE id = $1`, runID)
		if w := flushWakeups(t, r, sid); len(w) != 0 {
			t.Fatalf("start for %s woke manager: %+v", tc.status, w)
		}
		r.later(10 * time.Second)
		r.exec(`UPDATE workflow_runs SET status = $2 WHERE id = $1`, runID, tc.status)
		w := flushWakeups(t, r, sid)
		if len(w) != 1 || !strings.Contains(w[0], tc.needle) {
			t.Fatalf("status %s wakeup = %+v, want %q", tc.status, w, tc.needle)
		}
	}
}

func TestManagerPromptDocumentsFoldedWakeupRules(t *testing.T) {
	t.Parallel()
	sess := Session{ID: "11111111-1111-4111-8111-111111111111", Host: "host-1", Repo: "/w/desk", Branch: "grimm/11111111", MaxWorkers: 10}
	mp := managerPrompt(sess, []string{SeedDirective}, []string{"Check status"})
	for _, want := range []string{
		"rejected/expired/stale",
		"3rd or later send-back",
		"Normal approve-and-start transitions, dequeues, 1st/2nd send-backs, and entering a sign-off step before `waiting` fold",
	} {
		if !strings.Contains(mp, want) {
			t.Errorf("managerPrompt missing updated wakeup rule %q", want)
		}
	}
	if strings.Contains(mp, "queues/dequeues, hits a gate send-back") {
		t.Error("managerPrompt still lists old wake conditions (queues/dequeues, hits a gate send-back)")
	}
	if v := CurrentPromptVersion(); v < 7 {
		t.Errorf("CurrentPromptVersion() = %d, want >= 7 for updated wakeup rules", v)
	}
}
