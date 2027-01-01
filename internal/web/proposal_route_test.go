package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (r *postRig) reviewer(b bot.Bot, scope string) string {
	r.t.Helper()
	turn := r.turn(b)
	knownTurn(r.t, r.d, turn, "agent-"+b.Slug)
	grantBotSession(r.t, r.h, r.key, turn, `{"op":"request",`+scope+`,"actions":["proposal-approve","proposal-reject","proposal-edit"],"ttl":"1d","reason":"Review runs"}`)
	return turn
}

func (r *postRig) fileRun(more map[string]any) string {
	r.t.Helper()
	return needsProposal(r.t, r.h, r.key, r.wf, "Check the garden plan", more, map[string]string{workflow.AgentHeader: knownFiler})
}

func (r *postRig) routed(id, want string) {
	r.t.Helper()
	if n := needsValue[int](r.t, r.d, `SELECT count(*) FROM needs_you WHERE id=$1`, id); (n == 1) != (want == "") || n > 1 {
		r.t.Errorf("owner rows = %d, expected deciding bot %q", n, want)
	}
	got := needsValue[string](r.t, r.d, `SELECT coalesce((SELECT bot_id::text FROM workflow_proposal_bot_waits WHERE proposal_id=$1),'')`, id)
	if got != want {
		r.t.Errorf("deciding bot = %q, want %q", got, want)
	}
}

func (r *postRig) proposalAction(turn, id, action, body string, want int) {
	r.t.Helper()
	rec := call(r.t, anon(r.h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+id+"/"+action, body, hostJSON(r.key))
	if rec.Code != want {
		r.t.Fatalf("%s = %d %s, want %d", action, rec.Code, rec.Body, want)
	}
}

func TestProposalRouteVisibility(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	needsExec(t, r.d, `UPDATE bots SET is_primary=true WHERE id=$1`, r.bot.ID)
	turn := r.reviewer(r.bot, `"scope":"all"`)
	id := r.fileRun(map[string]any{"input": "Review the layout. Limits: no spending, no new access."})
	if n := bootOf(t, r.h, "/bots").Needs; n.Total != 0 || n.Recent != 0 || len(n.Items) != 0 {
		t.Errorf("unexpected owner card: %+v", n)
	}
	if code, res := sqlPost(t, r.h, q(`SELECT count(*) FROM needs_you WHERE kind='proposal' OR NOT older`)); code != 200 || len(res.Rows) != 1 || res.Rows[0][0] != float64(0) {
		t.Errorf("menu counts = %v %v", code, res.Rows)
	}
	if rows, err := readWorkflows(t.Context(), r.d.Owner, r.wf); err != nil || len(rows) != 1 || rows[0].PendingProposals != 0 {
		t.Errorf("workflow count includes delegated run (rows=%d, err=%v)", len(rows), err)
	}
	r.routed(id, r.bot.ID)
	for _, m := range []map[string]any{
		{"title": "Review", "reason": "decision", "request": id},
		{"title": "Review", "reason": "decision", "body": "/workflow-proposals/" + id},
	} {
		r.notify(turn, m, 409)
	}
	if n := needsValue[int](t, r.d, `SELECT (SELECT count(*) FROM notification_events)+(SELECT count(*) FROM bot_owner_posts)`); n != 0 {
		t.Fatalf("leaked %d notices/posts", n)
	}
	if err := r.h.(*testServer).srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := needsValue[int](t, r.d, `SELECT advisor_wake_attempts FROM workflow_proposals WHERE id=$1`, id); n != 0 {
		t.Fatalf("advisor attempts = %d", n)
	}
	page := get(t, r.h, "/workflow-proposals/"+id, nil)
	if page.Code != 200 || !strings.Contains(page.Body.String(), "Waiting for Fern") {
		t.Errorf("missing reviewer on detail page (%d)", page.Code)
	}
	r.owner("POST", "/api/workflow-proposals/"+id+"/approve", `{"revision":1}`, 200, nil)
}

func TestProposalRouteEligibility(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	r.routed(r.fileRun(nil), "")
	other := r.ownerMain("mint", "Mint")
	second := r.reviewer(other, `"scope":"repo","scopeValue":"/w/app"`)
	first := r.reviewer(r.bot, `"scope":"workflow","scopeValue":"`+r.wf+`"`)
	needsExec(t, r.d, `UPDATE bots SET is_primary=true WHERE id=$1`, r.bot.ID)
	id := r.fileRun(nil)
	r.routed(id, r.bot.ID)
	r.proposalAction(first, id, "approve", `{"revision":1}`, 200)
	own := proposeRunAs(t, r.h, r.key, r.wf, "Review paths", "Check paths", "agent-fern", "", "")
	r.routed(own, other.ID)
	r.proposalAction(first, own, "approve", `{}`, 403)
	r.proposalAction(second, own, "approve", `{"revision":1}`, 200)
	edited := r.fileRun(nil)
	r.proposalAction(first, edited, "edit", `{"summary":"Check the paths"}`, 200)
	r.routed(edited, other.ID)
	r.proposalAction(first, edited, "approve", `{"revision":2}`, 403)
	r.proposalAction(second, edited, "approve", `{"revision":2}`, 200)
	outside := agentTokenSignoffWorkflow(t, r.h, "/w/other")
	bad := proposeRunAs(t, r.h, r.key, outside, "Count seeds", "Count seeds", knownFiler, "", "")
	r.routed(bad, "")
	for _, turn := range []string{first, second} {
		r.proposalAction(turn, bad, "approve", `{}`, 403)
	}
	unknown := r.proposal("Check plans")
	r.routed(unknown, "")
	r.proposalAction(first, unknown, "approve", `{}`, 403)
	needsExec(t, r.d, `UPDATE bots SET status='paused' WHERE id=$1`, r.bot.ID)
	active := r.fileRun(nil)
	r.routed(active, other.ID)
	needsExec(t, r.d, `UPDATE agent_approval_tokens SET revoked_at=now() WHERE bot_id=$1`, other.ID)
	r.routed(active, "")
	r.routed(r.fileRun(nil), "")
}

func TestProposalRouteSessionLimits(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.turn(r.bot)
	knownTurn(t, r.d, turn, "agent-fern")
	grantBotSession(t, r.h, r.key, turn, `{"op":"request","scope":"all","actions":["proposal-reject"],"ttl":"1d","reason":"Review runs"}`)
	id := r.fileRun(nil)
	r.routed(id, "")
	r.proposalAction(turn, id, "approve", `{"revision":1}`, 403)
	grantBotSession(t, r.h, r.key, turn, `{"op":"request","scope":"workflows","workflows":["`+r.wf+`"],"actions":["proposal-approve"],"ttl":"1d","reason":"Review one workflow"}`)
	own := r.fileRun(map[string]any{"proposedBy": "bot:fern"})
	r.routed(own, "")
	r.proposalAction(turn, own, "approve", `{"revision":1}`, 403)
	id = r.fileRun(map[string]any{"summary": "Check the tokenization of accessible text", "reason": "Show the paymentless path"})
	r.routed(id, r.bot.ID)
	r.proposalAction(turn, id, "approve", `{"revision":1}`, 200)
	needsExec(t, r.d, `UPDATE bots SET status='archived',deleted_at=now() WHERE id=$1`, r.bot.ID)
	r.routed(r.fileRun(nil), "")
	needsExec(t, r.d, `UPDATE bots SET status='active',deleted_at=NULL WHERE id=$1`, r.bot.ID)
	needsExec(t, r.d, `UPDATE agent_approval_tokens SET expires_at=now() WHERE bot_id=$1`, r.bot.ID)
	id = r.fileRun(nil)
	r.routed(id, "")
	r.proposalAction(turn, id, "approve", `{"revision":1}`, 401)
}

func TestProposalRouteSQLGuards(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	r.reviewer(r.bot, `"scope":"all"`)
	id := r.fileRun(nil)
	r.routed(id, r.bot.ID)
	needsExec(t, r.d, `UPDATE workflow_proposals SET secret_slots='[{"name":"Example"}]' WHERE id=$1`, id)
	r.routed(id, "")
	needsExec(t, r.d, `UPDATE workflow_proposals SET secret_slots='[]' WHERE id=$1`, id)
	needsExec(t, r.d, `UPDATE hosts SET ephemeral=true WHERE name='host-1'`)
	r.routed(id, "")
	needsExec(t, r.d, `UPDATE workflow_proposals SET host='host-1' WHERE id=$1`, id)
	r.routed(id, "")
}

func TestProposalRouteOwnerNeeds(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.reviewer(r.bot, `"scope":"all"`)
	for _, label := range []string{"money", "access", "message", "destructive", "security", "other"} {
		r.routed(r.fileRun(map[string]any{"ownerNeed": label}), "")
	}
	for _, words := range []string{"Pay $25 for bulbs", "Grant access to the garden", "Email the supplier", "Send a message to Sam", "Delete the old file", "Security review", "Rotate credentials", "Destructive cleanup", "Ping the coordinator", "Revoke an invite", "Reset two-factor authentication", "Purchase an annual plan", "Destroy a database", "Shred the backup"} {
		for _, field := range []string{"summary", "reason"} {
			r.routed(r.fileRun(map[string]any{field: words}), "")
		}
	}
	secret := r.fileRun(map[string]any{"secretSlots": []map[string]string{{"name": "Example", "purpose": "Check the garden"}}})
	r.routed(secret, "")
	r.proposalAction(turn, secret, "approve", `{}`, 403)
	r.routed(proposeWorkflowUpdateForTest(t, r.h, r.key, r.wf, "Change the plan", workflow.Starting), "")
	r.routed(r.fileRun(map[string]any{"operation": "bot_update", "botId": r.bot.ID, "bot": map[string]any{"name": "New name"}, "workflowId": "", "input": ""}), "")
	perm := requestAgentToken(t, r.h, r.key, `{"scope":"all","actions":["input"],"ttl":"1h","reason":"Review"}`)
	if needOf(needsRows(t, r.h), perm.ID) == nil {
		t.Fatal("permission hidden")
	}
	needsExec(t, r.d, `UPDATE hosts SET ephemeral=true WHERE name='host-1'`)
	r.routed(r.fileRun(map[string]any{"host": "host-1"}), "")
}

func TestProposalRouteCitedMessage(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	r.reviewer(r.bot, `"scope":"all"`)
	for _, field := range []string{"summary", "reason"} {
		id := r.fileRun(map[string]any{field: "Check the plan, as asked by Fern in message 12."})
		r.routed(id, r.bot.ID)
		if got := needsValue[string](t, r.d, `SELECT coalesce(bot_id::text,'') FROM workflow_proposal_routes WHERE proposal_id=$1 AND revision=1`, id); got != r.bot.ID {
			t.Errorf("%s: route's bot = %q, want %q", field, got, r.bot.ID)
		}
		r.decisionSweep()
		r.decisionBody(id, 1, r.bot.ID)
	}
	for _, more := range []map[string]any{
		{"reason": "As asked in message 12.", "ownerNeed": "other"},
		{"reason": "Send message 12 to the guest"},
		{"summary": "Delete the old plan", "reason": "As asked in message 12."},
	} {
		r.routed(r.fileRun(more), "")
	}
}

func TestProposalRoutePassAudit(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.reviewer(r.bot, `"scope":"all"`)
	other := r.reviewer(r.ownerMain("mint", "Mint"), `"scope":"all"`)
	needsExec(t, r.d, "UPDATE bots SET is_primary=true WHERE id=$1", r.bot.ID)
	id := r.fileRun(nil)
	r.routed(id, r.bot.ID)
	const pass = `{"revision":1,"reason":"Check the seedlings"}`
	r.proposalAction(other, id, "pass", pass, 403)
	r.proposalAction(turn, id, "pass", `{"revision":1}`, 400)
	r.proposalAction(turn, id, "pass", `{"revision":2,"reason":"Check the seedlings"}`, 409)
	for range 2 {
		r.proposalAction(turn, id, "pass", pass, 200)
	}
	r.proposalAction(turn, id, "pass", `{"revision":1,"reason":"Move the seedlings"}`, 409)
	const uses = `SELECT count(*) FROM audit u WHERE u.action = 'grant.use' AND request_id=$1 AND permission='proposal-pass'`
	if n := needsValue[int](t, r.d, uses, id); n != 5 {
		t.Errorf("got %d rows for four refusals, a pass and its replay", n)
	}
	for _, tc := range []struct {
		turn, actor string
		allowed     bool
		want        int
	}{{other, "bot:mint", false, 1}, {turn, "bot:fern", false, 3}, {turn, "bot:fern", true, 1}} {
		n := needsValue[int](t, r.d, uses+` AND data->>'workflow_id'=$2 AND turn_id=$3 AND agent_id=$4 AND (result='done')=$5
			AND (result='done' OR data->>'refusal' <> '') AND strpos(to_jsonb(u)::text,'seedlings')=0`, id, r.wf, tc.turn, tc.actor, tc.allowed)
		if n != tc.want {
			t.Errorf("%s allowed=%v got %d correctly attributed rows without handoff text, want %d", tc.actor, tc.allowed, n, tc.want)
		}
	}
}

func TestProposalRouteDeadlineAndPass(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.reviewer(r.bot, `"scope":"all"`)
	other := r.reviewer(r.ownerMain("mint", "Mint"), `"scope":"all"`)
	needsExec(t, r.d, `UPDATE bots SET is_primary=true, quiet_hours='{"start":"00:00","end":"23:59","tz":"UTC"}' WHERE id=$1`, r.bot.ID)
	id := r.fileRun(nil)
	r.proposalAction(other, id, "pass", `{"revision":1,"reason":"Other"}`, 403)
	r.proposalAction(turn, id, "pass", `{"revision":1,"reason":" "}`, 400)
	r.owner("POST", "/api/workflow-proposals/"+id+"/edit", `{"summary":"Check paths","input":"Check the garden"}`, 204, nil)
	for _, act := range []string{"pass", "reject", "approve"} {
		body := `{"revision":1,"reason":"Old"}`
		if act == "approve" {
			body = `{"revision":1}`
		}
		r.proposalAction(turn, id, act, body, 409)
	}
	r.routed(id, r.bot.ID)
	srv := httptest.NewServer(anon(r.h))
	defer srv.Close()
	home := t.TempDir()
	file := filepath.Join(home, "host.key")
	if err := os.WriteFile(file, []byte(r.key), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home, "HOST_SERVER": srv.URL, "HOST_KEY_FILE": file, "INTELLIGENCE_BOT_TURN_ID": turn}
	for range 2 {
		var output bytes.Buffer
		if cli.BotCLI(t.Context(), []string{"proposals", "pass", "--proposal", id, "--revision", "2", "--why", "Needs a choice"}, func(k string) string { return env[k] }, strings.NewReader(""), &output, &output, srv.Client()) != 0 {
			t.Fatal(output.String())
		}
	}
	r.routed(id, "")
	if n := needsValue[int](t, r.d, `SELECT count(*) FROM audit WHERE action = 'grant.use' AND permission='proposal-pass' AND result = 'done' AND request_id=$1`, id); n != 1 {
		t.Fatalf("passes=%d", n)
	}
	r.proposalAction(turn, id, "pass", `{"revision":2,"reason":"Different"}`, 409)
	if row := needOf(needsRows(t, r.h), id); row == nil || !strings.Contains(row.Reason, "Needs a choice") {
		t.Fatalf("pass reason missing: %+v", row)
	}
	r.owner("POST", "/api/workflow-proposals/"+id+"/edit", `{"summary":"Another plan","input":"Check paths"}`, 204, nil)
	r.routed(id, "")
	orig := r.fileRun(nil)
	needsExec(t, r.d, `UPDATE workflow_proposals SET created_at=now()-interval '119 minutes' WHERE id=$1`, orig)
	needsExec(t, r.d, `UPDATE workflow_proposal_routes SET first_filed_at=(SELECT created_at FROM workflow_proposals WHERE id=$1) WHERE proposal_id=$1`, orig)
	next := r.fileRun(map[string]any{"replacesId": orig})
	r.owner("POST", "/api/workflow-proposals/"+next+"/edit", `{"summary":"Review layout","input":"Check paths"}`, 204, nil)
	r.routed(next, r.bot.ID)
	if !needsValue[bool](t, r.d, `SELECT due_at=(SELECT created_at FROM workflow_proposals WHERE id=$1)+interval '2 hours' FROM workflow_proposal_bot_waits WHERE proposal_id=$2`, orig, next) {
		t.Fatal("deadline restarted")
	}
	needsExec(t, r.d, `UPDATE workflow_proposal_routes SET first_filed_at=now()-interval '2 hours' WHERE proposal_id=$1`, next)
	r.routed(next, "")
	r.proposalAction(turn, next, "pass", `{"revision":2,"reason":"Late"}`, 409)
	r.owner("POST", "/api/workflow-proposals/"+next+"/edit", `{"summary":"Review layout again","input":"Check beds"}`, 204, nil)
	r.routed(next, "")
	if !needsValue[bool](t, r.d, `SELECT max(first_filed_at) FILTER (WHERE revision=3)=min(first_filed_at) FROM workflow_proposal_routes WHERE proposal_id=$1`, next) {
		t.Fatal("edit reset the deadline")
	}
	for range 2 {
		h := newServer(t, r.d, r.d.Owner, "v")
		if needOf(needsRows(t, h), next) == nil {
			t.Fatal("missing after restart")
		}
	}
}

// What a grant covers is applied as it is filed and goes to no reviewer. What it does not cover, or what the owner
// is to decide, waits: with a reviewer (out of Needs you), or with the owner.
func TestPreapprovedRunSkipsReview(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	r.reviewer(r.bot, `"scope":"repo","scopeValue":"/w/app"`)
	_, covers := issueAgentToken(t, r.h, r.key, `{"scope":"repo","scopeValue":"/w/app","actions":["proposal-auto-approve"],"ttl":"1h"}`)
	_, elsewhere := issueAgentToken(t, r.h, r.key, `{"scope":"repo","scopeValue":"/w/other","actions":["proposal-auto-approve"],"ttl":"1h"}`)
	file := func(token string, more map[string]any, want int) preapproved {
		t.Helper()
		m := map[string]any{"operation": "run", "workflowId": r.wf, "summary": "Check the garden plan", "input": "Check the garden plan"}
		for k, v := range more {
			m[k] = v
		}
		out, _ := proposeWith(t, r.h, proposalJSON(t, m), with(withPreapproval(r.key, token, ""), workflow.AgentHeader, knownFiler), want)
		return out
	}

	asks := requestAgentToken(t, r.h, r.key, `{"scope":"repo","scopeValue":"/w/app","actions":["proposal-auto-approve","proposal-auto-approve-privileged"],"ttl":"1h"}`)
	if title := needsValue[string](t, r.d, `SELECT title FROM needs_you WHERE id=$1`, asks.ID); !strings.Contains(title, "start the runs I propose, make the workflow changes I propose") {
		t.Errorf("the request asks %q", title)
	}

	done := file(covers, nil, http.StatusCreated)
	if done.Status != "applied" {
		t.Fatalf("covered run = %+v", done)
	}
	r.decisionSweep()
	if n := needsValue[int](t, r.d, `SELECT (SELECT count(*) FROM workflow_proposal_routes WHERE proposal_id=$1 AND bot_id IS NOT NULL)
		+ (SELECT count(*) FROM needs_you_candidates WHERE id=$1)
		+ (SELECT count(*) FROM bot_messages WHERE origin_class='system' AND strpos(body,$1::text)>0)`, done.ID); n != 0 {
		t.Errorf("an applied run is still put to someone (%d)", n)
	}

	waits := file(elsewhere, nil, http.StatusCreated)
	r.routed(waits.ID, r.bot.ID)
	if n := needsValue[int](t, r.d, `SELECT count(*) FROM needs_you_candidates WHERE id=$1`, waits.ID); n != 1 {
		t.Errorf("a run at a reviewer has %d candidate rows, want 1", n)
	}

	r.routed(file(covers, map[string]any{"autoApprove": false}, http.StatusCreated).ID, "")
	need := file(covers, map[string]any{"ownerNeed": "money"}, http.StatusCreated)
	r.routed(need.ID, "")
	r.routed(file(covers, map[string]any{"replacesId": need.ID}, http.StatusCreated).ID, "")
	before := needsValue[int](t, r.d, `SELECT count(*) FROM workflow_proposals`)
	file(covers, map[string]any{"ownerNeed": "money", "autoApprove": true}, http.StatusForbidden)
	if n := needsValue[int](t, r.d, `SELECT count(*) FROM workflow_proposals`); n != before {
		t.Errorf("a refused claim filed %d proposals", n-before)
	}
}

// A turn woken to decide one request reads words that anyone filed: it starts nothing of its own.
func TestDecisionTurnPreapprovesNothing(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.turn(r.bot)
	knownTurn(t, r.d, turn, "agent-"+r.bot.Slug)
	grantBotSession(t, r.h, r.key, turn, `{"op":"request","scope":"repo","scopeValue":"/w/app","actions":["proposal-approve","proposal-auto-approve"],"ttl":"1d"}`)
	path := "/api/bot-turns/" + turn + "/proposals"
	body := func(more string) string {
		return `{"operation":"run","workflowId":"` + r.wf + `","summary":"Check the paths","input":"Check the paths"` + more + `}`
	}
	if out, raw := proposeAt(t, r.h, path, body(""), hostJSON(r.key), http.StatusCreated); out.Status != "applied" {
		t.Fatalf("an ordinary turn = %s", raw)
	}
	id := r.fileRun(nil)
	r.routed(id, r.bot.ID)
	needsExec(t, r.d, `UPDATE workflow_proposal_routes SET wake_message_id=(SELECT trigger_message_id FROM bot_turns WHERE id=$1), woken_at=now() WHERE proposal_id=$2`, turn, id)
	if out, raw := proposeAt(t, r.h, path, body(""), hostJSON(r.key), http.StatusCreated); out.Status != "pending" {
		t.Errorf("a decision turn = %s", raw)
	}
	proposeAt(t, r.h, path, body(`,"autoApprove":true`), hostJSON(r.key), http.StatusConflict)
	r.proposalAction(turn, id, "approve", `{"revision":1}`, 200)
}

// A bot is never asked to review what its own turn filed, whatever agent the request names.
func TestProposalRouteSkipsTheFilingBot(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.reviewer(r.bot, `"scope":"all"`)
	body := `{"operation":"run","workflowId":"` + r.wf + `","summary":"Check the paths","input":"Check the paths"}`
	own := func() string {
		out, _ := proposeAt(t, r.h, "/api/bot-turns/"+turn+"/proposals", body, with(hostJSON(r.key), workflow.AgentHeader, knownFiler), http.StatusCreated)
		return out.ID
	}
	r.routed(own(), "")
	other := r.ownerMain("mint", "Mint")
	r.reviewer(other, `"scope":"all"`)
	r.routed(own(), other.ID)
}
