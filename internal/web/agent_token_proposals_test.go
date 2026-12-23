package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func proposeRunForTest(t *testing.T, h http.Handler, key, wfID, summary, input, proposedBy, repo string) string {
	t.Helper()
	body := map[string]any{
		"operation":  "run",
		"workflowId": wfID,
		"summary":    summary,
		"input":      input,
	}
	if proposedBy != "" {
		body["proposedBy"] = proposedBy
	}
	if repo != "" {
		body["repo"] = repo
	}
	raw, _ := json.Marshal(body)
	r := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(raw), map[string]string{
		"Authorization": "Bearer " + key,
		"Content-Type":  "application/json",
	})
	if r.Code != http.StatusCreated {
		t.Fatalf("propose run = %d %s", r.Code, r.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || out.ID == "" {
		t.Fatalf("propose run body = %s (%v)", r.Body, err)
	}
	return out.ID
}

func proposeWorkflowUpdateForTest(t *testing.T, h http.Handler, key, wfID, summary string, d workflow.Definition) string {
	t.Helper()
	raw := `{"operation":"update","summary":` + jsonQuote(summary) + `,"workflowId":"` + wfID + `","baseVersion":1,"workflow":` + wfBody(t, "Updated Workflow", d) + `}`
	r := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", raw, map[string]string{
		"Authorization": "Bearer " + key,
		"Content-Type":  "application/json",
	})
	if r.Code != http.StatusCreated {
		t.Fatalf("propose update = %d %s", r.Code, r.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || out.ID == "" {
		t.Fatalf("propose update body = %s (%v)", r.Body, err)
	}
	return out.ID
}

func grantBotSession(t *testing.T, h http.Handler, key, turnID, askBody string) string {
	t.Helper()
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnID+"/agent-session", askBody, hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("request bot session = %d %s", rec.Code, rec.Body)
	}
	var asked struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &asked)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve bot session = %d %s", rec.Code, rec.Body)
	}
	return asked.ID
}

// TestBotSessionProposalRejectAndScope covers:
//  1. A session with proposal-reject rejects a pending run proposal in its scope, ending as rejected
//     with the reason and the session recorded.
//  2. Rejecting outside the scope is refused.
//  3. Approving without proposal-approve is refused.
func TestBotSessionProposalRejectAndScope(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wfIn := agentTokenSignoffWorkflow(t, h, "/w/app")
	wfOut := agentTokenSignoffWorkflow(t, h, "/w/other")
	_, turn := startedBotTurn(t, h, "triage-bot")
	turnURL := "/api/bot-turns/" + turn

	sessID := grantBotSession(t, h, key, turn, `{"op":"request","scope":"workflow","scopeValue":"`+wfIn+`","actions":["proposal-reject"],"ttl":"1d","reason":"Triage proposals"}`)

	pIn := proposeRunForTest(t, h, key, wfIn, "Run docs check", "Check the docs", "agent-other", "")
	pOut := proposeRunForTest(t, h, key, wfOut, "Run other check", "Check other repo", "agent-other", "")

	// 3. Approving without proposal-approve is refused.
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+pIn+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve without proposal-approve = %d %s, want 403", rec.Code, rec.Body)
	}

	// 2. Rejecting outside the scope is refused.
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+pOut+"/reject", `{"reason":"Wrong workflow"}`, hostJSON(key)); rec.Code != http.StatusForbidden {
		t.Fatalf("reject out of scope = %d %s, want 403", rec.Code, rec.Body)
	}

	// Missing reason is 400.
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+pIn+"/reject", `{}`, hostJSON(key)); rec.Code != http.StatusBadRequest {
		t.Fatalf("reject without reason = %d %s, want 400", rec.Code, rec.Body)
	}

	// 1. In-scope reject succeeds and records reason, session, and proposal history.
	rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+pIn+"/reject", `{"reason":"Duplicate of an open run"}`, hostJSON(key))
	if rec.Code != http.StatusOK {
		t.Fatalf("reject in scope = %d %s", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT status, reject_reason, decided_agent_token_id::text, decided_agent_id FROM workflow_proposal_status WHERE id = `+sqlString(pIn)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "rejected" || res.Rows[0][1] != "Duplicate of an open run" || res.Rows[0][2] != sessID || res.Rows[0][3] != "bot:triage-bot" {
		t.Fatalf("rejected proposal row = %d %+v", code, res.Rows)
	}
	code, res = sqlPost(t, h, q(`SELECT kind, agent_token_id::text, actor_agent_id, on_behalf_of, reason FROM workflow_proposal_events WHERE proposal_id = `+sqlString(pIn)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "rejected" || res.Rows[0][1] != sessID || res.Rows[0][2] != "bot:triage-bot" || res.Rows[0][3] != true || res.Rows[0][4] != "Duplicate of an open run" {
		t.Fatalf("proposal history = %d %+v", code, res.Rows)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM agent_approval_token_uses WHERE token_id = `+sqlString(sessID)+` AND proposal_id = `+sqlString(pIn)+` AND action = 'proposal-reject' AND allowed AND bot_turn_id = `+sqlString(turn)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(1) {
		t.Fatalf("token uses = %d %+v", code, res.Rows)
	}
}

// TestProposalSelfApprovalAndSelfEditRefused covers:
// 4. A session can't approve its own bot's proposal, nor a proposal it edited itself.
func TestProposalSelfApprovalAndSelfEditRefused(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "reviewer-bot")
	turnURL := "/api/bot-turns/" + turn

	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve","proposal-edit"],"ttl":"1d","reason":"Review and edit proposals"}`)

	// Bot's own proposal cannot be approved by its session.
	ownProposal := proposeRunForTest(t, h, key, wf, "Bot own task", "Do my own task", "bot:reviewer-bot", "")
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+ownProposal+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve own bot proposal = %d %s, want 403", rec.Code, rec.Body)
	}

	// Someone else's proposal edited by the bot cannot then be approved by the bot.
	otherProposal := proposeRunForTest(t, h, key, wf, "Other agent task", "Original input", "agent-other", "")
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+otherProposal+"/edit", `{"summary":"Edited summary"}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("edit other proposal = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+otherProposal+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve self-edited proposal = %d %s, want 403", rec.Code, rec.Body)
	}

	// An unedited proposal by another agent CAN be approved by the bot.
	cleanProposal := proposeRunForTest(t, h, key, wf, "Clean task", "Clean input", "agent-other", "")
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+cleanProposal+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("approve clean run proposal = %d %s", rec.Code, rec.Body)
	}
}

// TestProposalApproveRefusesSecretSlots: a run proposal that declares secret slots waits for Zach,
// who may fill them as he approves it; a token or bot session never approves it (as batch approval
// leaves it to be approved on its own), and the refusal is recorded.
func TestProposalApproveRefusesSecretSlots(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "slots-bot")
	sessID := grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Approve run proposals"}`)

	body, _ := json.Marshal(map[string]any{
		"operation": "run", "workflowId": wf, "summary": "Sync billing", "input": "Run billing sync", "proposedBy": "agent-other",
		"secretSlots": []map[string]any{{"name": "Stripe API key", "purpose": "Read invoices"}},
	})
	r := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(body), hostJSON(key))
	if r.Code != http.StatusCreated {
		t.Fatalf("propose with slots = %d %s", r.Code, r.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || out.ID == "" {
		t.Fatalf("propose body = %s (%v)", r.Body, err)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+out.ID+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("approve proposal with secret slots = %d %s, want 403 naming the secret slots", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT effective_status FROM workflow_proposal_status WHERE id = `+sqlString(out.ID)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "pending" {
		t.Fatalf("proposal after refused approve = %d %+v, want pending", code, res.Rows)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM agent_approval_token_uses WHERE token_id = `+sqlString(sessID)+` AND proposal_id = `+sqlString(out.ID)+` AND NOT allowed`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(1) {
		t.Fatalf("refusal uses = %d %+v, want 1", code, res.Rows)
	}
}

// TestProposalPrivilegedApprovalPermission covers:
//  5. Approving a workflow-change proposal is refused without the separate permission
//     (proposal-approve-privileged) and allowed when it is granted.
func TestProposalPrivilegedApprovalPermission(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "ops-bot")
	turnURL := "/api/bot-turns/" + turn

	// Grant proposal-approve ONLY (no proposal-approve-privileged).
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Approve run proposals"}`)

	d := workflow.Definition{
		Host:    "host-1",
		Trigger: workflow.TriggerManual,
		Project: workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"},
		Orchestrator: workflow.Orchestrator{
			Provider: "claude", Model: "opus", Instructions: "Orchestrate v2.",
		},
		Steps: []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."},
		},
	}
	wfChangeProp := proposeWorkflowUpdateForTest(t, h, key, wf, "Update workflow instructions", d)

	// Refused without proposal-approve-privileged.
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+wfChangeProp+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve workflow change without privileged perm = %d %s, want 403", rec.Code, rec.Body)
	}

	// Grant a new session WITH proposal-approve-privileged.
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"1d","reason":"Approve workflow changes"}`)

	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+wfChangeProp+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("approve workflow change with privileged perm = %d %s, want 200", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT status FROM workflow_proposal_status WHERE id = `+sqlString(wfChangeProp)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "applied" {
		t.Fatalf("privileged proposal after approve = %d %+v", code, res.Rows)
	}
}

// TestProposalEditRevisionAndApprovalReset covers:
//  6. Editing a pending proposal's summary, input, repo, or proposed state records a new revision
//     and resets approval if it already had one.
func TestProposalEditRevisionAndApprovalReset(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := createWorkflow(t, h, workflow.Definition{
		Host:    "host-1",
		Trigger: workflow.TriggerManual,
		Project: workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Model: "opus", Instructions: "Match repo."},
		Orchestrator: workflow.Orchestrator{
			Provider: "claude", Model: "opus", Instructions: "Orchestrate.",
		},
		Steps: []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."},
		},
	})

	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["proposal-edit"],"ttl":"1h","reason":"Edit proposals"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve token = %d %s", rec.Code, rec.Body)
	}
	statusCode, tok := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)
	if statusCode != http.StatusOK || tok == "" {
		t.Fatalf("claim = %d", statusCode)
	}

	// Run proposal: edit summary, input, repo; verify revision recorded and prior approval reset.
	pRun := proposeRunForTest(t, h, key, wf, "Initial summary", "Initial input", "agent-other", "/w/app")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_proposals SET approved_at = now(), approved_by = 'account:alice' WHERE id = $1`, pRun); err != nil {
		t.Fatal(err)
	}
	rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+pRun+"/edit", `{"summary":"Revised summary","input":"Revised input","repo":"/w/app"}`, tokenJSON(tok))
	if rec.Code != http.StatusOK {
		t.Fatalf("edit run proposal = %d %s", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT revision, summary, input, repo, approved_at IS NULL, approved_by FROM workflow_proposal_status WHERE id = `+sqlString(pRun)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(2) || res.Rows[0][1] != "Revised summary" || res.Rows[0][2] != "Revised input" || res.Rows[0][3] != "/w/app" || res.Rows[0][4] != true || res.Rows[0][5] != "" {
		t.Fatalf("edited run proposal = %d %+v", code, res.Rows)
	}
	code, res = sqlPost(t, h, q(`SELECT revision, summary, input, agent_token_id::text FROM workflow_proposal_revisions WHERE proposal_id = `+sqlString(pRun)+` ORDER BY revision`))
	if code != http.StatusOK || len(res.Rows) != 2 || res.Rows[0][0] != float64(1) || res.Rows[1][0] != float64(2) || res.Rows[1][1] != "Revised summary" || res.Rows[1][3] != req.ID {
		t.Fatalf("revisions = %d %+v", code, res.Rows)
	}

	// Workflow update proposal: edit proposedState.
	defV2 := workflow.Definition{
		Host:    "host-1",
		Trigger: workflow.TriggerManual,
		Project: workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Model: "opus", Instructions: "Match repo v2."},
		Orchestrator: workflow.Orchestrator{
			Provider: "claude", Model: "opus", Instructions: "Orchestrate v2.",
		},
		Steps: []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build v2 {{input}}."},
		},
	}
	pUpdate := proposeWorkflowUpdateForTest(t, h, key, wf, "Update v1", defV2)
	defV3 := defV2
	defV3.Orchestrator.Instructions = "Orchestrate v3."
	editBody, _ := json.Marshal(map[string]any{
		"summary": "Update v2",
		"proposedState": map[string]any{
			"name":        "Updated Workflow v3",
			"description": "Edited by agent",
			"definition":  defV3,
		},
	})
	rec = call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+pUpdate+"/edit", string(editBody), tokenJSON(tok))
	if rec.Code != http.StatusOK {
		t.Fatalf("edit workflow proposal = %d %s", rec.Code, rec.Body)
	}
	code, res = sqlPost(t, h, q(`SELECT revision, summary, proposed_state->>'name' FROM workflow_proposal_status WHERE id = `+sqlString(pUpdate)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(2) || res.Rows[0][1] != "Update v2" || res.Rows[0][2] != "Updated Workflow v3" {
		t.Fatalf("edited workflow proposal = %d %+v", code, res.Rows)
	}
}

// TestProposalWithdrawScopeAndHistory covers:
//  7. Out-of-scope withdraw is refused; in-scope withdraw (of another agent's proposal) ends as
//     withdrawn with the reason and token recorded.
func TestProposalWithdrawScopeAndHistory(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wfIn := agentTokenSignoffWorkflow(t, h, "/w/app")
	wfOut := agentTokenSignoffWorkflow(t, h, "/w/other")

	req := requestAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/app","actions":["proposal-withdraw"],"ttl":"1h","reason":"Withdraw stale proposals"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	_, tok := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)

	pIn := proposeRunForTest(t, h, key, wfIn, "In-scope task", "Run in /w/app", "someone-else", "")
	pOut := proposeRunForTest(t, h, key, wfOut, "Out-of-scope task", "Run in /w/other", "someone-else", "")

	// Out-of-scope withdraw is refused.
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+pOut+"/withdraw", `{"reason":"Superseded"}`, tokenJSON(tok)); rec.Code != http.StatusForbidden {
		t.Fatalf("withdraw out of scope = %d %s, want 403", rec.Code, rec.Body)
	}
	// Missing reason is 400.
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+pIn+"/withdraw", `{}`, tokenJSON(tok)); rec.Code != http.StatusBadRequest {
		t.Fatalf("withdraw without reason = %d %s, want 400", rec.Code, rec.Body)
	}
	// In-scope withdraw succeeds even though another agent filed it.
	rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+pIn+"/withdraw", `{"reason":"Superseded by new plan"}`, tokenJSON(tok))
	if rec.Code != http.StatusOK {
		t.Fatalf("withdraw in scope = %d %s", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT status, withdraw_reason, decided_agent_token_id::text FROM workflow_proposal_status WHERE id = `+sqlString(pIn)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "withdrawn" || res.Rows[0][1] != "Superseded by new plan" || res.Rows[0][2] != req.ID {
		t.Fatalf("withdrawn proposal = %d %+v", code, res.Rows)
	}
}

// TestAgentTokenReviewPageProposalPermissions checks that /agent-tokens displays all proposal
// permissions as separate checkboxes (off by default when not asked) with risk notes, and that
// the proposal review page shows token history.
func TestAgentTokenReviewPageProposalPermissions(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["proposal-reject","proposal-edit"],"ttl":"1h","reason":"Manage proposals"}`)

	page := get(t, h, "/agent-tokens", nil).Body.String()
	form := page[strings.Index(page, `data-approve-form="`+req.ID+`"`):]
	form = form[:strings.Index(form, "</form>")]

	for _, action := range []string{"proposal-approve", "proposal-reject", "proposal-edit", "proposal-withdraw", "proposal-approve-privileged"} {
		if !strings.Contains(form, `value="`+action+`"`) {
			t.Errorf("review form missing checkbox for %s", action)
		}
	}
	// proposal-approve and proposal-approve-privileged were NOT asked, so they must not be checked.
	if strings.Contains(form, `value="proposal-approve" checked`) {
		t.Error("proposal-approve should be unchecked when not asked")
	}
	if strings.Contains(form, `value="proposal-approve-privileged" checked`) {
		t.Error("proposal-approve-privileged should be unchecked when not asked")
	}
	// Risk notes must be present on the review page.
	if !strings.Contains(strings.ToLower(form), "risk") {
		t.Error("review form missing risk note for proposal permissions")
	}
}

// TestAgentTokenAndBotProposalCLI exercises the CLI subcommands for both agent-token and bot.
func TestAgentTokenAndBotProposalCLI(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	srv := httptest.NewServer(anon(h))
	defer srv.Close()

	// Agent-token CLI: reject and withdraw.
	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["proposal-reject","proposal-withdraw","proposal-edit"],"ttl":"1h","reason":"CLI test"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	_, tok := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)

	p1 := proposeRunForTest(t, h, key, wf, "CLI reject test", "Input 1", "agent-other", "")
	p2 := proposeRunForTest(t, h, key, wf, "CLI withdraw test", "Input 2", "agent-other", "")

	home := t.TempDir()
	keyFile := filepath.Join(home, "host.key")
	if err := os.WriteFile(keyFile, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(k string) string {
		switch k {
		case "HOME":
			return home
		case "HOST_SERVER":
			return srv.URL
		case "HOST_KEY_FILE":
			return keyFile
		case "INTELLIGENCE_AGENT_TOKEN":
			return tok
		case "PASEO_AGENT_ID":
			return "agent-cli"
		}
		return ""
	}
	var out, errBuf bytes.Buffer
	if code := workflow.AgentTokenCLI(t.Context(), []string{"proposal", "edit", "--proposal", p1, "--summary", "Edited via CLI"}, env, strings.NewReader(""), &out, &errBuf, srv.Client(), func(time.Duration) {}); code != 0 {
		t.Fatalf("agent-token proposal edit = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := workflow.AgentTokenCLI(t.Context(), []string{"proposal", "reject", "--proposal", p1, "--why", "Not needed now"}, env, strings.NewReader(""), &out, &errBuf, srv.Client(), func(time.Duration) {}); code != 0 {
		t.Fatalf("agent-token proposal reject = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := workflow.AgentTokenCLI(t.Context(), []string{"proposal", "withdraw", "--proposal", p2, "--why", "Withdrawn via CLI"}, env, strings.NewReader(""), &out, &errBuf, srv.Client(), func(time.Duration) {}); code != 0 {
		t.Fatalf("agent-token proposal withdraw = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}

	// Bot CLI: proposals reject and approve.
	_, turn := startedBotTurn(t, h, "cli-bot")
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-reject","proposal-approve"],"ttl":"1d","reason":"Bot CLI test"}`)
	p3 := proposeRunForTest(t, h, key, wf, "Bot CLI reject", "Input 3", "agent-other", "")
	p4 := proposeRunForTest(t, h, key, wf, "Bot CLI approve", "Input 4", "agent-other", "")

	botEnv := func(k string) string {
		switch k {
		case "HOME":
			return home
		case "HOST_SERVER":
			return srv.URL
		case "HOST_KEY_FILE":
			return keyFile
		case "INTELLIGENCE_BOT_TURN_ID":
			return turn
		}
		return ""
	}
	out.Reset()
	errBuf.Reset()
	if code := workflow.BotCLI(t.Context(), []string{"proposals", "reject", "--proposal", p3, "--why", "Bot rejected"}, botEnv, strings.NewReader(""), &out, &errBuf, srv.Client()); code != 0 {
		t.Fatalf("bot proposals reject = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := workflow.BotCLI(t.Context(), []string{"proposals", "approve", "--proposal", p4}, botEnv, strings.NewReader(""), &out, &errBuf, srv.Client()); code != 0 {
		t.Fatalf("bot proposals approve = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
}

// TestProposalSelfApprovalViaHostHeaderRefused (M1 regression): an agent files a run proposal via
// POST /api/workflow-proposals sending X-Paseo-Agent without proposedBy in JSON, then attempts to
// approve it with its own agent approval token. Must be refused (403).
func TestProposalSelfApprovalViaHostHeaderRefused(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")

	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["proposal-approve"],"ttl":"1h","reason":"Approve proposals"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve token = %d %s", rec.Code, rec.Body)
	}
	_, tok := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)

	// File with X-Paseo-Agent header only (no proposedBy in body).
	body, _ := json.Marshal(map[string]any{"operation": "run", "workflowId": wf, "summary": "Mine", "input": "Do my task"})
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(body), hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)

	// Same agent's token must be refused with 403.
	rec = call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+out.ID+"/approve", `{}`, tokenJSON(tok))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("approve own proposal filed via X-Paseo-Agent = %d %s, want 403", rec.Code, rec.Body)
	}
}

// TestProposalApproveRefusesStaleRevisionAfterEdit (M2 regression): after a proposal is edited
// (bumping revision 1 -> 2), approving with stale revision 1 must be refused with 409 Conflict
// across single human approve, batch approve, and MCP embed approve (API and form).
func TestProposalApproveRefusesStaleRevisionAfterEdit(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")

	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["proposal-edit"],"ttl":"1h","reason":"Edit proposals"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve token = %d %s", rec.Code, rec.Body)
	}
	_, tok := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)

	p1 := proposeRunForTest(t, h, key, wf, "Original summary", "Original input", "agent-other", "")

	// Review page renders data-proposal-revision="1".
	page := get(t, h, "/workflow-proposals/"+p1, nil).Body.String()
	if !strings.Contains(page, `data-proposal-revision="1"`) {
		t.Fatalf("review page missing data-proposal-revision=\"1\"")
	}

	// Embed page renders data-revision="1" and hidden revision input.
	embedTok := h.(*testServer).srv.signEmbedToken(embedScopeProposal, h.(*testServer).acct.ID, p1)
	embedPage := call(t, anon(h), http.MethodGet, "/embed/workflow-proposals/"+p1+"?token="+embedTok, "", nil).Body.String()
	if !strings.Contains(embedPage, `data-revision="1"`) || !strings.Contains(embedPage, `name="revision" value="1"`) {
		t.Fatalf("embed page missing revision 1 attributes")
	}

	// Agent edits p1 -> revision 2.
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+p1+"/edit", `{"input":"Changed input"}`, tokenJSON(tok)); rec.Code != http.StatusOK {
		t.Fatalf("edit p1 = %d %s", rec.Code, rec.Body)
	}

	// 1. Single human approve with revision 1 -> 409 Conflict.
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p1+"/approve", `{"revision":1}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("single approve stale revision = %d %s, want 409", rec.Code, rec.Body)
	}

	// 2. Batch approve with revision 1 -> conflict result for p1.
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/approve-batch", `{"ids":["`+p1+`"],"revisions":{"`+p1+`":1}}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"conflict"`) {
		t.Fatalf("batch approve stale revision = %d %s, want conflict result", rec.Code, rec.Body)
	}

	// 3. Embed API approve with revision 1 -> 409 Conflict.
	embedHeaders := map[string]string{
		"Content-Type":   "application/json",
		"Origin":         "http://example.com",
		embedTokenHeader: embedTok,
	}
	if rec := call(t, anon(h), http.MethodPost, "/embed/api/workflow-proposals/"+p1+"/approve", `{"revision":1}`, embedHeaders); rec.Code != http.StatusConflict {
		t.Fatalf("embed API approve stale revision = %d %s, want 409", rec.Code, rec.Body)
	}

	// 4. Embed form approve with revision 1 -> 303 redirect with err=proposal_changed (not approved).
	formHeaders := map[string]string{
		"Content-Type":   "application/x-www-form-urlencoded",
		"Origin":         "http://example.com",
		"Sec-Fetch-Mode": "navigate",
	}
	rec = call(t, anon(h), http.MethodPost, "/embed/form/workflow-proposals/"+p1+"/approve", "token="+embedTok+"&revision=1", formHeaders)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "err=proposal_changed") {
		t.Fatalf("embed form approve stale revision = %d loc=%q, want 303 with err=proposal_changed", rec.Code, rec.Header().Get("Location"))
	}

	// Approving with current revision 2 succeeds.
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p1+"/approve", `{"revision":2}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("single approve current revision 2 = %d %s, want 200", rec.Code, rec.Body)
	}
}

// TestBotSessionCannotApproveOwnTurnAgentProposal (M1 bot-filed regression): a bot turn's own
// Paseo agent (agent-1) files a run proposal over the host API (sending X-Paseo-Agent-Id without
// proposedBy), then the bot's session attempts to approve it. Must be refused (403).
func TestBotSessionCannotApproveOwnTurnAgentProposal(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "probe-bot")
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Approve proposals"}`)

	body, _ := json.Marshal(map[string]any{"operation": "run", "workflowId": wf, "summary": "Mine", "input": "Do my task"})
	hdr := map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", workflow.AgentHeader: "agent-1"}
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(body), hdr)
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)

	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+out.ID+"/approve", `{}`, hdr)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bot session approve of its own turn agent's proposal = %d %s, want 403", rec.Code, rec.Body)
	}
}

// TestHumanRunProposalEditRecordsRevision: the owner's own edit of a run proposal is a new revision
// with its history, like an agent's: the original is kept as revision 1, the edit is on record as
// theirs, a decision on the old revision is refused, and an agent's later edit continues the count.
func TestHumanRunProposalEditRecordsRevision(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["proposal-edit"],"ttl":"1h","reason":"Edit proposals"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve token = %d %s", rec.Code, rec.Body)
	}
	_, tok := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)

	p := proposeRunForTest(t, h, key, wf, "Original summary", "Original input", "agent-other", "")
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p+"/edit", `{"summary":"Owner summary","input":"Owner input"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("owner edit = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p+"/approve", `{"revision":1}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("approve the revision before the owner's edit = %d %s, want 409", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+p+"/edit", `{"input":"Agent input"}`, tokenJSON(tok)); rec.Code != http.StatusOK {
		t.Fatalf("agent edit = %d %s", rec.Code, rec.Body)
	}

	owner := "account:" + h.(*testServer).acct.Username
	code, res := sqlPost(t, h, q(`SELECT string_agg(concat_ws('|', revision, summary, input, actor = `+sqlString(owner)+`, agent_token_id IS NOT NULL), E'\n' ORDER BY revision) FROM workflow_proposal_revisions WHERE proposal_id = `+sqlString(p)))
	want := "1|Original summary|Original input|f|f\n2|Owner summary|Owner input|t|f\n3|Owner summary|Agent input|f|t"
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != want {
		t.Fatalf("revisions = %d %+v, want %q", code, res.Rows, want)
	}
	code, res = sqlPost(t, h, q(`SELECT string_agg(concat_ws('|', kind, revision, actor = `+sqlString(owner)+`, on_behalf_of), E'\n' ORDER BY id) FROM workflow_proposal_events WHERE proposal_id = `+sqlString(p)))
	if want := "edited|2|t|f\nedited|3|f|t"; code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != want {
		t.Fatalf("events = %d %+v, want %q", code, res.Rows, want)
	}
}
