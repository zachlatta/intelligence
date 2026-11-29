package grimm

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// readyAs is ready with the session's manager running as agent.
func (r *rig) readyAs(agent string) string {
	r.t.Helper()
	ctx := r.t.Context()
	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.s.Post(ctx, r.acct, id, "Keep an eye on the runs"); err != nil {
		r.t.Fatal(err)
	}
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take("create_agent"), `{"agentId":"`+agent+`"}`)
	r.reconcile(id)
	r.setAgent(agent, "idle")
	return id
}

// linkWorkflow saves a two-step workflow (build, then a human sign-off) on host-1.
func (r *rig) linkWorkflow(wf *workflow.Engine) string {
	r.t.Helper()
	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build it"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Ask for sign-off", RequireHumanSignoff: true},
	}
	id, err := wf.CreateWorkflow(r.t.Context(), r.acct, "Factory Task", "Build workflow", def)
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *rig) call(agent string, c Call) (string, error) {
	return r.s.AgentCall(r.t.Context(), nil, r.acct, "host-1", agent, c)
}

func wantStatus(t *testing.T, err error, status int, substr string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Status != status || !strings.Contains(e.Msg, substr) {
		t.Fatalf("err = %v, want %d containing %q", err, status, substr)
	}
}

func (r *rig) link(sid, runID string) (id int64, mode, status string) {
	r.t.Helper()
	if err := r.d.Owner.QueryRow(r.t.Context(), `SELECT id, mode, link_status FROM grimm_workflow_runs
		WHERE session_id = $1 AND coalesce(run_id, (SELECT started_run_id FROM workflow_proposals WHERE id = proposal_id)) = $2`, sid, runID).Scan(&id, &mode, &status); err != nil {
		r.t.Fatalf("link %s/%s: %v", sid, runID, err)
	}
	return id, mode, status
}

func TestTrackRunTheSessionDidNotPropose(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf
	wfID := r.linkWorkflow(wf)
	sid := r.readyAs("mgr-a")
	other := r.readyAs("mgr-b")

	runID, err := wf.StartRun(ctx, r.acct, wfID, "Fix the login page", "")
	if err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-1' WHERE id = $1`, runID)
	r.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'orch-1', 'e1', now())`)
	r.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item) VALUES ('host-1', 'orch-1', 1, 1, '{"type":"assistant_message","text":"Building the login page"}')`)

	// Before tracking, the run is not this session's.
	_, err = r.call("mgr-a", Call{Verb: "workflow", Args: []string{"status", runID}})
	wantStatus(t, err, 404, "")

	out, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"track", runID[:8]}})
	if err != nil || !strings.Contains(out, "tracking") || !strings.Contains(out, "Factory Task") {
		t.Fatalf("track = %q, %v", out, err)
	}
	if _, mode, status := r.link(sid, runID); mode != "watch" || status != "active" {
		t.Fatalf("link = %s/%s, want watch/active", mode, status)
	}
	if got := r.one(`SELECT count(*) FROM grimm_workflow_runs WHERE session_id = $1 AND proposal_id IS NULL AND run_id = $2`, sid, runID); got != int64(1) {
		t.Fatalf("tracked links without a proposal = %v", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'notice' AND body LIKE '%Tracking%Factory Task%'`, sid); got != int64(1) {
		t.Fatalf("tracking notices = %v", got)
	}
	var pStatus, wfName, summary string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_status, workflow_name, input FROM grimm_workflow_run_status WHERE session_id = $1 AND run_id = $2`, sid, runID).Scan(&pStatus, &wfName, &summary); err != nil {
		t.Fatal(err)
	}
	if pStatus != "applied" || wfName != "Factory Task" || !strings.Contains(summary, "Fix the login page") {
		t.Fatalf("view row = %q %q %q", pStatus, wfName, summary)
	}

	// Tracking again is a no-op; another session may track the same run too.
	if out, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"track", runID}}); err != nil || !strings.Contains(out, "already") {
		t.Fatalf("track again = %q, %v", out, err)
	}
	if _, err := r.call("mgr-b", Call{Verb: "workflow", Args: []string{"track", runID}}); err != nil {
		t.Fatalf("second session track: %v", err)
	}

	// Reads work on a tracked run.
	if out, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"status", runID}}); err != nil || !strings.Contains(out, "tracked") {
		t.Fatalf("status = %q, %v", out, err)
	}
	if out, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"list"}}); err != nil || !strings.Contains(out, runID[:8]) || !strings.Contains(out, "watch") {
		t.Fatalf("list = %q, %v", out, err)
	}
	if _, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"events", runID}}); err != nil {
		t.Fatalf("events: %v", err)
	}
	if out, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"peek", runID}}); err != nil || !strings.Contains(out, "Building the login page") {
		t.Fatalf("peek = %q, %v", out, err)
	}

	// A tracked-only session can neither send input nor cancel.
	_, err = r.call("mgr-a", Call{Verb: "workflow", Args: []string{"input", runID}, Text: "Try the other button"})
	wantStatus(t, err, 403, "steer")
	_, err = r.call("mgr-a", Call{Verb: "workflow", Args: []string{"cancel", runID}, Reason: "stop"})
	wantStatus(t, err, 403, "steer")

	// Tracking itself wakes nobody; the run's next milestone does.
	r.reconcile(sid)
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND wakes_manager AND summary LIKE '%Factory Task%'`, sid); got != int64(0) {
		t.Fatalf("wakeups right after tracking = %v", got)
	}
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "Which login provider?"}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(sid)
	var detail string
	if err := r.d.Owner.QueryRow(ctx, `SELECT detail FROM grimm_wakeups WHERE session_id = $1 AND wakes_manager ORDER BY id DESC LIMIT 1`, sid).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "Which login provider?") || !strings.Contains(detail, "ask_kind=clarification") {
		t.Fatalf("ask wakeup = %q", detail)
	}
	var askData []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT data FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_ask'`, sid).Scan(&askData); err != nil {
		t.Fatal(err)
	}
	var ask map[string]any
	_ = json.Unmarshal(askData, &ask)
	if ask["runId"] != runID || ask["linkId"] == nil {
		t.Fatalf("ask card data = %s", askData)
	}

	// Prefill drafts an answer on the tracked run's ask (never answering it).
	if out, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"prefill", runID}, Recommend: "answer", Text: "Use the existing OAuth provider"}); err != nil || !strings.Contains(out, "prefilled") {
		t.Fatalf("prefill = %q, %v", out, err)
	}
	var reply string
	if err := r.d.Owner.QueryRow(ctx, `SELECT ask_prefill->>'reply_text' FROM grimm_workflow_run_status WHERE session_id = $1 AND run_id = $2`, sid, runID).Scan(&reply); err != nil || reply != "Use the existing OAuth provider" {
		t.Fatalf("ask_prefill = %q, %v", reply, err)
	}
	if got := r.one(`SELECT count(*) FROM grimm_workflow_prefills WHERE session_id = $1 AND proposal_id IS NULL AND run_id = $2`, sid, runID); got != int64(1) {
		t.Fatalf("link prefills = %v", got)
	}
	_, err = r.call("mgr-a", Call{Verb: "workflow", Args: []string{"reply", runID}, Text: "Use OAuth"})
	wantStatus(t, err, 403, "cannot reply")
	if got := r.one(`SELECT status FROM workflow_runs WHERE id = $1`, runID); got != "waiting" {
		t.Fatalf("run status after prefill = %v", got)
	}

	// Untrack releases it: no more reads or wakeups.
	if out, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"untrack", runID}}); err != nil || !strings.Contains(out, "untracked") {
		t.Fatalf("untrack = %q, %v", out, err)
	}
	if _, _, status := r.link(sid, runID); status != "released" {
		t.Fatalf("link status after untrack = %s", status)
	}
	_, err = r.call("mgr-a", Call{Verb: "workflow", Args: []string{"status", runID}})
	wantStatus(t, err, 404, "")
	before := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1`, sid)
	if err := wf.ReplyFromBrowser(ctx, r.acct, runID, "OAuth", false); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'failed', error = 'boom' WHERE id = $1`, runID)
	r.reconcile(sid)
	if after := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1`, sid); after != before {
		t.Fatalf("wakeups after untrack %v -> %v", before, after)
	}
	// The other session still tracks it and hears about the failure.
	r.reconcile(other)
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND summary LIKE '%failed%'`, other); got != int64(1) {
		t.Fatalf("other session failure wakeups = %v", got)
	}

	// An unknown run is refused.
	_, err = r.call("mgr-a", Call{Verb: "workflow", Args: []string{"track", "ffffffff"}})
	wantStatus(t, err, 404, "")
}

func TestTrackIsCappedPerSession(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf
	wfID := r.linkWorkflow(wf)
	r.readyAs("mgr-a")
	for i := range MaxTrackedRunsPerSession + 1 {
		runID, err := wf.StartRun(ctx, r.acct, wfID, "Task "+strconv.Itoa(i), "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.call("mgr-a", Call{Verb: "workflow", Args: []string{"track", runID}})
		if i < MaxTrackedRunsPerSession && err != nil {
			t.Fatalf("track %d: %v", i, err)
		}
		if i == MaxTrackedRunsPerSession {
			wantStatus(t, err, 429, "at most")
		}
	}
}

func TestSteerNeedsTheHumanAndTakesOverTheRun(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf
	r.linkWorkflow(wf)
	a := r.readyAs("mgr-a")
	b := r.readyAs("mgr-b")
	c := r.readyAs("mgr-c")

	// Session A proposes the run; the human approves it, so A steers it.
	if _, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task", Text: "Ship it"}); err != nil {
		t.Fatal(err)
	}
	var propID string
	_ = r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, a).Scan(&propID)
	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatal(err)
	}
	var runID string
	_ = r.d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, propID).Scan(&runID)
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-1' WHERE id = $1`, runID)
	r.reconcile(a)
	if got := r.one(`SELECT run_id::text FROM grimm_workflow_runs WHERE proposal_id = $1`, propID); got != runID {
		t.Fatalf("requested link run_id = %v, want %s once started", got, runID)
	}
	if _, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"input", runID}, Text: "From A"}); err != nil {
		t.Fatalf("A input: %v", err)
	}

	// Session B asks to steer: a pending link and an Approve/Deny card naming A as the steerer.
	out, err := r.call("mgr-b", Call{Verb: "workflow", Args: []string{"steer", runID}, Reason: "I own the follow-up"})
	if err != nil || !strings.Contains(out, "pending") {
		t.Fatalf("steer = %q, %v", out, err)
	}
	bLink, mode, status := r.link(b, runID)
	if mode != "steer" || status != "pending" {
		t.Fatalf("B link = %s/%s, want steer/pending", mode, status)
	}
	var cardData []byte
	var cardBody string
	if err := r.d.Owner.QueryRow(ctx, `SELECT body, data FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_steer'`, b).Scan(&cardBody, &cardData); err != nil {
		t.Fatal(err)
	}
	var card map[string]any
	_ = json.Unmarshal(cardData, &card)
	if card["runId"] != runID || card["linkId"] != float64(bLink) || card["holderSessionId"] != a || !strings.Contains(cardBody, "I own the follow-up") {
		t.Fatalf("steer card %q %s", cardBody, cardData)
	}
	var holder string
	if err := r.d.Owner.QueryRow(ctx, `SELECT coalesce(steer_holder_session_id::text, '') FROM grimm_workflow_run_status WHERE link_id = $1`, bLink).Scan(&holder); err != nil || holder != a {
		t.Fatalf("view steer holder = %q, %v", holder, err)
	}
	// While pending B can read but not write.
	if _, err := r.call("mgr-b", Call{Verb: "workflow", Args: []string{"status", runID}}); err != nil {
		t.Fatalf("pending steerer status: %v", err)
	}
	_, err = r.call("mgr-b", Call{Verb: "workflow", Args: []string{"input", runID}, Text: "From B"})
	wantStatus(t, err, 403, "steer")

	// ctl attach re-posts the pending steer card, by run id or link id.
	if out, err := r.call("mgr-b", Call{Verb: "attach", Args: []string{runID[:8]}}); err != nil || !strings.Contains(out, "steer") {
		t.Fatalf("attach by run = %q, %v", out, err)
	}
	if _, err := r.call("mgr-b", Call{Verb: "attach", Args: []string{strconv.FormatInt(bLink, 10)}}); err != nil {
		t.Fatalf("attach by link: %v", err)
	}
	if got := r.one(`SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_attach' AND data->>'targetKind' = 'steer' AND (data->>'linkId')::bigint = $2`, b, bLink); got != int64(2) {
		t.Fatalf("steer attach cards = %v", got)
	}

	// Grimm can never decide it: there is no agent verb, and approve/deny are refused.
	for _, v := range []string{"approve", "deny"} {
		_, err := r.call("mgr-b", Call{Verb: "workflow", Args: []string{v, strconv.FormatInt(bLink, 10)}})
		wantStatus(t, err, 403, "only the human")
	}

	// The human approves in the browser: B steers, A is downgraded to watch.
	wantStatus(t, r.s.DecideRunLink(ctx, r.acct, a, bLink, true), 404, "steer request")
	if err := r.s.DecideRunLink(ctx, r.acct, b, bLink, true); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, mode, status := r.link(b, runID); mode != "steer" || status != "active" {
		t.Fatalf("B after approval = %s/%s", mode, status)
	}
	if _, mode, status := r.link(a, runID); mode != "watch" || status != "active" {
		t.Fatalf("A after takeover = %s/%s, want watch/active", mode, status)
	}
	if err := r.s.DecideRunLink(ctx, r.acct, b, bLink, true); err == nil {
		t.Fatal("deciding twice succeeded")
	}
	_, err = r.call("mgr-a", Call{Verb: "workflow", Args: []string{"input", runID}, Text: "From A again"})
	wantStatus(t, err, 403, "steer")
	if _, err := r.call("mgr-b", Call{Verb: "workflow", Args: []string{"input", runID}, Text: "From B"}); err != nil {
		t.Fatalf("B input after approval: %v", err)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND summary LIKE '%steer%'`, a); got != int64(1) {
		t.Fatalf("A takeover wakeups = %v", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND summary LIKE '%steer%approved%'`, b); got != int64(1) {
		t.Fatalf("B approval wakeups = %v", got)
	}

	// The database itself refuses a second active steerer.
	if _, err := r.d.Owner.Exec(ctx, `INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, mode, link_status) VALUES ($1, $2, $3, 'steer', 'active')`, c, r.acct, runID); err == nil {
		t.Fatal("a second active steerer was inserted")
	}

	// Session C asks too and is denied: it keeps read-only tracking.
	if _, err := r.call("mgr-c", Call{Verb: "workflow", Args: []string{"steer", runID}}); err != nil {
		t.Fatal(err)
	}
	cLink, _, _ := r.link(c, runID)
	if err := r.s.DecideRunLink(ctx, r.acct, c, cLink, false); err != nil {
		t.Fatalf("deny: %v", err)
	}
	if _, mode, status := r.link(c, runID); mode != "watch" || status != "denied" {
		t.Fatalf("C after deny = %s/%s, want watch/denied", mode, status)
	}
	_, err = r.call("mgr-c", Call{Verb: "workflow", Args: []string{"cancel", runID}, Reason: "stop"})
	wantStatus(t, err, 403, "steer")
	if _, err := r.call("mgr-c", Call{Verb: "workflow", Args: []string{"status", runID}}); err != nil {
		t.Fatalf("denied session status: %v", err)
	}
	if _, mode, status := r.link(b, runID); mode != "steer" || status != "active" {
		t.Fatalf("B after C's denial = %s/%s", mode, status)
	}

	// Sign-off stays human-only for the steerer too.
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, runID)
	_, err = r.call("mgr-b", Call{Verb: "workflow", Args: []string{"input", runID}, Text: "Merge it"})
	wantStatus(t, err, 403, "sign-off")

	// The approved steerer can cancel.
	if _, err := r.call("mgr-b", Call{Verb: "workflow", Args: []string{"cancel", runID}, Reason: "The human asked"}); err != nil {
		t.Fatalf("B cancel: %v", err)
	}
	if got := r.one(`SELECT status FROM workflow_runs WHERE id = $1`, runID); got != "canceled" {
		t.Fatalf("run status = %v", got)
	}
}

func TestParseCLITrackUntrackSteer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		sub  string
		want Call
	}{
		{[]string{"ctl", "workflow", "track", "abc12345"}, "track", Call{Args: []string{"track", "abc12345"}}},
		{[]string{"ctl", "workflow", "untrack", "abc12345"}, "untrack", Call{Args: []string{"untrack", "abc12345"}}},
		{[]string{"ctl", "workflow", "steer", "abc12345", "--reason", "follow-up"}, "steer", Call{Args: []string{"steer", "abc12345"}, Reason: "follow-up"}},
	} {
		c, err := ParseCLI(tc.args, strings.NewReader(""))
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if c.Verb != "workflow" || strings.Join(c.Args, " ") != strings.Join(tc.want.Args, " ") || c.Reason != tc.want.Reason {
			t.Fatalf("%v parsed to %+v", tc.args, c)
		}
	}
	for _, bad := range [][]string{
		{"ctl", "workflow", "track"},
		{"ctl", "workflow", "untrack"},
		{"ctl", "workflow", "steer"},
	} {
		if _, err := ParseCLI(bad, strings.NewReader("")); err == nil {
			t.Fatalf("%v parsed", bad)
		}
	}
	for _, want := range []string{"workflow track <run>", "workflow untrack <run>", "workflow steer <run>"} {
		if !strings.Contains(CLIUsage, want) {
			t.Fatalf("CLIUsage lacks %q", want)
		}
	}
	p := managerPrompt(Session{ID: "11111111-1111-4111-8111-111111111111", Host: "host-1", Repo: "/w/app", Branch: "grimm/11111111", MaxWorkers: 10}, nil, nil)
	for _, want := range []string{"workflow track", "workflow untrack", "workflow steer"} {
		if !strings.Contains(p, want) {
			t.Fatalf("manager prompt lacks %q", want)
		}
	}
}

// The re-keyed grimm_workflow_runs: a surrogate id, a link needs a proposal or a run, one link per
// session and run, one active steerer per run, and prefills belong to a link.
func TestRunLinkSchema(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf
	wfID := r.linkWorkflow(wf)
	a := r.readyAs("mgr-a")
	b := r.readyAs("mgr-b")
	if _, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task", Text: "Ship it"}); err != nil {
		t.Fatal(err)
	}
	var id int64
	var mode, status string
	var runIsNull bool
	if err := r.d.Owner.QueryRow(ctx, `SELECT id, mode, link_status, run_id IS NULL FROM grimm_workflow_runs WHERE session_id = $1`, a).Scan(&id, &mode, &status, &runIsNull); err != nil {
		t.Fatal(err)
	}
	if id <= 0 || mode != "requested" || status != "active" || !runIsNull {
		t.Fatalf("requested link = %d %s/%s run null %v", id, mode, status, runIsNull)
	}
	runID, err := wf.StartRun(ctx, r.acct, wfID, "Other task", "")
	if err != nil {
		t.Fatal(err)
	}
	bad := func(what, q string, args ...any) {
		t.Helper()
		if _, err := r.d.Owner.Exec(ctx, q, args...); err == nil {
			t.Fatalf("%s was accepted", what)
		}
	}
	bad("a link to nothing", `INSERT INTO grimm_workflow_runs (session_id, account_id) VALUES ($1, $2)`, b, r.acct)
	bad("an unknown mode", `INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, mode) VALUES ($1, $2, $3, 'drive')`, b, r.acct, runID)
	r.exec(`INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, mode) VALUES ($1, $2, $3, 'watch')`, b, r.acct, runID)
	bad("a second link of one session to one run", `INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, mode) VALUES ($1, $2, $3, 'watch')`, b, r.acct, runID)
	r.exec(`INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, mode, link_status) VALUES ($1, $2, $3, 'steer', 'active')`, a, r.acct, runID)
	bad("a second active steerer", `UPDATE grimm_workflow_runs SET mode = 'steer' WHERE session_id = $1 AND run_id = $2`, b, runID)
	r.exec(`UPDATE grimm_workflow_runs SET mode = 'steer', link_status = 'pending' WHERE session_id = $1 AND run_id = $2`, b, runID)
	bad("an ask prefill without a run or proposal", `INSERT INTO grimm_workflow_prefills (session_id, account_id, target_kind) VALUES ($1, $2, 'ask')`, b, r.acct)
	// A tracked run's ask prefill is keyed by session and run, with no proposal.
	r.exec(`INSERT INTO grimm_workflow_prefills (session_id, account_id, run_id, target_kind, ask_event_id) VALUES ($1, $2, $3, 'ask', 1)`, b, r.acct, runID)
}

// boardPushSpy records the workflow engine's own pushes and which subscriptions each one skipped.
type boardPushSpy struct {
	mu       sync.Mutex
	excluded [][]string
}

func (p *boardPushSpy) SendAccount(_ context.Context, _ int64, _ webpush.Message) (int, int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.excluded = append(p.excluded, nil)
	return 1, 0, nil
}

func (p *boardPushSpy) SendAccountExcept(_ context.Context, _ int64, ex []string, _ webpush.Message) (int, int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.excluded = append(p.excluded, ex)
	return 1, 0, nil
}

func (p *boardPushSpy) last() ([]string, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.excluded) == 0 {
		return nil, 0
	}
	return p.excluded[len(p.excluded)-1], len(p.excluded)
}

// A tracked run's ask reaches the session's phone once, through Grimm: the board's own ask push
// leaves that phone out, until the session untracks the run.
func TestTrackedRunAskSkipsTheGrimmPhoneInTheBoardPush(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	spy := &boardPushSpy{}
	wf.Push = spy
	r.s.Workflows = wf
	wfID := r.linkWorkflow(wf)
	sid := r.readyAs("mgr-a")
	sub := r.addTestSub("phone")
	r.exec(`UPDATE accounts SET grimm_phone_notifications = true WHERE id = $1`, r.acct)
	r.exec(`UPDATE grimm_messages SET origin_is_phone = true, origin_subscription_id = $2 WHERE session_id = $1 AND kind = 'human'`, sid, sub)

	runID, err := wf.StartRun(ctx, r.acct, wfID, "Fix the login page", "")
	if err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-1' WHERE id = $1`, runID)
	if _, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"track", runID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "Which provider?"}); err != nil {
		t.Fatal(err)
	}
	ex, n := spy.last()
	if n != 1 || !slices.Contains(ex, sub) {
		t.Fatalf("board ask push excluded %v (%d pushes), want the tracking session's phone %s", ex, n, sub)
	}
	// Nor does the board record its own chat bubble for the tracked run: Grimm's covers it.
	if got := r.one(`SELECT count(*) FROM notification_events WHERE conversation_id = $1`, "workflow-"+runID); got != int64(0) {
		t.Fatalf("standalone bubble events for a tracked run = %v", got)
	}

	if _, err := r.call("mgr-a", Call{Verb: "workflow", Args: []string{"untrack", runID}}); err != nil {
		t.Fatal(err)
	}
	if err := wf.ReplyFromBrowser(ctx, r.acct, runID, "OAuth", false); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "And the scopes?"}); err != nil {
		t.Fatal(err)
	}
	if ex, n := spy.last(); n != 2 || slices.Contains(ex, sub) {
		t.Fatalf("after untrack the board ask push excluded %v (%d pushes), want the phone included", ex, n)
	}
	if got := r.one(`SELECT count(*) FROM notification_events WHERE conversation_id = $1`, "workflow-"+runID); got != int64(1) {
		t.Fatalf("standalone bubble events after untrack = %v, want 1", got)
	}
}
