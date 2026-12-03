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

// busy gives host a fresh minute at 97% CPU: a normal run queues there.
func busy(r *rig, host string) {
	r.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ($1, date_trunc('minute', now()) - interval '1 minute', 12, 8, 97, 1, 100::bigint << 30, 50::bigint << 30)`, host)
}

func runOf(t *testing.T, r *rig, propID string) (id, host, status string, auto bool) {
	t.Helper()
	if err := r.d.Owner.QueryRow(t.Context(), `SELECT r.id::text, r.host, r.status, r.host_auto FROM workflow_proposals p
		JOIN workflow_runs r ON r.id = p.started_run_id WHERE p.id = $1`, propID).Scan(&id, &host, &status, &auto); err != nil {
		t.Fatalf("run of %s: %v", propID, err)
	}
	return id, host, status, auto
}

// `ctl workflow request --host auto` places the approved run where there is room, and
// `ctl workflow move` moves a queued run in place: the same run, never a second proposal.
func TestGrimmPlacesAutoRunsAndMovesQueuedRunsInPlace(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := hostRig(t)
	busy(r, "host-1")

	propID, host, _, err := requestCard(t, r, sid, Call{Host: "auto", Text: "Ship it"})
	if err != nil || host != "auto" {
		t.Fatalf("request --host auto: card host %q, %v", host, err)
	}
	if err := wf.Decide(t.Context(), r.acct, propID, "approve"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, host, status, auto := runOf(t, r, propID); host != "host-2" || status == "queued" || !auto {
		t.Fatalf("auto run on %s (%s, auto %v), want started on host-2, which has room", host, status, auto)
	}

	propID, _, _, err = requestCard(t, r, sid, Call{Text: "Ship it again"})
	if err != nil {
		t.Fatal(err)
	}
	if err := wf.Decide(t.Context(), r.acct, propID, "approve"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	run, host, status, _ := runOf(t, r, propID)
	if host != "host-1" || status != "queued" {
		t.Fatalf("run on %s (%s), want queued on busy host-1", host, status)
	}
	move := func(to string) (string, error) {
		return r.s.AgentCall(t.Context(), nil, r.acct, "host-1", "mgr", Call{Verb: "workflow", Args: []string{"move", run[:8]}, Host: to})
	}
	if _, err := move("host-9"); err == nil {
		t.Fatal("moved to a host not the account's")
	}
	out, err := move("host-2")
	if err != nil || !strings.Contains(out, "host-2") {
		t.Fatalf("move --host host-2: %q, %v", out, err)
	}
	if again, host, _, _ := runOf(t, r, propID); again != run || host != "host-2" {
		t.Fatalf("after the move: run %s on %s, want %s on host-2", again, host, run)
	}
	var runs, proposals int
	if err := r.d.Owner.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM workflow_runs), (SELECT count(*) FROM workflow_proposals)`).Scan(&runs, &proposals); err != nil {
		t.Fatal(err)
	}
	if runs != 2 || proposals != 2 {
		t.Fatalf("runs %d, proposals %d after the move: want 2 and 2 (nothing made twice)", runs, proposals)
	}
	if _, err := move("host-1"); err == nil || !strings.Contains(err.Error(), "not started") {
		t.Fatalf("move of a started run: %v, want refused", err)
	}
}

func TestWorkflowRequestRefusesUnreadyAndGoneDevboxes(t *testing.T) {
	t.Parallel()
	r, _, _, sid := hostRig(t)
	ctx := t.Context()

	// Ephemeral devbox still verifying readiness must be refused with its reason.
	r.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('burst-verifying', $1, 'hash-v', now())`, r.acct)
	if err := r.reg.Record(ctx, hostclient.Report{Name: "burst-verifying", Version: "v", Paseo: hostclient.PaseoStatus{
		Connected:  true,
		Workspaces: []hostclient.Workspace{{ID: "ws-v", Name: "app", Kind: "worktree", Status: "running", Directory: "/w/app", ProjectRoot: "/w/app"}},
	}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE hosts SET ephemeral = true, stream_id = gen_random_uuid(), last_seen = now() WHERE name = 'burst-verifying'`)
	r.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, idle_timeout_min, hard_expires_at, spend_cap_usd, state, step, last_error)
		VALUES ($1, 'burst-verifying', 'hetzner-auction', 0.25, 30, now() + interval '6 hours', 5, 'verifying', 'verify', 'providers: antigravity unavailable')`, r.acct)

	_, _, _, err := requestCard(t, r, sid, Call{Host: "burst-verifying", Repo: "/w/app", Text: "Ship it"})
	if err == nil || !strings.Contains(err.Error(), "not ready") || !strings.Contains(err.Error(), "antigravity unavailable") {
		t.Fatalf("verifying devbox err = %v, want not ready with reason", err)
	}

	// Failed/gone devbox must be treated as unavailable/unknown (not selectable).
	r.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('burst-failed', $1, 'hash-f', now())`, r.acct)
	if err := r.reg.Record(ctx, hostclient.Report{Name: "burst-failed", Version: "v"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE hosts SET ephemeral = true WHERE name = 'burst-failed'`)
	r.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, idle_timeout_min, hard_expires_at, spend_cap_usd, state, step, last_error)
		VALUES ($1, 'burst-failed', 'hetzner-auction', 0.25, 30, now() + interval '6 hours', 5, 'failed', 'order', 'boot failed')`, r.acct)

	_, _, _, err = requestCard(t, r, sid, Call{Host: "burst-failed", Repo: "/w/app", Text: "Ship it"})
	if err == nil || !strings.Contains(err.Error(), "no longer available (failed)") {
		t.Fatalf("failed devbox err = %v, want no longer available (failed)", err)
	}
}
