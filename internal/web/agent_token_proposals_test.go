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

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// knownFiler is an agent host-1 reports (sampleReport): a filer the server knows.
const knownFiler = "a2000000-0000-4000-8000-000000000002"

// proposeRunForTest files a run proposal with host-1's key, naming no agent but in proposedBy.
func proposeRunForTest(t *testing.T, h http.Handler, key, wfID, summary, input, proposedBy, repo string) string {
	t.Helper()
	return proposeRunAs(t, h, key, wfID, summary, input, "", proposedBy, repo)
}

// proposeRunAs is proposeRunForTest by agent, as the intelligence CLI in its session names it.
func proposeRunAs(t *testing.T, h http.Handler, key, wfID, summary, input, agent, proposedBy, repo string) string {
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
		"Authorization":      "Bearer " + key,
		"Content-Type":       "application/json",
		workflow.AgentHeader: agent,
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
		"Authorization":      "Bearer " + key,
		"Content-Type":       "application/json",
		workflow.AgentHeader: knownFiler,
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
	code, res = sqlPost(t, h, q(`SELECT data->>'decision', grant_id::text, agent_id, data->'on_behalf_of' FROM audit WHERE action = 'request.decided' AND request_id = `+sqlString(pIn)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "rejected" || res.Rows[0][1] != sessID || res.Rows[0][2] != "bot:triage-bot" || res.Rows[0][3] != true {
		t.Fatalf("proposal history = %d %+v", code, res.Rows)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM audit WHERE action = 'grant.use' AND grant_id = `+sqlString(sessID)+` AND request_id = `+sqlString(pIn)+` AND permission = 'proposal-reject' AND result = 'done' AND turn_id = `+sqlString(turn)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(1) {
		t.Fatalf("token uses = %d %+v", code, res.Rows)
	}
}

// TestProposalSelfApprovalAndSelfEditRefused covers:
// 4. A session can't approve its own bot's proposal, nor a proposal it edited itself.
func TestProposalSelfApprovalAndSelfEditRefused(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "reviewer-bot")
	knownTurn(t, d, turn, "agent-1")
	turnURL := "/api/bot-turns/" + turn

	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve","proposal-edit"],"ttl":"1d","reason":"Review and edit proposals"}`)

	// Bot's own proposal cannot be approved by its session.
	ownProposal := proposeRunForTest(t, h, key, wf, "Bot own task", "Do my own task", "bot:reviewer-bot", "")
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+ownProposal+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve own bot proposal = %d %s, want 403", rec.Code, rec.Body)
	}

	// Someone else's proposal edited by the bot cannot then be approved by the bot.
	otherProposal := proposeRunAs(t, h, key, wf, "Other agent task", "Original input", knownFiler, "", "")
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+otherProposal+"/edit", `{"summary":"Edited summary"}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("edit other proposal = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+otherProposal+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve self-edited proposal = %d %s, want 403", rec.Code, rec.Body)
	}

	// An unedited proposal by another agent CAN be approved by the bot.
	cleanProposal := proposeRunAs(t, h, key, wf, "Clean task", "Clean input", knownFiler, "", "")
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+cleanProposal+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("approve clean run proposal = %d %s", rec.Code, rec.Body)
	}
}

// TestProposalApproveRefusesSecretSlots: a run proposal that declares secret slots waits for Zach,
// who may fill them as he approves it; a token or bot session never approves it (as batch approval
// leaves it to be approved on its own), and the refusal is recorded.
func TestProposalApproveRefusesSecretSlots(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "slots-bot")
	knownTurn(t, d, turn, "agent-1")
	sessID := grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Approve run proposals"}`)

	body, _ := json.Marshal(map[string]any{
		"operation": "run", "workflowId": wf, "summary": "Sync billing", "input": "Run billing sync", "proposedBy": "agent-other",
		"secretSlots": []map[string]any{{"name": "Stripe API key", "purpose": "Read invoices"}},
	})
	filer := hostJSON(key)
	filer[workflow.AgentHeader] = knownFiler
	r := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(body), filer)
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
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM audit WHERE action = 'grant.use' AND grant_id = `+sqlString(sessID)+` AND request_id = `+sqlString(out.ID)+` AND result = 'refused'`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(1) {
		t.Fatalf("refusal uses = %d %+v, want 1", code, res.Rows)
	}
}

// TestProposalPrivilegedApprovalPermission covers:
//  5. Approving a workflow-change proposal is refused without the separate permission
//     (proposal-approve-privileged) and allowed when it is granted.
func TestProposalPrivilegedApprovalPermission(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "ops-bot")
	knownTurn(t, d, turn, "agent-1")
	turnURL := "/api/bot-turns/" + turn

	// Grant proposal-approve ONLY (no proposal-approve-privileged).
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Approve run proposals"}`)

	def := workflow.Definition{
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
	wfChangeProp := proposeWorkflowUpdateForTest(t, h, key, wf, "Update workflow instructions", def)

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

	h.(*testServer).srv.wf.HostRuntimeOff = true // V1 off: no V1 workflow, or run of one, is proposed this way either
	for id, edit := range map[string]string{pUpdate: string(editBody), pRun: `{"input":"Revised again"}`} {
		rec = call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/edit", edit, tokenJSON(tok))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "V1 is off") {
			t.Errorf("edit with V1 off = %d %s", rec.Code, rec.Body)
		}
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
	h, d := dbServer(t)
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
	if code := cli.AgentTokenCLI(t.Context(), []string{"proposal", "edit", "--proposal", p1, "--summary", "Edited via CLI"}, env, strings.NewReader(""), &out, &errBuf, srv.Client(), func(time.Duration) {}); code != 0 {
		t.Fatalf("agent-token proposal edit = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.AgentTokenCLI(t.Context(), []string{"proposal", "reject", "--proposal", p1, "--why", "Not needed now"}, env, strings.NewReader(""), &out, &errBuf, srv.Client(), func(time.Duration) {}); code != 0 {
		t.Fatalf("agent-token proposal reject = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.AgentTokenCLI(t.Context(), []string{"proposal", "withdraw", "--proposal", p2, "--why", "Withdrawn via CLI"}, env, strings.NewReader(""), &out, &errBuf, srv.Client(), func(time.Duration) {}); code != 0 {
		t.Fatalf("agent-token proposal withdraw = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}

	// Bot CLI: proposals reject and approve.
	_, turn := startedBotTurn(t, h, "cli-bot")
	knownTurn(t, d, turn, "agent-1")
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-reject","proposal-approve"],"ttl":"1d","reason":"Bot CLI test"}`)
	p3 := proposeRunForTest(t, h, key, wf, "Bot CLI reject", "Input 3", "agent-other", "")
	p4 := proposeRunAs(t, h, key, wf, "Bot CLI approve", "Input 4", knownFiler, "", "")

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
	if code := cli.BotCLI(t.Context(), []string{"proposals", "reject", "--proposal", p3, "--why", "Bot rejected"}, botEnv, strings.NewReader(""), &out, &errBuf, srv.Client()); code != 0 {
		t.Fatalf("bot proposals reject = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.BotCLI(t.Context(), []string{"proposals", "approve", "--proposal", p4}, botEnv, strings.NewReader(""), &out, &errBuf, srv.Client()); code != 0 {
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

	// 4. A stale form returns a conflict and requests a fresh review.
	formHeaders := map[string]string{
		"Content-Type":   "application/x-www-form-urlencoded",
		"Origin":         "http://example.com",
		"Sec-Fetch-Mode": "navigate",
	}
	rec = call(t, anon(h), http.MethodPost, "/embed/form/workflow-proposals/"+p1+"/approve", "token="+embedTok+"&revision=1", formHeaders)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `data-state="changed"`) {
		t.Fatalf("embed form approve stale revision = %d, want 409 and redraw", rec.Code)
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
	code, res = sqlPost(t, h, q(`SELECT string_agg(concat_ws('|', action, data->>'revision', data->>'actor' = `+sqlString(owner)+`, (data->>'on_behalf_of')::boolean), E'\n' ORDER BY id) FROM audit WHERE action LIKE 'request.%' AND request_id = `+sqlString(p)))
	if want := "request.edited|2|t|f\nrequest.edited|3|f|t"; code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != want {
		t.Fatalf("events = %d %+v, want %q", code, res.Rows, want)
	}
}

// knownApprover makes every agent token one that an agent host-1 reports (sampleReport) asked for, other than
// knownFiler: an approver the server knows.
func knownApprover(t *testing.T, d dbtest.DB) {
	t.Helper()
	needsExec(t, d, `UPDATE agent_approval_tokens SET requested_host = 'host-1', requested_agent_id = 'a1000000-0000-4000-8000-000000000001' WHERE bot_id IS NULL`)
}

// knownTurn has host-1 report agent, and the bot's turn run on it: a bot session the server knows.
func knownTurn(t *testing.T, d dbtest.DB, turn, agent string) {
	t.Helper()
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, created_at) VALUES ('host-1', $1, 'w-app', now() - interval '1 hour') ON CONFLICT DO NOTHING`, agent)
	needsExec(t, d, `UPDATE bot_turns SET agent_id = $2 WHERE id = $1`, turn, agent)
}

func approveWithSession(t *testing.T, h http.Handler, key, turn, proposal string) (int, string) {
	t.Helper()
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+proposal+"/approve", `{}`, hostJSON(key))
	return rec.Code, rec.Body.String()
}

// Whatever a proposal calls its filer, a bot's session does not approve one that names that bot. Every
// proposal here is also filed by an agent the server knows, so the name alone decides.
func TestProposalApprovalReadsEverySpellingOfABot(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	b, turn := startedBotTurn(t, h, "fern-garden")
	needsExec(t, d, `UPDATE bots SET name = 'Fern of the Garden' WHERE id = $1`, b.ID)
	_, otherTurn := startedBotTurn(t, h, "fern")
	knownTurn(t, d, turn, "agent-1")
	knownTurn(t, d, otherTurn, "agent-of-fern")
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Approve proposals"}`)
	for name, want := range map[string]int{
		"bot:fern-garden": 403, "bot/fern-garden": 403, "Bot/Fern-Garden": 403, " bot/fern-garden ": 403, "bot: fern-garden": 403,
		"bot:fern-garden (turn " + turn + ")": 403, "bot/fern-garden (turn " + turn + ")": 403, "bot/fern-garden turn " + turn: 403,
		"bot/fern-garden (turn " + turn + "): the signs are due": 403, "bot:fern-garden:turn:" + turn: 403,
		"fern-garden": 403, "Fern of the Garden": 403, "fern-garden (turn " + turn + ")": 403, "bot:" + b.ID: 403,
		"bot/an-older-slug (turn " + turn + ")": 403, // renamed since, but the turn is the bot's

		"": 200, "bot/fern": 200, "bot:fern": 200, "bot/fern (turn " + otherTurn + ")": 200, // its slug starts this bot's
		"bot/fern-garden-two": 200, "bot:fern-garden-two (turn " + otherTurn + ")": 200, // this bot's slug starts its
		"an agent": 200,
	} {
		p := proposeRunAs(t, h, key, wf, "Print the signs", "Do it", knownFiler, name, "")
		if code, body := approveWithSession(t, h, key, turn, p); code != want {
			t.Errorf("proposedBy %q: %d %s, want %d", name, code, body, want)
		} else if want == 403 && !strings.Contains(body, "Zach must approve it") {
			t.Errorf("proposedBy %q: %s does not say who can approve it", name, body)
		}
	}
}

// Only a filer the server itself recorded lets an agent approve: a name in the proposal does not.
func TestProposalApprovalNeedsARecordedFiler(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "reviewer-bot")
	knownTurn(t, d, turn, "agent-1")
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Approve proposals"}`)
	_, token := issueAgentTokenGranting(t, h, key, `{"scope":"all","actions":["proposal-approve"],"ttl":"1h","reason":"Approve proposals"}`, `{}`)
	knownApprover(t, d)
	_, mcp := mintMCP(t, h)
	throughMCP := func(proposedBy, agent string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "propose_mutation",
			"arguments": map[string]any{"operation": "run", "workflowId": wf, "summary": "Through MCP", "input": "Do it", "proposedBy": proposedBy}}})
		rec := call(t, anon(h), http.MethodPost, "/mcp", string(body), map[string]string{"Authorization": "Bearer " + mcp, "Content-Type": "application/json",
			"Accept": "application/json, text/event-stream", workflow.AgentHeader: agent})
		id := needsValue[string](t, d, `SELECT coalesce((SELECT id::text FROM workflow_proposals WHERE proposer LIKE 'mcp:%' AND status = 'pending' ORDER BY created_at DESC, id LIMIT 1), '')`)
		if id == "" {
			t.Fatalf("propose through MCP = %d %s", rec.Code, rec.Body)
		}
		return id
	}
	hostAs := func(agent, proposedBy string) string {
		return proposeRunAs(t, h, key, wf, "With the host key", "Do it", agent, proposedBy, "")
	}
	for name, tc := range map[string]struct {
		file func() string
		want int
	}{
		"host key, no name at all":             {func() string { return hostAs("", "") }, 403},
		"host key, another bot only claimed":   {func() string { return hostAs("", "bot/fern") }, 403},
		"host key, an agent it never reported": {func() string { return hostAs("agent-nobody-reported", "") }, 403},
		"host key, a reported agent":           {func() string { return hostAs(knownFiler, "") }, 200},
		"MCP token":                            {func() string { return throughMCP("", "") }, 403},
		"MCP token, a name claimed":            {func() string { return throughMCP("bot/fern", "") }, 403},
		"MCP token, a reported agent claimed":  {func() string { return throughMCP("", knownFiler) }, 403},
	} {
		for who, approve := range map[string]func(string) (int, string){
			"session": func(id string) (int, string) { return approveWithSession(t, h, key, turn, id) },
			"token": func(id string) (int, string) {
				rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(token))
				return rec.Code, rec.Body.String()
			},
		} {
			id := tc.file()
			code, body := approve(id)
			if code != tc.want {
				t.Errorf("%s, by %s: %d %s, want %d", name, who, code, body, tc.want)
			}
			if tc.want != 403 {
				continue
			}
			if !strings.Contains(body, "Zach must approve it") || !strings.Contains(body, "intelligence CLI") {
				t.Errorf("%s, by %s: %s does not say what to do", name, who, body)
			}
			if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
				t.Errorf("%s: the owner's own approval = %d %s", name, rec.Code, rec.Body)
			}
		}
	}
}

// A bot is its session, its turns' agents, those they start and the tokens they ask for: what one of
// them filed or edited, no other approves.
func TestProposalApprovalKnowsABotsAgents(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "reviewer-bot")
	knownTurn(t, d, turn, "agent-1")
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, parent_id) VALUES ('host-1', 'agent-child', 'w-app', 'agent-1')`)
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve","proposal-edit"],"ttl":"1d","reason":"Review proposals"}`)
	token := func(agent string) string {
		t.Helper()
		_, tok := issueAgentTokenGranting(t, h, key, `{"scope":"all","actions":["proposal-approve","proposal-edit"],"ttl":"1h","reason":"Review proposals"}`, `{}`)
		needsExec(t, d, `UPDATE agent_approval_tokens SET requested_agent_id = $1 WHERE id = (SELECT id FROM agent_approval_tokens WHERE bot_id IS NULL ORDER BY created_at DESC LIMIT 1)`, agent)
		return tok
	}
	botsToken := token("agent-1")
	act := func(id, action, body, tok string) int {
		t.Helper()
		headers := map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json", workflow.AgentHeader: "someone-else"}
		return call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/"+action, body, headers).Code
	}
	file := func(agent string) string {
		return proposeRunAs(t, h, key, wf, "Print the signs", "Do it", agent, "", "")
	}

	for _, agent := range []string{"agent-1", "agent-child"} {
		id := file(agent)
		if code, body := approveWithSession(t, h, key, turn, id); code != 403 || !strings.Contains(body, "its own agent or bot filed") {
			t.Errorf("filed by %s, approved by its bot's session: %d %s", agent, code, body)
		}
		if code := act(id, "approve", `{}`, botsToken); code != 403 {
			t.Errorf("filed by %s, approved with the token its bot's agent asked for: %d", agent, code)
		}
	}
	id := file(knownFiler)
	if code := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+id+"/edit", `{"summary":"Edited"}`, hostJSON(key)).Code; code != 200 {
		t.Fatalf("edit = %d", code)
	}
	if code := act(id, "approve", `{}`, botsToken); code != 403 {
		t.Errorf("edited by the session, approved with the token its bot's agent asked for: %d", code)
	}
	id = file(knownFiler)
	if code := act(id, "edit", `{"summary":"Edited"}`, botsToken); code != 200 {
		t.Fatalf("edit = %d", code)
	}
	if code, _ := approveWithSession(t, h, key, turn, id); code != 403 {
		t.Errorf("edited with a token its bot's agent asked for, approved by the session: %d", code)
	}
	if code, body := approveWithSession(t, h, key, turn, file(knownFiler)); code != 200 {
		t.Errorf("another agent's proposal: %d %s", code, body)
	}
}

// A token approves, and an editor counts as known, only by the agent its host reported when the token was
// asked for. What a request calls itself when it uses the token can refuse, never permit.
func TestProposalApprovalNeedsARecordedApproverAndEditor(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "reviewer-bot")
	knownTurn(t, d, turn, "agent-1")
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, parent_id) VALUES
		('host-1', 'agent-top', 'w-app', ''), ('host-1', 'agent-middle', 'w-app', 'agent-top'), ('host-1', 'agent-child', 'w-app', 'agent-middle')`)
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Review proposals"}`)
	const other = "a1000000-0000-4000-8000-000000000001" // host-1 reports it too
	token := func(host, agent string) string {
		t.Helper()
		_, tok := issueAgentTokenGranting(t, h, key, `{"scope":"all","actions":["proposal-approve","proposal-edit"],"ttl":"1h","reason":"Review proposals"}`, `{}`)
		needsExec(t, d, `UPDATE agent_approval_tokens SET requested_agent_id = $1, requested_host = $2 WHERE id = (SELECT id FROM agent_approval_tokens WHERE bot_id IS NULL ORDER BY created_at DESC LIMIT 1)`, agent, host)
		return tok
	}
	act := func(id, action, body, tok, agent string) (int, string) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/"+action, body,
			map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json", workflow.AgentHeader: agent})
		return rec.Code, rec.Body.String()
	}
	file := func(agent string) string {
		return proposeRunAs(t, h, key, wf, "Print the signs", "Do it", agent, "", "")
	}
	approve := func(what, id, tok, agent string, want int) {
		t.Helper()
		if code, body := act(id, "approve", `{}`, tok, agent); code != want {
			t.Errorf("%s: %d %s, want %d", what, code, body, want)
		}
	}
	nameless, unreported, elsewhere := token("host-1", ""), token("host-1", "agent-nobody-reported"), token("host-2", other)
	reported, childs, tops := token("host-1", other), token("host-1", "agent-child"), token("host-1", "agent-top")

	for _, agent := range []string{"a-name", other} {
		approve("token that names no agent, used as "+agent, file(knownFiler), nameless, agent, 403)
		approve("token of an agent never reported, used as "+agent, file(knownFiler), unreported, agent, 403)
		approve("token of an agent another host reported, used as "+agent, file(knownFiler), elsewhere, agent, 403)
		approve("token of a reported agent, used as "+agent, file(knownFiler), reported, agent, 200)
	}
	approve("token of a reported agent, used as the filer", file(knownFiler), reported, knownFiler, 403)

	for what, tok := range map[string]string{"names no agent": nameless, "is of an agent never reported": unreported, "is of an agent another host reported": elsewhere} {
		id := file(knownFiler)
		if code, body := act(id, "edit", `{"summary":"Edited"}`, tok, "a-name"); code != 200 {
			t.Fatalf("edit = %d %s", code, body)
		}
		if code, body := approveWithSession(t, h, key, turn, id); code != 403 || !strings.Contains(body, "no record of an agent that edited") {
			t.Errorf("edited with a token that %s: %d %s", what, code, body)
		}
	}
	id := file(knownFiler)
	if code, body := act(id, "edit", `{"summary":"Edited"}`, reported, "a-name"); code != 200 {
		t.Fatalf("edit = %d %s", code, body)
	}
	if code, body := approveWithSession(t, h, key, turn, id); code != 200 {
		t.Errorf("edited with a token of a reported agent: %d %s", code, body)
	}

	// an agent and those it started stay one, also once a record of one of them is gone
	edited := func() string {
		t.Helper()
		id := file(knownFiler)
		if code, body := act(id, "edit", `{"summary":"Edited"}`, childs, "a-name"); code != 200 {
			t.Fatalf("edit = %d %s", code, body)
		}
		return id
	}
	family := func(when string) {
		t.Helper()
		approve(when+": the child's token, its starter's proposal", file("agent-top"), childs, "a-name", 403)
		approve(when+": the starter's token, its child's proposal", file("agent-child"), tops, "a-name", 403)
		approve(when+": the starter's token, what its child edited", edited(), tops, "a-name", 403)
	}
	family("all on record")
	approve("a child's token, another agent's proposal", file(knownFiler), childs, "a-name", 200)
	needsExec(t, d, `DELETE FROM agents WHERE id = 'agent-middle'`)
	family("the agent between them gone")
	needsExec(t, d, `DELETE FROM agents WHERE id = 'agent-child'`)
	family("the child gone")
	needsExec(t, d, `DELETE FROM agents WHERE id = 'agent-top'`)
	family("all gone")
}

// A bot's session approves a proposal only by a turn whose agent the server has on record, and only one that
// another agent filed. Each state a turn can be in has its answer here.
func TestProposalApprovalNeedsTheTurnsAgentOnRecord(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	b, turn := startedBotTurn(t, h, "reviewer-bot")
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Review proposals"}`)
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, parent_id, created_at) VALUES ('host-1', 'agent-1', 'w-app', '', now()),
		('host-1', 'agent-new', 'w-app', '', now()), ('host-1', 'agent-child', 'w-app', 'agent-1', now()), ('host-1', 'agent-orphan', 'w-app', 'agent-gone', now())`)
	set := func(cols string) {
		t.Helper()
		needsExec(t, d, `UPDATE bot_turns SET `+cols+` WHERE id = '`+turn+`'`)
	}
	file := func(agent string) string {
		return proposeRunAs(t, h, key, wf, "Print the signs", "Do it", agent, "", "")
	}
	approveAs := func(caller, id string) (int, string) {
		t.Helper()
		hdr := hostJSON(key)
		hdr[workflow.AgentHeader] = caller
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+id+"/approve", `{}`, hdr)
		return rec.Code, rec.Body.String()
	}
	check := func(what, caller, filer string, want int, says string) {
		t.Helper()
		if code, body := approveAs(caller, file(filer)); code != want || !strings.Contains(body, says) {
			t.Errorf("%s: %d %s, want %d saying %q", what, code, body, want, says)
		}
	}
	const ownWords, earlyWords = "its own agent or bot filed", "try again in a minute"

	for _, status := range []string{"starting", "running"} {
		set("agent_id = '', status = '" + status + "'")
		check(status+", no agent yet, another agent's", "agent-new", knownFiler, 403, earlyWords)
		check(status+", no agent yet, the caller's own", "agent-new", "agent-new", 403, ownWords)
		check(status+", no agent yet, the caller's own, unnamed", "", "agent-new", 403, earlyWords)
		set("agent_id = 'agent-1', status = '" + status + "'")
		check(status+", another agent's", "agent-1", knownFiler, 200, "")
		check(status+", its agent's own", "agent-1", "agent-1", 403, ownWords)
		check(status+", its agent's child's", "", "agent-child", 403, ownWords)
		check(status+", used by another agent, which filed it", "agent-new", "agent-new", 403, ownWords)
		check(status+", used by the child of the filer", "agent-child", "agent-1", 403, ownWords)
		set("agent_id = 'agent-nobody-reported', status = '" + status + "'")
		check(status+", an agent its host has not reported", "", knownFiler, 403, earlyWords)
		set("agent_id = 'agent-orphan', status = '" + status + "'")
		check(status+", an agent whose starter is not on record", "", knownFiler, 403, earlyWords)
	}
	set("agent_id = 'agent-1', status = 'running'")
	id := file(knownFiler)
	for _, status := range []string{"queued", "succeeded", "failed", "canceled"} {
		set("status = '" + status + "', finished_at = CASE WHEN '" + status + "' <> 'queued' THEN now() END")
		if code, body := approveAs("agent-1", id); code != 409 {
			t.Errorf("a %s turn: %d %s, want 409", status, code, body)
		}
	}
	set("status = 'running', finished_at = NULL, kind = 'reflect'")
	if code, body := approveAs("agent-1", id); code < 400 {
		t.Errorf("a reflection: %d %s", code, body)
	}
	set("kind = 'message'")

	// The agents of the bot's other starts are its own: one that was replaced or came late, whether its
	// answer has come or not.
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, created_at) VALUES ('host-1', 'agent-late', 'w-app', now()), ('host-1', 'agent-before', 'w-app', now() - interval '1 hour')`)
	start := func(bot, status, result string, sent bool, attempts int) string {
		t.Helper()
		return needsValue[string](t, d, `INSERT INTO commands (host, kind, args, status, result, attempts, created_at, expires_at, sent_at)
			VALUES ('host-1', 'bot_turn_start', jsonb_build_object('botId', $1::text), $2, nullif($3, '')::jsonb, $5, now() - interval '1 minute', now() + interval '9 minutes', CASE WHEN $4 THEN now() END) RETURNING id::text`,
			bot, status, result, sent, attempts)
	}
	check("another agent, no start open", "agent-1", "agent-late", 200, "")
	for what, c := range map[string]struct {
		status, result string
		sent           bool
		attempts       int
		want           int
	}{
		"answered with that agent":                 {"succeeded", `{"agentId":"agent-late"}`, true, 1, 403},
		"answered with another agent":              {"succeeded", `{"agentId":"agent-1"}`, true, 1, 200},
		"sent, no answer yet":                      {"sent", "", true, 1, 403},
		"running on the host":                      {"running", "", true, 1, 403},
		"failed, and nobody can say":               {"failed", `{}`, true, 1, 403},
		"failed, nothing started":                  {"failed", `{"notStarted":true}`, true, 1, 200},
		"failed again, and only the last is known": {"failed", `{"notStarted":true}`, true, 2, 403},
		"failed again, and never given":            {"failed", `{"notStarted":true,"neverGiven":true}`, true, 2, 200},
		"done after one never given":               {"succeeded", `{"neverGiven":true}`, true, 2, 403},
		"never sent":                               {"expired", "", false, 1, 200},
	} {
		cmd := start(b.ID, c.status, c.result, c.sent, c.attempts)
		says := ""
		if c.want == 403 {
			says = ownWords
		}
		check("a start "+what, "agent-1", "agent-late", c.want, says)
		check("a start "+what+", an agent made before it", "agent-1", "agent-before", 200, "")
		needsExec(t, d, `DELETE FROM commands WHERE id = $1::uuid`, cmd)
	}
	other, otherTurn := startedBotTurn(t, h, "fern")
	knownTurn(t, d, otherTurn, "agent-of-fern")
	start(b.ID, "sent", "", true, 1)
	needsExec(t, d, `UPDATE agents SET created_at = now() WHERE id = 'agent-of-fern'`)
	check("a start open, the agent of another bot", "agent-1", "agent-of-fern", 200, "")
	start(other.ID, "succeeded", `{"agentId":"agent-late"}`, true, 1)
	check("a start open, an agent another bot's start made", "agent-1", "agent-late", 200, "")

	// So a token that such an agent asked for acts as the bot.
	_, token := issueAgentTokenGranting(t, h, key, `{"scope":"all","actions":["proposal-approve"],"ttl":"1h","reason":"Review proposals"}`, `{}`)
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, created_at) VALUES ('host-1', 'agent-stray', 'w-app', now())`)
	needsExec(t, d, `UPDATE agent_approval_tokens SET requested_host = 'host-1', requested_agent_id = 'agent-stray' WHERE bot_id IS NULL`)
	for filer, want := range map[string]int{"agent-1": 403, knownFiler: 200} {
		if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+file(filer)+"/approve", `{}`, tokenJSON(token)); rec.Code != want {
			t.Errorf("token of an agent that may be the bot's, proposal of %s: %d %s, want %d", filer, rec.Code, rec.Body, want)
		}
	}
}

// A container turn has no agent that a host reports: its own container's run token says whose it is.
func TestProposalApprovalFromAContainerTurn(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	b, turn := startedBotTurn(t, h, "reviewer-bot")
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Review proposals"}`)
	container := "ir-" + strings.ReplaceAll(turn, "-", "")[:12] + "-g0"
	needsExec(t, d, `UPDATE bot_turns SET runtime = 'container', agent_id = '', container_id = $2 WHERE id = $1`, turn, container)
	ts := h.(*testServer)
	tok, _, err := ts.srv.runCreds.Mint(t.Context(), runcreds.MintRequest{AccountID: ts.acct.ID, Host: "host-1", Owner: runcreds.Owner{BotTurnID: turn}, ContainerID: container})
	if err != nil {
		t.Fatal(err)
	}
	approve := func(id, container, token string) (int, string) {
		t.Helper()
		hdr := hostJSON(key)
		hdr[runner.ContainerHeader], hdr[runTokenHeader] = container, token
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+id+"/approve", `{}`, hdr)
		return rec.Code, rec.Body.String()
	}
	file := func(agent, by string) string {
		return proposeRunAs(t, h, key, wf, "Print the signs", "Do it", agent, by, "")
	}

	id := file(knownFiler, "")
	if code, body := approve(id, container, ""); code < 400 {
		t.Errorf("no run token: %d %s", code, body)
	}
	if code, body := approve(id, "ir-000000000000-g0", tok.Reveal()); code != 403 {
		t.Errorf("another container: %d %s", code, body)
	}
	for _, by := range []string{"bot/reviewer-bot", "bot/reviewer-bot (turn " + turn + ")", "turn " + turn} {
		if code, body := approve(file(knownFiler, by), container, tok.Reveal()); code != 403 || !strings.Contains(body, "its own agent or bot filed") {
			t.Errorf("filed as %q: %d %s", by, code, body)
		}
	}
	if code, body := approve(file("", ""), container, tok.Reveal()); code != 403 || !strings.Contains(body, "no record of which agent filed") {
		t.Errorf("filed with no agent named: %d %s", code, body)
	}
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, created_at) VALUES ('host-1', 'agent-earlier', 'w-app', now())`)
	needsExec(t, d, `INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, host, agent_id, finished_at) SELECT account_id, bot_id, thread_id, lane_id, 'message', 'succeeded', 'host-1', 'agent-earlier', now() FROM bot_turns WHERE id = $1`, turn)
	if code, body := approve(file("agent-earlier", ""), container, tok.Reveal()); code != 403 || !strings.Contains(body, "its own agent or bot filed") {
		t.Errorf("filed by the agent of another turn of bot %s: %d %s", b.ID, code, body)
	}
	if code, body := approve(id, container, tok.Reveal()); code != 200 {
		t.Errorf("another agent's proposal: %d %s", code, body)
	}
}

// inContainer makes turn a container turn and is the headers of a request from its container.
func inContainer(t *testing.T, h http.Handler, d dbtest.DB, key, turn string) map[string]string {
	t.Helper()
	container := "ir-" + strings.ReplaceAll(turn, "-", "")[:12] + "-g0"
	needsExec(t, d, `UPDATE bot_turns SET runtime = 'container', agent_id = '', container_id = $2 WHERE id = $1`, turn, container)
	ts := h.(*testServer)
	tok, _, err := ts.srv.runCreds.Mint(t.Context(), runcreds.MintRequest{AccountID: ts.acct.ID, Host: "host-1", Owner: runcreds.Owner{BotTurnID: turn}, ContainerID: container})
	if err != nil {
		t.Fatal(err)
	}
	hdr := hostJSON(key)
	hdr[runner.ContainerHeader], hdr[runTokenHeader] = container, tok.Reveal()
	return hdr
}
