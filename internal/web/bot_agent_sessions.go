package web

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Bot agent sessions (README, Bots: Agent sessions; workflow/bot_agent_sessions.go). A bot's
// running turn asks the owner for an agent session, reads where it stands and gives it up
// (/api/bot-turns/{id}/agent-session), and, once the owner approves it on /agent-tokens, acts on
// runs with it: approve, deny, reply, input and escalate (/api/bot-turns/{id}/runs/{run}/{action}) and
// launch (/api/bot-turns/{id}/workflows/{workflow}/runs). What the turn proposes and the session covers applies at
// once (/api/bot-turns/{id}/proposals; workflow/proposal_preapproval.go). The server finds the bot from the turn
// and its session from the bot: the caller names neither, and no token is ever sent. The run
// routes are the agent token routes' own handlers, with the bot as the agent (bot:<slug>) and
// each use recorded with the turn.

func (a *app) botAgentSessionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/bot-turns/{id}/agent-session", a.hostRead(a.botTurnBound(a.botSessionGet)))
	mux.HandleFunc("POST /api/bot-turns/{id}/agent-session", a.hostWrite(a.botTurnBound(a.botSessionPost)))
	mux.HandleFunc("POST /api/bot-turns/{id}/runs/{run}/{action}", a.hostWrite(a.botTurnBound(a.botSessionRunAction)))
	mux.HandleFunc("POST /api/bot-turns/{id}/proposals", a.hostWrite(a.botTurnBound(a.botTurnPropose)))
	mux.HandleFunc("POST /api/bot-turns/{id}/proposals/{proposal}/{action}", a.hostWrite(a.botTurnBound(a.botSessionProposalAction)))
	mux.HandleFunc("POST /api/bot-turns/{id}/workflows/{workflow}/runs", a.hostWrite(a.botTurnBound(a.botSessionLaunch)))
}

// botSessionRequest is POST /api/bot-turns/{id}/agent-session: op request (with the agent token
// request's fields), status or revoke.
type botSessionRequest struct {
	Op    string `json:"op"`
	Check string `json:"check"` // the check that this turn made of what it asks for (bot.GateAsk)
	workflow.AgentTokenRequest
}

// sessionTurn is the turn host runs ({id}) and its bot, or false once it has answered. A reflection has
// no use of its bot's session.
func (a *app) sessionTurn(w http.ResponseWriter, r *http.Request, account int64, host string) (bot.Turn, bot.Bot, bool) {
	turn, err := a.bots.OutwardTurn(r.Context(), account, host, r.PathValue("id"))
	if err != nil {
		botAnswer(w, err)
		return bot.Turn{}, bot.Bot{}, false
	}
	b, err := a.bots.Get(r.Context(), account, turn.BotID)
	if err != nil {
		botAnswer(w, err)
		return bot.Turn{}, bot.Bot{}, false
	}
	return turn, b, true
}

// botSessionGet: GET /api/bot-turns/{id}/agent-session: where the bot's session stands.
func (a *app) botSessionGet(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, b, ok := a.sessionTurn(w, r, acct.ID, host); ok {
			a.botSessionStatus(w, r, acct.ID, b)
		}
	}
}

// botSessionPost: POST /api/bot-turns/{id}/agent-session {"op": "request", "scope", "scopeValue"?,
// "workflows"?, "actions", "launchRepos"?, "ttl"?, "reason"?}: 201 {"id", "status": "pending",
// "approvalURL", "message"}; {"op": "status"}: as GET; {"op": "revoke"}: 200, the session (or the
// waiting request) given up.
func (a *app) botSessionPost(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var req botSessionRequest
		if !decodeBot(w, r, &req) {
			return
		}
		turn, b, ok := a.sessionTurn(w, r, acct.ID, host)
		if !ok {
			return
		}
		switch req.Op {
		case "status":
			a.botSessionStatus(w, r, acct.ID, b)
		case "request":
			if _, err := a.bots.GateAsk(r.Context(), acct.ID, host, turn.ID, bot.AskGate{Check: req.Check, Session: &req.AgentTokenRequest}); err != nil {
				botAnswer(w, err)
				return
			}
			t, err := a.wf.RequestBotAgentSession(workflow.WithBotTurn(a.liveChecked(r.Context(), b.ID), turn.ID), acct.ID, host, b.ID, req.AgentTokenRequest)
			if err != nil {
				workflowResult(w, "", err)
				return
			}
			approvalURL := requestOrigin(a.cfg, r) + "/agent-tokens#token-" + t.ID
			botJSON(w, http.StatusCreated, map[string]any{
				"id": t.ID, "status": "pending", "approvalURL": approvalURL, "requestExpiresAt": t.RequestExpiresAt,
				"scope": t.RequestedScope, "scopeValue": t.RequestedScopeValue, "workflows": t.RequestedWorkflowIDs,
				"actions": t.RequestedActions, "launchRepos": t.RequestedLaunchRepos, "ttlSeconds": t.RequestedTTLSeconds,
				"message": "Asked the owner for an agent session " + t.ID + " for bot " + b.Slug + ". Send them this link to approve or deny it: " +
					approvalURL + " (in an MCP Apps chat, the Intelligence MCP tool show_agent_token, id " + t.ID + ", shows it inline). " +
					"Once approved, this bot's turns use it at once; there is nothing to claim. You are told of the decision in this thread, so end your turn: they need not write back.",
			})
		case "revoke":
			if err := a.wf.EndBotAgentSession(workflow.WithBotTurn(r.Context(), turn.ID), acct.ID, b.ID, "turn:"+turn.ID); err != nil {
				workflowResult(w, "", err)
				return
			}
			botJSON(w, http.StatusOK, map[string]any{"revoked": true, "message": "Gave up bot " + b.Slug + "'s agent session."})
		default:
			workflowMessage(w, http.StatusBadRequest, "op is request, status or revoke")
		}
	}
}

// botSessionStatus answers where bot b's session stands: {"status": "none"} when it never asked;
// else its live session when it has one (status active), or its newest request or session
// (pending, revoked, expired, denied, request_expired): its id, what it allows (scope, actions,
// workflows, launch repositories), when it expires and the approval URL; and a request still
// waiting beside a live session (pendingRequest).
func (a *app) botSessionStatus(w http.ResponseWriter, r *http.Request, account int64, b bot.Bot) {
	ctx := r.Context()
	latest, latestStatus, err := a.wf.LatestBotAgentSession(ctx, account, b.ID)
	if errors.Is(err, workflow.ErrNotFound) {
		botJSON(w, http.StatusOK, map[string]any{"status": "none", "message": "Bot " + b.Slug +
			" has no agent session. Ask the owner for one: intelligence bot session request --actions approve,deny,input[,launch] ..."})
		return
	}
	if err != nil {
		workflowResult(w, "", err)
		return
	}
	t, status := latest, latestStatus
	live, err := a.wf.BotAgentSession(ctx, account, b.ID)
	switch {
	case err == nil:
		t, status = live, "active"
	case !errors.Is(err, workflow.ErrNoBotAgentSession):
		workflowResult(w, "", err)
		return
	}
	approvalURL := func(id string) string { return requestOrigin(a.cfg, r) + "/agent-tokens#token-" + id }
	out := map[string]any{"id": t.ID, "status": status, "approvalURL": approvalURL(t.ID),
		"requestedScope": t.RequestedScope, "requestedScopeValue": t.RequestedScopeValue, "requestedActions": t.RequestedActions}
	msg := "Bot " + b.Slug + "'s agent session " + t.ID + " is " + status
	if t.Status == "approved" {
		wfs, err := a.wf.AgentTokenWorkflows(ctx, account, t.ID)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		out["scope"], out["scopeValue"], out["actions"] = t.Scope, t.ScopeValue, t.Actions
		out["workflows"], out["launchRepos"], out["expiresAt"] = grantedWorkflows(wfs), t.LaunchRepos, t.ExpiresAt
		if status == "active" {
			msg += ": " + agentTokenGrantSummary(t, wfs) + "; expires " + derefTime(t.ExpiresAt).UTC().Format(time.RFC3339)
		}
	}
	if status == "pending" {
		msg += ": waiting for the owner at " + approvalURL(t.ID)
	}
	if latest.ID != t.ID && latestStatus == "pending" {
		out["pendingRequest"] = map[string]any{"id": latest.ID, "approvalURL": approvalURL(latest.ID)}
		msg += "; a new request " + latest.ID + " waits for the owner at " + approvalURL(latest.ID)
	}
	out["message"] = msg
	botJSON(w, http.StatusOK, out)
}

// actAsBot serves h (an agent token route's handler) for the turn host runs, with its bot's live
// session, as the bot (bot:<slug>), each use recorded with the turn. What the caller calls itself is kept beside
// that, for the check of who approves a proposal. pathID is the path value h
// reads as {id} (the run or the workflow). No session: 401.
func (a *app) actAsBot(acct accounts.Account, host, pathID string, h func(workflow.AgentToken) http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		turn, b, ok := a.sessionTurn(w, r, acct.ID, host)
		if !ok {
			return
		}
		t, err := a.wf.BotAgentSession(r.Context(), acct.ID, b.ID)
		if errors.Is(err, workflow.ErrNoBotAgentSession) {
			workflowMessage(w, http.StatusUnauthorized, err.Error())
			return
		}
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		r = r.WithContext(workflow.WithTurnCallerAgent(workflow.WithBotTurn(r.Context(), turn.ID), r.Header.Get(workflow.AgentHeader)))
		r.SetPathValue("id", r.PathValue(pathID))
		r.Header.Set(workflow.AgentHeader, workflow.BotSessionAgentID(b.Slug))
		h(t)(w, r)
	}
}

// botSessionRunAction: POST /api/bot-turns/{id}/runs/{run}/{action} {"text", "hold"?}: approve, deny,
// reply, input, escalate or cancel on run {run} (an id or a prefix of one) with the bot's session,
// as /api/agent-token/runs/{id}/{action} does with a token.
func (a *app) botSessionRunAction(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch strings.ToLower(r.PathValue("action")) {
		case workflow.AgentTokenApprove, workflow.AgentTokenDeny, "reply", workflow.AgentTokenInput, workflow.AgentTokenEscalate, workflow.AgentTokenCancel, workflow.AgentTokenRaiseCap:
		default:
			workflowMessage(w, http.StatusNotFound, "unknown action: want approve, deny, reply, input, escalate, cancel or raise-cap")
			return
		}
		if strings.EqualFold(r.PathValue("action"), workflow.AgentTokenEscalate) {
			if r = a.gateEscalation(w, r, acct.ID, host); r == nil {
				return
			}
		}
		a.actAsBot(acct, host, "run", a.agentTokenRunAction)(w, r)
	}
}

// botSessionProposalAction: POST /api/bot-turns/{id}/proposals/{proposal}/{action}: approve,
// reject, pass, edit or withdraw proposal {proposal} (an id or a prefix of one) with the bot's session,
// as /api/agent-token/proposals/{id}/{action} does with a token.
func (a *app) botSessionProposalAction(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch strings.ToLower(r.PathValue("action")) {
		case "approve", "reject", "pass", "edit", "withdraw":
		default:
			workflowMessage(w, http.StatusNotFound, "unknown proposal action: want approve, reject, pass, edit or withdraw")
			return
		}
		a.actAsBot(acct, host, "proposal", a.agentTokenProposalAction)(w, r)
	}
}

// botTurnPropose: POST /api/bot-turns/{id}/proposals (workflow.ProposalRequest): as POST /api/workflow-proposals,
// for the turn's bot. What its live session covers is applied at once; anything else waits for the owner.
func (a *app) botTurnPropose(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.ProposalRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		turn, b, ok := a.sessionTurn(w, r, acct.ID, host)
		if !ok {
			return
		}
		ctx, with, err := a.turnPreapproval(r, acct.ID, turn, b, &req)
		if err != nil {
			workflowError(w, err)
			return
		}
		a.answerProposed(w, r.WithContext(ctx), acct.ID, host, req, with)
	}
}

// botSessionLaunch: POST /api/bot-turns/{id}/workflows/{workflow}/runs {"input", "repo"?,
// "dependsOn"?, "dependencyCondition"?} with an Idempotency-Key header: starts a run with the bot's
// session, as /api/agent-token/workflows/{id}/runs does with a token.
func (a *app) botSessionLaunch(acct accounts.Account, host string) http.HandlerFunc {
	return a.actAsBot(acct, host, "workflow", a.agentTokenLaunch)
}
