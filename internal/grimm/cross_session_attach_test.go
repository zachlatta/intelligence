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

func TestParseCLICrossSessionCommands(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		args     []string
		wantVerb string
		wantArgs []string
		wantAll  bool
	}{
		{
			name:     "workflow list all",
			args:     []string{"ctl", "workflow", "list", "--all"},
			wantVerb: "workflow",
			wantArgs: []string{"list"},
			wantAll:  true,
		},
		{
			name:     "workflow needs-you",
			args:     []string{"ctl", "workflow", "needs-you"},
			wantVerb: "workflow",
			wantArgs: []string{"needs-you"},
		},
		{
			name:     "ctl needs-you alias",
			args:     []string{"ctl", "needs-you"},
			wantVerb: "workflow",
			wantArgs: []string{"needs-you"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ParseCLI(tc.args, strings.NewReader(""))
			if err != nil {
				t.Fatalf("ParseCLI(%v) error = %v", tc.args, err)
			}
			if c.Verb != tc.wantVerb {
				t.Fatalf("Verb = %q, want %q", c.Verb, tc.wantVerb)
			}
			if strings.Join(c.Args, ",") != strings.Join(tc.wantArgs, ",") {
				t.Fatalf("Args = %v, want %v", c.Args, tc.wantArgs)
			}
			if c.All != tc.wantAll {
				t.Fatalf("All = %v, want %v", c.All, tc.wantAll)
			}
		})
	}
}

func TestCrossSessionAttachPrefillAndNeedsYou(t *testing.T) {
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
	def.Steps = []workflow.Step{
		{ID: "build", Title: "Build", Kind: workflow.KindStep, Instructions: "Build it"},
		{ID: "signoff", Title: "Zach sign-off", Kind: workflow.KindSignoff, RequireHumanSignoff: true, Instructions: "Wait for Zach"},
	}
	wfID, err := wf.CreateWorkflow(ctx, r.acct, "Factory Task", "Build and sign off", def)
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}

	// Session A (will create a proposal)
	sessA := r.ready()
	r.setAgent("mgr", "idle")

	// Session B (a separate Grimm session in the same account)
	sessBID, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app", MaxWorkers: 5})
	if err != nil {
		t.Fatalf("CreateSession sessB: %v", err)
	}
	if _, err := r.s.Post(ctx, r.acct, sessBID, "check pending items"); err != nil {
		t.Fatalf("Post sessB: %v", err)
	}
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-b"}`)
	r.reconcile(sessBID)
	r.succeed(r.take("create_agent"), `{"agentId":"mgr-b"}`)
	r.reconcile(sessBID)
	r.setAgent("mgr-b", "idle")

	// Worker in Session B (must be refused for attach/prefill)
	wB, err := r.s.HireWorker(ctx, r.acct, sessBID, Hire{Role: "researcher", Name: "lyra", Task: "research"})
	if err != nil {
		t.Fatalf("HireWorker in sessB: %v", err)
	}
	var wBCmd string
	_ = r.d.Owner.QueryRow(ctx, `SELECT command_id::text FROM grimm_workers WHERE session_id = $1 AND name = $2`, sessBID, wB.Name).Scan(&wBCmd)
	r.exec(`UPDATE commands SET status = 'succeeded', result = '{"agentId":"wrk-b"}' WHERE id = $1`, wBCmd)
	r.reconcile(sessBID)

	// (a) Proposal created in Session A
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: wfID, Summary: "Session A proposal", Repo: "/w/app", Text: "Build feature A",
	}); err != nil {
		t.Fatalf("request in sessA: %v", err)
	}
	var propFromA string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, sessA).Scan(&propFromA); err != nil {
		t.Fatalf("propFromA: %v", err)
	}

	// (b) External run proposal created outside Grimm (e.g. host CLI / Factory self-review)
	propExternal, err := wf.Propose(ctx, r.acct, "host:host-1", workflow.ProposalRequest{
		Operation:  "run",
		WorkflowID: wfID,
		Input:      "Self-review task from outside Grimm",
		Summary:    "Factory self-review proposal",
	})
	if err != nil {
		t.Fatalf("Propose external run: %v", err)
	}

	// (c) External workflow definition update proposal
	def2 := def
	def2.Steps = append([]workflow.Step{}, def.Steps...)
	def2.Steps[0].Instructions = "Build it with extra tests"
	propDefUpdate, err := wf.Propose(ctx, r.acct, "host:host-1", workflow.ProposalRequest{
		Operation:   "update",
		WorkflowID:  wfID,
		BaseVersion: 1,
		Summary:     "Update Factory Task instructions",
		Workflow: &workflow.WorkflowState{
			Name:        "Factory Task",
			Description: "Build and sign off",
			Definition:  def2,
		},
	})
	if err != nil {
		t.Fatalf("Propose def update: %v", err)
	}

	// (d) Direct workflow run (NO proposal) waiting on clarification ask
	directAskRun, err := wf.StartRun(ctx, r.acct, wfID, "Direct email run asking a question", "host-1")
	if err != nil {
		t.Fatalf("StartRun directAskRun: %v", err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-direct-ask' WHERE id = $1`, directAskRun)
	if _, err := wf.MoveRun(ctx, "host-1", directAskRun, workflow.Move{Move: "ask", Note: "Should we deploy to staging first?"}); err != nil {
		t.Fatalf("ask directAskRun: %v", err)
	}

	// (e) Direct workflow run (NO proposal) waiting on human sign-off
	directSignoffRun, err := wf.StartRun(ctx, r.acct, wfID, "Direct OpenWhoop run at sign-off", "host-1")
	if err != nil {
		t.Fatalf("StartRun directSignoffRun: %v", err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1, orchestrator_id = 'orch-direct-sign' WHERE id = $1`, directSignoffRun)
	if _, err := wf.MoveRun(ctx, "host-1", directSignoffRun, workflow.Move{Move: "ask", Note: "Ready for Zach sign-off on OpenWhoop"}); err != nil {
		t.Fatalf("ask directSignoffRun: %v", err)
	}

	// (f) Another account's proposal and waiting run (must NEVER be accessible from Session B)
	var acct2 int64
	if err := r.d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('otheracct', 'h', 'otheracct_ro') RETURNING id`).Scan(&acct2); err != nil {
		t.Fatalf("insert acct2: %v", err)
	}
	r.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-2', $1, decode('02', 'hex'), now())`, acct2)
	if err := r.reg.Record(ctx, hostclient.Report{Name: "host-2", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true}}, time.Now()); err != nil {
		t.Fatalf("record host-2: %v", err)
	}
	defOther := def
	defOther.Host = "host-2"
	wf2ID, err := wf.CreateWorkflow(ctx, acct2, "Other Workflow", "Other", defOther)
	if err != nil {
		t.Fatalf("CreateWorkflow acct2: %v", err)
	}
	otherAcctProp, err := wf.Propose(ctx, acct2, "host:host-2", workflow.ProposalRequest{
		Operation:  "run",
		WorkflowID: wf2ID,
		Input:      "Secret other account task",
		Summary:    "Other account proposal",
	})
	if err != nil {
		t.Fatalf("Propose acct2: %v", err)
	}
	otherAcctRun, err := wf.StartRun(ctx, acct2, wf2ID, "Other account waiting run", "host-2")
	if err != nil {
		t.Fatalf("StartRun acct2: %v", err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-other' WHERE id = $1`, otherAcctRun)
	if _, err := wf.MoveRun(ctx, "host-2", otherAcctRun, workflow.Move{Move: "ask", Note: "Other account question"}); err != nil {
		t.Fatalf("ask otherAcctRun: %v", err)
	}

	// 1. `workflow list --all` and `workflow needs-you` from Session B list all 5 Account 1 items and none from Account 2.
	for _, call := range []Call{
		{Verb: "workflow", Args: []string{"list"}, All: true},
		{Verb: "workflow", Args: []string{"needs-you"}},
	} {
		out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", call)
		if err != nil {
			t.Fatalf("%+v: %v", call, err)
		}
		for _, want := range []string{shortID(propFromA), shortID(propExternal), shortID(propDefUpdate), shortID(directAskRun), shortID(directSignoffRun)} {
			if !strings.Contains(out, want) {
				t.Fatalf("%+v output missing %s:\n%s", call, want, out)
			}
		}
		for _, forbid := range []string{shortID(otherAcctProp), shortID(otherAcctRun), "Other account"} {
			if strings.Contains(out, forbid) {
				t.Fatalf("%+v leaked cross-account item %q:\n%s", call, forbid, out)
			}
		}
	}

	// 2. Session B's manager can attach ALL 5 Account 1 items (even though Session B created none of them).
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
		Verb: "attach",
		Args: []string{shortID(propFromA), shortID(propExternal), shortID(propDefUpdate), shortID(directAskRun), shortID(directSignoffRun)},
		Note: "All pending items across sessions",
	})
	if err != nil {
		t.Fatalf("attach cross-session items: %v", err)
	}
	for _, want := range []string{shortID(propFromA), shortID(propExternal), shortID(propDefUpdate), shortID(directAskRun), shortID(directSignoffRun)} {
		if !strings.Contains(out, want) {
			t.Fatalf("attach output missing %s:\n%s", want, out)
		}
	}

	// 3. Session B's manager can prefill external proposals AND direct waiting runs (with no proposal).
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
		Verb: "workflow", Args: []string{"prefill", shortID(propFromA)},
		Summary: "Refined Session A proposal", Recommend: "approve", Note: "Looks safe to run",
	}); err != nil {
		t.Fatalf("prefill propFromA: %v", err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
		Verb: "workflow", Args: []string{"prefill", shortID(propExternal)},
		Recommend: "deny", Note: "Duplicate of recent work",
	}); err != nil {
		t.Fatalf("prefill propExternal: %v", err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
		Verb: "workflow", Args: []string{"prefill", shortID(propDefUpdate)},
		Recommend: "approve", Note: "Extra tests instruction is good",
	}); err != nil {
		t.Fatalf("prefill propDefUpdate: %v", err)
	}
	// Editing fields on a non-run proposal via prefill should be refused (400).
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
		Verb: "workflow", Args: []string{"prefill", shortID(propDefUpdate)},
		Summary: "Should fail",
	}); err == nil {
		t.Fatal("prefill summary on update proposal succeeded, want 400")
	} else {
		var ge *Error
		if !errors.As(err, &ge) || ge.Status != 400 {
			t.Fatalf("prefill summary on update proposal err = %v, want 400", err)
		}
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
		Verb: "workflow", Args: []string{"prefill", shortID(directAskRun)},
		Recommend: "answer", Note: "Staging first is safer", Text: "Yes, deploy to staging first.",
	}); err != nil {
		t.Fatalf("prefill directAskRun: %v", err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
		Verb: "workflow", Args: []string{"prefill", shortID(directSignoffRun)},
		Recommend: "approve", Note: "All checks passed",
	}); err != nil {
		t.Fatalf("prefill directSignoffRun: %v", err)
	}

	// 4. Verify grimm_session_workflow_items returns all 5 items for Session B with their prefills.
	var itemCount int
	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_session_workflow_items WHERE session_id = $1`, sessBID).Scan(&itemCount); err != nil {
		t.Fatalf("query grimm_session_workflow_items: %v", err)
	}
	if itemCount != 5 {
		t.Fatalf("grimm_session_workflow_items count for sessB = %d, want 5", itemCount)
	}
	var askPrefillRaw []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT ask_prefill FROM grimm_session_workflow_items WHERE session_id = $1 AND run_id = $2`, sessBID, directAskRun).Scan(&askPrefillRaw); err != nil {
		t.Fatalf("read directAskRun ask_prefill: %v", err)
	}
	var askPF map[string]any
	if err := json.Unmarshal(askPrefillRaw, &askPF); err != nil || askPF["reply_text"] != "Yes, deploy to staging first." {
		t.Fatalf("directAskRun ask_prefill = %s", string(askPrefillRaw))
	}

	// 5. Cross-account attach/prefill/edit are refused with 404.
	for _, ref := range []string{otherAcctProp, shortID(otherAcctProp), otherAcctRun, shortID(otherAcctRun)} {
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
			Verb: "attach", Args: []string{ref},
		}); err == nil {
			t.Fatalf("cross-account attach %s succeeded, want 404", ref)
		} else {
			var ge *Error
			if !errors.As(err, &ge) || ge.Status != 404 {
				t.Fatalf("cross-account attach %s err = %v, want 404", ref, err)
			}
		}
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
			Verb: "workflow", Args: []string{"prefill", ref}, Note: "nope",
		}); err == nil {
			t.Fatalf("cross-account prefill %s succeeded, want 404", ref)
		} else {
			var ge *Error
			if !errors.As(err, &ge) || ge.Status != 404 {
				t.Fatalf("cross-account prefill %s err = %v, want 404", ref, err)
			}
		}
	}

	// 6. Worker in Session B cannot attach or prefill (403).
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "wrk-b", Call{
		Verb: "attach", Args: []string{shortID(propFromA)},
	}); err == nil {
		t.Fatal("worker attach succeeded, want 403")
	} else {
		var ge *Error
		if !errors.As(err, &ge) || ge.Status != 403 {
			t.Fatalf("worker attach err = %v, want 403", err)
		}
	}

	// 7. Human-only actions are still refused for Session B manager (403).
	for _, act := range []string{"approve", "reject", "deny", "signoff", "reply"} {
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-b", Call{
			Verb: "workflow", Args: []string{act, shortID(propFromA)}, Text: "go",
		}); err == nil {
			t.Fatalf("manager %s succeeded, want 403", act)
		} else {
			var ge *Error
			if !errors.As(err, &ge) || ge.Status != 403 {
				t.Fatalf("manager %s err = %v, want 403", act, err)
			}
		}
	}

	// 8. Human editing an attached external run proposal from Session B succeeds.
	if err := r.s.UpdateWorkflowRequest(ctx, r.acct, sessBID, propExternal, WorkflowRequestEdit{
		Summary: "Edited external proposal",
		Input:   "Updated task input from Session B",
	}); err != nil {
		t.Fatalf("UpdateWorkflowRequest on propExternal from sessB: %v", err)
	}
	var gotSummary, gotInput string
	if err := r.d.Owner.QueryRow(ctx, `SELECT summary, input FROM workflow_proposals WHERE id = $1`, propExternal).Scan(&gotSummary, &gotInput); err != nil {
		t.Fatalf("read edited propExternal: %v", err)
	}
	if gotSummary != "Edited external proposal" || gotInput != "Updated task input from Session B" {
		t.Fatalf("edited propExternal = summary=%q input=%q", gotSummary, gotInput)
	}
}
