package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Agent approval tokens (README, Agent approval tokens). An agent on an enrolled host asks with
// the host's key (POST /api/agent-tokens); Zach approves or denies on /agent-tokens, which reads
// agent_approval_token_status through the account's read-only role and writes through the routes
// below; the agent claims the token once (POST /api/agent-tokens/{id}/claim) and acts on runs with
// it (POST /api/agent-token/runs/{id}/{action}). No page or answer but the claim shows a token.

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
	mux.HandleFunc("POST /api/agent-token/proposals", a.agentTokenCaller(a.agentTokenPropose))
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
			a.recordRefusal(r, audit.AccountID(acct.ID), "agent_token.request", "agent_token", "", refusalReason(err))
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
			a.recordRefusal(r, audit.AccountID(acct.ID), "agent_token.claim", "agent_token", r.PathValue("id"), refusalReason(err))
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
			a.recordRefusal(r, nil, "agent_token.use", "route", r.Method+" "+r.URL.Path, "invalid_token")
			workflowMessage(w, http.StatusUnauthorized, err.Error())
			return
		}
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		signedInAs(r, t.Account)
		actAs(r, t.Account, audit.Actor{Kind: audit.ActorAgentToken, ID: t.ID, AgentID: caller.Clean(r.Header.Get(workflow.AgentHeader)), ClientAddr: audit.ClientAddr(r)})
		*r = *r.WithContext(caller.WithUserAgent(r.Context(), r.UserAgent()))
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
		parts = append(parts, "create new workflows (starting them needs a separate grant, no automatic triggers)")
		if t.Scope == workflow.AgentTokenScopeAll {
			parts = append(parts, "create non-primary bots")
		}
	}
	if t.HasAction(workflow.AgentTokenBotEdit) {
		parts = append(parts, "edit any bot (settings, model/model group, runtime, primary, files, routines)")
	}
	if t.HasAction(workflow.AgentTokenBotDelete) {
		parts = append(parts, "delete (archive) bots")
	}
	if t.HasAction(workflow.AgentTokenBotUnarchive) {
		parts = append(parts, "bring back (unarchive) bots")
	}
	for _, act := range t.Actions {
		if workflow.IsSettingsAction(act) {
			parts = append(parts, act+" on "+scope)
		}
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

// maxLaunchDependencies bounds the runs one launch with an agent token may wait for.
const maxLaunchDependencies = 50

// resolveLaunchDependencies has req name the runs it waits for by their full ids, each given as an id
// or a prefix of one. It answers what it refuses, and says whether there was nothing to refuse: a
// run of another account reads as one that does not exist, and so does, to a bot in a container, any
// that it does not know of (workflow.KnownRuns), which makes no prefix ambiguous either.
func (a *app) resolveLaunchDependencies(w http.ResponseWriter, r *http.Request, t workflow.AgentToken, req *workflow.AgentTokenLaunchRequest) bool {
	if len(req.DependsOn) > maxLaunchDependencies {
		workflowMessage(w, http.StatusBadRequest, fmt.Sprintf("a run waits for at most %d runs", maxLaunchDependencies))
		return false
	}
	if len(req.DependsOn) == 0 {
		return true
	}
	only, err := a.wf.OnlyKnownRuns(r.Context())
	if err != nil {
		workflowResult(w, "", err)
		return false
	}
	for i, ref := range req.DependsOn {
		ref = strings.ToLower(strings.TrimSpace(ref))
		if !runPrefixRe.MatchString(ref) {
			workflowMessage(w, http.StatusNotFound, "no such run to wait for: want a workflow run id or a prefix of one")
			return false
		}
		id, err := a.resolveLaunchRun(r.Context(), t, only, ref)
		switch {
		case errors.Is(err, errNoRunMatch):
			workflowMessage(w, http.StatusNotFound, err.Error())
			return false
		case errors.Is(err, errAmbiguousRunRef):
			workflowMessage(w, http.StatusBadRequest, err.Error())
			return false
		case err != nil:
			workflowResult(w, "", err)
			return false
		}
		req.DependsOn[i] = id
	}
	return true
}

// resolveLaunchRun is the run of t's account that ref names: with only, of those t's bot knows of.
func (a *app) resolveLaunchRun(ctx context.Context, t workflow.AgentToken, only bool, ref string) (string, error) {
	if !only {
		return a.resolveRunRef(ctx, t.Account, ref)
	}
	ids, err := a.wf.KnownRuns(ctx, t, ref)
	if err != nil {
		return "", err
	}
	return oneRunOf(ids, ref)
}

// launchWait is a run that a launched one waits for, as a launch answers it.
type launchWait struct {
	RunID     string `json:"runId"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	Condition string `json:"condition"`
	State     string `json:"state"`
}

// launchWaitText says what a launched run with status waits for; "" for one with no dependencies.
// told is whether a bot launched it, which hears of it when it is blocked.
func launchWaitText(status string, waits []launchWait, told bool) string {
	if len(waits) == 0 {
		return ""
	}
	var b strings.Builder
	switch status {
	case workflow.WaitingDependency:
		b.WriteString("\nIt waits for (waiting_dependency):")
	case workflow.DependencyBlocked:
		b.WriteString("\nIt is blocked (dependency_blocked) and does not start by itself. It waits for:")
	default:
		b.WriteString("\nThere is nothing left to wait for, so it is " + strings.ReplaceAll(status, "_", " ") + ". It was to start after:")
	}
	for _, d := range waits {
		ends := "to succeed"
		if d.Condition == workflow.DependencyOnAnyFinish {
			ends = "to finish, however it ends"
		}
		title := strings.Join(strings.Fields(d.Title), " ")
		fmt.Fprintf(&b, "\n- run %s (%q, %s) %s (%s)", d.RunID, title, d.Status, ends, d.Condition)
	}
	if i := slices.IndexFunc(waits, func(d launchWait) bool { return d.Status == workflow.DependencyBlocked }); i >= 0 && status == workflow.WaitingDependency {
		b.WriteString("\nRun " + waits[i].RunID + " is itself blocked, so this one waits until someone starts or cancels that one.")
	} else if status == workflow.WaitingDependency {
		b.WriteString("\nIt takes no room on a host until then, and starts by itself: do not wait for that in your turn, or wake up to start it.")
		if told {
			b.WriteString(" If it is blocked, since a run it needs did not succeed, you are told in this thread.")
		}
	}
	return b.String()
}

// launchWaits is run's status now and the runs it depends on.
func (a *app) launchWaits(ctx context.Context, account int64, run string) (string, []launchWait, error) {
	var status string
	if err := a.cfg.DB.QueryRow(ctx, "SELECT status FROM workflow_runs WHERE id = $1 AND account_id = $2", run, account).Scan(&status); err != nil {
		return "", nil, err
	}
	upstream, _, err := readRunDependencies(ctx, a.cfg.DB, run)
	var waits []launchWait
	for _, d := range upstream {
		waits = append(waits, launchWait{RunID: d.ID, Title: d.Title, Status: d.Status, Condition: d.Condition, State: d.State})
	}
	return status, waits, err
}

// agentTokenLaunch: POST /api/agent-token/workflows/{id}/runs {"input", "repo"?, "dependsOn"?,
// "dependencyCondition"?} with the token and an Idempotency-Key header: 201 {"runId", "workflowId",
// "replayed": false, "status", "dependsOn"?, "message"}, or 200 with the first run for a retry with the
// same key. dependsOn names runs of the account, by id or prefix, that it starts after.
func (a *app) agentTokenLaunch(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.AgentTokenLaunchRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		if !a.resolveLaunchDependencies(w, r, t, &req) {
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
		answer := map[string]any{"runId": out.RunID, "workflowId": out.WorkflowID, "replayed": out.Replayed,
			"runURL": requestOrigin(a.cfg, r) + "/workflow-runs/" + out.RunID}
		status, waits, err := a.launchWaits(r.Context(), t.Account, out.RunID)
		if err != nil { // the run is there all the same: say so, not that the launch failed
			log.Printf("launched run %s: read what it waits for: %v", out.RunID, err)
		} else {
			answer["status"] = status
			if len(waits) > 0 {
				answer["dependsOn"] = waits
			}
			msg += launchWaitText(status, waits, t.BotID != "")
		}
		if out.Note != "" {
			msg += "\n" + out.Note
		}
		answer["message"] = msg
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(answer)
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

// storedAsSecretNotice follows the answer to an agent whose words were stored as the secret name. The CLI
// prints the message as it is, so older ones say it too.
func storedAsSecretNotice(name string) string {
	return "\nWARNING: your text looked like it holds a secret, so all of it was stored encrypted as a secret (\"" + name +
		"\") and not sent as text: the run was not told your words, only how to fetch that secret. " +
		"If it held no secret, tell the run again with the input action, without the word that looks random."
}

// sentInput is answer, which says that more input was sent, with whether it was stored as a secret instead.
func sentInput(storedAsSecret bool, answer map[string]any) map[string]any {
	if storedAsSecret {
		answer["storedAsSecret"] = true
		msg, _ := answer["message"].(string)
		answer["message"] = strings.TrimSpace(msg + storedAsSecretNotice(workflow.InputCredentialSecretName))
	}
	return answer
}

// agentTokenRunAction: POST /api/agent-token/runs/{id}/{action} {"text", "hold"?} with the token: approve
// (a sign-off, with a hold on another run if it should land after that one), deny (what a waiting run asked), reply (to an ask), input (more input), escalate
// or cancel (for runs it owns/started, with launch), or hand (text: a bot's slug, which then answers what the run asks; for a run it started, with launch). {id} may be a prefix of the run's id.
// 200 {"message", "runId", "status", "storedAsSecret"}: storedAsSecret, and message with it, say that
// the text looked like a secret, so the run got that secret to fetch and none of the text.
func (a *app) agentTokenRunAction(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			workflow.CancelFields
			Text string `json:"text"`
			Hold string `json:"hold"` // approve: "land after run <id> lands" or "land after run <id>'s watch ends"
			// Check goes with a bot's escalate, and was looked at before (gateEscalation).
			Check string `json:"check"`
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
		case workflow.AgentTokenApprove, workflow.AgentTokenDeny, "reply", workflow.AgentTokenInput, workflow.AgentTokenEscalate, workflow.AgentTokenCancel, workflow.AgentTokenHand, workflow.AgentTokenRaiseCap:
		default:
			workflowMessage(w, http.StatusNotFound, "unknown action: want approve, deny, reply, input, escalate, cancel, hand or raise-cap")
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
		ctx := workflow.WithSignoffHold(r.Context(), req.Hold)
		if action == workflow.AgentTokenCancel {
			ctx = workflow.WithCancelFields(ctx, req.CancelFields)
		} else if req.CancelFields != (workflow.CancelFields{}) {
			workflowMessage(w, http.StatusBadRequest, "cancel fields go with cancel")
			return
		}
		storedAsSecret, err := a.wf.ActWithAgentToken(ctx, t, id, action, req.Text, r.Header.Get(workflow.AgentHeader))
		if errors.Is(err, workflow.ErrAgentTokenInvalid) {
			a.recordRefusal(r, nil, "agent_token.use", "route", r.Method+" "+r.URL.Path, "invalid_token")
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
		done := map[string]string{"approve": "Approved the sign-off of", "deny": "Denied what was asked by", "reply": "Replied to", "input": "Sent input to", "escalate": "Escalated", "cancel": "Canceled", "hand": "Gave a bot", "raise-cap": "Raised the token cap of"}[action]
		msg := done + " run " + id + " (" + status + ") with agent approval token " + short(t.ID) + ", on Zach's behalf."
		if storedAsSecret {
			name := workflow.DefaultCredentialSecretName
			if action == workflow.AgentTokenInput {
				name = workflow.InputCredentialSecretName
			}
			msg += storedAsSecretNotice(name)
		}
		writeJSON(w, map[string]any{"message": msg, "runId": id, "status": status, "storedAsSecret": storedAsSecret})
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

// agentTokenPropose: POST /api/agent-token/proposals, a proposal about a bot's routine, a model group or a
// provider's plan as POST /api/workflow-proposals takes it: 201, applied at once, when the token allows exactly
// that change; else 403, and nothing is filed.
func (a *app) agentTokenPropose(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.ProposalRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		out, err := a.wf.ProposeWithAgentToken(r.Context(), t, req, r.Header.Get(workflow.AgentHeader))
		if !agentTokenAnswer(w, err, "no such bot, routine or model group in this account") {
			return
		}
		p := out.Proposals[0]
		botJSON(w, http.StatusCreated, map[string]any{"id": p.ID, "status": p.Status, "autoApproved": true, "grant": out.Grant,
			"approvalURL": a.proposalURL(r, p.ID), "message": "Applied with agent approval token " + t.ID + ". The owner sees it in Proposals and can undo it."})
	}
}

// agentTokenProposalAction: POST /api/agent-token/proposals/{id}/{action} where action is
// approve, reject, edit or withdraw. {id} may be a full UUID or a unique prefix.
func (a *app) agentTokenProposalAction(t workflow.AgentToken) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		action := strings.ToLower(strings.TrimSpace(r.PathValue("action")))
		switch action {
		case "approve", "reject", "edit", "withdraw", "pass": // pass is a bot turn's: PassProposal refuses and records any other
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
		case "reject", "pass":
			var req struct {
				Reason   string `json:"reason"`
				Revision int    `json:"revision,omitempty"`
			}
			if !decodeWorkflowJSON(w, r, &req) {
				return
			}
			if action == "pass" {
				if agentTokenAnswer(w, a.wf.PassProposal(r.Context(), t, id, req.Revision, req.Reason, agentID), "no such proposal in this account") {
					writeJSON(w, map[string]any{"proposalId": id, "revision": req.Revision, "message": "Passed to the owner."})
				}
				return
			}
			if req.Revision < 0 {
				workflowMessage(w, http.StatusBadRequest, "revision must be positive")
				return
			}
			out, err = a.wf.RejectProposalWithAgentToken(workflow.WithExpectedProposalRevision(r.Context(), req.Revision), t, id, req.Reason, agentID)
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
