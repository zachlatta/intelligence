package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Tests for proposals that a pre-approval grant covers (README, Pre-approved proposals): filed and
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
	return scalar[int](t, d, `SELECT count(*)::int FROM agent_approval_token_uses WHERE token_id = $1 AND NOT allowed AND refusal ILIKE '%' || $2 || '%'`, token, like)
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
		s.before_state = s.after_state, s.before_state->>'version', e.kind, e.on_behalf_of, e.agent_token_id::text, e.actor_agent_id,
		u.action, u.allowed, u.run_id::text, r.agent_token_id::text
		FROM workflow_proposal_status s JOIN workflow_proposal_events e ON e.proposal_id = s.id
		JOIN agent_approval_token_uses u ON u.proposal_id = s.id JOIN workflow_runs r ON r.id = s.started_run_id WHERE s.id = `+sqlString(out.ID)))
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
		if ok := scalar[bool](t, d, `SELECT p.decided_agent_id = 'bot:docs-bot' AND p.proposed_by = 'bot:docs-bot' AND p.owner_bot_id = $2 AND e.bot_id = $2 AND e.bot_turn_id = $3 AND e.on_behalf_of
			FROM workflow_proposals p JOIN workflow_proposal_events e ON e.proposal_id = p.id WHERE p.id = $1`, out.ID, b.ID, turn); !ok {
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
	code, res := sqlPost(t, h, q(`SELECT s.operation, s.auto_approved_action, count(*), bool_and(s.status = 'applied' AND e.on_behalf_of AND e.agent_token_id = s.decided_agent_token_id AND u.allowed AND s.after_state IS NOT NULL)
		FROM workflow_proposal_status s JOIN workflow_proposal_events e ON e.proposal_id = s.id JOIN agent_approval_token_uses u ON u.proposal_id = s.id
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
			headers[workflow.AgentTokenHeader] = hdr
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
	if n := scalar[int](t, d, `SELECT (SELECT count(*) FROM agent_approval_token_uses)::int + (SELECT count(*) FROM workflow_proposals)::int`); n != 0 {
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

// A token's change to a bot's routine is on the proposal record with the routine before and after. It is not undone
// from there, which the page does not offer and the route says.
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
	code, res := sqlPost(t, h, q(`SELECT p.before_state->'routine'->>'instructions', p.after_state->'routine'->>'instructions', p.after_state->'routine'->>'status', p.status,
			p.auto_approved_action, e.on_behalf_of AND e.agent_token_id = p.decided_agent_token_id, u.action
		FROM workflow_proposals p JOIN workflow_proposal_events e ON e.proposal_id = p.id JOIN agent_approval_token_uses u ON u.proposal_id = p.id
		WHERE p.operation = 'bot_update' ORDER BY u.id`))
	got, _ := json.Marshal(res.Rows)
	want := `[[null,"Look","active","applied","bot_edit",true,"bot_routine_create"],["Look","Look twice","paused","applied","bot_edit",true,"bot_routine_update"],["Look twice",null,null,"applied","bot_edit",true,"bot_routine_delete"]]`
	if code != http.StatusOK || string(got) != want {
		t.Fatalf("records = %d %s\nwant %s", code, got, want)
	}
	last := scalar[string](t, d, `SELECT proposal_id::text FROM agent_approval_token_uses WHERE action = 'bot_routine_delete' AND allowed`)
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+last+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "routine") {
		t.Errorf("undo = %d %s, want 409 that says why", rec.Code, rec.Body)
	}
	page := get(t, h, "/workflow-proposals/"+last, nil)
	if !strings.Contains(page.Body.String(), "Look twice") || strings.Contains(page.Body.String(), `data-action="undo"`) {
		t.Errorf("the page does not show the routine, or offers Undo")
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
			if ok := scalar[bool](t, d, `SELECT count(*) = 1 AND bool_and(NOT allowed AND refusal <> '' AND agent_id = 'bot:docs-bot' AND bot_turn_id = $2 AND workflow_id = $3)
				FROM agent_approval_token_uses WHERE token_id = $1`, sess, turn, wf); !ok {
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
