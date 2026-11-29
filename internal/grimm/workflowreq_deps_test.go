package grimm

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type spyDepPush struct {
	mu   sync.Mutex
	msgs []webpush.Message
}

func (s *spyDepPush) SendAccount(_ context.Context, _ int64, msg webpush.Message) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msg)
	return 1, 0, nil
}

func TestParseCLIWorkflowRequestAfterFlags(t *testing.T) {
	t.Parallel()
	call, err := ParseCLI([]string{
		"ctl", "workflow", "request",
		"--workflow", "Factory Task",
		"--after", "4f26ce01",
		"--after", "932e56a1",
		"--after-condition", "on_any_finish",
		"--host", "host-2",
		"--repo", "/w/app-next",
		"Build the dependent feature",
	}, nil)
	if err != nil {
		t.Fatalf("ParseCLI: %v", err)
	}
	if call.Verb != "workflow" || len(call.Args) != 1 || call.Args[0] != "request" {
		t.Fatalf("unexpected verb/args: %+v", call)
	}
	wantAfter := []string{"4f26ce01", "932e56a1"}
	if !slices.Equal(call.After, wantAfter) {
		t.Fatalf("After = %v, want %v", call.After, wantAfter)
	}
	if call.AfterCondition != "on_any_finish" {
		t.Fatalf("AfterCondition = %q, want on_any_finish", call.AfterCondition)
	}
	if call.Host != "host-2" || call.Repo != "/w/app-next" {
		t.Fatalf("Host=%q Repo=%q", call.Host, call.Repo)
	}
	if call.Text != "Build the dependent feature" {
		t.Fatalf("Text = %q", call.Text)
	}

	// Missing value for --after returns an error.
	if _, err := ParseCLI([]string{"ctl", "workflow", "request", "--workflow", "Factory Task", "--after"}, nil); err == nil || !strings.Contains(err.Error(), "--after") {
		t.Fatalf("expected --after value error, got %v", err)
	}
}

func TestGrimmWorkflowRequestAfterAndDeferRepoCheck(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := hostRig(t)
	ctx := t.Context()

	// Request proposal A first.
	propA, _, _, err := requestCard(t, r, sid, Call{Text: "Set up /w/new-repo on host-2"})
	if err != nil {
		t.Fatalf("request A: %v", err)
	}

	// Request proposal B --after <prefix of A> targeting /w/new-repo on host-2 (not reported yet!).
	propB, _, out, err := requestCard(t, r, sid, Call{
		Text:           "Build feature in /w/new-repo",
		Host:           "host-2",
		Repo:           "/w/new-repo",
		After:          []string{propA[:8]},
		AfterCondition: "on_success",
	})
	if err != nil {
		t.Fatalf("request B with --after: %v", err)
	}
	if !strings.Contains(out, propA[:8]) || !strings.Contains(out, "on_success") {
		t.Fatalf("output missing dependency note: %s", out)
	}

	// Verify grimm_workflow_run_status exposes dependencies on B and dependents on A.
	var depsB, dependentsA string
	if err := r.d.Owner.QueryRow(ctx, `SELECT dependencies::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, propB).Scan(&depsB); err != nil {
		t.Fatalf("query depsB: %v", err)
	}
	if !strings.Contains(depsB, propA) {
		t.Fatalf("depsB = %s, want %s", depsB, propA)
	}
	if err := r.d.Owner.QueryRow(ctx, `SELECT dependents::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, propA).Scan(&dependentsA); err != nil {
		t.Fatalf("query dependentsA: %v", err)
	}
	if !strings.Contains(dependentsA, propB) {
		t.Fatalf("dependentsA = %s, want %s", dependentsA, propB)
	}

	// Approve both A and B; B enters waiting_dependency.
	if err := wf.Decide(ctx, r.acct, propA, "approve"); err != nil {
		t.Fatalf("approve A: %v", err)
	}
	if err := wf.Decide(ctx, r.acct, propB, "approve"); err != nil {
		t.Fatalf("approve B: %v", err)
	}
	var runStatusB string
	if err := r.d.Owner.QueryRow(ctx, `SELECT run_status FROM grimm_workflow_run_status WHERE proposal_id = $1`, propB).Scan(&runStatusB); err != nil {
		t.Fatalf("query runStatusB: %v", err)
	}
	if runStatusB != "waiting_dependency" {
		t.Fatalf("runStatusB = %q, want waiting_dependency", runStatusB)
	}
}

func TestGrimmMatchModeAfterWithRepoRevalidatesAtStart(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := hostRig(t)
	ctx := t.Context()
	push := &spyDepPush{}
	wf.Push = push

	// Create a match-mode workflow (like Factory Task) on host-1.
	matchDef := workflow.Starting
	matchDef.Host = "host-1"
	matchDef.Orchestrator.Provider = "claude"
	matchDef.Orchestrator.Model = "claude-opus-5-5"
	matchDef.Orchestrator.Thinking = "medium"
	matchDef.Project = workflow.Project{
		Mode:         workflow.ProjectMatch,
		Provider:     "claude",
		Model:        "claude-opus-5-5",
		Thinking:     "medium",
		Instructions: "Find the repository.",
	}
	matchDef.Steps = []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build it"}}
	if _, err := wf.CreateWorkflow(ctx, r.acct, "Factory Match", "Match workflow", matchDef); err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}

	reqMatch := func(c Call) string {
		t.Helper()
		c.Verb, c.Args, c.Workflow = "workflow", []string{"request"}, "Factory Match"
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", c); err != nil {
			t.Fatalf("AgentCall request: %v", err)
		}
		var propID string
		if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_run_status WHERE session_id = $1 ORDER BY created_at DESC LIMIT 1`, sid).Scan(&propID); err != nil {
			t.Fatalf("read proposal: %v", err)
		}
		return propID
	}

	completeUpstream := func(runID string) {
		t.Helper()
		var cmdID string
		if err := r.d.Owner.QueryRow(ctx, `SELECT pending_command::text FROM workflow_runs WHERE id = $1`, runID).Scan(&cmdID); err != nil {
			t.Fatalf("pending_command: %v", err)
		}
		resBytes, _ := json.Marshal(hostclient.CommandResult{WorkspaceID: "ws-" + runID[:8], AgentID: "orch-" + runID[:8]})
		r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=now() WHERE id=$1`, cmdID, resBytes)
		if err := wf.CommandUpdated(ctx, cmdID); err != nil {
			t.Fatalf("CommandUpdated: %v", err)
		}
		if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "done", Summary: "Upstream done"}); err != nil {
			t.Fatalf("MoveRun done: %v", err)
		}
	}

	// Case 1: Missing repo on host-2 at start time -> fails cleanly and notifies!
	propA1, _, _, err := requestCard(t, r, sid, Call{Text: "Set up /w/new-repo on host-2"})
	if err != nil {
		t.Fatalf("request A1: %v", err)
	}
	propB1 := reqMatch(Call{
		Text:  "Build feature in /w/new-repo",
		Host:  "host-2",
		Repo:  "/w/new-repo",
		After: []string{propA1[:8]},
	})
	if err := wf.Decide(ctx, r.acct, propA1, "approve"); err != nil {
		t.Fatalf("approve A1: %v", err)
	}
	if err := wf.Decide(ctx, r.acct, propB1, "approve"); err != nil {
		t.Fatalf("approve B1: %v", err)
	}
	var runA1, runB1 string
	_ = r.d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id=$1`, propA1).Scan(&runA1)
	_ = r.d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id=$1`, propB1).Scan(&runB1)

	completeUpstream(runA1)

	var statusB1, errB1 string
	_ = r.d.Owner.QueryRow(ctx, `SELECT status, error FROM workflow_runs WHERE id=$1`, runB1).Scan(&statusB1, &errB1)
	if statusB1 != workflow.Failed {
		t.Fatalf("runB1 status with missing --repo = %q, want %q", statusB1, workflow.Failed)
	}
	if !strings.Contains(errB1, "/w/new-repo") || !strings.Contains(errB1, "host-2") {
		t.Fatalf("runB1 error = %q, want /w/new-repo and host-2", errB1)
	}
	push.mu.Lock()
	gotPushes := len(push.msgs)
	push.mu.Unlock()
	if gotPushes == 0 {
		t.Fatalf("expected failure push notification when requested --repo is missing at start")
	}

	// Case 2: Repo exists on host-2 by the time upstream finishes -> skips finder and starts orchestrator in /w/new-repo!
	propA2, _, _, err := requestCard(t, r, sid, Call{Text: "Set up /w/new-repo on host-2 (attempt 2)"})
	if err != nil {
		t.Fatalf("request A2: %v", err)
	}
	propB2 := reqMatch(Call{
		Text:  "Build feature in /w/new-repo",
		Host:  "host-2",
		Repo:  "/w/new-repo",
		After: []string{propA2[:8]},
	})
	if err := wf.Decide(ctx, r.acct, propA2, "approve"); err != nil {
		t.Fatalf("approve A2: %v", err)
	}
	if err := wf.Decide(ctx, r.acct, propB2, "approve"); err != nil {
		t.Fatalf("approve B2: %v", err)
	}
	var runA2, runB2 string
	_ = r.d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id=$1`, propA2).Scan(&runA2)
	_ = r.d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id=$1`, propB2).Scan(&runB2)

	// Host-2 now reports /w/new-repo.
	rep := hostclient.Report{Name: "host-2", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true,
		Projects: []hostclient.Project{{ID: "p-new", Name: "new-repo", Kind: "git", Directory: "/w/new-repo"}},
	}}
	if err := r.reg.Record(ctx, rep, time.Now()); err != nil {
		t.Fatalf("record host-2 with /w/new-repo: %v", err)
	}

	completeUpstream(runA2)

	var statusB2, errB2, repoB2 string
	var selectedB2 bool
	_ = r.d.Owner.QueryRow(ctx, `SELECT status, error, repo, project_selected FROM workflow_runs WHERE id=$1`, runB2).Scan(&statusB2, &errB2, &repoB2, &selectedB2)
	if statusB2 != workflow.StartingOrchestrator || !selectedB2 || repoB2 != "/w/new-repo" {
		t.Fatalf("runB2 when --repo exists at start: status=%q selected=%v repo=%q (error=%q), want %q true /w/new-repo", statusB2, selectedB2, repoB2, errB2, workflow.StartingOrchestrator)
	}
}
