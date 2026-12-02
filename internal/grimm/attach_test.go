package grimm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestParseCLIAttach(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		args     []string
		wantVerb string
		wantArgs []string
		wantNote string
		wantErr  bool
	}{
		{
			name:     "single positional",
			args:     []string{"ctl", "attach", "f115fabe"},
			wantVerb: "attach",
			wantArgs: []string{"f115fabe"},
		},
		{
			name:     "multiple positional with note",
			args:     []string{"ctl", "attach", "f115fabe", "27b3ef20", "--note", "Ready for review"},
			wantVerb: "attach",
			wantArgs: []string{"f115fabe", "27b3ef20"},
			wantNote: "Ready for review",
		},
		{
			name:     "repeatable --attach flag",
			args:     []string{"ctl", "attach", "--attach", "f115fabe", "--attach=27b3ef20"},
			wantVerb: "attach",
			wantArgs: []string{"f115fabe", "27b3ef20"},
		},
		{
			name:     "workflow attach alias",
			args:     []string{"ctl", "workflow", "attach", "f115fabe", "--note", "Please approve"},
			wantVerb: "attach",
			wantArgs: []string{"f115fabe"},
			wantNote: "Please approve",
		},
		{
			name:    "missing id",
			args:    []string{"ctl", "attach"},
			wantErr: true,
		},
		{
			name:    "workflow attach missing id",
			args:    []string{"ctl", "workflow", "attach"},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ParseCLI(tc.args, strings.NewReader(""))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseCLI(%v) = %+v, want error", tc.args, c)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseCLI(%v) error = %v", tc.args, err)
			}
			if c.Verb != tc.wantVerb {
				t.Fatalf("Verb = %q, want %q", c.Verb, tc.wantVerb)
			}
			if strings.Join(c.Args, ",") != strings.Join(tc.wantArgs, ",") {
				t.Fatalf("Args = %v, want %v", c.Args, tc.wantArgs)
			}
			if c.Note != tc.wantNote {
				t.Fatalf("Note = %q, want %q", c.Note, tc.wantNote)
			}
		})
	}
}

func TestManagerPromptMentionsInlineAttach(t *testing.T) {
	t.Parallel()
	prompt := managerPrompt(Session{Repo: "/w/app", Branch: "grimm/1", Host: "host-1", MaxWorkers: 5}, nil, nil)
	if !strings.Contains(prompt, "ctl attach") {
		t.Fatalf("managerPrompt missing ctl attach guidance")
	}
	if !strings.Contains(prompt, "proposal") || !strings.Contains(prompt, "sign-off") {
		t.Fatalf("managerPrompt missing proposal/sign-off attach guidance")
	}
}

func TestAttachWorkflowItemsAndEnforcements(t *testing.T) {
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

	sid := r.ready()
	r.setAgent("mgr", "idle")
	w, err := r.s.HireWorker(ctx, r.acct, sid, Hire{Role: "researcher", Name: "atlas", Task: "research"})
	if err != nil {
		t.Fatalf("HireWorker: %v", err)
	}
	var wCmd string
	_ = r.d.Owner.QueryRow(ctx, `SELECT command_id::text FROM grimm_workers WHERE session_id = $1 AND name = $2`, sid, w.Name).Scan(&wCmd)
	r.exec(`UPDATE commands SET status = 'succeeded', result = '{"agentId":"wrk-attach"}' WHERE id = $1`, wCmd)
	r.reconcile(sid)

	// 1. Create a pending proposal and attach it by short ID.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: wfID, Summary: "Pending prop", Repo: "/w/app", Text: "Ship it",
	}); err != nil {
		t.Fatalf("request prop1: %v", err)
	}
	var prop1 string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, sid).Scan(&prop1); err != nil {
		t.Fatalf("prop1: %v", err)
	}

	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "attach", Args: []string{shortID(prop1), prop1}, Note: "Needs your Approve & start",
	})
	if err != nil {
		t.Fatalf("attach pending proposal: %v", err)
	}
	if !strings.Contains(out, shortID(prop1)) {
		t.Fatalf("attach output = %q, want short id %s", out, shortID(prop1))
	}

	// Verify exactly one workflow_attach message was inserted (deduped) and proposal is still pending.
	var attachCount int
	var body string
	var dataRaw []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_attach'`, sid).Scan(&attachCount); err != nil {
		t.Fatalf("count workflow_attach: %v", err)
	}
	if attachCount != 1 {
		t.Fatalf("workflow_attach count = %d, want 1", attachCount)
	}
	if err := r.d.Owner.QueryRow(ctx, `SELECT body, data FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_attach' ORDER BY id DESC LIMIT 1`, sid).Scan(&body, &dataRaw); err != nil {
		t.Fatalf("read workflow_attach: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal(dataRaw, &data); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
	if body != "Needs your Approve & start" || data["proposalId"] != prop1 || data["targetKind"] != "proposal" {
		t.Fatalf("workflow_attach = body=%q data=%v", body, data)
	}
	var propStatus string
	_ = r.d.Owner.QueryRow(ctx, `SELECT proposal_status FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop1).Scan(&propStatus)
	if propStatus != "pending" {
		t.Fatalf("attach mutated proposal status to %q", propStatus)
	}

	// 2. Worker cannot attach (403).
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "wrk-attach", Call{
		Verb: "attach", Args: []string{shortID(prop1)},
	}); err == nil {
		t.Fatal("worker attach succeeded, want 403")
	} else {
		var ge *Error
		if !errors.As(err, &ge) || ge.Status != 403 {
			t.Fatalf("worker attach err = %v, want 403", err)
		}
	}

	// 3. Unknown / unlinked ID is refused (404).
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "attach", Args: []string{"deadbeef"},
	}); err == nil {
		t.Fatal("unknown attach succeeded, want 404")
	} else {
		var ge *Error
		if !errors.As(err, &ge) || ge.Status != 404 {
			t.Fatalf("unknown attach err = %v, want 404", err)
		}
	}

	// 4. Approve proposal -> running run (not waiting) -> attach refused (409).
	if err := wf.Decide(ctx, r.acct, prop1, "approve"); err != nil {
		t.Fatalf("Decide approve: %v", err)
	}
	var run1 string
	_ = r.d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop1).Scan(&run1)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-a' WHERE id = $1`, run1)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "attach", Args: []string{shortID(run1)},
	}); err == nil {
		t.Fatal("attach non-waiting run succeeded, want 409")
	} else {
		var ge *Error
		if !errors.As(err, &ge) || ge.Status != 409 {
			t.Fatalf("non-waiting run attach err = %v, want 409", err)
		}
	}

	// 5. Run hits clarification ask -> attach succeeds with targetKind=ask, askKind=clarification.
	if _, err := wf.MoveRun(ctx, "host-1", run1, workflow.Move{Move: "ask", Note: "Which region?"}); err != nil {
		t.Fatalf("ask clarification: %v", err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "attach", Args: []string{shortID(run1)},
	}); err != nil {
		t.Fatalf("attach clarification ask: %v", err)
	}
	if err := r.d.Owner.QueryRow(ctx, `SELECT data FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_attach' ORDER BY id DESC LIMIT 1`, sid).Scan(&dataRaw); err != nil {
		t.Fatalf("read ask attach: %v", err)
	}
	data = nil
	_ = json.Unmarshal(dataRaw, &data)
	if data["targetKind"] != "ask" || data["askKind"] != "clarification" || data["runId"] != run1 {
		t.Fatalf("clarification attach data = %v", data)
	}

	// 6. Run moves to sign-off step and asks -> attach succeeds with targetKind=ask, askKind=signoff.
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, run1)
	if _, err := wf.MoveRun(ctx, "host-1", run1, workflow.Move{Move: "ask", Note: "Ready for Zach sign-off"}); err != nil {
		t.Fatalf("ask signoff: %v", err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "attach", Args: []string{shortID(run1)},
	}); err != nil {
		t.Fatalf("attach signoff: %v", err)
	}
	if err := r.d.Owner.QueryRow(ctx, `SELECT data FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_attach' ORDER BY id DESC LIMIT 1`, sid).Scan(&dataRaw); err != nil {
		t.Fatalf("read signoff attach: %v", err)
	}
	data = nil
	_ = json.Unmarshal(dataRaw, &data)
	if data["targetKind"] != "ask" || data["askKind"] != "signoff" || data["runId"] != run1 {
		t.Fatalf("signoff attach data = %v", data)
	}
}

// A batch attach with one pending proposal and one already-running run attaches the pending one
// and reports the other as skipped instead of failing the whole call with 409; a batch with no
// actionable id still fails with 409.
func TestAttachWorkflowBatchSkipsNonActionable(t *testing.T) {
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
	sid := r.ready()
	r.setAgent("mgr", "idle")

	request := func(summary string) string {
		t.Helper()
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
			Verb: "workflow", Args: []string{"request"}, Workflow: wfID, Summary: summary, Repo: "/w/app", Text: summary,
		}); err != nil {
			t.Fatalf("request %s: %v", summary, err)
		}
		var id string
		if err := r.d.Owner.QueryRow(ctx, `SELECT g.proposal_id::text FROM grimm_workflow_runs g JOIN grimm_messages m ON m.id = g.message_id
			WHERE g.session_id = $1 AND m.body = $2`, sid, summary).Scan(&id); err != nil {
			t.Fatalf("proposal id: %v", err)
		}
		return id
	}
	running := request("Already started")
	pending := request("Still pending")
	if running == pending {
		t.Fatalf("both requests resolved to proposal %s", running)
	}
	if err := wf.Decide(ctx, r.acct, running, "approve"); err != nil {
		t.Fatalf("Decide approve: %v", err)
	}
	var runID string
	_ = r.d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, running).Scan(&runID)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-a' WHERE id = $1`, runID)

	countAttach := func() int {
		t.Helper()
		var n int
		if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_attach'`, sid).Scan(&n); err != nil {
			t.Fatalf("count workflow_attach: %v", err)
		}
		return n
	}

	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "attach", Args: []string{shortID(running), shortID(pending)}, Note: "Both from earlier",
	})
	if err != nil {
		t.Fatalf("batch attach with one actionable id: %v", err)
	}
	if !strings.Contains(out, "attached inline action for pending proposal "+shortID(pending)) {
		t.Fatalf("attach output = %q, want the pending proposal attached", out)
	}
	if !strings.Contains(out, "skipped: ") || !strings.Contains(out, shortID(running)) {
		t.Fatalf("attach output = %q, want a skipped line for %s", out, shortID(running))
	}
	if n := countAttach(); n != 1 {
		t.Fatalf("workflow_attach count = %d, want 1", n)
	}
	var dataRaw []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT data FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_attach'`, sid).Scan(&dataRaw); err != nil {
		t.Fatalf("read workflow_attach: %v", err)
	}
	var data map[string]any
	_ = json.Unmarshal(dataRaw, &data)
	if data["proposalId"] != pending {
		t.Fatalf("workflow_attach data = %v, want proposal %s", data, pending)
	}

	// Nothing actionable in the batch: 409, and no card.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "attach", Args: []string{shortID(running), runID},
	}); err == nil {
		t.Fatal("attach with no actionable id succeeded, want 409")
	} else {
		var ge *Error
		if !errors.As(err, &ge) || ge.Status != 409 {
			t.Fatalf("attach with no actionable id err = %v, want 409", err)
		}
	}
	if n := countAttach(); n != 1 {
		t.Fatalf("workflow_attach count after refused attach = %d, want 1", n)
	}
}
