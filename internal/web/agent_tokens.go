package web

import (
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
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
			"ttlSeconds": t.RequestedTTLSeconds,
			"message": "Asked Zach for agent approval token " + t.ID + ": he approves or denies it at " + approvalURL +
				" (in an MCP Apps chat, show it to him inline with the Intelligence MCP tool show_agent_token, id " + t.ID +
				"; only he can decide it, with his password, in its panel)",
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
		writeJSON(w, map[string]any{"id": t.ID, "token": token, "expiresAt": t.ExpiresAt, "scope": t.Scope,
			"scopeValue": t.ScopeValue, "actions": t.Actions,
			"message": "Claimed agent approval token " + t.ID + " (" + workflow.AgentTokenScopeLabel(t.Scope, t.ScopeValue) + "; " + strings.Join(t.Actions, ", ") + ")"})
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

// agentTokenWhoami: GET /api/agent-token: the token's grant (never the token).
func (a *app) agentTokenWhoami(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": t.ID, "scope": t.Scope, "scopeValue": t.ScopeValue, "actions": t.Actions,
			"expiresAt": t.ExpiresAt, "requestedHost": t.RequestedHost,
			"message": "Agent approval token " + t.ID + ": " + workflow.AgentTokenScopeLabel(t.Scope, t.ScopeValue) + "; " + strings.Join(t.Actions, ", ") + "; expires " + derefTime(t.ExpiresAt).UTC().Format(time.RFC3339)})
	}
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

// agentTokenRunAction: POST /api/agent-token/runs/{id}/{action} {"text"} with the token: approve
// (a sign-off), deny (what a waiting run asked), reply (to an ask) or input (more input). {id} may
// be a prefix of the run's id. 200 {"message", "runId", "status"}.
func (a *app) agentTokenRunAction(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		action := r.PathValue("action")
		switch action {
		case workflow.AgentTokenApprove, workflow.AgentTokenDeny, "reply", workflow.AgentTokenInput:
		default:
			workflowMessage(w, http.StatusNotFound, "unknown action: want approve, deny, reply or input")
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
		err = a.wf.ActWithAgentToken(r.Context(), t, id, action, req.Text, r.Header.Get(workflow.AgentHeader))
		if errors.Is(err, workflow.ErrAgentTokenInvalid) {
			workflowMessage(w, http.StatusUnauthorized, err.Error())
			return
		}
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		status := ""
		_ = a.cfg.DB.QueryRow(r.Context(), "SELECT status FROM workflow_runs WHERE id = $1 AND account_id = $2", id, t.Account).Scan(&status)
		done := map[string]string{"approve": "Approved the sign-off of", "deny": "Denied what was asked by", "reply": "Replied to", "input": "Sent input to"}[action]
		writeJSON(w, map[string]string{"message": done + " run " + id + " (" + status + ") with agent approval token " + short(t.ID) + ", on Zach's behalf.", "runId": id, "status": status})
	}
}

// agentTokenView is one row of agent_approval_token_status as the page shows it.
type agentTokenView struct {
	ID, Status, EffectiveStatus, RequestedHost, RequestedAgentID, Reason string
	RequestedScope, RequestedScopeValue, Scope, ScopeValue               string
	RequestedActions, Actions                                            []string
	RequestedTTLSeconds, TTLSeconds, UseCount                            int
	CreatedAt, RequestExpiresAt                                          time.Time
	DecidedAt, ExpiresAt, ClaimedAt, RevokedAt, LastUsedAt               *time.Time
	DecidedBy, DecisionNote, TokenPrefix, RevokedBy, RevokeReason        string
}

type agentTokenUseView struct {
	TokenID, RunID, Action, AgentID, Refusal string
	At                                       time.Time
	Allowed                                  bool
}

func agentTokensPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		rows, err := v.pool.Query(ctx, `SELECT id::text, status, effective_status, requested_host, requested_agent_id, reason,
				requested_scope, requested_scope_value, coalesce(scope, ''), coalesce(scope_value, ''),
				requested_actions, coalesce(actions, '{}'), requested_ttl_seconds, coalesce(ttl_seconds, 0), use_count,
				created_at, request_expires_at, decided_at, expires_at, claimed_at, revoked_at, last_used_at,
				decided_by, decision_note, token_prefix, revoked_by, revoke_reason
			FROM agent_approval_token_status ORDER BY created_at DESC, id DESC LIMIT 200`)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentTokenView, error) {
			var t agentTokenView
			err := row.Scan(&t.ID, &t.Status, &t.EffectiveStatus, &t.RequestedHost, &t.RequestedAgentID, &t.Reason,
				&t.RequestedScope, &t.RequestedScopeValue, &t.Scope, &t.ScopeValue,
				&t.RequestedActions, &t.Actions, &t.RequestedTTLSeconds, &t.TTLSeconds, &t.UseCount,
				&t.CreatedAt, &t.RequestExpiresAt, &t.DecidedAt, &t.ExpiresAt, &t.ClaimedAt, &t.RevokedAt, &t.LastUsedAt,
				&t.DecidedBy, &t.DecisionNote, &t.TokenPrefix, &t.RevokedBy, &t.RevokeReason)
			return t, err
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var pending, live, past []agentTokenView
		for _, t := range all {
			switch t.EffectiveStatus {
			case "pending":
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
		urows, err := v.pool.Query(ctx, `SELECT token_id::text, coalesce(run_id::text, ''), action, agent_id, refusal, at, allowed
			FROM agent_approval_token_uses ORDER BY at DESC, id DESC LIMIT 50`)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		uses, err := pgx.CollectRows(urows, func(row pgx.CollectableRow) (agentTokenUseView, error) {
			var u agentTokenUseView
			err := row.Scan(&u.TokenID, &u.RunID, &u.Action, &u.AgentID, &u.Refusal, &u.At, &u.Allowed)
			return u, err
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		wfRows, err := v.pool.Query(ctx, `SELECT id::text, name FROM workflows WHERE deleted_at IS NULL ORDER BY lower(name)`)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		type wfOption struct{ ID, Name string }
		workflows, err := pgx.CollectRows(wfRows, func(row pgx.CollectableRow) (wfOption, error) {
			var o wfOption
			err := row.Scan(&o.ID, &o.Name)
			return o, err
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := agentTokensTmpl.ExecuteTemplate(w, "agent-tokens", map[string]any{
			"Version": cfg.Version, "Now": cfg.Now(), "Pending": pending, "Live": live, "Past": past, "Uses": uses,
			"Workflows": workflows, "AllActions": workflow.AgentTokenActions,
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
}
