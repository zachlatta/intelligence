package grimm

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// hostRig is a rig with a second host, host-2, that has the repository /w/app, and a saved
// workflow pinned to host-1 that always works in /w/app.
func hostRig(t *testing.T) (*rig, *workflow.Engine, string, string) {
	t.Helper()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf

	r.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-2', $1, 'hash-2', now())`, r.acct)
	rep := hostclient.Report{Name: "host-2", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true,
		Providers: []hostclient.Provider{
			{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Thinking: []string{"medium"}}}},
		},
		Workspaces: []hostclient.Workspace{{ID: "ws-2", Name: "app", Kind: "worktree", Status: "running", Directory: "/w/app-2", ProjectRoot: "/w/app"}},
	}}
	if err := r.reg.Record(ctx, rep, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = now()`)

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "claude"
	def.Orchestrator.Model = "claude-opus-5-5"
	def.Orchestrator.Thinking = "medium"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build it"}}
	wfID, err := wf.CreateWorkflow(ctx, r.acct, "Ship feature", "Ships a feature", def)
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	sid := r.ready()
	r.setAgent("mgr", "idle")
	return r, wf, wfID, sid
}

// requestCard requests a run and returns its proposal id and the thread card's host.
func requestCard(t *testing.T, r *rig, sid string, c Call) (string, string, string, error) {
	t.Helper()
	c.Verb, c.Args, c.Workflow = "workflow", []string{"request"}, "Ship feature"
	out, err := r.s.AgentCall(t.Context(), nil, r.acct, "host-1", "mgr", c)
	if err != nil {
		return "", "", out, err
	}
	var propID, viewHost string
	var data []byte
	if err := r.d.Owner.QueryRow(t.Context(), `SELECT s.proposal_id::text, s.host, m.data FROM grimm_workflow_run_status s
		JOIN grimm_messages m ON m.id = s.message_id
		WHERE s.session_id = $1 ORDER BY s.created_at DESC LIMIT 1`, sid).Scan(&propID, &viewHost, &data); err != nil {
		t.Fatalf("read request: %v", err)
	}
	var card map[string]any
	_ = json.Unmarshal(data, &card)
	if card["host"] != viewHost {
		t.Fatalf("card host %v, view host %s: want the same", card["host"], viewHost)
	}
	return propID, viewHost, out, nil
}

func approvedRunHost(t *testing.T, r *rig, wf *workflow.Engine, propID string) (string, bool) {
	t.Helper()
	if err := wf.Decide(t.Context(), r.acct, propID, "approve"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	var host string
	var chosen bool
	if err := r.d.Owner.QueryRow(t.Context(), `SELECT r.host, r.host_chosen FROM workflow_proposals p JOIN workflow_runs r ON r.id = p.started_run_id
		WHERE p.id = $1`, propID).Scan(&host, &chosen); err != nil {
		t.Fatalf("run of %s: %v", propID, err)
	}
	return host, chosen
}

func TestWorkflowRequestRunsOnTheChosenHost(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := hostRig(t)

	propID, host, out, err := requestCard(t, r, sid, Call{Host: "host-2", Repo: "/w/app", Text: "Ship it"})
	if err != nil {
		t.Fatalf("request --host host-2: %v", err)
	}
	if host != "host-2" || !strings.Contains(out, "host-2") {
		t.Fatalf("card host %q, output %q: want host-2", host, out)
	}
	if got, chosen := approvedRunHost(t, r, wf, propID); got != "host-2" || !chosen {
		t.Fatalf("approved run on %s (chosen %v), want host-2", got, chosen)
	}
	// after approval the card still names the run's host
	var after string
	if err := r.d.Owner.QueryRow(t.Context(), `SELECT host FROM grimm_workflow_run_status WHERE proposal_id = $1`, propID).Scan(&after); err != nil || after != "host-2" {
		t.Fatalf("status host = %q, %v", after, err)
	}
}

func TestWorkflowRequestDefaultsToTheWorkflowsHost(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := hostRig(t)

	propID, host, _, err := requestCard(t, r, sid, Call{Text: "Ship it"})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if host != "host-1" {
		t.Fatalf("card host %q, want host-1", host)
	}
	if got, chosen := approvedRunHost(t, r, wf, propID); got != "host-1" || chosen {
		t.Fatalf("approved run on %s (chosen %v), want host-1 unchosen", got, chosen)
	}

	// naming the workflow's own host is the default too
	propID, host, _, err = requestCard(t, r, sid, Call{Host: "host-1", Text: "Ship it again"})
	if err != nil || host != "host-1" {
		t.Fatalf("request --host host-1: host %q, %v", host, err)
	}
	if got, chosen := approvedRunHost(t, r, wf, propID); got != "host-1" || chosen {
		t.Fatalf("approved run on %s (chosen %v), want host-1 unchosen", got, chosen)
	}
}

func TestWorkflowRequestRefusesAnUnknownHost(t *testing.T) {
	t.Parallel()
	r, _, _, sid := hostRig(t)

	_, _, _, err := requestCard(t, r, sid, Call{Host: "host-9", Text: "Ship it"})
	if err == nil || !strings.Contains(err.Error(), "unknown host host-9") || !strings.Contains(err.Error(), "host-1") || !strings.Contains(err.Error(), "host-2") {
		t.Fatalf("err = %v, want unknown host naming the known hosts", err)
	}
	if _, _, _, err := requestCard(t, r, sid, Call{Host: "not a host!", Text: "Ship it"}); err == nil {
		t.Fatal("a malformed host name was accepted")
	}
	var n int
	if err := r.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_proposals`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("proposals = %d, %v: want none", n, err)
	}
}

func TestWorkflowRequestNeedsTheRepoOnTheChosenHost(t *testing.T) {
	t.Parallel()
	r, _, _, sid := hostRig(t)

	_, _, _, err := requestCard(t, r, sid, Call{Host: "host-2", Repo: "/w/other", Text: "Ship it"})
	if err == nil || !strings.Contains(err.Error(), "/w/other") || !strings.Contains(err.Error(), "host-2") {
		t.Fatalf("err = %v, want repo not on host-2", err)
	}
}

func TestRunProposalOnAnotherHostNeedsTheFixedDirectory(t *testing.T) {
	t.Parallel()
	r, wf, wfID, _ := hostRig(t)
	ctx := t.Context()
	r.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-3', $1, 'hash-3', now())`, r.acct)
	if err := r.reg.Record(ctx, hostclient.Report{Name: "host-3", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, err := wf.Propose(ctx, r.acct, "host:host-1", workflow.ProposalRequest{Operation: "run", WorkflowID: wfID, Input: "Ship it", Summary: "Run", Host: "host-3"})
	if err == nil || !strings.Contains(err.Error(), "/w/app") {
		t.Fatalf("err = %v, want fixed directory missing on host-3", err)
	}
	_, err = wf.Propose(ctx, r.acct, "host:host-1", workflow.ProposalRequest{Operation: "run", WorkflowID: wfID, Input: "Ship it", Summary: "Run", Host: "host-9"})
	if err == nil || !strings.Contains(err.Error(), "host-9") {
		t.Fatalf("err = %v, want host-9 refused", err)
	}
}
