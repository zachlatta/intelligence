package grimm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestInlineProposalEditDenyReasonPrefillAndRefusals(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := context.Background()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf

	// Register a second host and repositories so host/repo inline editing can be tested.
	r.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-2', $1, 'h2', now())`, r.acct)
	if err := r.reg.Record(ctx, hostclient.Report{
		Name: "host-2", Version: "v",
		Paseo: hostclient.PaseoStatus{
			Connected:  true,
			Workspaces: []hostclient.Workspace{{ID: "ws-other", Name: "other", Kind: "worktree", Status: "running", Directory: "/w/other-wt", ProjectRoot: "/w/other"}},
		},
	}, time.Now()); err != nil {
		t.Fatalf("record host-2: %v", err)
	}
	r.exec(`UPDATE hosts SET projects = '[{"name":"app","directory":"/w/app","isGit":true},{"name":"desk","directory":"/w/desk","isGit":true}]'::jsonb WHERE name = 'host-1'`)

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Title: "Build", Kind: workflow.KindStep, Instructions: "Build it"},
		{ID: "signoff", Title: "Sign-off", Kind: workflow.KindSignoff, RequireHumanSignoff: true, Instructions: "Wait for Zach"},
	}
	wfID, err := wf.CreateWorkflow(ctx, r.acct, "Factory Task", "Build and sign off", def)
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}

	sid := r.ready()
	r.setAgent("mgr", "idle")
	w, err := r.s.HireWorker(ctx, r.acct, sid, Hire{Role: "researcher", Name: "atlas", Task: "research"})
	if err != nil {
		t.Fatalf("HireWorker: %v", err)
	}
	var wCmd string
	_ = r.d.Owner.QueryRow(ctx, `SELECT command_id::text FROM grimm_workers WHERE session_id = $1 AND name = $2`, sid, w.Name).Scan(&wCmd)
	r.exec(`UPDATE commands SET status = 'succeeded', result = '{"agentId":"wrk-1"}' WHERE id = $1`, wCmd)
	r.reconcile(sid)

	// 1. Request a proposal with repo and verify repo is stored on grimm_workflow_runs & view.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: wfID, Summary: "Initial summary", Repo: "/w/app", Text: "Initial brief",
	}); err != nil {
		t.Fatalf("request: %v", err)
	}
	var prop1, gotRepo string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text, repo FROM grimm_workflow_run_status WHERE session_id = $1`, sid).Scan(&prop1, &gotRepo); err != nil {
		t.Fatalf("query status: %v", err)
	}
	if gotRepo != "/w/app" {
		t.Fatalf("repo = %q, want /w/app", gotRepo)
	}

	// 2. Grimm manager can prefill edits on a pending proposal without mutating the proposal itself.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"prefill", prop1},
		Summary: "Refined summary", Repo: "/w/other", Host: "host-2", Note: "host-2 has more RAM", Text: "Refined brief",
	}); err != nil {
		t.Fatalf("prefill proposal: %v", err)
	}
	// Worker cannot prefill.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "wrk-1", Call{
		Verb: "workflow", Args: []string{"prefill", prop1}, Summary: "Nope",
	}); err == nil {
		t.Fatal("worker prefill succeeded, want 403")
	}
	// Proposal itself is untouched until Zach edits/approves.
	var origSum, origHost string
	var pfRaw []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT summary, host, proposal_prefill FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop1).Scan(&origSum, &origHost, &pfRaw); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if origSum != "Initial summary" || origHost != "host-1" {
		t.Fatalf("prefill mutated proposal: summary=%q host=%q", origSum, origHost)
	}
	var pf struct {
		ID      string `json:"id"`
		Summary string `json:"summary"`
		Input   string `json:"input"`
		Repo    string `json:"repo"`
		Host    string `json:"host"`
		Note    string `json:"note"`
	}
	if err := json.Unmarshal(pfRaw, &pf); err != nil || pf.ID == "" || pf.Summary != "Refined summary" || pf.Repo != "/w/other" || pf.Host != "host-2" {
		t.Fatalf("proposal_prefill = %s, err = %v", string(pfRaw), err)
	}

	// 3. Grimm manager MUST be refused (403) on approve/reject/deny/signoff.
	for _, verb := range []string{"approve", "reject", "deny", "signoff"} {
		_, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
			Verb: "workflow", Args: []string{verb, prop1},
		})
		var ge *Error
		if !errors.As(err, &ge) || ge.Status != 403 {
			t.Fatalf("ctl workflow %s = %v, want 403", verb, err)
		}
	}

	// 4. Human edits brief, summary, repo, and host inline.
	otherRepo := "/w/other"
	if err := r.s.UpdateWorkflowRequest(ctx, r.acct, sid, prop1, WorkflowRequestEdit{
		Summary: "Edited summary",
		Input:   "Edited brief",
		Repo:    &otherRepo,
		Host:    "host-2",
	}); err != nil {
		t.Fatalf("UpdateWorkflowRequest: %v", err)
	}
	var edSum, edHost, edRepo, edInput string
	var pfAfter []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT summary, host, repo, input, proposal_prefill FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop1).
		Scan(&edSum, &edHost, &edRepo, &edInput, &pfAfter); err != nil {
		t.Fatalf("read edited status: %v", err)
	}
	if edSum != "Edited summary" || edHost != "host-2" || edRepo != "/w/other" || !strings.HasPrefix(edInput, "Repo: /w/other\n\n") || !strings.Contains(edInput, "Edited brief") {
		t.Fatalf("edited = sum:%q host:%q repo:%q input:%q", edSum, edHost, edRepo, edInput)
	}
	if len(pfAfter) != 0 {
		t.Fatalf("proposal_prefill after edit = %s, want NULL", string(pfAfter))
	}

	// 5. Reject with reason records reject_reason and includes it in manager wakeup.
	if err := wf.DecideWithReason(ctx, r.acct, prop1, "reject", "Wrong branch target"); err != nil {
		t.Fatalf("DecideWithReason reject: %v", err)
	}
	var rejReason string
	if err := r.d.Owner.QueryRow(ctx, `SELECT reject_reason FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop1).Scan(&rejReason); err != nil {
		t.Fatalf("read reject_reason: %v", err)
	}
	if rejReason != "Wrong branch target" {
		t.Fatalf("reject_reason = %q, want Wrong branch target", rejReason)
	}
	r.reconcile(sid)
	var wakeDetail string
	if err := r.d.Owner.QueryRow(ctx, `SELECT detail FROM grimm_wakeups WHERE session_id = $1 ORDER BY id DESC LIMIT 1`, sid).Scan(&wakeDetail); err != nil {
		t.Fatalf("read wakeup: %v", err)
	}
	if !strings.Contains(wakeDetail, "Wrong branch target") {
		t.Fatalf("rejection wakeup missing reason: %q", wakeDetail)
	}

	// 6. Second proposal approved -> run asks clarification, sign-off, secret:
	//    - reconcile posts inline workflow_ask thread cards
	//    - Grimm can prefill drafted answer/recommendation
	//    - Grimm is HARD-REFUSED (403) from replying directly to ANY ask (including clarification!)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: wfID, Summary: "Run 2", Text: "Do the work",
	}); err != nil {
		t.Fatalf("request #2: %v", err)
	}
	var prop2 string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 AND proposal_id <> $2`, sid, prop1).Scan(&prop2); err != nil {
		t.Fatalf("prop2: %v", err)
	}
	if err := wf.Decide(ctx, r.acct, prop2, "approve"); err != nil {
		t.Fatalf("approve prop2: %v", err)
	}
	var runID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop2).Scan(&runID); err != nil {
		t.Fatalf("runID: %v", err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-1' WHERE id = $1`, runID)

	// Clarification ask
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "Should we support dark mode?"}); err != nil {
		t.Fatalf("ask clarification: %v", err)
	}
	r.reconcile(sid)
	var askCardCount int
	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_ask'`, sid).Scan(&askCardCount); err != nil {
		t.Fatalf("count workflow_ask: %v", err)
	}
	if askCardCount != 1 {
		t.Fatalf("workflow_ask count = %d, want 1", askCardCount)
	}
	// Idempotent on second tick
	r.reconcile(sid)
	_ = r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_ask'`, sid).Scan(&askCardCount)
	if askCardCount != 1 {
		t.Fatalf("workflow_ask duplicated on second tick: %d", askCardCount)
	}

	// Grimm MUST be refused (403) when trying to reply directly to even a clarification ask!
	_, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"reply", runID}, Text: "Yes, support dark mode",
	})
	var ge *Error
	if !errors.As(err, &ge) || ge.Status != 403 {
		t.Fatalf("ctl workflow reply on clarification = %v, want 403", err)
	}
	// Even direct Engine.Reply with GrimmActor must be 403!
	var wr *workflow.Refusal
	if err := wf.Reply(workflow.WithGrimmActor(ctx, workflow.GrimmActor{SessionID: sid, AgentID: "mgr"}), r.acct, runID, "Sneaky reply"); !errors.As(err, &wr) || !wr.Forbidden {
		t.Fatalf("wf.Reply with GrimmActor = %v, want forbidden refusal", err)
	}

	// Grimm CAN prefill a drafted answer & recommendation for the ask!
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"prefill", runID},
		Recommend: "answer", Note: "Matches existing CSS variables", Text: "Yes, use the existing CSS variables.",
	}); err != nil {
		t.Fatalf("prefill ask: %v", err)
	}
	var askPfRaw []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT ask_prefill FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop2).Scan(&askPfRaw); err != nil {
		t.Fatalf("read ask_prefill: %v", err)
	}
	var askPf struct {
		ID             string `json:"id"`
		ReplyText      string `json:"reply_text"`
		Recommendation string `json:"recommendation"`
		Note           string `json:"note"`
	}
	if err := json.Unmarshal(askPfRaw, &askPf); err != nil || askPf.ID == "" || askPf.ReplyText != "Yes, use the existing CSS variables." || askPf.Recommendation != "answer" {
		t.Fatalf("ask_prefill = %s, err = %v", string(askPfRaw), err)
	}

	// Dismiss prefill works for human.
	if err := r.s.DismissWorkflowPrefill(ctx, r.acct, sid, askPf.ID); err != nil {
		t.Fatalf("DismissWorkflowPrefill: %v", err)
	}
	var dismissedRaw []byte
	_ = r.d.Owner.QueryRow(ctx, `SELECT ask_prefill FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop2).Scan(&dismissedRaw)
	if len(dismissedRaw) != 0 {
		t.Fatalf("ask_prefill after dismiss = %s, want NULL", string(dismissedRaw))
	}
}

func TestInlineEditRepoPreservationAndClear(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := context.Background()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "build", Title: "Build", Kind: workflow.KindStep, Instructions: "Build it"}}
	wfID, err := wf.CreateWorkflow(ctx, r.acct, "Factory Task", "Build", def)
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	// A "Repo:" line is stored only when the host reports that repository.
	r.projects = []hostclient.Project{{ID: "p1", Name: "app", Kind: "git", Directory: "/w/app"}}
	r.report()
	sid := r.ready()
	r.setAgent("mgr", "idle")

	// Case A: Grimm wrote "Repo: /w/app" directly in text without --repo.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: wfID,
		Summary: "Text repo summary", Text: "Repo: /w/app\n\nFix auth middleware",
	}); err != nil {
		t.Fatalf("request with text Repo: %v", err)
	}
	var propID, storedRepo string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text, repo FROM grimm_workflow_run_status WHERE session_id = $1`, sid).Scan(&propID, &storedRepo); err != nil {
		t.Fatalf("query status: %v", err)
	}
	if storedRepo != "/w/app" {
		t.Fatalf("stored repo from text Repo: = %q, want /w/app", storedRepo)
	}

	// Simulate a pre-migration proposal where grimm_workflow_runs.repo = '' while input has "Repo: /w/app".
	r.exec(`UPDATE grimm_workflow_runs SET repo = '' WHERE proposal_id = $1`, propID)

	// Editing only summary (repo omitted -> nil) MUST preserve "Repo: /w/app" in input and sync repo.
	if err := r.s.UpdateWorkflowRequest(ctx, r.acct, sid, propID, WorkflowRequestEdit{
		Summary: "Updated summary only",
		Input:   "Repo: /w/app\n\nFix auth middleware",
	}); err != nil {
		t.Fatalf("UpdateWorkflowRequest (omit repo): %v", err)
	}
	var gotSum, gotRepo, gotInput string
	if err := r.d.Owner.QueryRow(ctx, `SELECT summary, repo, input FROM grimm_workflow_run_status WHERE proposal_id = $1`, propID).Scan(&gotSum, &gotRepo, &gotInput); err != nil {
		t.Fatalf("query after summary edit: %v", err)
	}
	if gotSum != "Updated summary only" || gotRepo != "/w/app" || !strings.HasPrefix(gotInput, "Repo: /w/app\n\n") {
		t.Fatalf("after summary edit: sum=%q repo=%q input=%q", gotSum, gotRepo, gotInput)
	}

	// Case B: Explicitly clearing Repository (repo = "") MUST clear both stored repo AND leading Repo: line.
	empty := ""
	if err := r.s.UpdateWorkflowRequest(ctx, r.acct, sid, propID, WorkflowRequestEdit{
		Summary: "Cleared repo summary",
		Input:   "Repo: /w/app\n\nFix auth middleware",
		Repo:    &empty,
	}); err != nil {
		t.Fatalf("UpdateWorkflowRequest (clear repo): %v", err)
	}
	if err := r.d.Owner.QueryRow(ctx, `SELECT summary, repo, input FROM grimm_workflow_run_status WHERE proposal_id = $1`, propID).Scan(&gotSum, &gotRepo, &gotInput); err != nil {
		t.Fatalf("query after clear repo: %v", err)
	}
	if gotRepo != "" || strings.HasPrefix(strings.ToLower(gotInput), "repo:") || gotInput != "Fix auth middleware" {
		t.Fatalf("after clear repo: repo=%q input=%q, want repo=\"\" input=\"Fix auth middleware\"", gotRepo, gotInput)
	}
}
