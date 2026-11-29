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
