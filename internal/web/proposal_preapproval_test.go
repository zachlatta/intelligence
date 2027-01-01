package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Tests for proposals that a pre-approval grant covers (docs/workflows.md): filed and
// applied in one request, by a token or a bot's session. Every name here is invented.

type preapproved struct {
	ID               string `json:"id"`
	Status           string `json:"status"`
	AutoApproved     bool   `json:"autoApproved"`
	OnBehalfOf       bool   `json:"onBehalfOf"`
	AgentTokenID     string `json:"agentTokenId"`
	Grant            string `json:"grant"`
	StartedRunID     string `json:"startedRunId"`
	WorkflowID       string `json:"workflowId"`
	BotID            string `json:"botId"`
	Replayed         bool   `json:"replayed"`
	AutoApprovalNote string `json:"autoApprovalNote"`
}

func proposalJSON(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func withPreapproval(key, token, idem string) map[string]string {
	hdr := hostJSON(key)
	if token != "" {
		hdr[workflow.AgentTokenHeader] = token
	}
	if idem != "" {
		hdr["Idempotency-Key"] = idem
	}
	return hdr
}

func proposeAt(t *testing.T, h http.Handler, path, body string, hdr map[string]string, want int) (preapproved, string) {
	t.Helper()
	rec := call(t, anon(h), http.MethodPost, path, body, hdr)
	if rec.Code != want {
		t.Fatalf("POST %s = %d %s, want %d", path, rec.Code, rec.Body, want)
	}
	var out preapproved
	if want/100 == 2 {
		decodeBotBody(t, rec.Body.Bytes(), &out)
	}
	return out, rec.Body.String()
}

func proposeWith(t *testing.T, h http.Handler, body string, hdr map[string]string, want int) (preapproved, string) {
	t.Helper()
	return proposeAt(t, h, "/api/workflow-proposals", body, hdr, want)
}

func scalar[T any](t *testing.T, d dbtest.DB, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := d.Owner.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func refusedUses(t *testing.T, d dbtest.DB, token, like string) int {
	t.Helper()
	return scalar[int](t, d, `SELECT count(*)::int FROM audit WHERE action = 'grant.use' AND grant_id = $1 AND result = 'refused' AND data->>'refusal' ILIKE '%' || $2 || '%'`, token, like)
}

// A run proposal that a launch grant covers starts its run in the same request, once per idempotency key, with who
// acted, the token, the grant and the snapshots on record, and nobody is asked or told to decide anything.
func TestPreapprovedRunAppliesOnceWithProvenance(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	id, token := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"],"ttl":"1h"}`)
	body := proposalJSON(t, map[string]any{"operation": "run", "workflowId": wf, "summary": "Check the docs", "input": "Check the docs"})

	out, raw := proposeWith(t, h, body, withPreapproval(key, token, "once-1"), http.StatusCreated)
	if out.Status != "applied" || !out.AutoApproved || !out.OnBehalfOf || out.AgentTokenID != id || out.Grant != "launch" || out.StartedRunID == "" || out.Replayed {
		t.Fatalf("pre-approved run = %s", raw)
	}
	if strings.Contains(raw, token) {
		t.Fatal("the answer repeats the token")
	}
	again, raw := proposeWith(t, h, body, withPreapproval(key, token, "once-1"), http.StatusOK)
	if again.ID != out.ID || again.StartedRunID != out.StartedRunID || !again.Replayed || !again.AutoApproved {
		t.Fatalf("retry = %s, want proposal %s again", raw, out.ID)
	}
	other := proposalJSON(t, map[string]any{"operation": "run", "workflowId": wf, "summary": "Other", "input": "Something else"})
	proposeWith(t, h, other, withPreapproval(key, token, "once-1"), http.StatusConflict)
	if n := scalar[int](t, d, `SELECT count(*)::int FROM workflow_runs WHERE workflow_id = $1`, wf); n != 1 {
		t.Fatalf("%d runs, want 1", n)
	}

	code, res := sqlPost(t, h, q(`SELECT s.effective_status, s.proposer, s.filed_by_agent_id, s.decided_agent_token_id::text, s.decided_agent_id, s.auto_approved_action,
		s.before_state = s.after_state, s.before_state->>'version', e.data->>'decision', e.data->'on_behalf_of', e.grant_id::text, e.agent_id,
		u.permission, u.result = 'done', u.run_id::text, r.agent_token_id::text
		FROM workflow_proposal_status s JOIN audit e ON e.action = 'request.decided' AND e.request_id = s.id
		JOIN audit u ON u.action = 'grant.use' AND u.request_id = s.id JOIN workflow_runs r ON r.id = s.started_run_id WHERE s.id = `+sqlString(out.ID)))
	want := []any{"applied", "host:host-1", "agent-helper", id, "agent-helper", "launch", true, "1", "approved", true, id, "agent-helper", "launch", true, out.StartedRunID, id}
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("audit trail = %d %+v, want one row", code, res.Rows)
	}
	for i := range want {
		if res.Rows[0][i] != want[i] {
			t.Errorf("audit column %d = %v, want %v", i, res.Rows[0][i], want[i])
		}
	}
	if n := scalar[int](t, d, `SELECT count(*)::int FROM audit_log WHERE action = 'workflow_proposal.approved' AND object_id = $1 AND summary->>'on_behalf_of' = 'true'`, out.ID); n != 1 {
		t.Errorf("%d approvals in the audit log, want 1", n)
	}
	if untold := scalar[bool](t, d, `SELECT asker_told_at IS NULL FROM workflow_proposals WHERE id = $1`, out.ID); untold {
		t.Error("the agent would be sent word of its own approval")
	}
}

// What no grant covers stays a pending proposal, saying why, or, for a caller that claims auto-approval, is refused:
// nothing is filed, and the token's log has the reason.
func TestPreapprovalOutOfScope(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	in, other := agentTokenSignoffWorkflow(t, h, "/w/app"), agentTokenSignoffWorkflow(t, h, "/w/other")
	id, token := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+in+`","actions":["launch"],"ttl":"1h"}`)
	run := func(wf string, more map[string]any) string {
		b := map[string]any{"operation": "run", "workflowId": wf, "summary": "Do it", "input": "Do it"}
		for k, v := range more {
			b[k] = v
		}
		return proposalJSON(t, b)
	}
	claim := map[string]any{"autoApprove": true}
	hdr := withPreapproval(key, token, "")

	out, raw := proposeWith(t, h, run(other, nil), hdr, http.StatusCreated)
	if out.Status != "pending" || out.AutoApproved || out.AutoApprovalNote == "" {
		t.Fatalf("unclaimed, out of scope = %s", raw)
	}
	before := scalar[int](t, d, `SELECT count(*)::int FROM workflow_proposals`)
	_, raw = proposeWith(t, h, run(other, claim), hdr, http.StatusForbidden)
	if !strings.Contains(raw, "pre-approv") {
		t.Errorf("refusal does not say the scope: %s", raw)
	}
	if refusedUses(t, d, id, "pre-approv") != 1 {
		t.Error("the refusal is not in the token's log")
	}
	// Secret slots and a host of the agent's choosing are beyond a launch grant.
	proposeWith(t, h, run(in, map[string]any{"autoApprove": true, "secretSlots": []map[string]any{{"name": "Example key"}}}), hdr, http.StatusForbidden)
	proposeWith(t, h, run(in, map[string]any{"autoApprove": true, "host": "auto"}), hdr, http.StatusForbidden)
	// No token at all, and one nobody issued.
	proposeWith(t, h, run(in, claim), hostJSON(key), http.StatusForbidden)
	proposeWith(t, h, run(in, claim), withPreapproval(key, "iapt_unknown", ""), http.StatusUnauthorized)
	if after := scalar[int](t, d, `SELECT count(*)::int FROM workflow_proposals`); after != before {
		t.Errorf("refused claims left %d proposals", after-before)
	}
	if n := scalar[int](t, d, `SELECT count(*)::int FROM workflow_runs`); n != 0 {
		t.Errorf("%d runs started", n)
	}
	// The caller may ask for the owner's own review of something it could do.
	if out, raw := proposeWith(t, h, run(in, map[string]any{"autoApprove": false}), hdr, http.StatusCreated); out.Status != "pending" {
		t.Errorf("autoApprove false = %s", raw)
	}
	// Launch repositories bind a pre-approved run as they bind a launch.
	_, bound := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+in+`","actions":["launch"],"launchRepos":["/w/other"],"ttl":"1h"}`)
	proposeWith(t, h, run(in, claim), withPreapproval(key, bound, ""), http.StatusForbidden)
}

// An expired or revoked token pre-approves nothing: a claim is refused (401) and logged, and a plain proposal waits.
func TestPreapprovalEndsWithTheToken(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	body := map[string]any{"operation": "run", "workflowId": wf, "summary": "Do it", "input": "Do it"}
	for name, end := range map[string]string{
		"expired": `UPDATE agent_approval_tokens SET expires_at = now() - interval '1 minute' WHERE id = $1`,
		"revoked": `UPDATE agent_approval_tokens SET revoked_at = now() WHERE id = $1`,
	} {
		id, token := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"],"ttl":"1h"}`)
		needsExec(t, d, end, id)
		delete(body, "autoApprove")
		if out, raw := proposeWith(t, h, proposalJSON(t, body), withPreapproval(key, token, ""), http.StatusCreated); out.Status != "pending" || !strings.Contains(out.AutoApprovalNote, "expired") {
			t.Errorf("%s: %s", name, raw)
		}
		body["autoApprove"] = true
		proposeWith(t, h, proposalJSON(t, body), withPreapproval(key, token, ""), http.StatusUnauthorized)
		if refusedUses(t, d, id, "expired or revoked") != 1 {
			t.Errorf("%s: the refused claim is not in the token's log", name)
		}
	}
	if n := scalar[int](t, d, `SELECT count(*)::int FROM workflow_runs`); n != 0 {
		t.Errorf("%d runs started", n)
	}
}

// proposal-approve is for other agents' proposals. Only proposal-auto-approve, which the owner grants by itself and
// never for the whole account, lets an agent's own proposal apply, in its repository or workflows.
func TestOwnProposalsNeedTheirOwnGrant(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	app, other := agentTokenSignoffWorkflow(t, h, "/w/app"), agentTokenSignoffWorkflow(t, h, "/w/other")
	run := func(wf string) string {
		return proposalJSON(t, map[string]any{"operation": "run", "workflowId": wf, "summary": "Do it", "input": "Do it", "autoApprove": true})
	}
	old, oldToken := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/app","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"1h"}`)
	proposeWith(t, h, run(app), withPreapproval(key, oldToken, ""), http.StatusForbidden)
	if refusedUses(t, d, old, "pre-approv") != 1 {
		t.Error("the refusal is not in the token's log")
	}
	for name, ask := range map[string]string{
		"every run":            `{"scope":"all","actions":["proposal-auto-approve"]}`,
		"privileged by itself": `{"scope":"repo","scopeValue":"/w/app","actions":["proposal-auto-approve-privileged"]}`,
	} {
		if rec := call(t, h, http.MethodPost, "/api/agent-tokens", ask, hostJSON(key)); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", name, rec.Code, rec.Body)
		}
	}
	_, token := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/app","actions":["proposal-auto-approve"],"ttl":"1h"}`)
	if out, raw := proposeWith(t, h, run(app), withPreapproval(key, token, ""), http.StatusCreated); out.Grant != "proposal-auto-approve" || out.StartedRunID == "" {
		t.Errorf("in its repository = %s", raw)
	}
	proposeWith(t, h, run(other), withPreapproval(key, token, ""), http.StatusForbidden)
	// The approve route still never takes an agent's own proposal.
	own := proposeRunAs(t, h, key, app, "Own", "Own", knownFiler, "", "")
	needsExec(t, d, `UPDATE agent_approval_tokens SET requested_host = 'host-1', requested_agent_id = $1`, knownFiler)
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+own+"/approve", `{}`, tokenJSON(oldToken)); rec.Code != http.StatusForbidden {
		t.Errorf("approving its own proposal = %d %s", rec.Code, rec.Body)
	}
}

// With the privileged grant an agent's own change to a workflow in scope applies, and can be undone; one that would
// reach further (its project, secrets, triggers or a human sign-off) waits for the owner.
func TestPreapprovedWorkflowChangeStaysInsideItsGrant(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	var def workflow.Definition
	if err := json.Unmarshal([]byte(scalar[string](t, d, `SELECT definition::text FROM workflow_versions WHERE workflow_id = $1`, wf)), &def); err != nil {
		t.Fatal(err)
	}
	name := scalar[string](t, d, `SELECT name FROM workflows WHERE id = $1`, wf)
	update := func(version int, change func(*workflow.Definition)) string {
		next := def
		next.Steps = append([]workflow.Step(nil), def.Steps...)
		change(&next)
		return proposalJSON(t, map[string]any{"operation": "update", "workflowId": wf, "baseVersion": version, "summary": "Change it", "autoApprove": true,
			"workflow": map[string]any{"name": name, "description": "", "definition": next}})
	}
	words := func(n *workflow.Definition) { n.Steps[0].Instructions = "Build {{input}} with care." }
	_, runsOnly := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["proposal-auto-approve"],"ttl":"1h"}`)
	proposeWith(t, h, update(1, words), withPreapproval(key, runsOnly, ""), http.StatusForbidden)

	_, token := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["proposal-auto-approve","proposal-auto-approve-privileged"],"ttl":"1h"}`)
	hdr := withPreapproval(key, token, "")
	for what, change := range map[string]func(*workflow.Definition){
		"project":       func(n *workflow.Definition) { n.Project.Directory = "/w/other" },
		"api trigger":   func(n *workflow.Definition) { n.APITrigger = true },
		"human signoff": func(n *workflow.Definition) { n.Steps[1].RequireHumanSignoff = false },
		"signoff step":  func(n *workflow.Definition) { n.Steps = append(n.Steps[:1:1], n.Steps[2]) },
		"runtime and secrets": func(n *workflow.Definition) {
			n.Runtime, n.Secrets, n.Project.Directory = workflow.RuntimeV2, []string{"example/key"}, "https://github.com/example/widget"
		},
	} {
		if _, raw := proposeWith(t, h, update(1, change), hdr, http.StatusForbidden); raw == "" {
			t.Errorf("%s: no reason", what)
		}
	}
	if v := scalar[int](t, d, `SELECT version FROM workflows WHERE id = $1`, wf); v != 1 {
		t.Fatalf("a refused change made version %d", v)
	}
	out, raw := proposeWith(t, h, update(1, words), hdr, http.StatusCreated)
	if out.Grant != "proposal-auto-approve-privileged" || out.Status != "applied" {
		t.Fatalf("change in scope = %s", raw)
	}
	if ok := scalar[bool](t, d, `SELECT before_state->>'version' = '1' AND after_state->>'version' = '2' AND before_state <> after_state FROM workflow_proposals WHERE id = $1`, out.ID); !ok {
		t.Error("the snapshots do not show the change")
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+out.ID+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Errorf("the owner undoes it = %d %s", rec.Code, rec.Body)
	}
}

// A bot's proposal from its own turn applies at once under its live session, needing no other bot, and is on record as
// the bot's; a bot's session never changes a bot, and without a session the proposal waits as before.
func TestBotSessionPreapprovesItsOwnProposals(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	b, turn := startedBotTurn(t, h, "docs-bot")
	run := map[string]any{"operation": "run", "workflowId": wf, "summary": "Check the docs", "input": "Check the docs"}
	path := "/api/bot-turns/" + turn + "/proposals"

	if out, raw := proposeAt(t, h, path, proposalJSON(t, run), hostJSON(key), http.StatusCreated); out.Status != "pending" || !strings.Contains(out.AutoApprovalNote, "session") {
		t.Fatalf("without a session = %s", raw)
	}
	sess := grantBotSession(t, h, key, turn, `{"op":"request","scope":"repo","scopeValue":"/w/app","actions":["proposal-auto-approve"],"ttl":"1d"}`)
	viaHeader := hostJSON(key)
	viaHeader[workflow.BotTurnHeader] = turn
	for name, propose := range map[string]func() (preapproved, string){
		"turn route": func() (preapproved, string) {
			return proposeAt(t, h, path, proposalJSON(t, run), hostJSON(key), http.StatusCreated)
		},
		"header": func() (preapproved, string) {
			return proposeWith(t, h, proposalJSON(t, run), viaHeader, http.StatusCreated)
		},
	} {
		out, raw := propose()
		if out.Status != "applied" || out.AgentTokenID != sess {
			t.Fatalf("%s: %s", name, raw)
		}
		if ok := scalar[bool](t, d, `SELECT p.decided_agent_id = 'bot:docs-bot' AND p.proposed_by = 'bot:docs-bot' AND p.owner_bot_id = $2 AND e.bot_id = $2 AND e.turn_id = $3 AND (e.data->>'on_behalf_of')::boolean
			FROM workflow_proposals p JOIN audit e ON e.action = 'request.decided' AND e.request_id = p.id WHERE p.id = $1`, out.ID, b.ID, turn); !ok {
			t.Errorf("%s: the bot and its turn are not on record", name)
		}
	}
	proposeAt(t, h, path, proposalJSON(t, map[string]any{"operation": "bot_update", "botId": b.ID, "summary": "Rename", "autoApprove": true, "bot": map[string]any{"name": "Better Name"}}), hostJSON(key), http.StatusForbidden)
	// Another host's key does not speak for the turn.
	proposeAt(t, h, path, proposalJSON(t, run), hostJSON(keyOf(t, h, "host-2")), http.StatusNotFound)
}

// Bot changes apply under the same grants as the direct bot routes, and never what only the owner decides. Files
// are kept as an agent's words, not the owner's.
func TestPreapprovedBotChanges(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	acct := h.(*testServer).acct.ID
	key := keyOf(t, h, "host-1")
	b, _ := startedBotTurn(t, h, "garden-bot")
	change := func(op string, more map[string]any) string {
		m := map[string]any{"operation": op, "summary": "Change a bot", "autoApprove": true}
		for k, v := range more {
			m[k] = v
		}
		return proposalJSON(t, m)
	}
	edit, create := withPreapproval(key, botToken(t, h, acct, "bot_edit"), ""), withPreapproval(key, botToken(t, h, acct, "create"), "")
	out, raw := proposeWith(t, h, change("bot_update", map[string]any{"botId": b.ID, "bot": map[string]any{"role": "Tends beds", "files": map[string]string{"notes.md": "Beds"}}}), edit, http.StatusCreated)
	if out.Grant != "bot_edit" || out.BotID != b.ID {
		t.Fatalf("bot_update = %s", raw)
	}
	if origin := scalar[string](t, d, `SELECT origin_class FROM bot_files WHERE bot_id = $1 AND path = 'notes.md'`, b.ID); origin == bot.OriginOwner {
		t.Error("an agent's file is kept as the owner's words")
	}
	for what, req := range map[string]string{
		"emergency": change("bot_update", map[string]any{"botId": b.ID, "bot": map[string]any{"allowEmergencyNotices": true}}),
		"delete":    change("bot_delete", map[string]any{"botId": b.ID}),
	} {
		if _, raw := proposeWith(t, h, req, edit, http.StatusForbidden); raw == "" {
			t.Errorf("%s: no reason", what)
		}
	}
	spec := map[string]any{"slug": "seed-bot", "name": "Seed Bot", "provider": "claude", "model": "m", "bgProvider": "claude", "bgModel": "m"}
	out, raw = proposeWith(t, h, change("bot_create", map[string]any{"bot": spec}), create, http.StatusCreated)
	if out.Grant != "create" || scalar[string](t, d, `SELECT created_by_agent_token_id::text FROM bots WHERE id = $1`, out.BotID) != out.AgentTokenID {
		t.Errorf("bot_create = %s", raw)
	}
	spec["slug"], spec["primary"] = "head-bot", true
	proposeWith(t, h, change("bot_create", map[string]any{"bot": spec}), create, http.StatusForbidden)

	// Several at once: all or none.
	many, raw := proposeWith(t, h, proposalJSON(t, map[string]any{"operation": "bot_update", "botIds": []string{"garden-bot", "seed-bot"}, "summary": "Both", "bot": map[string]any{"maxTurns": 3}}), withPreapproval(key, edit[workflow.AgentTokenHeader], "both"), http.StatusCreated)
	if !many.AutoApproved || scalar[int](t, d, `SELECT count(*)::int FROM bots WHERE max_turns = 3`) != 2 {
		t.Errorf("two bots = %s", raw)
	}
}

// A message for Channels is posted in the owner's name, so no grant pre-approves it: not launch, create or bot_edit,
// not proposal-auto-approve(-privileged), not a bot's own session. Claimed, it is refused, logged and nothing is
// filed; unclaimed, it waits for the owner, saying why, and nothing is posted.
func TestChannelPostIsNeverPreapproved(t *testing.T) {
	t.Parallel()
	h, turn, host := commsDemo(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := strings.TrimPrefix(host["Authorization"], "Bearer ")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	post := func(more map[string]any) string {
		b := postProposal(map[string]any{"channel": "general", "topic": "Feed is late", "text": "@alpha-bot why is the feed late?"})
		for k, v := range more {
			b[k] = v
		}
		return proposalJSON(t, b)
	}
	const owners = "posted in their name"
	launchID, launch := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"],"ttl":"1h"}`)
	autoID, auto := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/app","actions":["proposal-auto-approve","proposal-auto-approve-privileged"],"ttl":"1h"}`)
	all := botToken(t, h, ts.acct.ID, "create", "bot_edit", "proposal-approve", "proposal-approve-privileged")
	allID := scalar[string](t, ts.d, `SELECT id::text FROM agent_approval_tokens WHERE token_hash = encode(sha256(convert_to($1, 'UTF8')), 'hex')`, all)
	for name, tok := range map[string]struct{ id, token string }{"launch": {launchID, launch}, "auto-approve": {autoID, auto}, "scope all": {allID, all}} {
		hdr := withPreapproval(key, tok.token, "")
		if _, raw := proposeWith(t, h, post(map[string]any{"autoApprove": true}), hdr, http.StatusForbidden); !strings.Contains(raw, owners) {
			t.Errorf("%s: claimed = %s, want the owner's", name, raw)
		}
		if refusedUses(t, ts.d, tok.id, owners) != 1 {
			t.Errorf("%s: the refused claim is not in the token's log", name)
		}
		if out, raw := proposeWith(t, h, post(nil), hdr, http.StatusCreated); out.Status != "pending" || out.AutoApproved || !strings.Contains(out.AutoApprovalNote, owners) {
			t.Errorf("%s: unclaimed = %s, want pending for the owner", name, raw)
		}
		if out, raw := proposeWith(t, h, post(map[string]any{"autoApprove": false}), hdr, http.StatusCreated); out.Status != "pending" || out.AutoApproved {
			t.Errorf("%s: autoApprove false = %s", name, raw)
		}
	}

	// a bot's own session, from its turn
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"repo","scopeValue":"/w/app","actions":["proposal-auto-approve","proposal-auto-approve-privileged"],"ttl":"1d"}`)
	path := "/api/bot-turns/" + turn + "/proposals"
	if _, raw := proposeAt(t, h, path, post(map[string]any{"autoApprove": true}), host, http.StatusForbidden); !strings.Contains(raw, owners) {
		t.Errorf("bot session, claimed = %s, want the owner's", raw)
	}
	if out, raw := proposeAt(t, h, path, post(nil), host, http.StatusCreated); out.Status != "pending" || out.AutoApproved {
		t.Errorf("bot session, unclaimed = %s, want pending for the owner", raw)
	}

	if n := ts.count(t, `SELECT count(*) FROM workflow_proposals WHERE operation = 'channel_post' AND (status <> 'pending' OR auto_approved_action <> '' OR decided_agent_token_id IS NOT NULL)`); n != 0 {
		t.Errorf("%d channel_post proposals were decided by a grant", n)
	}
	if n := ts.count(t, `SELECT count(*) FROM workflow_proposals WHERE operation = 'channel_post'`); n != 7 {
		t.Errorf("%d channel_post proposals, want the 7 unclaimed ones", n)
	}
	if n := ts.count(t, `SELECT count(*) FROM comms_messages WHERE proposal_id IS NOT NULL`) + ts.count(t, `SELECT count(*) FROM comms_topics WHERE title = 'Feed is late'`); n != 0 {
		t.Errorf("%d messages and topics were posted", n)
	}
}

// The review panel of Bots chat (one tap) takes a request for the pre-approval permissions as one it knows: Needs you
// says them in words, and approving as asked grants them. A run proposal that grant covers is then applied as it is
// filed, with the grant on record in workflow_proposal_status.
func TestBotsPanelGrantsPreapproval(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	seeds := s.Workflow(t, "Seeds")
	req := requestAgentToken(t, s.Handler, s.HostKey, `{"scope":"workflow","scopeValue":"`+seeds+`","actions":["proposal-auto-approve","proposal-auto-approve-privileged"],"ttl":"1h","reason":"Tend the seeds"}`)
	if title := s.SQL(t, `SELECT title FROM needs_you_candidates WHERE kind = 'permission' AND id = $1::uuid`, req.ID); !strings.Contains(title, "start the runs I propose, make the workflow changes I propose for Seeds") {
		t.Errorf("Needs you title = %q", title)
	}
	page, form := s.reviewPanel(t, "agent-tokens", req.ID)
	if strings.Contains(page, "decide it in Intelligence") {
		t.Fatal("the panel does not know the pre-approval permissions")
	}
	s.submitPanel(t, "agent-tokens", req.ID, "approve", form, 303)
	if got := s.SQL(t, `SELECT status || ' ' || scope || ' ' || array_to_string(actions, ',') FROM agent_approval_tokens WHERE id = $1`, req.ID); got != "approved workflow proposal-auto-approve,proposal-auto-approve-privileged" {
		t.Fatalf("granted %q", got)
	}
	code, token := claimAgentToken(t, s.Handler, s.HostKey, req.ID, req.ClaimSecret)
	if code != http.StatusOK {
		t.Fatalf("claim = %d", code)
	}
	body := proposalJSON(t, map[string]any{"operation": "run", "workflowId": seeds, "summary": "Water the seeds", "input": "Water the seeds", "autoApprove": true})
	out, raw := proposeWith(t, s.Handler, body, withPreapproval(s.HostKey, token, ""), http.StatusCreated)
	if out.Status != "applied" || out.Grant != "proposal-auto-approve" || out.AgentTokenID != req.ID {
		t.Fatalf("covered run = %s", raw)
	}
	if got := s.SQL(t, `SELECT auto_approved_action || ' ' || effective_status FROM workflow_proposal_status WHERE id = $1`, out.ID); got != "proposal-auto-approve applied" {
		t.Errorf("on record: %q", got)
	}
}

// Every bot action a proposal can make takes the grant that the direct bot route does.
func TestPreapprovalBotGrantsFollowTheBotRoutes(t *testing.T) {
	t.Parallel()
	for op, grant := range workflow.BotProposalGrants {
		if needs := bot.TokenGrants[op]; len(needs) != 1 || needs[0] != grant {
			t.Errorf("%s: a proposal takes %s, the bot route %v", op, grant, needs)
		}
	}
	if len(workflow.BotProposalGrants) != 4 {
		t.Errorf("%d bot operations have a grant, want 4", len(workflow.BotProposalGrants))
	}
}

// The direct token routes leave the same proposal record: one trail for every write an agent makes.
func TestDirectTokenWritesAreOnTheProposalRecord(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	acct := h.(*testServer).acct.ID
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, launch := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"],"ttl":"1h"}`)
	for range 2 { // a retry records nothing more
		if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/workflows/"+wf+"/runs", `{"input":"Check the docs"}`, launchJSON(launch, "one")); rec.Code/100 != 2 {
			t.Fatalf("launch = %d %s", rec.Code, rec.Body)
		}
	}
	admin := tokenJSON(botToken(t, h, acct, "create", "bot_edit", "bot_delete", "bot_unarchive"))
	def := scalar[string](t, d, `SELECT definition::text FROM workflow_versions WHERE workflow_id = $1`, wf)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/agent-token/workflows", `{"name":"Made by an agent","definition":` + def + `}`},
		{http.MethodPost, "/api/bots", `{"slug":"pond-bot","name":"Pond Bot","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`},
		{http.MethodPut, "/api/bots/pond-bot", `{"role":"Minds the pond"}`},
		{http.MethodPut, "/api/bots/pond-bot/files", `{"path":"notes.md","content":"Reeds"}`},
		{http.MethodDelete, "/api/bots/pond-bot/files?path=notes.md", ``},
		{http.MethodDelete, "/api/bots/pond-bot", ``},
		{http.MethodPost, "/api/bots/pond-bot/unarchive", `{}`},
	} {
		if rec := call(t, anon(h), c.method, c.path, c.body, admin); rec.Code/100 != 2 {
			t.Fatalf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	code, res := sqlPost(t, h, q(`SELECT s.operation, s.auto_approved_action, count(*), bool_and(s.status = 'applied' AND (e.data->>'on_behalf_of')::boolean AND e.grant_id = s.decided_agent_token_id AND u.result = 'done' AND s.after_state IS NOT NULL)
		FROM workflow_proposal_status s JOIN audit e ON e.action = 'request.decided' AND e.request_id = s.id JOIN audit u ON u.action = 'grant.use' AND u.request_id = s.id
		GROUP BY 1, 2 ORDER BY 1, 2`))
	got, _ := json.Marshal(res.Rows)
	want := `[["bot_create","create",1,true],["bot_delete","bot_delete",1,true],["bot_unarchive","bot_unarchive",1,true],["bot_update","bot_edit",3,true],["create","create",1,true],["run","launch",1,true]]`
	if code != http.StatusOK || string(got) != want {
		t.Errorf("records = %d %s\nwant %s", code, got, want)
	}
	// The last change can be undone from its record.
	last := scalar[string](t, d, `SELECT id::text FROM workflow_proposals WHERE operation = 'bot_unarchive'`)
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+last+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Errorf("undo = %d %s", rec.Code, rec.Body)
	}
}

// propose_mutation takes the token in a header, never as an argument, and says what became of the proposal.
func TestMCPProposeMutationWithAPreapproval(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	id, token := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"],"ttl":"1h"}`)
	_, mcp := mintMCP(t, h)
	ask := func(hdr string, args map[string]any) (preapproved, bool) {
		headers := map[string]string{"Authorization": "Bearer " + mcp, "Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
		if hdr != "" {
			headers[workflow.AgentTokenHeader], headers[workflow.AgentHeader] = hdr, "claude-session:0123abcd"
		}
		rec := call(t, anon(h), http.MethodPost, "/mcp", proposalJSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "propose_mutation", "arguments": args}}), headers)
		var out struct {
			Result struct {
				IsError           bool        `json:"isError"`
				StructuredContent preapproved `json:"structuredContent"`
			} `json:"result"`
		}
		decodeBotBody(t, rec.Body.Bytes(), &out)
		return out.Result.StructuredContent, out.Result.IsError
	}
	args := map[string]any{"operation": "run", "workflowId": wf, "summary": "Check", "input": "Check", "idempotencyKey": "mcp-1"}
	out, isErr := ask(token, args)
	if isErr || out.Status != "applied" || out.AgentTokenID != id {
		t.Fatalf("with a token: %+v", out)
	}
	if again, _ := ask(token, args); again.ID != out.ID || !again.Replayed {
		t.Errorf("retry: %+v", again)
	}
	delete(args, "idempotencyKey")
	if out, isErr := ask("", args); isErr || out.Status != "pending" {
		t.Errorf("without a token: %+v", out)
	}
	args["autoApprove"] = true
	if _, isErr := ask("", args); !isErr {
		t.Error("a claim without a token was not refused")
	}
	if n := scalar[int](t, d, `SELECT count(*)::int FROM workflow_runs`); n != 1 {
		t.Errorf("%d runs, want 1", n)
	}
	for _, word := range []string{"autoApprove", "idempotencyKey", "--auto-approve", workflow.AgentTokenHeader} {
		if !strings.Contains(proposalHelp, word) {
			t.Errorf("propose_mutation_help does not tell of %s", word)
		}
	}
	if strings.Contains(proposalHelp, "no change runs until the account owner opens") {
		t.Error("a pre-approved proposal applies even without PUBLIC_URL")
	}
}

// A live token pre-approves only in its own account: with another account's host key it is no more
// than an unknown one, its log gets nothing, and nothing is filed.
func TestPreapprovalStaysInItsAccount(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	token := botToken(t, h, h.(*testServer).fixture.acct.ID, "create")
	_, otherKey, _ := otherAccount(t, h, d)
	body := func(host string) string {
		def := workflow.Starting
		def.Host = host
		return `{"operation":"create","summary":"New workflow","autoApprove":true,"workflow":` + wfBody(t, "New", def) + `}`
	}
	_, raw := proposeWith(t, h, body("other-host"), withPreapproval(otherKey, token, ""), http.StatusUnauthorized)
	if strings.Contains(raw, token) {
		t.Error("the refusal repeats the token")
	}
	if n := scalar[int](t, d, `SELECT (SELECT count(*) FROM audit WHERE action = 'grant.use')::int + (SELECT count(*) FROM workflow_proposals)::int`); n != 0 {
		t.Errorf("%d uses and proposals on record, want none", n)
	}
	// The same request in the token's own account is applied.
	if out, raw := proposeWith(t, h, body("host-1"), withPreapproval(key, token, ""), http.StatusCreated); out.Status != "applied" || out.Grant != "create" {
		t.Errorf("in its own account: %s", raw)
	}
}

// The direct route that makes a workflow refuses what no grant pre-approves, as a proposal is, and logs it: else its
// holder could make a workflow that reaches secrets and then start it with its own pre-approved run.
func TestDirectCreateStaysInsidePreapproval(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	id, token := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/app","actions":["create","proposal-auto-approve"],"ttl":"1h"}`)
	base := workflow.Starting
	base.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	v2 := func(n *workflow.Definition) {
		n.Runtime, n.Project.Directory = "v2", "https://github.com/example/app"
	}
	create := func(change func(*workflow.Definition)) *httptest.ResponseRecorder {
		def := base
		change(&def)
		return call(t, anon(h), http.MethodPost, "/api/agent-token/workflows", wfBody(t, "New", def), tokenJSON(token))
	}
	for i, c := range []struct {
		why    string
		change func(*workflow.Definition)
	}{
		{"secrets", func(n *workflow.Definition) { v2(n); n.Secrets = []string{"example/key"} }},
		{"PDW", func(n *workflow.Definition) { v2(n); n.PDW = workflow.PDWWrite }},
		{"automatic trigger", func(n *workflow.Definition) { n.Trigger = workflow.TriggerEmail }},
		{"API", func(n *workflow.Definition) { n.APITrigger = true }},
	} {
		if rec := create(c.change); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), c.why) {
			t.Errorf("%s = %d %s, want 403", c.why, rec.Code, rec.Body)
		}
		if n := refusedUses(t, d, id, c.why); n != 1 {
			t.Errorf("%s: %d refusals logged, want 1", c.why, n)
		}
		if n := scalar[int](t, d, `SELECT (SELECT count(*) FROM workflows WHERE created_by_agent_token_id = $1)::int + (SELECT count(*) FROM workflow_proposals)::int`, id); n != 0 {
			t.Fatalf("%s: %d workflows and proposals after refusal %d, want none", c.why, n, i+1)
		}
	}
	// A plain one is made, and its run starts under the same token: the chain reaches no secret.
	rec := create(func(*workflow.Definition) {})
	var made struct{ WorkflowID string }
	decodeBotBody(t, rec.Body.Bytes(), &made)
	if rec.Code/100 != 2 || made.WorkflowID == "" {
		t.Fatalf("a plain workflow = %d %s", rec.Code, rec.Body)
	}
	run := proposalJSON(t, map[string]any{"operation": "run", "workflowId": made.WorkflowID, "summary": "Check", "input": "Check", "autoApprove": true})
	if out, raw := proposeWith(t, h, run, withPreapproval(key, token, ""), http.StatusCreated); out.Status != "applied" {
		t.Errorf("its run = %s", raw)
	}
}

// A token's change to a bot's routine is on the proposal record, once, with the routine before and after, and can be
// undone from there.
func TestTokenRoutineChangesAreOnTheProposalRecord(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	acct := h.(*testServer).acct.ID
	hdr := tokenJSON(botToken(t, h, acct, "create", "bot_edit"))
	send := func(method, path, body string, as map[string]string) string {
		t.Helper()
		rec := call(t, anon(h), method, path, body, as)
		if rec.Code/100 != 2 {
			t.Fatalf("%s %s = %d %s", method, path, rec.Code, rec.Body)
		}
		var out struct{ ID string }
		if rec.Body.Len() > 0 {
			decodeBotBody(t, rec.Body.Bytes(), &out)
		}
		return out.ID
	}
	send(http.MethodPost, "/api/bots", `{"slug":"pond-bot","name":"Pond Bot","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, hdr)
	id := send(http.MethodPost, "/api/bots/pond-bot/routines", `{"name":"Check the reeds","instructions":"Look","every":"2h"}`, hdr)
	send(http.MethodPut, "/api/bots/pond-bot/routines/"+id, `{"instructions":"Look twice","status":"paused"}`, hdr)
	send(http.MethodDelete, "/api/bots/pond-bot/routines/"+id, ``, hdr)
	code, res := sqlPost(t, h, q(`SELECT p.before_state->>'instructions', p.after_state->>'instructions', p.after_state->>'status', p.operation || ' ' || p.status,
			p.auto_approved_action, (e.data->>'on_behalf_of')::boolean AND e.grant_id = p.decided_agent_token_id, u.permission
		FROM workflow_proposals p JOIN audit e ON e.action = 'request.decided' AND e.request_id = p.id JOIN audit u ON u.action = 'grant.use' AND u.request_id = p.id
		WHERE p.operation LIKE 'bot%' AND p.operation <> 'bot_create' ORDER BY u.id`))
	got, _ := json.Marshal(res.Rows)
	want := `[[null,"Look","active","bot_routine_create applied","bot_edit",true,"bot_routine_create"],["Look","Look twice","paused","bot_routine_update applied","bot_edit",true,"bot_routine_update"],["Look twice","Look twice","paused","bot_routine_delete applied","bot_edit",true,"bot_routine_delete"]]`
	if code != http.StatusOK || string(got) != want {
		t.Fatalf("records = %d %s\nwant %s", code, got, want)
	}
	last := scalar[string](t, d, `SELECT request_id::text FROM audit WHERE action = 'grant.use' AND permission = 'bot_routine_delete' AND result = 'done'`)
	page := get(t, h, "/workflow-proposals/"+last, nil)
	if !strings.Contains(page.Body.String(), "Look twice") || !strings.Contains(page.Body.String(), `data-action="undo"`) {
		t.Errorf("the page does not show the routine, or offers no Undo")
	}
	mustDecide(t, h, last, "undo")
	if got := scalar[string](t, d, `SELECT instructions || ' ' || status FROM bot_routines WHERE id = $1`, id); got != "Look twice paused" {
		t.Errorf("brought back it is %q", got)
	}
	// The owner's own change, and one that is refused, leave no record.
	n := scalar[int](t, d, `SELECT count(*)::int FROM workflow_proposals`)
	if rec := call(t, h, http.MethodPost, "/api/bots/pond-bot/routines", `{"name":"Mine","instructions":"Look","every":"2h"}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("owner = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/pond-bot/routines", `{"name":"No","instructions":"Look","every":"2h"}`, tokenJSON(botToken(t, h, acct, "input"))); rec.Code != http.StatusForbidden {
		t.Errorf("without the grant = %d %s", rec.Code, rec.Body)
	}
	if now := scalar[int](t, d, `SELECT count(*)::int FROM workflow_proposals`); now != n {
		t.Errorf("%d records, want %d", now, n)
	}
}

// A claim made under a bot's session that has ended is refused, and in that session's log.
func TestEndedBotSessionLogsARefusedClaim(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]string{
		"expired": `UPDATE agent_approval_tokens SET expires_at = now() - interval '1 minute' WHERE id = $1`,
		"revoked": `UPDATE agent_approval_tokens SET revoked_at = now(), revoked_by = 'account:1' WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			sendReport(t, h, wfReport())
			key := keyOf(t, h, "host-1")
			wf := agentTokenSignoffWorkflow(t, h, "/w/app")
			b, turn := startedBotTurn(t, h, "docs-bot")
			path := "/api/bot-turns/" + turn + "/proposals"
			body := map[string]any{"operation": "run", "workflowId": wf, "summary": "Check", "input": "Check", "autoApprove": true}
			proposeAt(t, h, path, proposalJSON(t, body), hostJSON(key), http.StatusUnauthorized) // it never had one: nowhere to log it
			sess := grantBotSession(t, h, key, turn, `{"op":"request","scope":"repo","scopeValue":"/w/app","actions":["proposal-auto-approve"],"ttl":"1d"}`)
			if _, err := d.Owner.Exec(t.Context(), end, sess); err != nil {
				t.Fatal(err)
			}
			ts := h.(*testServer)
			other := extraAccountFor(t, ts, "other")
			if got, err := ts.srv.wf.EndedBotAgentSession(t.Context(), other.ID, b.ID); !errors.Is(err, workflow.ErrNotFound) || got.ID != "" {
				t.Errorf("another account saw ended session %q, error %v", got.ID, err)
			}
			proposeAt(t, h, path, proposalJSON(t, body), hostJSON(key), http.StatusUnauthorized)
			if ok := scalar[bool](t, d, `SELECT count(*) = 1 AND bool_and(result = 'refused' AND data->>'refusal' <> '' AND agent_id = 'bot:docs-bot' AND turn_id = $2 AND data->>'workflow_id' = $3)
				FROM audit WHERE action = 'grant.use' AND grant_id = $1`, sess, turn, wf); !ok {
				t.Error("the refusal is not in the ended session's log")
			}
			if n := scalar[int](t, d, `SELECT (SELECT count(*) FROM workflow_proposals)::int + (SELECT count(*) FROM workflow_runs)::int`); n != 0 {
				t.Errorf("%d proposals and runs, want none", n)
			}
			delete(body, "autoApprove") // with no claim it waits, and that is no refusal
			if out, raw := proposeAt(t, h, path, proposalJSON(t, body), hostJSON(key), http.StatusCreated); out.Status != "pending" || out.AutoApprovalNote == "" {
				t.Errorf("without a claim = %s", raw)
			}
			if n := refusedUses(t, d, sess, ""); n != 1 {
				t.Errorf("%d refusals logged, want 1", n)
			}
		})
	}
}

// Tests for what the server itself knows of the bot that files a proposal (workflow_proposals.filed_by_bot_id), and
// for the one order in which direct bot changes and proposals take their locks. Every name here is invented.

func with(hdr map[string]string, more ...string) map[string]string {
	out := map[string]string{}
	for k, v := range hdr {
		out[k] = v
	}
	for i := 0; i < len(more); i += 2 {
		out[more[i]] = more[i+1]
	}
	return out
}

// proposal-approve never lets a bot approve what its own turn filed, whatever agent or name the request claimed.
func TestBotNeverApprovesWhatItsTurnFiled(t *testing.T) {
	t.Parallel()
	for _, runtime := range []string{"container", "host"} {
		t.Run(runtime, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			sendReport(t, h, wfReport())
			key := keyOf(t, h, "host-1")
			wf := agentTokenSignoffWorkflow(t, h, "/w/app")
			b, turn := startedBotTurn(t, h, "reviewer-bot")
			_, otherTurn := startedBotTurn(t, h, "writer-bot")
			grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d"}`)
			_, unrelated := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/other","actions":["proposal-auto-approve"],"ttl":"1h"}`)
			as := hostJSON(key)
			if runtime == "container" {
				as = inContainer(t, h, d, key, turn)
			} else {
				needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, created_at) VALUES ('host-1', 'agent-reviewer', 'w-app', now())`)
				needsExec(t, d, `UPDATE bot_turns SET agent_id = 'agent-reviewer' WHERE id = $1`, turn)
			}
			body := proposalJSON(t, map[string]any{"operation": "run", "workflowId": wf, "summary": "Print the signs", "input": "Do it", "proposedBy": "Someone else"})
			approve := func(id string) (int, string) {
				rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+id+"/approve", `{}`, as)
				return rec.Code, rec.Body.String()
			}
			viaHeader := with(hostJSON(key), workflow.BotTurnHeader, turn, workflow.AgentHeader, knownFiler)
			for name, file := range map[string]func() (preapproved, string){
				"turn route": func() (preapproved, string) {
					return proposeAt(t, h, "/api/bot-turns/"+turn+"/proposals", body, with(as, workflow.AgentHeader, knownFiler), http.StatusCreated)
				},
				"host route": func() (preapproved, string) {
					return proposeWith(t, h, body, viaHeader, http.StatusCreated)
				},
				"host route with a token too": func() (preapproved, string) {
					return proposeWith(t, h, body, with(viaHeader, workflow.AgentTokenHeader, unrelated), http.StatusCreated)
				},
			} {
				out, raw := file()
				if out.Status != "pending" {
					t.Fatalf("%s: filed = %s", name, raw)
				}
				if code, said := approve(out.ID); code != http.StatusForbidden || !strings.Contains(said, "its own agent or bot filed") {
					t.Errorf("%s: the bot approves its own proposal = %d %s", name, code, said)
				}
				if status := scalar[string](t, d, `SELECT status FROM workflow_proposals WHERE id = $1`, out.ID); status != "pending" {
					t.Errorf("%s: the proposal is %s", name, status)
				}
				if by := scalar[string](t, d, `SELECT coalesce(filed_by_bot_id::text, '') FROM workflow_proposal_status WHERE id = $1`, out.ID); by != b.ID {
					t.Errorf("%s: filed by bot %q on record, want %s", name, by, b.ID)
				}
			}
			// another bot's is still its to approve
			out, _ := proposeAt(t, h, "/api/bot-turns/"+otherTurn+"/proposals", body, with(hostJSON(key), workflow.AgentHeader, knownFiler), http.StatusCreated)
			if code, said := approve(out.ID); code != http.StatusOK {
				t.Errorf("another bot's proposal = %d %s", code, said)
			}
		})
	}
}

// replacesId withdraws only what the same bot filed: never a proposal of its host's, its owner's agents' or another
// bot's. A refusal files nothing and leaves the other as it was.
func TestBotReplacesOnlyItsOwnProposals(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "contained-bot")
	_, otherTurn := startedBotTurn(t, h, "other-bot")
	contained := inContainer(t, h, d, key, turn)
	path, otherPath := "/api/bot-turns/"+turn+"/proposals", "/api/bot-turns/"+otherTurn+"/proposals"
	body := func(replaces string) string {
		m := map[string]any{"operation": "run", "workflowId": wf, "summary": "Do it", "input": "Do it"}
		if replaces != "" {
			m["replacesId"] = replaces
			m["proposedBy"] = "bot:other-bot"
		}
		return proposalJSON(t, m)
	}
	hosts, _ := proposeWith(t, h, body(""), with(hostJSON(key), workflow.AgentHeader, knownFiler), http.StatusCreated)
	others, _ := proposeAt(t, h, otherPath, body(""), hostJSON(key), http.StatusCreated)
	own, _ := proposeAt(t, h, path, body(""), contained, http.StatusCreated)
	status := func(id string) string {
		return scalar[string](t, d, `SELECT status FROM workflow_proposals WHERE id = $1`, id)
	}
	refused := func(what, path, target string, hdr map[string]string) {
		t.Helper()
		before := scalar[int](t, d, `SELECT count(*)::int FROM workflow_proposals`)
		rec := call(t, anon(h), http.MethodPost, path, body(target), hdr)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "replace") {
			t.Errorf("%s = %d %s, want 403", what, rec.Code, rec.Body)
		}
		if s := status(target); s != "pending" {
			t.Errorf("%s: the other proposal is %s", what, s)
		}
		if n := scalar[int](t, d, `SELECT count(*)::int FROM workflow_proposals`); n != before {
			t.Errorf("%s filed %d proposals", what, n-before)
		}
	}
	spoof := with(contained, workflow.AgentHeader, knownFiler)
	refused("a host agent's, in its name", path, hosts.ID, spoof)
	refused("another bot's", path, others.ID, contained)
	viaHeader := with(hostJSON(key), workflow.BotTurnHeader, otherTurn, workflow.AgentHeader, knownFiler)
	refused("a host agent's, by the header", "/api/workflow-proposals", hosts.ID, viaHeader)
	refused("another bot's, by the header", "/api/workflow-proposals", own.ID, viaHeader)
	refused("a bot's, with no turn named", "/api/workflow-proposals", own.ID, hostJSON(key))

	next, _ := proposeAt(t, h, path, body(own.ID), contained, http.StatusCreated)
	if s := status(own.ID); s != "withdrawn" || status(next.ID) != "pending" {
		t.Errorf("its own is %s, and what replaced it %s", s, status(next.ID))
	}
	proposeWith(t, h, body(hosts.ID), hostJSON(key), http.StatusCreated) // a host's own, as before
	if s := status(hosts.ID); s != "withdrawn" {
		t.Errorf("the host's own replaced proposal is %s", s)
	}
}

// Two bots of one host that file with the same idempotency key are two filers.
func TestIdempotencyKeyIsTheFilingBots(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	body := proposalJSON(t, map[string]any{"operation": "run", "workflowId": wf, "summary": "Do it", "input": "Do it", "proposedBy": "x"})
	var ids []string
	for _, slug := range []string{"one-bot", "two-bot"} {
		_, turn := startedBotTurn(t, h, slug)
		out, _ := proposeAt(t, h, "/api/bot-turns/"+turn+"/proposals", body, with(hostJSON(key), "Idempotency-Key", "k"), http.StatusCreated)
		ids = append(ids, out.ID)
	}
	if ids[0] == ids[1] {
		t.Error("one bot was given the other's proposal")
	}
}

// Every change to a bot waits for its token, and one that may touch more for the account, before it holds a bot or a
// routine: the order a pre-approved proposal takes them in (workflow.LockForBotChange).
func TestBotChangesTakeLocksInOneOrder(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	ts := h.(*testServer)
	token := botToken(t, h, ts.acct.ID, "bot_edit", "bot_delete", "bot_unarchive", "create", "launch", "input")
	tokenID := scalar[string](t, d, `SELECT id::text FROM agent_approval_tokens`)
	hdr := tokenJSON(token)
	b, turn := startedBotTurn(t, h, "lock-bot")
	session := grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["approve"],"ttl":"1d"}`)
	var routine struct {
		ID string `json:"id"`
	}
	rec := call(t, h, http.MethodPost, "/api/bots/lock-bot/routines", `{"name":"Rounds","instructions":"Look","every":"2h"}`, sameOriginFetch)
	decodeBotBody(t, rec.Body.Bytes(), &routine)
	failed := scalar[string](t, d, `INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, host, finished_at)
		SELECT account_id, bot_id, thread_id, lane_id, 'message', 'failed', 'host-1', now() FROM bot_turns WHERE id = $1 RETURNING id::text`, turn)

	const (
		lockToken   = `SELECT 1 FROM agent_approval_tokens WHERE id = $1 FOR NO KEY UPDATE`
		lockAccount = `SELECT 1 FROM accounts WHERE id = $1::bigint FOR NO KEY UPDATE`
		lockBot     = `SELECT 1 FROM bots WHERE id = $1 FOR UPDATE`
		lockRoutine = `SELECT 1 FROM bot_routines WHERE id = $1 FOR UPDATE`
		lockTurn    = `SELECT 1 FROM bot_turns WHERE id = $1 FOR UPDATE`
	)
	account := fmt.Sprint(ts.acct.ID)
	bots := "/api/bots/lock-bot"
	propose := func(op, bot string) string {
		return `{"operation":"` + op + `","botId":"` + b.ID + `","summary":"Change it"` + bot + `}`
	}
	// While first is held, the request waits, and holds none of free.
	type row struct{ lock, id string }
	for _, c := range []struct {
		name, method, path, body string
		first                    row
		free                     []row
	}{
		{"settings, token", "PUT", bots, `{"role":"Tends"}`, row{lockToken, tokenID}, []row{{lockAccount, account}, {lockBot, b.ID}}},
		{"settings, account", "PUT", bots, `{"role":"Tends"}`, row{lockAccount, account}, []row{{lockBot, b.ID}}},
		{"file", "PUT", bots + "/files", `{"path":"notes.md","content":"One"}`, row{lockToken, tokenID}, []row{{lockBot, b.ID}}},
		{"file removed", "DELETE", bots + "/files?path=notes.md", ``, row{lockToken, tokenID}, []row{{lockBot, b.ID}}},
		{"routine made", "POST", bots + "/routines", `{"name":"More","instructions":"Look","every":"3h"}`, row{lockToken, tokenID}, []row{{lockBot, b.ID}}},
		{"routine changed, token", "PUT", bots + "/routines/" + routine.ID, `{"instructions":"Look twice"}`, row{lockToken, tokenID}, []row{{lockBot, b.ID}, {lockRoutine, routine.ID}}},
		{"routine changed, bot", "PUT", bots + "/routines/" + routine.ID, `{"instructions":"Look again"}`, row{lockBot, b.ID}, []row{{lockRoutine, routine.ID}}},
		{"routine run, token", "POST", bots + "/routines/" + routine.ID + "/run", `{}`, row{lockToken, tokenID}, []row{{lockBot, b.ID}, {lockRoutine, routine.ID}}},
		{"routine deleted, bot", "DELETE", bots + "/routines/" + routine.ID, ``, row{lockBot, b.ID}, []row{{lockRoutine, routine.ID}}},
		{"message", "POST", bots + "/messages", `{"text":"Hello"}`, row{lockToken, tokenID}, []row{{lockBot, b.ID}}},
		{"thread", "POST", bots + "/threads", `{"title":"Side"}`, row{lockToken, tokenID}, []row{{lockBot, b.ID}}},
		{"goal", "POST", bots + "/goals", `{"objective":"Weed the beds"}`, row{lockToken, tokenID}, []row{{lockBot, b.ID}}},
		{"retry with resume, token", "POST", bots + "/turns/" + failed + "/retry", `{"resume":true}`, row{lockToken, tokenID}, []row{{lockBot, b.ID}, {lockTurn, failed}}},
		{"retry with resume, bot", "POST", bots + "/turns/" + failed + "/retry", `{"resume":true}`, row{lockBot, b.ID}, []row{{lockTurn, failed}}},
		{"retry, bot", "POST", bots + "/turns/" + failed + "/retry", `{}`, row{lockBot, b.ID}, []row{{lockTurn, failed}}},
		{"turn canceled, bot", "POST", bots + "/turns/" + turn + "/cancel", `{}`, row{lockBot, b.ID}, []row{{lockTurn, turn}}},
		{"proposal, token", "POST", "/api/workflow-proposals", propose("bot_update", `,"bot":{"role":"Rakes"}`), row{lockToken, tokenID}, []row{{lockAccount, account}, {lockBot, b.ID}}},
		{"proposed archive, session", "POST", "/api/workflow-proposals", propose("bot_delete", ``), row{lockToken, session}, []row{{lockAccount, account}, {lockBot, b.ID}}},
		{"unarchive, account", "POST", "/api/bots/" + b.ID + "/unarchive", `{}`, row{lockAccount, account}, []row{{lockBot, b.ID}}},
		{"archive, account", "DELETE", bots, ``, row{lockAccount, account}, []row{{lockBot, b.ID}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			as := hdr
			if c.path == "/api/workflow-proposals" {
				as = withPreapproval(key, token, "")
			}
			code, body := whileHeld(t, h, d, c.first.lock, c.first.id, func() (int, string) {
				rec := call(t, anon(h), c.method, c.path, c.body, as)
				return rec.Code, rec.Body.String()
			}, func() {
				for _, f := range c.free {
					if _, err := d.Owner.Exec(t.Context(), f.lock+" NOWAIT", f.id); err != nil {
						t.Errorf("it waits while it holds what comes later (%s): %v", f.lock, err)
					}
				}
			})
			if strings.HasPrefix(c.name, "retry") && code == http.StatusConflict {
				return // no message of the invented turn's waits to be answered
			}
			if code/100 != 2 {
				t.Errorf("then = %d %s", code, body)
			}
		})
	}

	// The owner's own archive waits for the bot's session too, by the button and by approving a proposal.
	_, turn = startedBotTurn(t, h, "session-bot")
	session = grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["approve"],"ttl":"1d"}`)
	b2 := scalar[string](t, d, `SELECT id::text FROM bots WHERE slug = 'session-bot'`)
	out, _ := proposeWith(t, h, `{"operation":"bot_delete","botId":"`+b2+`","summary":"Archive it"}`, hostJSON(key), http.StatusCreated)
	for _, c := range []struct{ name, method, path string }{
		{"owner approves an archive", "POST", "/api/workflow-proposals/" + out.ID + "/approve"},
		{"owner archives", "DELETE", "/api/bots/session-bot"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if code, body := whileHeld(t, h, d, lockToken, session, func() (int, string) {
				rec := call(t, h, c.method, c.path, `{}`, sameOriginFetch)
				return rec.Code, rec.Body.String()
			}, func() {
				for _, f := range []row{{lockAccount, account}, {lockBot, b2}} {
					if _, err := d.Owner.Exec(t.Context(), f.lock+" NOWAIT", f.id); err != nil {
						t.Errorf("it waits while it holds what comes later (%s): %v", f.lock, err)
					}
				}
			}); code/100 != 2 {
				t.Errorf("then = %d %s", code, body)
			}
			if c.method == "POST" {
				if rec := call(t, h, http.MethodPost, "/api/bots/"+b2+"/unarchive", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
					t.Fatalf("unarchive = %d %s", rec.Code, rec.Body)
				}
				session = scalar[string](t, d, `UPDATE agent_approval_tokens SET revoked_at = NULL, revoked_by = '', revoke_reason = '' WHERE id = $1 RETURNING id::text`, session)
			}
		})
	}
}

// whileHeld runs request while another transaction holds what lock (with id) locks, check once request waits for it,
// and then lets request go on, and is its answer.
func whileHeld(t *testing.T, _ http.Handler, d dbtest.DB, lock, id string, request func() (int, string), check func()) (int, string) {
	t.Helper()
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(t.Context(), lock, id); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		code int
		body string
	}
	done := make(chan answer, 1)
	go func() {
		code, body := request()
		done <- answer{code, body}
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		select {
		case a := <-done:
			t.Errorf("it did not wait: %d %s", a.code, a.body)
			return a.code, a.body
		default:
		}
		if scalar[bool](t, d, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the request never waited for the lock")
		}
	}
	check()
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	a := <-done
	return a.code, a.body
}

// Direct changes and pre-approved proposals for one bot, with one token, all at once: each has its turn and none is
// ended by a deadlock.
func TestDirectBotWritesAndProposalsDoNotDeadlock(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	token := botToken(t, h, h.(*testServer).acct.ID, "bot_edit", "bot_delete", "bot_unarchive", "create")
	b, turn := startedBotTurn(t, h, "busy-bot")
	other, _ := startedBotTurn(t, h, "calm-bot")
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["approve"],"ttl":"1d"}`)
	var routine struct {
		ID string `json:"id"`
	}
	rec := call(t, h, http.MethodPost, "/api/bots/busy-bot/routines", `{"name":"Rounds","instructions":"Look","every":"2h"}`, sameOriginFetch)
	decodeBotBody(t, rec.Body.Bytes(), &routine)
	direct, filing := tokenJSON(token), withPreapproval(key, token, "")
	update := func(id, bot string) string {
		return `{"operation":"bot_update","botId":"` + id + `","summary":"Change it","bot":` + bot + `}`
	}
	writes := []struct {
		method, path, body string
		hdr                map[string]string
	}{
		{"PUT", "/api/bots/" + b.ID, `{"role":"Direct %d"}`, direct},
		{"PUT", "/api/bots/" + b.ID, `{"primary":true}`, direct},
		{"PUT", "/api/bots/" + b.ID + "/files", `{"path":"direct.md","content":"%d"}`, direct},
		{"PUT", "/api/bots/" + b.ID + "/routines/" + routine.ID, `{"instructions":"Look %d"}`, direct},
		{"POST", "/api/workflow-proposals", update(b.ID, `{"role":"Proposed %d"}`), filing},
		{"POST", "/api/workflow-proposals", update(b.ID, `{"files":{"proposed.md":"%d"}}`), filing},
		{"POST", "/api/workflow-proposals", update(other.ID, `{"primary":true}`), filing},
	}
	const rounds = 6
	var wg sync.WaitGroup
	for n, w := range writes {
		wg.Go(func() {
			for i := range rounds {
				body := strings.ReplaceAll(w.body, "%d", fmt.Sprint(i))
				if rec := call(t, anon(h), w.method, w.path, body, w.hdr); rec.Code/100 != 2 {
					t.Errorf("write %d, round %d: %s %s = %d %s", n, i, w.method, w.path, rec.Code, rec.Body)
				}
			}
		})
	}
	wg.Wait()
	if n := scalar[int](t, d, `SELECT count(*)::int FROM workflow_proposals WHERE status = 'applied'`); n != len(writes)*rounds {
		t.Errorf("%d changes on record, want %d", n, len(writes)*rounds)
	}

	// Archived and brought back while others write: what comes too late is refused, and nothing fails.
	for i := range rounds {
		for _, w := range append(writes[:4:4], struct {
			method, path, body string
			hdr                map[string]string
		}{"POST", "/api/workflow-proposals", `{"operation":"bot_delete","botId":"` + b.ID + `","summary":"Archive it"}`, filing}) {
			wg.Go(func() {
				if rec := call(t, anon(h), w.method, w.path, strings.ReplaceAll(w.body, "%d", fmt.Sprint(i)), w.hdr); rec.Code >= 500 {
					t.Errorf("archive round %d: %s %s = %d %s", i, w.method, w.path, rec.Code, rec.Body)
				}
			})
		}
		wg.Wait()
		if rec := call(t, h, http.MethodPost, "/api/bots/"+b.ID+"/unarchive", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("unarchive = %d %s", rec.Code, rec.Body)
		}
	}
}
