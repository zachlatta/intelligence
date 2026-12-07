package grimm

import (
	"errors"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Account prefills (from an MCP client, with no Grimm session) live beside Grimm's own: neither
// supersedes the other, Grimm's chat shows only its session's, and each dismiss path reaches only
// what it should.
func TestAccountPrefillsLiveBesideGrimmPrefills(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf
	def := workflow.Starting
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wfID, err := wf.CreateWorkflow(ctx, r.acct, "Factory Task", "", def)
	if err != nil {
		t.Fatal(err)
	}
	sess := r.ready()
	r.setAgent("mgr", "idle")
	prop, err := wf.Propose(ctx, r.acct, "host:host-1", workflow.ProposalRequest{Operation: "run", WorkflowID: wfID, Input: "Fix the help page.", Summary: "Help page"})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"prefill", shortID(prop)}, Summary: "Grimm's title", Recommend: "approve",
	}); err != nil {
		t.Fatalf("Grimm prefill: %v", err)
	}
	first, err := r.s.PrefillForAccount(ctx, r.acct, "mcp:token-1", PrefillRequest{Target: shortID(prop), Summary: "MCP title"})
	if err != nil {
		t.Fatalf("account prefill: %v", err)
	}
	second, err := r.s.PrefillForAccount(ctx, r.acct, "mcp:token-2", PrefillRequest{Target: prop, Recommend: "deny", Note: "Duplicate"})
	if err != nil {
		t.Fatalf("account prefill: %v", err)
	}
	if first.ID == "" || second.ID == "" || second.ProposalID != prop || second.Target != "proposal" {
		t.Fatalf("results = %+v %+v", first, second)
	}
	status := func(id string) string {
		t.Helper()
		var s string
		if err := r.d.Owner.QueryRow(ctx, `SELECT status FROM grimm_workflow_prefills WHERE id=$1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	var grimmID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT id::text FROM grimm_workflow_prefills WHERE session_id=$1`, sess).Scan(&grimmID); err != nil {
		t.Fatal(err)
	}
	if status(grimmID) != "pending" || status(first.ID) != "superseded" || status(second.ID) != "pending" {
		t.Fatalf("statuses grimm=%s first=%s second=%s", status(grimmID), status(first.ID), status(second.ID))
	}
	var shown string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_prefill->>'summary' FROM grimm_session_workflow_items WHERE session_id=$1 AND proposal_id=$2`, sess, prop).Scan(&shown); err != nil || shown != "Grimm's title" {
		t.Fatalf("Grimm item prefill = %q %v", shown, err)
	}

	var ge *Error
	if err := r.s.DismissWorkflowPrefill(ctx, r.acct, sess, second.ID); !errors.As(err, &ge) || ge.Status != 404 {
		t.Fatalf("Grimm session dismissed an account prefill: %v", err)
	}
	if err := r.s.DismissAccountPrefill(ctx, r.acct+1000, second.ID); !errors.As(err, &ge) || ge.Status != 404 {
		t.Fatalf("another account dismissed: %v", err)
	}
	if err := r.s.DismissAccountPrefill(ctx, r.acct, second.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.s.DismissAccountPrefill(ctx, r.acct, grimmID); err != nil {
		t.Fatalf("browser dismiss of Grimm's prefill: %v", err)
	}
	if status(second.ID) != "dismissed" || status(grimmID) != "dismissed" {
		t.Fatalf("after dismiss: %s %s", status(second.ID), status(grimmID))
	}
	if _, err := r.s.PrefillForAccount(ctx, r.acct, "", PrefillRequest{Target: prop, Note: "x"}); err == nil {
		t.Fatal("an account prefill without attribution was accepted")
	}
}
