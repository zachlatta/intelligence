package workflowsweb

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type depPushRecorder struct {
	mu   sync.Mutex
	msgs []webpush.Message
}

func (s *depPushRecorder) SendAccount(_ context.Context, _ int64, msg webpush.Message) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msg)
	return 1, 0, nil
}

func depEnrollHost(t *testing.T, store *accounts.Store, acct accounts.Account, host string) {
	t.Helper()
	ctx := t.Context()
	enr, err := store.Enroll(ctx, host)
	if err != nil {
		t.Fatalf("enroll %s: %v", host, err)
	}
	if _, err := store.Claim(ctx, acct, enr.Code); err != nil {
		t.Fatalf("claim %s: %v", host, err)
	}
	if _, _, err := store.Collect(ctx, enr.ID, enr.Secret); err != nil {
		t.Fatalf("collect %s: %v", host, err)
	}
}

func depEngineFixture(t *testing.T) (*workflow.Engine, dbtest.DB, *accounts.Store, accounts.Account, string, *depPushRecorder, *noticeRecorder) {
	t.Helper()
	d := dbtest.New(t)
	ctx := t.Context()
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	store := accounts.New(d.Owner, roles)
	acct := extraAccount(t, d, "zach")
	depEnrollHost(t, store, acct, "host-1")
	// Near the real time: proposals expire seven days after the engine's clock, judged by the
	// database's now(), so a fixed date stops proposals from being pending a week later.
	now := time.Now().UTC().Truncate(time.Minute)
	reg := fleet.New(d.Owner)
	if err := reg.Record(ctx, hostclient.Report{
		Name:        "host-1",
		CollectedAt: now,
		Paseo: hostclient.PaseoStatus{
			Connected: true,
			Providers: workflowCatalog(),
			Projects:  []hostclient.Project{{ID: "p1", Name: "app", Kind: "git", Directory: "/w/app"}},
		},
	}, now); err != nil {
		t.Fatalf("report host: %v", err)
	}
	push := &depPushRecorder{}
	notif := &noticeRecorder{}
	eng := workflow.NewEngine(d.Owner, func() time.Time { return now })
	eng.Push = push
	eng.Notify = notif
	eng.NotifyAccount = "zach"

	def := workflow.Definition{
		Host:    "host-1",
		Trigger: workflow.TriggerTask,
		Project: workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"},
		Orchestrator: workflow.Orchestrator{
			Provider:     "claude",
			Model:        "claude-opus-4-6",
			Instructions: "Orchestrate the workflow.",
		},
		Steps: []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Do the work."},
		},
	}
	wfID, err := eng.CreateWorkflow(ctx, acct.ID, "Factory Task", "Test workflow", def)
	if err != nil {
		t.Fatalf("create workflow: %v", err)
	}
	return eng, d, store, acct, wfID, push, notif
}

func depCompleteRun(t *testing.T, eng *workflow.Engine, d dbtest.DB, host, runID, doneSummary string) {
	t.Helper()
	ctx := t.Context()
	var cmdID string
	if err := d.Owner.QueryRow(ctx, "SELECT pending_command::text FROM workflow_runs WHERE id = $1", runID).Scan(&cmdID); err != nil {
		t.Fatalf("pending_command for %s: %v", runID, err)
	}
	resBytes, _ := json.Marshal(hostclient.CommandResult{WorkspaceID: "ws-" + runID[:8], AgentID: "orch-" + runID[:8]})
	if _, err := d.Owner.Exec(ctx, "UPDATE commands SET status='succeeded', result=$2, finished_at=now() WHERE id=$1", cmdID, resBytes); err != nil {
		t.Fatalf("mark command succeeded: %v", err)
	}
	if err := eng.CommandUpdated(ctx, cmdID); err != nil {
		t.Fatalf("CommandUpdated: %v", err)
	}
	if _, err := eng.MoveRun(ctx, host, runID, workflow.Move{Move: "done", Summary: doneSummary, Finish: &workflow.FinishReport{NoCode: true}}); err != nil {
		t.Fatalf("MoveRun done: %v", err)
	}
}

func depFailRun(t *testing.T, eng *workflow.Engine, d dbtest.DB, host, runID, why string) {
	t.Helper()
	ctx := t.Context()
	var cmdID string
	if err := d.Owner.QueryRow(ctx, "SELECT pending_command::text FROM workflow_runs WHERE id = $1", runID).Scan(&cmdID); err != nil {
		t.Fatalf("pending_command for %s: %v", runID, err)
	}
	resBytes, _ := json.Marshal(hostclient.CommandResult{WorkspaceID: "ws-" + runID[:8], AgentID: "orch-" + runID[:8]})
	if _, err := d.Owner.Exec(ctx, "UPDATE commands SET status='succeeded', result=$2, finished_at=now() WHERE id=$1", cmdID, resBytes); err != nil {
		t.Fatalf("mark command succeeded: %v", err)
	}
	if err := eng.CommandUpdated(ctx, cmdID); err != nil {
		t.Fatalf("CommandUpdated: %v", err)
	}
	if _, err := eng.MoveRun(ctx, host, runID, workflow.Move{Move: "fail", Why: why}); err != nil {
		t.Fatalf("MoveRun fail: %v", err)
	}
}

func depRunStatus(t *testing.T, d dbtest.DB, runID string) string {
	t.Helper()
	var s string
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_runs WHERE id = $1", runID).Scan(&s); err != nil {
		t.Fatalf("query status %s: %v", runID, err)
	}
	return s
}

func depOrchestratorPrompt(t *testing.T, d dbtest.DB, runID string) string {
	t.Helper()
	var argsBytes []byte
	if err := d.Owner.QueryRow(t.Context(), `SELECT c.args FROM workflow_runs r JOIN commands c ON c.id = r.pending_command WHERE r.id = $1`, runID).Scan(&argsBytes); err != nil {
		t.Fatalf("query command args for %s: %v", runID, err)
	}
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(argsBytes, &ws); err != nil || ws.Agent == nil {
		t.Fatalf("unmarshal CreateWorkspaceArgs: %v", err)
	}
	return ws.Agent.Prompt
}

func TestWorkflowDependencyChainAndContextInjection(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, wfID, _, _ := depEngineFixture(t)
	acctID := acct.ID
	ctx := t.Context()

	propA, err := eng.Propose(ctx, acctID, "host:host-1", workflow.ProposalRequest{
		Operation: "run", WorkflowID: wfID, Input: "Set up target repo", Summary: "Setup A",
	})
	if err != nil {
		t.Fatalf("propose A: %v", err)
	}
	propB, err := eng.Propose(ctx, acctID, "host:host-1", workflow.ProposalRequest{
		Operation: "run", WorkflowID: wfID, Input: "Build feature on target", Summary: "Build B",
		DependsOn: []string{propA},
	})
	if err != nil {
		t.Fatalf("propose B: %v", err)
	}
	propC, err := eng.Propose(ctx, acctID, "host:host-1", workflow.ProposalRequest{
		Operation: "run", WorkflowID: wfID, Input: "Deploy feature", Summary: "Deploy C",
		DependsOn: []string{propB},
	})
	if err != nil {
		t.Fatalf("propose C: %v", err)
	}

	for _, pid := range []string{propA, propB, propC} {
		if err := eng.Decide(ctx, acctID, pid, "approve"); err != nil {
			t.Fatalf("approve %s: %v", pid, err)
		}
	}

	var runA, runB, runC string
	_ = d.Owner.QueryRow(ctx, "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propA).Scan(&runA)
	_ = d.Owner.QueryRow(ctx, "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propB).Scan(&runB)
	_ = d.Owner.QueryRow(ctx, "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propC).Scan(&runC)

	if got := depRunStatus(t, d, runA); got != workflow.StartingOrchestrator {
		t.Fatalf("runA status = %q, want %q", got, workflow.StartingOrchestrator)
	}
	if got := depRunStatus(t, d, runB); got != workflow.WaitingDependency {
		t.Fatalf("runB status = %q, want %q", got, workflow.WaitingDependency)
	}
	if got := depRunStatus(t, d, runC); got != workflow.WaitingDependency {
		t.Fatalf("runC status = %q, want %q", got, workflow.WaitingDependency)
	}

	var qCount int
	_ = d.Owner.QueryRow(ctx, "SELECT count(*) FROM workflow_run_queue").Scan(&qCount)
	if qCount != 0 {
		t.Fatalf("workflow_run_queue count = %d, want 0", qCount)
	}

	depCompleteRun(t, eng, d, "host-1", runA, "Set up repo on host-1 and landed commit 1234567890abcdef1234567890abcdef12345678.")

	if got := depRunStatus(t, d, runB); got != workflow.StartingOrchestrator {
		t.Fatalf("runB status after A succeeded = %q, want %q", got, workflow.StartingOrchestrator)
	}
	if got := depRunStatus(t, d, runC); got != workflow.WaitingDependency {
		t.Fatalf("runC status after A succeeded = %q, want %q", got, workflow.WaitingDependency)
	}

	promptB := depOrchestratorPrompt(t, d, runB)
	for _, want := range []string{runA, "1234567890abcdef1234567890abcdef12345678", "/w/app", "host-1", "Set up repo on host-1"} {
		if !strings.Contains(promptB, want) {
			t.Errorf("runB prompt missing %q:\n%s", want, promptB)
		}
	}

	depCompleteRun(t, eng, d, "host-1", runB, "Built feature, landed deadbeef1234.")
	if got := depRunStatus(t, d, runC); got != workflow.StartingOrchestrator {
		t.Fatalf("runC status after B succeeded = %q, want %q", got, workflow.StartingOrchestrator)
	}
	promptC := depOrchestratorPrompt(t, d, runC)
	if !strings.Contains(promptC, "deadbeef1234") {
		t.Errorf("runC prompt missing B's SHA:\n%s", promptC)
	}
}

func TestWorkflowDependencyFanIn(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, wfID, _, _ := depEngineFixture(t)
	acctID := acct.ID
	ctx := t.Context()

	runA, err := eng.StartRun(ctx, acctID, wfID, "Task A", "")
	if err != nil {
		t.Fatalf("start A: %v", err)
	}
	runB, err := eng.StartRun(ctx, acctID, wfID, "Task B", "")
	if err != nil {
		t.Fatalf("start B: %v", err)
	}
	runC, err := eng.StartRunWithDependencies(ctx, acctID, wfID, "Task C after A and B", "", []string{runA, runB}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatalf("start C: %v", err)
	}
	if got := depRunStatus(t, d, runC); got != workflow.WaitingDependency {
		t.Fatalf("runC status = %q, want %q", got, workflow.WaitingDependency)
	}

	depCompleteRun(t, eng, d, "host-1", runA, "A done: aaa1111")
	if got := depRunStatus(t, d, runC); got != workflow.WaitingDependency {
		t.Fatalf("runC status after only A finished = %q, want %q", got, workflow.WaitingDependency)
	}

	depCompleteRun(t, eng, d, "host-1", runB, "B done: bbb2222")
	if got := depRunStatus(t, d, runC); got != workflow.StartingOrchestrator {
		t.Fatalf("runC status after both A and B finished = %q, want %q", got, workflow.StartingOrchestrator)
	}
	promptC := depOrchestratorPrompt(t, d, runC)
	if !strings.Contains(promptC, "aaa1111") || !strings.Contains(promptC, "bbb2222") {
		t.Errorf("runC prompt missing both upstream outcomes:\n%s", promptC)
	}
}

func TestWorkflowDependencyFailedBlockedNotifyStartAnywayAndOnAnyFinish(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, wfID, push, notif := depEngineFixture(t)
	acctID := acct.ID
	ctx := t.Context()

	runA, err := eng.StartRun(ctx, acctID, wfID, "Upstream A", "")
	if err != nil {
		t.Fatalf("start A: %v", err)
	}
	runB, err := eng.StartRunWithDependencies(ctx, acctID, wfID, "Dependent B on_success", "", []string{runA}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatalf("start B: %v", err)
	}
	runAny, err := eng.StartRunWithDependencies(ctx, acctID, wfID, "Dependent Any on_any_finish", "", []string{runA}, workflow.DependencyOnAnyFinish)
	if err != nil {
		t.Fatalf("start Any: %v", err)
	}

	depFailRun(t, eng, d, "host-1", runA, "build tests failed")

	if got := depRunStatus(t, d, runAny); got != workflow.StartingOrchestrator {
		t.Fatalf("runAny status = %q, want %q", got, workflow.StartingOrchestrator)
	}
	if got := depRunStatus(t, d, runB); got != workflow.DependencyBlocked {
		t.Fatalf("runB status = %q, want %q", got, workflow.DependencyBlocked)
	}
	push.mu.Lock()
	gotPushes := len(push.msgs)
	push.mu.Unlock()
	if gotPushes == 0 {
		t.Fatalf("expected web push notification for blocked runB, got 0")
	}
	if len(notif.Snapshot()) == 0 {
		t.Fatalf("expected PDW notification for blocked runB, got 0")
	}

	apiCtx := workflow.WithAPIActor(ctx, workflow.APIActor{KeyID: "11111111-1111-4111-8111-111111111111", KeyName: "bot"})
	if err := eng.StartAnywayFromBrowser(apiCtx, acctID, runB); err == nil {
		t.Fatalf("expected API actor StartAnywayFromBrowser to be refused")
	} else {
		var ref *workflow.Refusal
		if !errors.As(err, &ref) || !ref.Forbidden {
			t.Fatalf("expected Forbidden refusal, got %v", err)
		}
	}

	if err := eng.StartAnywayFromBrowser(ctx, acctID, runB); err != nil {
		t.Fatalf("StartAnywayFromBrowser: %v", err)
	}
	if got := depRunStatus(t, d, runB); got != workflow.StartingOrchestrator {
		t.Fatalf("runB status after StartAnyway = %q, want %q", got, workflow.StartingOrchestrator)
	}

	runC, err := eng.StartRun(ctx, acctID, wfID, "Upstream C", "")
	if err != nil {
		t.Fatalf("start C: %v", err)
	}
	runD, err := eng.StartRunWithDependencies(ctx, acctID, wfID, "Dependent D", "", []string{runC}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatalf("start D: %v", err)
	}
	if err := eng.Cancel(ctx, acctID, runC); err != nil {
		t.Fatalf("cancel C: %v", err)
	}
	if got := depRunStatus(t, d, runD); got != workflow.DependencyBlocked {
		t.Fatalf("runD status after C canceled = %q, want %q", got, workflow.DependencyBlocked)
	}
	if err := eng.Cancel(ctx, acctID, runD); err != nil {
		t.Fatalf("cancel blocked D: %v", err)
	}
	if got := depRunStatus(t, d, runD); got != workflow.Canceled {
		t.Fatalf("runD status after cancel = %q, want %q", got, workflow.Canceled)
	}
}

func TestWorkflowDependencyCycleRejected(t *testing.T) {
	t.Parallel()
	eng, _, _, acct, wfID, _, _ := depEngineFixture(t)
	acctID := acct.ID
	ctx := t.Context()

	runZ, err := eng.StartRun(ctx, acctID, wfID, "Z", "")
	if err != nil {
		t.Fatalf("start Z: %v", err)
	}
	// A waits on Z, so it is still waiting_dependency and may take more dependencies.
	runA, err := eng.StartRunWithDependencies(ctx, acctID, wfID, "A", "", []string{runZ}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatalf("start A: %v", err)
	}
	if err := eng.AddRunDependencies(ctx, acctID, runA, []string{runA}, workflow.DependencyOnSuccess); err == nil {
		t.Fatalf("expected self-dependency to be rejected")
	}

	runB, err := eng.StartRunWithDependencies(ctx, acctID, wfID, "B", "", []string{runA}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatalf("start B: %v", err)
	}
	runC, err := eng.StartRunWithDependencies(ctx, acctID, wfID, "C", "", []string{runB}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatalf("start C: %v", err)
	}

	if err := eng.AddRunDependencies(ctx, acctID, runA, []string{runC}, workflow.DependencyOnSuccess); err == nil {
		t.Fatalf("expected cycle A -> C -> B -> A to be rejected")
	} else if !strings.Contains(strings.ToLower(err.Error()), "cycle") {
		t.Fatalf("expected cycle error message, got: %v", err)
	}
}

// A run already released into admission (queued, starting, running...) never re-checks its
// dependencies, so adding one would record an edge that cannot hold it back. It is refused.
func TestWorkflowDependencyAddRefusedOnReleasedRun(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, wfID, _, _ := depEngineFixture(t)
	acctID := acct.ID
	ctx := t.Context()

	runA, err := eng.StartRun(ctx, acctID, wfID, "A", "")
	if err != nil {
		t.Fatalf("start A: %v", err)
	}
	runB, err := eng.StartRun(ctx, acctID, wfID, "B", "")
	if err != nil {
		t.Fatalf("start B: %v", err)
	}
	err = eng.AddRunDependencies(ctx, acctID, runB, []string{runA}, workflow.DependencyOnSuccess)
	var ref *workflow.Refusal
	if !errors.As(err, &ref) || !ref.Conflict {
		t.Fatalf("add dependency to released run B: err = %v, want a conflict refusal", err)
	}
	var n int
	if err := d.Owner.QueryRow(ctx, "SELECT count(*) FROM workflow_run_dependencies WHERE run_id = $1", runB).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("released run B has %d dependency rows, want 0", n)
	}
}

func TestWorkflowDependencyQueueSeparationAndStartTimeRevalidation(t *testing.T) {
	t.Parallel()
	eng, d, store, acct, wfID, _, _ := depEngineFixture(t)
	acctID := acct.ID
	ctx := t.Context()

	depEnrollHost(t, store, acct, "host-2")
	now := eng.Now()
	reg := fleet.New(d.Owner)
	if err := reg.Record(ctx, hostclient.Report{
		Name:        "host-2",
		CollectedAt: now,
		Paseo:       hostclient.PaseoStatus{Connected: true, Providers: workflowCatalog()},
	}, now); err != nil {
		t.Fatalf("report host-2: %v", err)
	}

	defHost2 := workflow.Definition{
		Host:    "host-2",
		Trigger: workflow.TriggerTask,
		Project: workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/new-app"},
		Orchestrator: workflow.Orchestrator{
			Provider:     "claude",
			Model:        "claude-opus-4-6",
			Instructions: "Work in new-app.",
		},
		Steps: []workflow.Step{{ID: "work", Kind: workflow.KindStep, Title: "Work", Instructions: "Do work."}},
	}
	wfHost2, err := eng.CreateWorkflow(ctx, acctID, "Host2 Work", "Needs new-app", defHost2)
	if err != nil {
		t.Fatalf("create host-2 workflow: %v", err)
	}

	runA, err := eng.StartRun(ctx, acctID, wfID, "Set up new-app on host-2", "")
	if err != nil {
		t.Fatalf("start A: %v", err)
	}

	propB, err := eng.Propose(ctx, acctID, "host:host-1", workflow.ProposalRequest{
		Operation: "run", WorkflowID: wfHost2, Input: "Build feature in new-app", Summary: "Work on new-app",
		Host: "host-2", DependsOn: []string{runA},
	})
	if err != nil {
		t.Fatalf("propose B before repo exists: %v", err)
	}
	if err := eng.Decide(ctx, acctID, propB, "approve"); err != nil {
		t.Fatalf("approve B before repo exists: %v", err)
	}
	var runB string
	_ = d.Owner.QueryRow(ctx, "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propB).Scan(&runB)
	if got := depRunStatus(t, d, runB); got != workflow.WaitingDependency {
		t.Fatalf("runB status = %q, want %q", got, workflow.WaitingDependency)
	}

	if err := reg.Record(ctx, hostclient.Report{
		Name:        "host-2",
		CollectedAt: now,
		Paseo: hostclient.PaseoStatus{
			Connected: true,
			Providers: workflowCatalog(),
			Projects:  []hostclient.Project{{ID: "p2", Name: "new-app", Kind: "git", Directory: "/w/new-app"}},
		},
	}, now); err != nil {
		t.Fatalf("report host-2 with repo: %v", err)
	}
	cpuHigh := 92.0
	if _, err := d.Owner.Exec(ctx, `INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('host-2', $1, 6, 8, $2, 1.0, 17179869184, 8589934592)`, now, cpuHigh); err != nil {
		t.Fatalf("insert host_minutes: %v", err)
	}

	depCompleteRun(t, eng, d, "host-1", runA, "Cloned /w/new-app on host-2.")
	if got := depRunStatus(t, d, runB); got != workflow.Queued {
		t.Fatalf("runB status after A succeeded on busy host = %q, want %q", got, workflow.Queued)
	}

	if _, err := d.Owner.Exec(ctx, `UPDATE host_minutes SET cpu_avg_pct = 20.0 WHERE host = 'host-2'`); err != nil {
		t.Fatalf("update host_minutes: %v", err)
	}
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatalf("StartQueued: %v", err)
	}
	if got := depRunStatus(t, d, runB); got != workflow.StartingOrchestrator {
		t.Fatalf("runB status after capacity opened = %q, want %q", got, workflow.StartingOrchestrator)
	}
}

func TestWorkflowDependencyRejectedProposalAndStartTimeValidationFailure(t *testing.T) {
	t.Parallel()
	eng, d, store, acct, wfID, push, notif := depEngineFixture(t)
	acctID := acct.ID
	ctx := t.Context()

	propA, err := eng.Propose(ctx, acctID, "host:host-1", workflow.ProposalRequest{
		Operation: "run", WorkflowID: wfID, Input: "Proposed upstream A", Summary: "Upstream A",
	})
	if err != nil {
		t.Fatalf("propose A: %v", err)
	}
	runB, err := eng.StartRunWithDependencies(ctx, acctID, wfID, "Dependent B on propA", "", []string{propA}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatalf("start B: %v", err)
	}
	if got := depRunStatus(t, d, runB); got != workflow.WaitingDependency {
		t.Fatalf("runB status = %q, want %q", got, workflow.WaitingDependency)
	}
	if err := eng.DecideWithReason(ctx, acctID, propA, "reject", "not needed"); err != nil {
		t.Fatalf("reject propA: %v", err)
	}
	if got := depRunStatus(t, d, runB); got != workflow.DependencyBlocked {
		t.Fatalf("runB status after propA rejected = %q, want %q", got, workflow.DependencyBlocked)
	}
	push.mu.Lock()
	gotP := len(push.msgs)
	push.mu.Unlock()
	if gotP == 0 || len(notif.Snapshot()) == 0 {
		t.Fatalf("expected push (%d) and PDW (%d) notifications for rejected proposal dependency", gotP, len(notif.Snapshot()))
	}

	depEnrollHost(t, store, acct, "host-2")
	now := eng.Now()
	// host-2 reports a repository, but not the one the run needs: that fails at once. (A host that
	// reports none at all is not ready yet, and is waited for: start_validation_retry_test.go.)
	if err := fleet.New(d.Owner).Record(ctx, hostclient.Report{
		Name:        "host-2",
		CollectedAt: now,
		Paseo: hostclient.PaseoStatus{Connected: true, Providers: workflowCatalog(),
			Projects: []hostclient.Project{{ID: "p9", Name: "other", Kind: "git", Directory: "/w/other"}}},
	}, now); err != nil {
		t.Fatalf("report host-2: %v", err)
	}
	defMissing := workflow.Definition{
		Host:    "host-2",
		Trigger: workflow.TriggerTask,
		Project: workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/never-created"},
		Orchestrator: workflow.Orchestrator{
			Provider:     "claude",
			Model:        "claude-opus-4-6",
			Instructions: "Work.",
		},
		Steps: []workflow.Step{{ID: "work", Kind: workflow.KindStep, Title: "Work", Instructions: "Do work."}},
	}
	wfMissing, err := eng.CreateWorkflow(ctx, acctID, "Missing Repo WF", "desc", defMissing)
	if err != nil {
		t.Fatalf("create workflow: %v", err)
	}
	runUp, err := eng.StartRun(ctx, acctID, wfID, "Upstream setup", "")
	if err != nil {
		t.Fatalf("start upstream: %v", err)
	}
	runDown, err := eng.StartRunWithDependencies(ctx, acctID, wfMissing, "Needs repo", "", []string{runUp}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatalf("start downstream: %v", err)
	}
	depCompleteRun(t, eng, d, "host-1", runUp, "Finished without creating repo.")
	if got := depRunStatus(t, d, runDown); got != workflow.Failed {
		t.Fatalf("runDown status when repo still missing = %q, want %q", got, workflow.Failed)
	}
	var errMsg string
	_ = d.Owner.QueryRow(ctx, "SELECT error FROM workflow_runs WHERE id = $1", runDown).Scan(&errMsg)
	if !strings.Contains(errMsg, "/w/never-created") {
		t.Fatalf("runDown error = %q, want missing repo path", errMsg)
	}
}

func TestWorkflowDependencyMapModeTreeSourceReleaseAndStartAnyway(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, wfID, _, _ := depEngineFixture(t)
	acctID := acct.ID
	ctx := t.Context()

	const (
		commitMain = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		cRoot      = "10000000-0000-4000-8000-000000000001"
		cAlpha     = "10000000-0000-4000-8000-000000000010"
		cAlphaLeaf = "10000000-0000-4000-8000-000000000011"
		gitOutline = `- Contracts <!-- id:10000000-0000-4000-8000-000000000001 -->
  - Alpha <!-- id:10000000-0000-4000-8000-000000000010 -->
    - Alpha leaf <!-- id:10000000-0000-4000-8000-000000000011 -->
`
	)

	reg := fleet.New(d.Owner)
	now := eng.Now()
	if err := reg.Record(ctx, hostclient.Report{
		Name:        "host-1",
		CollectedAt: now,
		Paseo: hostclient.PaseoStatus{
			Connected: true,
			Providers: workflowCatalog(),
			Projects: []hostclient.Project{
				{ID: "p1", Name: "app", Kind: "git", Directory: "/w/app"},
				{ID: "p2", Name: "alpha", Kind: "git", Directory: "/w/alpha"},
				{ID: "p3", Name: "contracts", Kind: "git", Directory: "/w/demo-contracts"},
			},
		},
	}, now); err != nil {
		t.Fatalf("report host-1 repos: %v", err)
	}

	stopHost := make(chan struct{})
	defer close(stopHost)
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopHost:
				return
			case <-tick.C:
				rows, err := d.Owner.Query(ctx, `SELECT id::text, args FROM commands WHERE host = 'host-1' AND kind = $1 AND status = 'queued'`, hostclient.ReadGitFileKind)
				if err != nil {
					continue
				}
				type item struct {
					id   string
					args []byte
				}
				var items []item
				for rows.Next() {
					var it item
					if rows.Scan(&it.id, &it.args) == nil {
						items = append(items, it)
					}
				}
				rows.Close()
				for _, it := range items {
					var a hostclient.ReadGitFileArgs
					_ = json.Unmarshal(it.args, &a)
					if a.Directory == "/w/demo-contracts" && a.Path == "outliner/outline.md" && a.Commit == commitMain {
						res, _ := json.Marshal(hostclient.CommandResult{Content: gitOutline})
						_ = reg.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: it.id, Status: hostclient.CommandSucceeded, Result: res}, time.Now())
					} else {
						_ = reg.UpdateCommand(ctx, "host-1", hostclient.CommandUpdate{ID: it.id, Status: hostclient.CommandFailed, Error: "unknown commit"}, time.Now())
					}
				}
			}
		}
	}()

	mapDef := workflow.Definition{
		Host:    "host-1",
		Trigger: workflow.TriggerTask,
		Project: workflow.Project{
			Mode: workflow.ProjectMap,
			Routes: []workflow.ProjectRoute{
				{Slug: "org/alpha", Directory: "/w/alpha", Keys: []string{cAlpha}},
			},
			TreeSource: &workflow.ProjectTreeSource{
				Directory: "/w/demo-contracts",
				Path:      "outliner/outline.md",
			},
		},
		Orchestrator: workflow.Orchestrator{
			Provider:     "claude",
			Model:        "claude-opus-4-6",
			Instructions: "Orchestrate mapped work.",
		},
		Steps: []workflow.Step{{ID: "work", Kind: workflow.KindStep, Title: "Work", Instructions: "Work in {{repo}}."}},
	}
	wfMapID, err := eng.CreateWorkflow(ctx, acctID, "Mapped Tree WF", "desc", mapDef)
	if err != nil {
		t.Fatalf("create map workflow: %v", err)
	}

	mappedInput := "---\ncontract_ids:\n  - " + cAlphaLeaf + "\noutline_commit_sha: " + commitMain + "\ncontract_tree:\n  - id: " + cRoot + "\n    children:\n      - id: " + cAlpha + "\n        children:\n          - id: " + cAlphaLeaf + "\n---\nFix alpha leaf.\n"

	// Case 1: Proposal with unsatisfied dependency -> wait -> upstream completes -> auto-releases and starts!
	runA, err := eng.StartRun(ctx, acctID, wfID, "Upstream setup A", "")
	if err != nil {
		t.Fatalf("start A: %v", err)
	}
	propB, err := eng.Propose(ctx, acctID, "host:host-1", workflow.ProposalRequest{
		Operation: "run", WorkflowID: wfMapID, Input: mappedInput, Summary: "Mapped dependent B",
		DependsOn: []string{runA},
	})
	if err != nil {
		t.Fatalf("propose B: %v", err)
	}
	if err := eng.Decide(ctx, acctID, propB, "approve"); err != nil {
		t.Fatalf("approve B: %v", err)
	}
	var runB string
	_ = d.Owner.QueryRow(ctx, "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propB).Scan(&runB)
	if got := depRunStatus(t, d, runB); got != workflow.WaitingDependency {
		t.Fatalf("runB status = %q, want %q", got, workflow.WaitingDependency)
	}

	depCompleteRun(t, eng, d, "host-1", runA, "A done")
	if got := depRunStatus(t, d, runB); got != workflow.StartingOrchestrator {
		var errMsg string
		_ = d.Owner.QueryRow(ctx, "SELECT error FROM workflow_runs WHERE id=$1", runB).Scan(&errMsg)
		t.Fatalf("runB status after A succeeded = %q (error=%q), want %q", got, errMsg, workflow.StartingOrchestrator)
	}
	var repoB string
	_ = d.Owner.QueryRow(ctx, "SELECT repo FROM workflow_runs WHERE id=$1", runB).Scan(&repoB)
	if repoB != "/w/alpha" {
		t.Fatalf("runB repo = %q, want /w/alpha", repoB)
	}

	// Case 2: Already-satisfied dependency at proposal approval time -> starts cleanly!
	propC, err := eng.Propose(ctx, acctID, "host:host-1", workflow.ProposalRequest{
		Operation: "run", WorkflowID: wfMapID, Input: mappedInput, Summary: "Mapped already satisfied C",
		DependsOn: []string{runA},
	})
	if err != nil {
		t.Fatalf("propose C: %v", err)
	}
	if err := eng.Decide(ctx, acctID, propC, "approve"); err != nil {
		t.Fatalf("approve C: %v", err)
	}
	var runC string
	_ = d.Owner.QueryRow(ctx, "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propC).Scan(&runC)
	if got := depRunStatus(t, d, runC); got != workflow.StartingOrchestrator {
		var errMsg string
		_ = d.Owner.QueryRow(ctx, "SELECT error FROM workflow_runs WHERE id=$1", runC).Scan(&errMsg)
		t.Fatalf("runC status (already satisfied at approval) = %q (error=%q), want %q", got, errMsg, workflow.StartingOrchestrator)
	}

	// Case 3: Blocked dependency -> human StartAnywayFromBrowser fetches verified tree and starts!
	runFailUp, err := eng.StartRun(ctx, acctID, wfID, "Upstream that fails", "")
	if err != nil {
		t.Fatalf("start runFailUp: %v", err)
	}
	runD, err := eng.StartRunWithDependencies(ctx, acctID, wfMapID, mappedInput, "", []string{runFailUp}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatalf("start D: %v", err)
	}
	depFailRun(t, eng, d, "host-1", runFailUp, "boom")
	if got := depRunStatus(t, d, runD); got != workflow.DependencyBlocked {
		t.Fatalf("runD status = %q, want %q", got, workflow.DependencyBlocked)
	}
	if err := eng.StartAnywayFromBrowser(ctx, acctID, runD); err != nil {
		t.Fatalf("StartAnywayFromBrowser D: %v", err)
	}
	if got := depRunStatus(t, d, runD); got != workflow.StartingOrchestrator {
		var errMsg string
		_ = d.Owner.QueryRow(ctx, "SELECT error FROM workflow_runs WHERE id=$1", runD).Scan(&errMsg)
		t.Fatalf("runD status after StartAnyway = %q (error=%q), want %q", got, errMsg, workflow.StartingOrchestrator)
	}
}
