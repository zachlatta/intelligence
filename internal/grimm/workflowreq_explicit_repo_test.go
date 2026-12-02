package grimm

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func matchModeTwoRepoRig(t *testing.T) (*rig, *workflow.Engine, string, string) {
	t.Helper()
	r := newRig(t)
	ctx := t.Context()
	r.projects = []hostclient.Project{
		{ID: "p-desk", Name: "desk", Kind: "git", Directory: "/w/desk"},
		{ID: "p-intel", Name: "intelligence", Kind: "git", Directory: "/w/intel"},
	}
	r.report()
	r.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = now()`)

	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "claude"
	def.Orchestrator.Model = "claude-opus-5-5"
	def.Orchestrator.Thinking = "medium"
	def.Project = workflow.Project{
		Mode:         workflow.ProjectMatch,
		Provider:     "claude",
		Model:        "claude-opus-5-5",
		Thinking:     "medium",
		Instructions: "Find the repository.",
	}
	def.Steps = []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build it"}}
	wfID, err := wf.CreateWorkflow(ctx, r.acct, "Factory Task", "Match workflow", def)
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	sid := r.ready()
	r.setAgent("mgr", "idle")
	return r, wf, wfID, sid
}

func TestGrimmExplicitRepoSkipsProjectFinderEvenWhenBriefNamesAnotherRepo(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := matchModeTwoRepoRig(t)
	ctx := t.Context()

	// Grimm requests a run with explicit --repo /w/intel, while the brief text heavily mentions desk (/w/desk).
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Repo:     "/w/intel",
		Summary:  "Fix explicit repo routing",
		Text:     "A request was started in /w/desk worktree because the brief mentioned desk; update desk notes and fix routing.",
	}); err != nil {
		t.Fatalf("AgentCall request: %v", err)
	}

	var propID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_run_status WHERE session_id = $1 ORDER BY created_at DESC LIMIT 1`, sid).Scan(&propID); err != nil {
		t.Fatalf("read proposal: %v", err)
	}

	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatalf("approve: %v", err)
	}

	var runID, status, repo string
	var projectSelected bool
	var projectCmd *string
	var pendingCmd string
	if err := r.d.Owner.QueryRow(ctx, `SELECT r.id::text, r.status, r.repo, r.project_selected, r.project_command::text, coalesce(r.pending_command::text, '')
		FROM workflow_proposals p JOIN workflow_runs r ON r.id = p.started_run_id
		WHERE p.id = $1`, propID).Scan(&runID, &status, &repo, &projectSelected, &projectCmd, &pendingCmd); err != nil {
		t.Fatalf("query started run: %v", err)
	}
	if status != workflow.StartingOrchestrator {
		t.Fatalf("run %s status = %q, want %q (project finder must be skipped when --repo is explicit)", runID, status, workflow.StartingOrchestrator)
	}
	if !projectSelected || repo != "/w/intel" {
		t.Fatalf("run %s project_selected=%v repo=%q, want true /w/intel", runID, projectSelected, repo)
	}
	if projectCmd != nil {
		t.Fatalf("run %s project_command = %q, want NULL (no finder command queued)", runID, *projectCmd)
	}

	var kind string
	var rawArgs []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT kind, args FROM commands WHERE id = $1`, pendingCmd).Scan(&kind, &rawArgs); err != nil {
		t.Fatalf("query pending command: %v", err)
	}
	if kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("pending command kind = %q, want %q", kind, hostclient.CreateWorkspaceKind)
	}
	var wsArgs hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(rawArgs, &wsArgs); err != nil {
		t.Fatalf("unmarshal create_workspace args: %v", err)
	}
	if wsArgs.Cwd != "/w/intel" || !wsArgs.Worktree {
		t.Fatalf("create_workspace cwd=%q worktree=%v, want /w/intel true", wsArgs.Cwd, wsArgs.Worktree)
	}
}

func TestGrimmNoExplicitRepoUsesProjectFinder(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := matchModeTwoRepoRig(t)
	ctx := t.Context()

	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Summary:  "General task without explicit repo",
		Text:     "Investigate the desk notes and update the right project.",
	}); err != nil {
		t.Fatalf("AgentCall request: %v", err)
	}

	var propID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_run_status WHERE session_id = $1 ORDER BY created_at DESC LIMIT 1`, sid).Scan(&propID); err != nil {
		t.Fatalf("read proposal: %v", err)
	}
	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatalf("approve: %v", err)
	}

	var status, repo string
	var projectSelected bool
	var projectCmd *string
	if err := r.d.Owner.QueryRow(ctx, `SELECT r.status, r.repo, r.project_selected, r.project_command::text
		FROM workflow_proposals p JOIN workflow_runs r ON r.id = p.started_run_id
		WHERE p.id = $1`, propID).Scan(&status, &repo, &projectSelected, &projectCmd); err != nil {
		t.Fatalf("query started run: %v", err)
	}
	if status != workflow.FindingProject {
		t.Fatalf("status = %q, want %q when no explicit repo is given", status, workflow.FindingProject)
	}
	if projectSelected || repo != "" {
		t.Fatalf("project_selected=%v repo=%q, want false empty", projectSelected, repo)
	}
	if projectCmd == nil {
		t.Fatalf("project_command is NULL, want finder command queued")
	}
}

func TestGrimmEditProposalRepoControlsFinderSkip(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := matchModeTwoRepoRig(t)
	ctx := t.Context()

	// Case 1: Requested with --repo /w/intel, then human clears repo -> uses project finder.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Repo:     "/w/intel",
		Summary:  "Task 1",
		Text:     "Mentions /w/desk in body",
	}); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	var prop1 string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_run_status WHERE session_id = $1 ORDER BY created_at DESC LIMIT 1`, sid).Scan(&prop1); err != nil {
		t.Fatalf("read prop1: %v", err)
	}
	empty := ""
	if err := r.s.UpdateWorkflowRequest(ctx, r.acct, sid, prop1, WorkflowRequestEdit{
		Summary: "Task 1 cleared",
		Input:   "Repo: /w/intel\n\nMentions /w/desk in body",
		Repo:    &empty,
	}); err != nil {
		t.Fatalf("clear repo: %v", err)
	}
	if err := wf.Decide(ctx, r.acct, prop1, "approve"); err != nil {
		t.Fatalf("approve prop1: %v", err)
	}
	var status1 string
	var selected1 bool
	if err := r.d.Owner.QueryRow(ctx, `SELECT r.status, r.project_selected FROM workflow_proposals p JOIN workflow_runs r ON r.id = p.started_run_id WHERE p.id = $1`, prop1).Scan(&status1, &selected1); err != nil {
		t.Fatalf("query run1: %v", err)
	}
	if status1 != workflow.FindingProject || selected1 {
		t.Fatalf("cleared repo run: status=%q selected=%v, want finding_project false", status1, selected1)
	}

	// Case 2: Requested without --repo, then human sets repo=/w/intel -> skips project finder.
	r.later(time.Second)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Summary:  "Task 2",
		Text:     "Mentions /w/desk in body",
	}); err != nil {
		t.Fatalf("request 2: %v", err)
	}
	var prop2 string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_run_status WHERE session_id = $1 ORDER BY created_at DESC LIMIT 1`, sid).Scan(&prop2); err != nil {
		t.Fatalf("read prop2: %v", err)
	}
	intel := "/w/intel"
	if err := r.s.UpdateWorkflowRequest(ctx, r.acct, sid, prop2, WorkflowRequestEdit{
		Summary: "Task 2 pinned",
		Input:   "Mentions /w/desk in body",
		Repo:    &intel,
	}); err != nil {
		t.Fatalf("set repo: %v", err)
	}
	if err := wf.Decide(ctx, r.acct, prop2, "approve"); err != nil {
		t.Fatalf("approve prop2: %v", err)
	}
	var status2, repo2 string
	var selected2 bool
	if err := r.d.Owner.QueryRow(ctx, `SELECT r.status, r.repo, r.project_selected FROM workflow_proposals p JOIN workflow_runs r ON r.id = p.started_run_id WHERE p.id = $1`, prop2).Scan(&status2, &repo2, &selected2); err != nil {
		t.Fatalf("query run2: %v", err)
	}
	if status2 != workflow.StartingOrchestrator || !selected2 || repo2 != "/w/intel" {
		t.Fatalf("pinned repo run: status=%q selected=%v repo=%q, want starting true /w/intel", status2, selected2, repo2)
	}
}

func TestGrimmExplicitRepoNotReportedOnHostIsRefused(t *testing.T) {
	t.Parallel()
	r, _, _, _ := matchModeTwoRepoRig(t)
	ctx := t.Context()

	_, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Repo:     "/w/does-not-exist",
		Summary:  "Bad repo",
		Text:     "Do something",
	})
	if err == nil || !strings.Contains(err.Error(), "/w/does-not-exist") {
		t.Fatalf("err = %v, want refusal naming /w/does-not-exist", err)
	}
}

// proseRepoInput starts with a "Repo:" line whose value is prose, not a reported directory
// (as on 2026-12-01, when such a line failed approvals and released runs).
const proseRepoInput = "Repo: example/notes (extra prose)\n\nFix the backup job."

func latestProposal(t *testing.T, r *rig, sid string) string {
	t.Helper()
	var propID string
	if err := r.d.Owner.QueryRow(t.Context(), `SELECT proposal_id::text FROM grimm_workflow_run_status WHERE session_id = $1 ORDER BY created_at DESC LIMIT 1`, sid).Scan(&propID); err != nil {
		t.Fatalf("read proposal: %v", err)
	}
	return propID
}

func startedRun(t *testing.T, r *rig, propID string) (id, status, repo, errText string) {
	t.Helper()
	if err := r.d.Owner.QueryRow(t.Context(), `SELECT r.id::text, r.status, r.repo, coalesce(r.error, '')
		FROM workflow_proposals p JOIN workflow_runs r ON r.id = p.started_run_id WHERE p.id = $1`, propID).Scan(&id, &status, &repo, &errText); err != nil {
		t.Fatalf("query started run: %v", err)
	}
	return id, status, repo, errText
}

func TestGrimmProseRepoLineIsNotStoredAndApprovalUsesFinder(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := matchModeTwoRepoRig(t)
	ctx := t.Context()
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Summary: "Prose repo line", Text: proseRepoInput,
	}); err != nil {
		t.Fatalf("AgentCall request: %v", err)
	}
	propID := latestProposal(t, r, sid)
	var grimmRepo, propRepo string
	if err := r.d.Owner.QueryRow(ctx, `SELECT coalesce(g.repo, ''), p.repo FROM grimm_workflow_runs g JOIN workflow_proposals p ON p.id = g.proposal_id
		WHERE g.proposal_id = $1`, propID).Scan(&grimmRepo, &propRepo); err != nil {
		t.Fatalf("read stored repo: %v", err)
	}
	if grimmRepo != "" || propRepo != "" {
		t.Fatalf("stored repo grimm=%q proposal=%q, want both empty for an unreported Repo: line", grimmRepo, propRepo)
	}
	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, status, _, _ := startedRun(t, r, propID); status != workflow.FindingProject {
		t.Fatalf("status = %q, want %q", status, workflow.FindingProject)
	}
}

func TestGrimmReportedRepoLineIsStillStored(t *testing.T) {
	t.Parallel()
	r, _, _, sid := matchModeTwoRepoRig(t)
	ctx := t.Context()
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Summary: "Reported repo line", Text: "Repo: /w/intel\n\nFix it.",
	}); err != nil {
		t.Fatalf("AgentCall request: %v", err)
	}
	propID := latestProposal(t, r, sid)
	var grimmRepo string
	if err := r.d.Owner.QueryRow(ctx, `SELECT coalesce(repo, '') FROM grimm_workflow_runs WHERE proposal_id = $1`, propID).Scan(&grimmRepo); err != nil {
		t.Fatalf("read stored repo: %v", err)
	}
	if grimmRepo != "/w/intel" {
		t.Fatalf("grimm repo = %q, want /w/intel", grimmRepo)
	}
}

func TestGrimmStoredProseRepoIsNotPromotedOnApproval(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := matchModeTwoRepoRig(t)
	ctx := t.Context()
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Summary: "Legacy prose repo", Text: proseRepoInput,
	}); err != nil {
		t.Fatalf("AgentCall request: %v", err)
	}
	propID := latestProposal(t, r, sid)
	// A row stored before the fix still carries the prose.
	r.exec(`UPDATE grimm_workflow_runs SET repo = 'example/notes (extra prose)' WHERE proposal_id = $1`, propID)
	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, status, _, _ := startedRun(t, r, propID); status != workflow.FindingProject {
		t.Fatalf("status = %q, want %q", status, workflow.FindingProject)
	}
}

// releaseAfterUpstream approves propID (which waits on upstream), marks upstream succeeded and
// reconciles dependencies, returning the released run's status and error.
func releaseAfterUpstream(t *testing.T, r *rig, wf *workflow.Engine, propID, upstream string) (status, errText string) {
	t.Helper()
	ctx := t.Context()
	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	id, status, _, _ := startedRun(t, r, propID)
	if status != workflow.WaitingDependency {
		t.Fatalf("status before release = %q, want %q", status, workflow.WaitingDependency)
	}
	r.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, upstream)
	if err := wf.ReconcileDependencies(ctx); err != nil {
		t.Fatalf("ReconcileDependencies: %v", err)
	}
	_, status, _, errText = startedRun(t, r, propID)
	_ = id
	return status, errText
}

func TestGrimmProseRepoLineAfterDependencyFallsThroughToFinder(t *testing.T) {
	t.Parallel()
	r, wf, wfID, sid := matchModeTwoRepoRig(t)
	ctx := t.Context()
	upstream, err := wf.StartRun(ctx, r.acct, wfID, "Upstream work", "")
	if err != nil {
		t.Fatalf("start upstream: %v", err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Summary: "Prose repo after", Text: proseRepoInput, After: []string{upstream},
	}); err != nil {
		t.Fatalf("AgentCall request: %v", err)
	}
	propID := latestProposal(t, r, sid)
	status, errText := releaseAfterUpstream(t, r, wf, propID, upstream)
	if status != workflow.FindingProject {
		t.Fatalf("released status = %q (error %q), want %q", status, errText, workflow.FindingProject)
	}
}

func TestGrimmExplicitMissingRepoListsReportedRepos(t *testing.T) {
	t.Parallel()
	r, _, _, _ := matchModeTwoRepoRig(t)
	_, err := r.s.AgentCall(t.Context(), nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Repo: "/missing", Summary: "Bad repo", Text: "Do something",
	})
	if err == nil {
		t.Fatal("request with an unreported --repo succeeded, want refusal")
	}
	for _, want := range []string{"/missing", "/w/desk", "/w/intel"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to name %s", err, want)
		}
	}
}

func TestGrimmExplicitMissingRepoAfterDependencyFailsWithReportedRepos(t *testing.T) {
	t.Parallel()
	r, wf, wfID, sid := matchModeTwoRepoRig(t)
	ctx := t.Context()
	upstream, err := wf.StartRun(ctx, r.acct, wfID, "Upstream work", "")
	if err != nil {
		t.Fatalf("start upstream: %v", err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Repo: "/missing", Summary: "Bad repo after", Text: "Do something", After: []string{upstream},
	}); err != nil {
		t.Fatalf("AgentCall request: %v", err)
	}
	propID := latestProposal(t, r, sid)
	status, errText := releaseAfterUpstream(t, r, wf, propID, upstream)
	if status != workflow.Failed {
		t.Fatalf("released status = %q, want %q", status, workflow.Failed)
	}
	for _, want := range []string{"start-time validation failed", "/missing", "/w/desk", "/w/intel"} {
		if !strings.Contains(errText, want) {
			t.Fatalf("error = %q, want it to name %s", errText, want)
		}
	}
}
