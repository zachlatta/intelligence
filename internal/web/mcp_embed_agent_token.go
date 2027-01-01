package web

import (
	_ "embed"
	"errors"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The presigned agent token panel, /embed/agent-tokens/{id}: what the MCP App review card frames so
// the owner reads an agent's request for an approval token (who asked, why, the exact targets,
// actions and lifetime) and decides it inside the chat.
//
// Its presigned link is signed as a proposal's or a schedule's is (scope "agent_token": one
// account, one request, 24 hours, dies with a password change), and like theirs it decides inline
// without asking for the account password again: the owner approves, narrows or denies it in the
// chat as any other mutation. A decision is a native form post (same origin, or the opaque origin
// of a nested sandbox; never a fetch, a JSON body, a bearer credential or a named cross-site
// origin), names the version of the request the panel showed, may only keep or narrow what was
// asked, and is refused for a request holding a permission this panel does not know. Every
// decision tried is recorded in audit (request.password_try).

const embedScopeAgentToken = "agent_token"

//go:embed mcpapp/embed_agent_token.html
var embedAgentTokenHTML string

var embedAgentTokenTmpl = template.Must(template.Must(embedProposalTmpl.Clone()).New("embed_agent_token.html").Parse(embedAgentTokenHTML))

func (a *app) embedAgentTokenURL(r *http.Request, accountID int64, tokenID string) string {
	origin := embedOrigin(a.cfg)
	if origin == "" || accountID <= 0 || !proposalIDRe.MatchString(tokenID) {
		return ""
	}
	tok := a.panelToken(r, embedScopeAgentToken, accountID, tokenID)
	return origin + "/embed/agent-tokens/" + tokenID + "?token=" + url.QueryEscape(tok)
}

// agentTokenActionText says what each action lets the agent do, as the panel and card show it.
var agentTokenActionText = map[string]string{
	workflow.AgentTokenApprove:                       "Approve a waiting run’s sign-off step",
	workflow.AgentTokenDeny:                          "Deny what a waiting run asked (an ask or a sign-off)",
	workflow.AgentTokenInput:                         "Reply to a run’s ask, or send a live run more input",
	workflow.AgentTokenLaunch:                        "Launch a run of a selected workflow (Factory Task included) with its input, in its project, and cancel live runs this token started (or its bot owns) with a reason",
	workflow.AgentTokenCreate:                        "Create a new workflow or non-primary bot (never starts a run, turns on a trigger or changes a default)",
	workflow.AgentTokenProposalApprove:               "Riskier: approve pending run proposals in scope on your behalf (never its own or edited proposals, nor one with no filer on record; the agents on a host share its V1 host key, so the filer is the agent’s own word)",
	workflow.AgentTokenProposalReject:                "Reject pending proposals in scope with a recorded reason",
	workflow.AgentTokenProposalEdit:                  "Edit a pending proposal’s summary, input, repo, or proposed state as a new revision (resets any prior approval)",
	workflow.AgentTokenProposalWithdraw:              "Withdraw any pending proposal in scope (not only its own) with a recorded reason",
	workflow.AgentTokenProposalApprovePrivileged:     "High risk: also approve proposals that create or change workflows, bots, schedules, secrets, or tokens",
	workflow.AgentTokenProposalAutoApprove:           "High risk: its own run proposals in scope start at once, without asking you (never one with secret slots or a host of its choosing)",
	workflow.AgentTokenProposalAutoApprovePrivileged: "High risk: its own workflow changes in scope are made at once, without asking you; you can undo each (never its triggers, project, secrets, data access or sign-offs)",
	workflow.AgentTokenBotEdit:                       "Edit any bot’s model/model group, runtime, primary flag, role, status, notify policy, files and routines (requires scope all)",
	workflow.AgentTokenBotDelete:                     "Archive/delete any bot (requires scope all)",
	workflow.AgentTokenBotUnarchive:                  "Bring back (unarchive) any archived bot, with its routines (requires scope all)",
	workflow.AgentTokenRoutineEdit:                   "Add, change, pause, resume and delete routines of the bot in scope at once, and nothing else of it. A routine’s gate command runs on its computer",
	workflow.AgentTokenModelGroupEdit:                "Change or delete the model group in scope at once (with scope all: any, and make new ones)",
	workflow.AgentTokenPlanEdit:                      "Turn agents of the provider in scope on or off at once, for the whole server",
}

var settingsScopeLabels = map[string]string{workflow.AgentTokenScopeBot: "The routines of one bot", workflow.AgentTokenScopeModelGroup: "One model group",
	workflow.AgentTokenScopeProvider: "The plan of one provider"}

// settingsTargetSQL is the name of the bot, model group or provider that a scope ($1) and its value ($2) name.
const settingsTargetSQL = `SELECT coalesce(CASE $1::text WHEN 'bot' THEN (SELECT name FROM bots WHERE id::text = $2)
	WHEN 'model_group' THEN (SELECT name FROM model_groups WHERE id::text = $2) WHEN 'provider' THEN $2 END, '')`

// embedAgentTokenAction is one action; Default says whether the panel checks it as it opens:
// every action asked for that the panel knows, launch and create included, so approving as it
// opens grants what was asked, and the owner unchecks any to leave it out.
type embedAgentTokenAction struct {
	Name, Text string
	Default    bool
}

// embedAgentTokenGrant is a scope, its target and actions, asked for or granted, with the
// workflows it names (with each one's project reach) and the repositories launches are kept to.
type embedAgentTokenGrant struct {
	Scope, ScopeLabel string
	TargetName        string // the workflow's name, or the run's title
	TargetID          string // the workflow's or run's id, or the repository
	Actions           []embedAgentTokenAction
	Lifetime          string
	Workflows         []workflow.AgentTokenWorkflow
	Launch, Create    bool
	LaunchRepos       []string
	RunActions        []string // approve, deny or input, for the launch repositories' note
	OpenLaunch        []string // workflows a launch could take to any repository the agent names
}

type embedChoice struct{ Value, Label string }

type embedAgentTokenPageData struct {
	panelControls
	CanRevoke                       bool
	Compact                         bool
	State, Theme, Username, TokenID string
	Token, Version, Decided, Error  string

	AgentID, Host, Reason       string
	CreatedAt, RequestExpiresAt string
	Status, StatusText          string
	StatusTone                  string // ok, bad, warn or muted
	Pending                     bool
	Asked                       embedAgentTokenGrant
	Granted                     *embedAgentTokenGrant
	DecidedBy, DecidedVia, Note string
	DecidedAt, ExpiresAt        string
	ClaimedAt, RevokedAt        string
	RevokeReason                string
	Unfamiliar                  []string

	// Narrowing: kinds of scope narrower than what was asked, shorter lifetimes, and choices for
	// the value of a narrower scope.
	ScopeChoices []embedChoice
	TTLChoices   []embedChoice
	Workflows    []embedChoice
	Runs         []embedChoice
}

func embedTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// embedAgentTokenTTLs are the shorter lifetimes the panel offers, in order.
var embedAgentTokenTTLs = []struct {
	value string
	secs  int
}{{"15m", 15 * 60}, {"1h", 3600}, {"8h", 8 * 3600}, {"24h", 24 * 3600}, {"7d", 7 * 24 * 3600}}

func agentTokenStatusText(status string) (string, string) {
	switch status {
	case "pending":
		return "Waiting for your decision", "warn"
	case "request_expired":
		return "The request ended before it was decided", "muted"
	case "denied":
		return "Denied", "bad"
	case "approved":
		return "Approved · Waiting for the agent to claim it", "ok"
	case "active":
		return "Approved · Active", "ok"
	case "expired":
		return "Approved · Expired", "muted"
	case "revoked":
		return "Approved · Revoked", "muted"
	}
	return status, "muted"
}

// embedAgentTokenGrantView describes a grant (scope, value, actions, lifetime) and, of wfs (the
// workflows the request names), those it covers, with the launch repositories.
func (a *app) embedAgentTokenGrantView(r *http.Request, v viewer, scope, value string, actions []string, ttlSecs int, wfs []workflow.AgentTokenWorkflow, launchRepos []string) embedAgentTokenGrant {
	g := embedAgentTokenGrant{Scope: scope, ScopeLabel: workflow.AgentTokenScopeLabel(scope, value), Lifetime: ttlLabel(ttlSecs), LaunchRepos: launchRepos}
	switch scope {
	case workflow.AgentTokenScopeAll:
		g.ScopeLabel = "Every run"
		g.TargetName = "every workflow run in " + v.acct.Username + "’s account"
	case workflow.AgentTokenScopeRepo:
		g.ScopeLabel = "One repository"
		g.TargetID = value
	case workflow.AgentTokenScopeWorkflow:
		g.ScopeLabel = "One workflow"
		g.TargetID = value
		// Read as the account (row-level security), never another's.
		_ = v.pool.QueryRow(r.Context(), "SELECT name FROM workflows WHERE id::text = $1", value).Scan(&g.TargetName)
	case workflow.AgentTokenScopeRun:
		g.ScopeLabel = "One run"
		g.TargetID = value
		_ = v.pool.QueryRow(r.Context(), `SELECT coalesce(nullif(r.task_summary, ''), r.title) || coalesce(' · ' || w.name, '')
			FROM workflow_runs r LEFT JOIN workflows w ON w.id = r.workflow_id WHERE r.id::text = $1`, value).Scan(&g.TargetName)
	}
	if workflow.IsSettingsScope(scope) {
		g.ScopeLabel = settingsScopeLabels[scope]
		g.TargetID = value
		_ = v.pool.QueryRow(r.Context(), settingsTargetSQL, scope, value).Scan(&g.TargetName)
	}
	for _, act := range actions {
		text, ok := agentTokenActionText[act]
		if !ok {
			text = "A permission this panel does not know"
		}
		runAction := slices.Contains(workflow.AgentTokenRunActions, act)
		g.Actions = append(g.Actions, embedAgentTokenAction{Name: act, Text: text, Default: ok})
		if runAction {
			g.RunActions = append(g.RunActions, act)
		}
	}
	g.Launch = slices.Contains(actions, workflow.AgentTokenLaunch)
	g.Create = slices.Contains(actions, workflow.AgentTokenCreate)
	if scope == workflow.AgentTokenScopeWorkflows || g.Launch {
		g.Workflows = wfs
	}
	if g.Launch && len(launchRepos) == 0 {
		for _, w := range wfs {
			if w.AnyRepository {
				g.OpenLaunch = append(g.OpenLaunch, w.Name)
			}
		}
	}
	return g
}

// pickAgentTokenWorkflows is those of wfs requested (granted false) or granted (true).
func pickAgentTokenWorkflows(wfs []workflow.AgentTokenWorkflow, granted bool) []workflow.AgentTokenWorkflow {
	var out []workflow.AgentTokenWorkflow
	for _, w := range wfs {
		if (granted && w.Granted) || (!granted && w.Requested) {
			out = append(out, w)
		}
	}
	return out
}

func (a *app) embedAgentTokenPage(w http.ResponseWriter, r *http.Request) {
	setEmbedPageHeaders(w)
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	id := r.PathValue("id")
	if !proposalIDRe.MatchString(id) {
		http.Error(w, "invalid agent token request id", http.StatusBadRequest)
		return
	}
	tok := r.URL.Query().Get("token")
	data := embedAgentTokenPageData{
		Compact: r.URL.Query().Get("compact") == "1",
		State:   "invalid",
		Theme:   normalizeEmbedTheme(r.URL.Query().Get("theme")),
		TokenID: id,
		Error:   agentTokenEmbedError(r.URL.Query().Get("err")),
	}
	v, err := a.embedViewerFor(r, embedScopeAgentToken, id, tok)
	switch {
	case errors.Is(err, errEmbedTokenExpired):
		data.State = "expired"
	case errors.Is(err, errEmbedTokenInvalid):
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	default:
		data.Username = v.acct.Username
		t, err := a.wf.AgentTokenByID(r.Context(), v.acct.ID, id)
		switch {
		case errors.Is(err, workflow.ErrNotFound):
			data.State = "not-found"
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		default:
			if err := a.fillEmbedAgentToken(r, v, t, tok, &data); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = embedAgentTokenTmpl.Execute(w, data)
}

func (a *app) fillEmbedAgentToken(r *http.Request, v viewer, t workflow.AgentToken, tok string, data *embedAgentTokenPageData) error {
	ctx := r.Context()
	data.State = "ready"
	if err := a.cfg.DB.QueryRow(ctx, `SELECT effective_status FROM agent_approval_token_status WHERE id = $1 AND account_id = $2`,
		t.ID, v.acct.ID).Scan(&data.Status); err != nil {
		return err
	}
	data.StatusText, data.StatusTone = agentTokenStatusText(data.Status)
	data.AgentID, data.Host, data.Reason = t.RequestedAgentID, t.RequestedHost, t.Reason
	data.CreatedAt, data.RequestExpiresAt = embedTime(&t.CreatedAt), embedTime(&t.RequestExpiresAt)
	data.Version = workflow.AgentTokenVersion(t)
	wfs, err := a.wf.AgentTokenWorkflows(ctx, v.acct.ID, t.ID)
	if err != nil {
		return err
	}
	data.Asked = a.embedAgentTokenGrantView(r, v, t.RequestedScope, t.RequestedScopeValue, t.RequestedActions, t.RequestedTTLSeconds,
		pickAgentTokenWorkflows(wfs, false), t.RequestedLaunchRepos)
	data.Asked.Lifetime += " from approval"
	unfamiliar, err := a.wf.AgentTokenUnfamiliar(ctx, v.acct.ID, t.ID)
	if err != nil {
		return err
	}
	data.Unfamiliar = unfamiliar
	data.Pending = data.Status == "pending"
	data.CanRevoke = v.sessionID != "" && (data.Status == "approved" || data.Status == "active")
	var decisions []string
	switch {
	case data.CanRevoke:
		decisions = []string{"revoke"}
	case data.Pending && len(unfamiliar) > 0:
		decisions = []string{"deny"}
	case data.Pending:
		decisions = []string{"approve", "deny"}
	}
	data.panelControls = a.controls(r, v, "agent-tokens", t.ID, data.Version, decisions...)
	if len(decisions) > 0 && !data.NeedsProof {
		data.Token = tok
		a.embedAgentTokenChoices(r, v, t, data)
	}
	if t.Status != "pending" {
		data.DecidedBy, data.DecidedVia, data.Note, data.DecidedAt = t.DecidedBy, "", "", embedTime(t.DecidedAt)
		var via, note string
		_ = a.cfg.DB.QueryRow(ctx, `SELECT decided_via, decision_note FROM agent_approval_tokens WHERE id = $1 AND account_id = $2`, t.ID, v.acct.ID).Scan(&via, &note)
		data.Note = note
		switch via {
		case workflow.AgentTokenDecidedInMCPCard:
			data.DecidedVia = "in a chat"
		case workflow.AgentTokenDecidedInBrowser:
			data.DecidedVia = "in Intelligence"
		}
	}
	if t.Status == "approved" {
		g := a.embedAgentTokenGrantView(r, v, t.Scope, t.ScopeValue, t.Actions, t.TTLSeconds, pickAgentTokenWorkflows(wfs, true), t.LaunchRepos)
		data.Granted = &g
		data.ExpiresAt, data.ClaimedAt, data.RevokedAt = embedTime(t.ExpiresAt), embedTime(t.ClaimedAt), embedTime(t.RevokedAt)
		var reason string
		_ = a.cfg.DB.QueryRow(ctx, `SELECT revoke_reason FROM agent_approval_tokens WHERE id = $1 AND account_id = $2`, t.ID, v.acct.ID).Scan(&reason)
		data.RevokeReason = reason
	}
	switch d := r.URL.Query().Get("decided"); {
	case d == "revoke" && t.RevokedAt != nil:
		data.Decided = d
	case d == "approve" && t.Status == "approved", d == "deny" && t.Status == "denied":
		data.Decided = d
	}
	return nil
}

// embedAgentTokenChoices fills what the owner may narrow a pending request to: the kinds of scope
// within the one asked, the lifetimes shorter than the one asked, and values to pick from.
func (a *app) embedAgentTokenChoices(r *http.Request, v viewer, t workflow.AgentToken, data *embedAgentTokenPageData) {
	ctx := r.Context()
	switch t.RequestedScope {
	case workflow.AgentTokenScopeAll:
		data.ScopeChoices = []embedChoice{{"repo", "One repository"}, {"workflow", "One workflow"}, {"run", "One run"}}
	case workflow.AgentTokenScopeRepo, workflow.AgentTokenScopeWorkflow:
		data.ScopeChoices = []embedChoice{{"run", "One run"}}
	case workflow.AgentTokenScopeWorkflows:
		data.ScopeChoices = []embedChoice{{"workflow", "One workflow"}, {"run", "One run"}}
		for _, w := range data.Asked.Workflows {
			data.Workflows = append(data.Workflows, embedChoice{w.ID, w.Name})
		}
	}
	for _, c := range embedAgentTokenTTLs {
		if c.secs < t.RequestedTTLSeconds {
			data.TTLChoices = append(data.TTLChoices, embedChoice{c.value, ttlLabel(c.secs)})
		}
	}
	if t.RequestedScope == workflow.AgentTokenScopeAll {
		if rows, err := v.pool.Query(ctx, `SELECT id::text, name FROM workflows WHERE deleted_at IS NULL ORDER BY lower(name) LIMIT 100`); err == nil {
			for rows.Next() {
				var c embedChoice
				if rows.Scan(&c.Value, &c.Label) == nil {
					data.Workflows = append(data.Workflows, c)
				}
			}
			rows.Close()
		}
	}
	if len(data.ScopeChoices) > 0 {
		wfs := []string{}
		switch t.RequestedScope {
		case workflow.AgentTokenScopeWorkflow:
			wfs = []string{t.RequestedScopeValue}
		case workflow.AgentTokenScopeWorkflows:
			wfs = t.RequestedWorkflowIDs
		}
		if rows, err := v.pool.Query(ctx, `SELECT r.id::text, coalesce(nullif(r.task_summary, ''), r.title) || coalesce(' · ' || w.name, '')
			FROM workflow_runs r LEFT JOIN workflows w ON w.id = r.workflow_id
			WHERE r.status NOT IN ('succeeded', 'failed', 'canceled') AND (cardinality($1::text[]) = 0 OR r.workflow_id::text = ANY($1))
			ORDER BY r.updated_at DESC LIMIT 30`, wfs); err == nil {
			for rows.Next() {
				var c embedChoice
				if rows.Scan(&c.Value, &c.Label) == nil {
					data.Runs = append(data.Runs, c)
				}
			}
			rows.Close()
		}
	}
}

// agentTokenEmbedError is what the panel says of a refusal. It comes back with the defaults, so it also says that.
func agentTokenEmbedError(code string) string {
	why := ""
	switch code {
	case "changed":
		return "This request changed since you read it: it may have been decided elsewhere. Here it is as it is now."
	case "too_wide":
		why = "This panel can only keep or narrow what was asked. To grant more, open it in Intelligence."
	case "narrowing":
		why = "What you narrowed it to contradicts itself. Choose the scope that fits the workflow, run or repository you name, and keep its workflow checked."
	case "unfamiliar":
		why = "This request has a permission this panel cannot show. Decide it in Intelligence."
	case "refused":
		why = "Could not record the decision. It needs at least one action, at least one workflow and a run within the scope asked. You can also decide it in Intelligence."
	default:
		return ""
	}
	return why + " Nothing was approved. Your choices and note were reset to the defaults: check them again."
}

// embedFormDecideAgentToken: POST /embed/form/agent-tokens/{id}/approve or /deny, a native form
// post from the panel with the presigned token, the version shown and any narrowing (scope,
// scopeValue, actions, workflows, launchRepos, ttl; each *Shown field says the panel showed that
// choice, so an empty one is the owner's) and note, answered with a 303 back to the panel. Like
// the other mutations' panels it never asks for the account password. In another app's panel the
// presigned link, the native-form origin checks and the version shown are what it takes. A panel in
// Bots also needs the proof cookie of the signed-in browser and the form's one-time token.
func (a *app) embedFormDecideAgentToken(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !refuseEmbedAuthHeader(w, r) {
			return
		}
		if !a.embedFormOriginAllowed(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		if !parseEmbedForm(w, r) {
			return
		}
		id := r.PathValue("id")
		if !proposalIDRe.MatchString(id) {
			http.Error(w, "invalid agent token request id", http.StatusBadRequest)
			return
		}
		tok := r.PostForm.Get("token")
		v, err := a.embedViewerFor(r, embedScopeAgentToken, id, tok)
		if err != nil {
			writeEmbedTokenError(w, err)
			return
		}
		if action == "revoke" && v.sessionID == "" {
			http.Error(w, "revoke requires Bots", http.StatusForbidden)
			return
		}
		if !a.usePanelAction(w, r, v, "agent-tokens", id, r.PostForm.Get("version"), action) {
			return
		}
		ctx := r.Context()
		back := func(key, value string) {
			http.Redirect(w, r, embedRedirectURL("/embed/agent-tokens/"+id, tok, r.PostForm.Get("theme"), keepCompact(r, url.Values{key: {value}})), http.StatusSeeOther)
		}
		record := func(outcome string, detail audit.Words) {
			if err := a.wf.RecordAgentTokenInlineAttempt(ctx, v.acct.ID, id, action, outcome, detail); err != nil {
				log.Printf("agent token %s: record inline %s attempt: %v", id, action, err)
			}
		}
		if action == "revoke" {
			if err := a.wf.RevokeLiveAgentToken(ctx, v.acct.ID, id, agentTokenBy(v.acct), r.PostForm.Get("version")); err != nil {
				panelConflict(w, r)
				return
			}
			back("decided", action)
			return
		}
		decision := workflow.AgentTokenInlineDecision{
			Version:       r.PostForm.Get("version"),
			Scope:         r.PostForm.Get("scope"),
			ScopeValue:    r.PostForm.Get("scopeValue"),
			Actions:       r.PostForm["actions"],
			ActionsChosen: r.PostForm.Get("actionsShown") != "",
			TTL:           r.PostForm.Get("ttl"),
			Note:          r.PostForm.Get("note"),
		}
		if v.sessionID != "" {
			decision.Via = workflow.AgentTokenDecidedInBrowser
		}
		if r.PostForm.Has("workflows") || r.PostForm.Get("workflowsShown") != "" {
			decision.Workflows = append([]string{}, r.PostForm["workflows"]...)
		}
		if r.PostForm.Has("launchRepos") || r.PostForm.Get("launchReposShown") != "" {
			repos := []string{}
			for _, raw := range r.PostForm["launchRepos"] {
				repos = append(repos, strings.FieldsFunc(raw, func(c rune) bool { return c == ',' || unicode.IsSpace(c) })...)
			}
			decision.LaunchRepos = &repos
		}
		_, err = a.wf.DecideAgentTokenInline(ctx, v.acct.ID, id, agentTokenBy(v.acct), action, decision)
		var refusal *workflow.Refusal
		switch {
		case err == nil:
			record(map[string]string{"approve": "approved", "deny": "denied"}[action], "") // the note is on the token
			back("decided", action)
		case errors.Is(err, workflow.ErrAgentTokenChanged):
			record("refused", audit.ReasonOf(err))
			panelConflict(w, r)
		case errors.Is(err, workflow.ErrAgentTokenTooWide):
			record("refused", audit.ReasonOf(err))
			back("err", "too_wide")
		case errors.Is(err, workflow.ErrAgentTokenNarrowing):
			record("refused", audit.ReasonOf(err))
			back("err", "narrowing")
		case errors.Is(err, workflow.ErrAgentTokenUnfamiliar):
			record("refused", audit.ReasonOf(err))
			back("err", "unfamiliar")
		case errors.Is(err, workflow.ErrNotFound), errors.As(err, &refusal):
			record("refused", audit.ReasonOf(err))
			back("err", "refused")
		default:
			log.Printf("agent token %s: inline %s: %v", id, action, err)
			http.Error(w, "could not record the decision", http.StatusInternalServerError)
		}
	}
}
