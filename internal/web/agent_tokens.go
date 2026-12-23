package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Agent approval tokens (README, Agent approval tokens). An agent on an enrolled host asks with
// the host's key (POST /api/agent-tokens); Zach approves or denies on /agent-tokens, which reads
// agent_approval_token_status through the account's read-only role and writes through the routes
// below; the agent claims the token once (POST /api/agent-tokens/{id}/claim) and acts on runs with
// it (POST /api/agent-token/runs/{id}/{action}). No page or answer but the claim shows a token.

//go:embed agent_tokens.html
var agentTokensHTML string

//go:embed dist/agent_tokens.js
var agentTokensJS []byte

var (
	agentTokensTmpl = template.Must(template.New("agent-tokens").Funcs(localFuncs).Funcs(template.FuncMap{
		"short": short, "deref": derefTime, "scopeLabel": workflow.AgentTokenScopeLabel,
		"join": strings.Join, "ttlLabel": ttlLabel,
	}).Parse(agentTokensHTML + layoutHTML))
	agentTokensScript = asset("agent_tokens.js", "text/javascript; charset=utf-8", agentTokensJS)
)

func (a *app) agentTokenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /agent-tokens", a.page(func(v viewer) http.HandlerFunc { return agentTokensPage(a.cfg, v) }))
	mux.HandleFunc("GET /agent_tokens.js", agentTokensScript)
	mux.HandleFunc("POST /api/agent-tokens", a.hostWrite(a.requestAgentToken))
	mux.HandleFunc("POST /api/agent-tokens/{id}/claim", a.hostWrite(a.claimAgentToken))
	mux.HandleFunc("POST /api/agent-tokens/{id}/approve", a.write(a.approveAgentToken))
	mux.HandleFunc("POST /api/agent-tokens/{id}/deny", a.write(a.denyAgentToken))
	mux.HandleFunc("POST /api/agent-tokens/{id}/revoke", a.write(a.revokeAgentToken))
	mux.HandleFunc("GET /api/agent-token", a.agentTokenCaller(a.agentTokenWhoami))
	mux.HandleFunc("POST /api/agent-token/revoke", a.agentTokenCaller(a.agentTokenRevokeSelf))
	mux.HandleFunc("POST /api/agent-token/runs/{id}/{action}", a.agentTokenCaller(a.agentTokenRunAction))
	mux.HandleFunc("POST /api/agent-token/proposals/{id}/{action}", a.agentTokenCaller(a.agentTokenProposalAction))
	mux.HandleFunc("POST /api/agent-token/workflows", a.agentTokenCaller(a.agentTokenCreateWorkflow))
	mux.HandleFunc("POST /api/agent-token/workflows/{id}/runs", a.agentTokenCaller(a.agentTokenLaunch))
}

func ttlLabel(secs int) string {
	d := time.Duration(secs) * time.Second
	switch {
	case d%(24*time.Hour) == 0:
		n := int(d / (24 * time.Hour))
		if n == 1 {
			return "1 day"
		}
		return strconv.Itoa(n) + " days"
	case d%time.Hour == 0:
		n := int(d / time.Hour)
		if n == 1 {
			return "1 hour"
		}
		return strconv.Itoa(n) + " hours"
	case d%time.Minute == 0:
		return strconv.Itoa(int(d/time.Minute)) + " minutes"
	}
	return d.String()
}

func agentTokenBy(acct accounts.Account) string { return "account:" + acct.Username }

// requestAgentToken: POST /api/agent-tokens {"scope", "scopeValue", "actions", "ttl", "reason"},
// with a host's key: 201 {"id", "approvalURL", "claimSecret", "requestExpiresAt", "message"}.
func (a *app) requestAgentToken(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var req workflow.AgentTokenRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		t, secret, err := a.wf.RequestAgentToken(r.Context(), acct.ID, host, r.Header.Get(workflow.AgentHeader), req)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		approvalURL := requestOrigin(a.cfg, r) + "/agent-tokens#token-" + t.ID
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": t.ID, "approvalURL": approvalURL, "claimSecret": secret, "requestExpiresAt": t.RequestExpiresAt,
			"scope": t.RequestedScope, "scopeValue": t.RequestedScopeValue, "actions": t.RequestedActions,
			"workflows": t.RequestedWorkflowIDs, "launchRepos": t.RequestedLaunchRepos,
			"ttlSeconds": t.RequestedTTLSeconds,
			"message": "Asked Zach for agent approval token " + t.ID + ": he approves or denies it at " + approvalURL +
				" (in an MCP Apps chat, show it to him inline with the Intelligence MCP tool show_agent_token, id " + t.ID +
				"; he decides it in its panel)",
		})
	}
}

// claimAgentToken: POST /api/agent-tokens/{id}/claim {"claimSecret"}, with the requesting host's
// key: 200 {"id", "token", "expiresAt", "scope", "scopeValue", "actions"} once; 202 {"status":
// "pending"} while Zach has not decided; 403 denied or not the requester; 409 expired, revoked or
// already claimed.
func (a *app) claimAgentToken(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var req struct {
			ClaimSecret string `json:"claimSecret"`
		}
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		t, token, err := a.wf.ClaimAgentToken(r.Context(), acct.ID, host, r.PathValue("id"), req.ClaimSecret)
		if errors.Is(err, workflow.ErrAgentTokenPending) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "pending", "message": err.Error()})
			return
		}
		if errors.Is(err, workflow.ErrNotFound) {
			workflowMessage(w, http.StatusNotFound, "no such agent approval token request in this account")
			return
		}
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		wfs, err := a.wf.AgentTokenWorkflows(r.Context(), acct.ID, t.ID)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		writeJSON(w, map[string]any{"id": t.ID, "token": token, "expiresAt": t.ExpiresAt, "scope": t.Scope,
			"scopeValue": t.ScopeValue, "actions": t.Actions, "workflows": grantedWorkflows(wfs), "launchRepos": t.LaunchRepos,
			"message": "Claimed agent approval token " + t.ID + " (" + agentTokenGrantSummary(t, wfs) + ")"})
	}
}

// approveAgentToken: POST /api/agent-tokens/{id}/approve {"scope"?, "scopeValue"?, "actions"?,
// "ttl"?, "note"?} (browser session only): approves as asked, or as changed.
func (a *app) approveAgentToken(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var grant workflow.AgentTokenGrant
		if !decodeJSON(w, r, &grant) {
			return
		}
		t, err := a.wf.ApproveAgentToken(r.Context(), v.acct.ID, r.PathValue("id"), agentTokenBy(v.acct), grant)
		if err != nil {
			workflowError(w, err)
			return
		}
		writeJSON(w, t)
	}
}

// denyAgentToken: POST /api/agent-tokens/{id}/deny {"note"?} (browser session only).
func (a *app) denyAgentToken(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Note string `json:"note"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		id := r.PathValue("id")
		if err := a.wf.DenyAgentToken(r.Context(), v.acct.ID, id, agentTokenBy(v.acct), req.Note); err != nil {
			workflowError(w, err)
			return
		}
		writeJSON(w, map[string]any{"id": id, "status": "denied"})
	}
}

// revokeAgentToken: POST /api/agent-tokens/{id}/revoke {"reason"?} (browser session only).
func (a *app) revokeAgentToken(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Reason string `json:"reason"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		id := r.PathValue("id")
		if err := a.wf.RevokeAgentToken(r.Context(), v.acct.ID, id, agentTokenBy(v.acct), req.Reason); err != nil {
			workflowError(w, err)
			return
		}
		writeJSON(w, map[string]any{"id": id, "revoked": true})
	}
}

// agentTokenCaller serves h to a request with a live agent approval token (Authorization: Bearer
// iapt_...), and refuses any other with 401: no cookie, host key or other key is a token.
func (a *app) agentTokenCaller(h func(workflow.AgentToken) http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		raw, ok := bearerOf(r)
		if !ok || !strings.HasPrefix(raw, workflow.AgentTokenPrefix) {
			workflowMessage(w, http.StatusUnauthorized, "send an agent approval token: Authorization: Bearer "+workflow.AgentTokenPrefix+"...")
			return
		}
		if r.Method != http.MethodGet && !requireJSON(w, r) {
			return
		}
		t, err := a.wf.AgentTokenByToken(r.Context(), raw)
		if errors.Is(err, workflow.ErrAgentTokenInvalid) {
			workflowMessage(w, http.StatusUnauthorized, err.Error())
			return
		}
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		signedInAs(r, t.Account)
		h(t)(w, r)
	}
}

// grantedWorkflows are the workflows of wfs the token was granted.
func grantedWorkflows(wfs []workflow.AgentTokenWorkflow) []workflow.AgentTokenWorkflow {
	out := []workflow.AgentTokenWorkflow{}
	for _, w := range wfs {
		if w.Granted {
			out = append(out, w)
		}
	}
	return out
}

// agentTokenGrantSummary says in one line what t allows: which runs it decides and how, which
// workflows it may launch and where, and whether it may create workflows. wfs names its workflows.
func agentTokenGrantSummary(t workflow.AgentToken, wfs []workflow.AgentTokenWorkflow) string {
	var names, open []string
	for _, w := range grantedWorkflows(wfs) {
		n := w.Name
		if w.Deleted {
			n += " (deleted)"
		}
		names = append(names, n+" "+w.ID+" ["+w.Project+"]")
		if w.AnyRepository {
			open = append(open, w.Name)
		}
	}
	var parts []string
	var decide []string
	for _, act := range t.Actions {
		if slices.Contains(workflow.AgentTokenRunActions, act) {
			decide = append(decide, act)
		}
	}
	scope := workflow.AgentTokenScopeLabel(t.Scope, t.ScopeValue)
	if len(names) > 0 {
		scope = "workflows " + strings.Join(names, ", ")
	}
	if len(decide) > 0 {
		parts = append(parts, strings.Join(decide, ", ")+" on runs of "+scope)
	}
	if t.HasAction(workflow.AgentTokenLaunch) {
		where := "only in each workflow's project as listed"
		if len(open) > 0 {
			where = "in each workflow's project as listed; with no launch repositories set, the agent may name ANY repository the host reports for " + strings.Join(open, ", ")
		}
		if len(t.LaunchRepos) > 0 {
			where = "only in " + strings.Join(t.LaunchRepos, ", ")
			if len(decide) > 0 {
				where += " (this restricts launches only: " + strings.Join(decide, ", ") + " cover those runs in any repository)"
			}
		}
		parts = append(parts, "launch "+scope+" "+where)
	}
	if t.HasAction(workflow.AgentTokenCreate) {
		parts = append(parts, "create new workflows and non-primary bots (no runs, no automatic triggers; not launchable with this token)")
	}
	if t.HasAction(workflow.AgentTokenBotEdit) {
		parts = append(parts, "edit any bot (settings, model/model group, runtime, primary, files, routines)")
	}
	if t.HasAction(workflow.AgentTokenBotDelete) {
		parts = append(parts, "delete (archive) bots")
	}
	var propActs []string
	for _, act := range t.Actions {
		if slices.Contains(workflow.AgentTokenProposalActions, act) {
			propActs = append(propActs, act)
		}
	}
	if len(propActs) > 0 {
		parts = append(parts, strings.Join(propActs, ", ")+" on proposals of "+scope)
	}
	return strings.Join(parts, "; ")
}

// agentTokenWhoami: GET /api/agent-token: the token's grant (never the token).
func (a *app) agentTokenWhoami(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		wfs, err := a.wf.AgentTokenWorkflows(r.Context(), t.Account, t.ID)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		writeJSON(w, map[string]any{"id": t.ID, "scope": t.Scope, "scopeValue": t.ScopeValue, "actions": t.Actions,
			"workflows": grantedWorkflows(wfs), "launchRepos": t.LaunchRepos,
			"expiresAt": t.ExpiresAt, "requestedHost": t.RequestedHost,
			"message": "Agent approval token " + t.ID + ": " + agentTokenGrantSummary(t, wfs) + "; expires " + derefTime(t.ExpiresAt).UTC().Format(time.RFC3339)})
	}
}

// agentTokenLaunch: POST /api/agent-token/workflows/{id}/runs {"input", "repo"?} with the token
// and an Idempotency-Key header: 201 {"runId", "workflowId", "replayed": false, "message"}, or 200
// with the first run for a retry with the same key.
func (a *app) agentTokenLaunch(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.AgentTokenLaunchRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		out, err := a.wf.LaunchWithAgentToken(r.Context(), t, r.PathValue("id"), req, r.Header.Get("Idempotency-Key"), r.Header.Get(workflow.AgentHeader))
		if !agentTokenAnswer(w, err, "no such workflow in this account") {
			return
		}
		msg := "Launched run " + out.RunID + " of workflow " + out.WorkflowID + " with agent approval token " + short(t.ID) + ", on Zach's behalf."
		code := http.StatusCreated
		if out.Replayed {
			msg = "This launch already started run " + out.RunID + " (same Idempotency-Key); no new run."
			code = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"runId": out.RunID, "workflowId": out.WorkflowID, "replayed": out.Replayed,
			"runURL": requestOrigin(a.cfg, r) + "/workflow-runs/" + out.RunID, "message": msg})
	}
}

// agentTokenCreateWorkflow: POST /api/agent-token/workflows {"name", "description"?, "definition"}
// with the token (and optionally an Idempotency-Key header): 201 {"workflowId", "message"}, or 200
// with the first workflow for a retry with the same key.
func (a *app) agentTokenCreateWorkflow(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.AgentTokenCreateRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		out, err := a.wf.CreateWithAgentToken(r.Context(), t, req, r.Header.Get("Idempotency-Key"), r.Header.Get(workflow.AgentHeader))
		if !agentTokenAnswer(w, err, "not found") {
			return
		}
		msg := "Created workflow " + out.WorkflowID + " with agent approval token " + short(t.ID) + ". It starts nothing by itself; launching it needs a token that names it."
		code := http.StatusCreated
		if out.Replayed {
			msg = "This creation already made workflow " + out.WorkflowID + " (same Idempotency-Key); nothing new."
			code = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"workflowId": out.WorkflowID, "replayed": out.Replayed,
			"workflowURL": requestOrigin(a.cfg, r) + "/workflows/" + out.WorkflowID, "message": msg})
	}
}

// agentTokenAnswer writes err's answer (401 for a dead token, 404 with notFound) and reports
// whether there was none.
func agentTokenAnswer(w http.ResponseWriter, err error, notFound string) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, workflow.ErrAgentTokenInvalid):
		workflowMessage(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, workflow.ErrNotFound):
		workflowMessage(w, http.StatusNotFound, notFound)
	default:
		workflowResult(w, "", err)
	}
	return false
}

// agentTokenRevokeSelf: POST /api/agent-token/revoke {}: the agent ends the token it holds.
func (a *app) agentTokenRevokeSelf(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		raw, _ := bearerOf(r)
		if _, err := a.wf.RevokeOwnAgentToken(r.Context(), raw, r.Header.Get(workflow.AgentHeader)); err != nil {
			workflowResult(w, "", err)
			return
		}
		writeJSON(w, map[string]string{"id": t.ID, "message": "Revoked agent approval token " + t.ID})
	}
}

// agentTokenRunAction: POST /api/agent-token/runs/{id}/{action} {"text", "hold"?} with the token: approve
// (a sign-off, with a hold on another run if it should land after that one), deny (what a waiting run asked), reply (to an ask), input (more input), escalate
// or cancel (for runs it owns/started, with launch). {id} may be a prefix of the run's id.
// 200 {"message", "runId", "status"}.
func (a *app) agentTokenRunAction(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
			Hold string `json:"hold"` // approve: "land after run <id> lands" or "land after run <id>'s watch ends"
		}
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		action := r.PathValue("action")
		if req.Hold != "" && action != workflow.AgentTokenApprove {
			workflowMessage(w, http.StatusBadRequest, "a hold goes with approve")
			return
		}
		switch action {
		case workflow.AgentTokenApprove, workflow.AgentTokenDeny, "reply", workflow.AgentTokenInput, workflow.AgentTokenEscalate, workflow.AgentTokenCancel:
		default:
			workflowMessage(w, http.StatusNotFound, "unknown action: want approve, deny, reply, input, escalate or cancel")
			return
		}
		if len(req.Text) > workflow.MaxAPITextBytes {
			workflowMessage(w, http.StatusRequestEntityTooLarge, "text exceeds 1 MiB limit")
			return
		}
		ref := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
		if !runPrefixRe.MatchString(ref) {
			workflowMessage(w, http.StatusNotFound, "no such run: want a workflow run id or a prefix of one")
			return
		}
		id, err := a.resolveRunRef(r.Context(), t.Account, ref)
		switch {
		case errors.Is(err, errNoRunMatch):
			workflowMessage(w, http.StatusNotFound, err.Error())
			return
		case errors.Is(err, errAmbiguousRunRef):
			workflowMessage(w, http.StatusBadRequest, err.Error())
			return
		case err != nil:
			workflowResult(w, "", err)
			return
		}
		err = a.wf.ActWithAgentToken(workflow.WithSignoffHold(r.Context(), req.Hold), t, id, action, req.Text, r.Header.Get(workflow.AgentHeader))
		if errors.Is(err, workflow.ErrAgentTokenInvalid) {
			workflowMessage(w, http.StatusUnauthorized, err.Error())
			return
		}
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		if action == workflow.AgentTokenCancel {
			a.kickQueue(r.Context())
		}
		status := ""
		_ = a.cfg.DB.QueryRow(r.Context(), "SELECT status FROM workflow_runs WHERE id = $1 AND account_id = $2", id, t.Account).Scan(&status)
		done := map[string]string{"approve": "Approved the sign-off of", "deny": "Denied what was asked by", "reply": "Replied to", "input": "Sent input to", "escalate": "Escalated", "cancel": "Canceled"}[action]
		writeJSON(w, map[string]string{"message": done + " run " + id + " (" + status + ") with agent approval token " + short(t.ID) + ", on Zach's behalf.", "runId": id, "status": status})
	}
}

// errAmbiguousProposalRef is a proposal prefix that names more than one of the account's proposals.
var errAmbiguousProposalRef = errors.New("ambiguous proposal prefix: give more characters of the proposal id")

func (a *app) resolveProposalRef(ctx context.Context, account int64, ref string) (string, error) {
	rows, err := a.cfg.DB.Query(ctx, `SELECT id::text FROM workflow_proposals
		WHERE account_id = $1 AND id::text LIKE $2 || '%'
		ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, account, ref)
	if err != nil {
		return "", err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	switch {
	case len(ids) == 0:
		return "", workflow.ErrNotFound
	case len(ids) > 1 && ids[0] != ref:
		return "", errAmbiguousProposalRef
	}
	return ids[0], nil
}

// agentTokenProposalAction: POST /api/agent-token/proposals/{id}/{action} where action is
// approve, reject, edit or withdraw. {id} may be a full UUID or a unique prefix.
func (a *app) agentTokenProposalAction(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		action := strings.ToLower(strings.TrimSpace(r.PathValue("action")))
		switch action {
		case "approve", "reject", "edit", "withdraw":
		default:
			workflowMessage(w, http.StatusNotFound, "unknown proposal action: want approve, reject, edit or withdraw")
			return
		}
		ref := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
		if !proposalPrefixRe.MatchString(ref) {
			workflowMessage(w, http.StatusNotFound, "no such proposal: want a proposal id or a prefix of one")
			return
		}
		id, err := a.resolveProposalRef(r.Context(), t.Account, ref)
		switch {
		case errors.Is(err, workflow.ErrNotFound):
			workflowMessage(w, http.StatusNotFound, "no such proposal in this account")
			return
		case errors.Is(err, errAmbiguousProposalRef):
			workflowMessage(w, http.StatusBadRequest, err.Error())
			return
		case err != nil:
			workflowResult(w, "", err)
			return
		}
		agentID := r.Header.Get(workflow.AgentHeader)
		var out workflow.AgentTokenProposalResult
		switch action {
		case "approve":
			var req struct {
				Revision int `json:"revision,omitempty"`
			}
			if !decodeWorkflowJSON(w, r, &req) {
				return
			}
			if req.Revision < 0 {
				workflowMessage(w, http.StatusBadRequest, "revision must be positive")
				return
			}
			actx := r.Context()
			if req.Revision > 0 {
				actx = workflow.WithExpectedProposalRevision(actx, req.Revision)
			}
			out, err = a.wf.ApproveProposalWithAgentToken(actx, t, id, agentID)
		case "reject":
			var req struct {
				Reason string `json:"reason"`
			}
			if !decodeWorkflowJSON(w, r, &req) {
				return
			}
			out, err = a.wf.RejectProposalWithAgentToken(r.Context(), t, id, req.Reason, agentID)
		case "withdraw":
			var req struct {
				Reason string `json:"reason"`
			}
			if !decodeWorkflowJSON(w, r, &req) {
				return
			}
			out, err = a.wf.WithdrawProposalWithAgentToken(r.Context(), t, id, req.Reason, agentID)
		case "edit":
			var req workflow.AgentTokenProposalEditRequest
			if !decodeWorkflowJSON(w, r, &req) {
				return
			}
			out, err = a.wf.EditProposalWithAgentToken(r.Context(), t, id, req, agentID)
		}
		if !agentTokenAnswer(w, err, "no such proposal in this account") {
			return
		}
		verb := map[string]string{"approve": "Approved", "reject": "Rejected", "edit": "Edited", "withdraw": "Withdrew"}[action]
		msg := verb + " proposal " + out.ProposalID + " (" + out.Status + ") with agent approval token " + short(t.ID) + ", on Zach's behalf."
		if out.StartedRunID != "" {
			msg += " Started run " + out.StartedRunID + "."
		}
		writeJSON(w, map[string]any{
			"proposalId":   out.ProposalID,
			"status":       out.Status,
			"revision":     out.Revision,
			"startedRunId": out.StartedRunID,
			"workflowId":   out.WorkflowID,
			"message":      msg,
		})
	}
}

// agentTokenView is one row of agent_approval_token_status as the page shows it.
type agentTokenView struct {
	ID, Status, EffectiveStatus, RequestedHost, RequestedAgentID, Reason string
	RequestedScope, RequestedScopeValue, Scope, ScopeValue               string
	RequestedActions, Actions                                            []string
	RequestedLaunchRepos, LaunchRepos                                    []string
	RequestedTTLSeconds, TTLSeconds, UseCount                            int
	CreatedAt, RequestExpiresAt                                          time.Time
	DecidedAt, ExpiresAt, ClaimedAt, RevokedAt, LastUsedAt               *time.Time
	DecidedBy, DecisionNote, TokenPrefix, RevokedBy, RevokeReason        string
	// BotSlug and BotName name the bot whose agent session this is (README, Bots: Agent sessions).
	BotSlug, BotName string
	// Named are the workflows the token names (agent_approval_token_workflows), Choices what the
	// approve form offers: the ones asked for first (checked), then the account's others.
	Named                                      []workflow.AgentTokenWorkflow
	Choices                                    []agentTokenChoice
	AdviceBotName, AdviceVerdict, AdviceReason string
	FromPrimaryBot                             bool
}

func (t agentTokenView) AdviceVerdictLabel() string { return bot.AdviceVerdictLabel(t.AdviceVerdict) }

// Requested reports whether the agent asked for action.
func (t agentTokenView) Requested(action string) bool {
	return slices.Contains(t.RequestedActions, action)
}

// Granted reports whether the token carries action: launch and create show only when granted.
func (t agentTokenView) Granted(action string) bool { return slices.Contains(t.Actions, action) }

// RunActions are the granted actions that decide on runs.
func (t agentTokenView) RunActions() []string {
	var out []string
	for _, a := range t.Actions {
		if slices.Contains(workflow.AgentTokenRunActions, a) {
			out = append(out, a)
		}
	}
	return out
}

// ProposalActions are the granted actions that handle proposals.
func (t agentTokenView) ProposalActions() []string {
	var out []string
	for _, a := range t.Actions {
		if slices.Contains(workflow.AgentTokenProposalActions, a) {
			out = append(out, a)
		}
	}
	return out
}

// GrantedWorkflows are what a live token covers and, with launch, may start (not what was asked).
func (t agentTokenView) GrantedWorkflows() []workflow.AgentTokenWorkflow {
	return grantedWorkflows(t.Named)
}

// AnyRequestedOpen reports whether a workflow the agent asked for would launch into any
// repository the agent names (a matched project), so the form warns when no repository limits it.
func (t agentTokenView) AnyRequestedOpen() bool {
	for _, w := range t.RequestedWorkflows() {
		if w.AnyRepository {
			return true
		}
	}
	return false
}

// OpenGranted names the granted workflows a launch could start in any repository the agent names.
func (t agentTokenView) OpenGranted() []string {
	var out []string
	for _, w := range t.GrantedWorkflows() {
		if w.AnyRepository {
			out = append(out, w.Name)
		}
	}
	return out
}

// AnyGrantedOpen decides whether the live token warns that its launches are unlimited in repository.
func (t agentTokenView) AnyGrantedOpen() bool { return len(t.OpenGranted()) > 0 }

// RequestedWorkflows are the named workflows the agent asked for.
func (t agentTokenView) RequestedWorkflows() []workflow.AgentTokenWorkflow {
	out := []workflow.AgentTokenWorkflow{}
	for _, w := range t.Named {
		if w.Requested {
			out = append(out, w)
		}
	}
	return out
}

// agentTokenChoice is one workflow the approve form offers to select.
type agentTokenChoice struct {
	ID, Name, Project                 string
	Requested, Deleted, AnyRepository bool
}

type agentTokenUseView struct {
	TokenID, RunID, WorkflowID, ProposalID, BotID, BotSlug, Action, AgentID, Refusal string
	At                                                                               time.Time
	Allowed                                                                          bool
}

func agentTokensPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		fail := func(err error) { http.Error(w, err.Error(), http.StatusInternalServerError) }
		rows, err := v.pool.Query(ctx, `SELECT s.id::text, s.status, s.effective_status, s.requested_host, s.requested_agent_id, s.reason,
				s.requested_scope, s.requested_scope_value, coalesce(s.scope, ''), coalesce(s.scope_value, ''),
				s.requested_actions, coalesce(s.actions, '{}'), s.requested_ttl_seconds, coalesce(s.ttl_seconds, 0), s.use_count,
				s.created_at, s.request_expires_at, s.decided_at, s.expires_at, s.claimed_at, s.revoked_at, s.last_used_at,
				s.decided_by, s.decision_note, s.token_prefix, s.revoked_by, s.revoke_reason, s.requested_launch_repos, s.launch_repos,
				s.bot_slug, s.bot_name,
				coalesce(adv.bot_name, ''), coalesce(adv.recommendation, ''), coalesce(adv.note, ''),
				s.effective_status = 'pending' AND EXISTS (SELECT 1
					FROM asking_bot(s.account_id, s.bot_id, s.requested_host, s.requested_agent_id, s.requested_agent_id, s.created_at) k
					JOIN bots b ON b.id = k.bot_id AND b.is_primary AND b.deleted_at IS NULL)
			FROM agent_approval_token_status s
			LEFT JOIN LATERAL (
				SELECT pf.bot_name, pf.recommendation, pf.note
				FROM workflow_prefills pf
				WHERE s.effective_status = 'pending' AND pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'permission' AND pf.token_id = s.id AND pf.revision = 0
				ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1
			) adv ON true
			ORDER BY s.created_at DESC, s.id DESC LIMIT 200`)
		if err != nil {
			fail(err)
			return
		}
		all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentTokenView, error) {
			var t agentTokenView
			err := row.Scan(&t.ID, &t.Status, &t.EffectiveStatus, &t.RequestedHost, &t.RequestedAgentID, &t.Reason,
				&t.RequestedScope, &t.RequestedScopeValue, &t.Scope, &t.ScopeValue,
				&t.RequestedActions, &t.Actions, &t.RequestedTTLSeconds, &t.TTLSeconds, &t.UseCount,
				&t.CreatedAt, &t.RequestExpiresAt, &t.DecidedAt, &t.ExpiresAt, &t.ClaimedAt, &t.RevokedAt, &t.LastUsedAt,
				&t.DecidedBy, &t.DecisionNote, &t.TokenPrefix, &t.RevokedBy, &t.RevokeReason, &t.RequestedLaunchRepos, &t.LaunchRepos,
				&t.BotSlug, &t.BotName, &t.AdviceBotName, &t.AdviceVerdict, &t.AdviceReason, &t.FromPrimaryBot)
			return t, err
		})
		if err != nil {
			fail(err)
			return
		}
		nrows, err := v.pool.Query(ctx, `SELECT token_id::text, `+workflow.AgentTokenWorkflowColumns+`
			FROM agent_approval_token_workflows
			WHERE token_id IN (SELECT id FROM agent_approval_token_status ORDER BY created_at DESC, id DESC LIMIT 200)
			ORDER BY lower(workflow_name), workflow_id`)
		if err != nil {
			fail(err)
			return
		}
		named := map[string][]workflow.AgentTokenWorkflow{}
		if _, err := pgx.CollectRows(nrows, func(row pgx.CollectableRow) (struct{}, error) {
			var tok string
			n, err := workflow.ScanAgentTokenWorkflow(row, &tok)
			named[tok] = append(named[tok], n)
			return struct{}{}, err
		}); err != nil {
			fail(err)
			return
		}
		wfRows, err := v.pool.Query(ctx, `SELECT w.id::text, w.name, coalesce(v.definition -> 'project', '{}'::jsonb),
				coalesce(v.definition ->> 'host', ''), coalesce(v.definition ->> 'runtime', '')
			FROM workflows w LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
			WHERE w.deleted_at IS NULL ORDER BY lower(w.name), w.id`)
		if err != nil {
			fail(err)
			return
		}
		type wfOption struct {
			ID, Name, Project string
			AnyRepository     bool
		}
		workflows, err := pgx.CollectRows(wfRows, func(row pgx.CollectableRow) (wfOption, error) {
			var o wfOption
			var project []byte
			var host, runtime string
			err := row.Scan(&o.ID, &o.Name, &project, &host, &runtime)
			o.Project, o.AnyRepository = workflow.ProjectReach(project, host, runtime)
			return o, err
		})
		if err != nil {
			fail(err)
			return
		}
		var pending, live, past []agentTokenView
		for _, t := range all {
			t.Named = named[t.ID]
			switch t.EffectiveStatus {
			case "pending":
				seen := map[string]bool{}
				for _, n := range t.Named {
					if n.Requested {
						t.Choices = append(t.Choices, agentTokenChoice{ID: n.ID, Name: n.Name, Project: n.Project, Requested: true, Deleted: n.Deleted, AnyRepository: n.AnyRepository})
						seen[n.ID] = true
					}
				}
				for _, o := range workflows {
					if !seen[o.ID] {
						t.Choices = append(t.Choices, agentTokenChoice{ID: o.ID, Name: o.Name, Project: o.Project, AnyRepository: o.AnyRepository})
					}
				}
				pending = append(pending, t)
			case "approved", "active":
				live = append(live, t)
			default:
				past = append(past, t)
			}
		}
		if len(past) > 30 {
			past = past[:30]
		}
		urows, err := v.pool.Query(ctx, `SELECT u.token_id::text, coalesce(u.run_id::text, ''), coalesce(u.workflow_id::text, ''), coalesce(u.proposal_id::text, ''),
				coalesce(u.bot_id::text, ''), coalesce(b.slug, ''), u.action, u.agent_id, u.refusal, u.at, u.allowed
			FROM agent_approval_token_uses u
			LEFT JOIN bots b ON b.id = u.bot_id
			ORDER BY u.at DESC, u.id DESC LIMIT 50`)
		if err != nil {
			fail(err)
			return
		}
		uses, err := pgx.CollectRows(urows, func(row pgx.CollectableRow) (agentTokenUseView, error) {
			var u agentTokenUseView
			err := row.Scan(&u.TokenID, &u.RunID, &u.WorkflowID, &u.ProposalID, &u.BotID, &u.BotSlug, &u.Action, &u.AgentID, &u.Refusal, &u.At, &u.Allowed)
			return u, err
		})
		if err != nil {
			fail(err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := agentTokensTmpl.ExecuteTemplate(w, "agent-tokens", map[string]any{
			"Version": cfg.Version, "Now": cfg.Now(), "Pending": pending, "Live": live, "Past": past, "Uses": uses,
			"Workflows": workflows, "AllActions": workflow.AgentTokenActions,
			"NonProposalActions": []string{workflow.AgentTokenApprove, workflow.AgentTokenDeny, workflow.AgentTokenInput, workflow.AgentTokenLaunch, workflow.AgentTokenCreate, workflow.AgentTokenBotEdit, workflow.AgentTokenBotDelete},
			"ProposalActions":    workflow.AgentTokenProposalActions,
		}); err != nil {
			fail(err)
		}
	}
}
