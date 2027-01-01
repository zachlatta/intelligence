package web

import (
	"context"
	_ "embed"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The Agent tokens page, /agent-tokens. It reads through the account's read-only role and has no
// write of its own (agent_tokens.ts calls the /api/agent-tokens routes). Each token on it is one
// element, #token-<id>, in every state. A link to a token it does not list goes, by the page's
// script, to /agent-tokens?token=<id>, which shows that one too, however old.

//go:embed agent_tokens.html
var agentTokensHTML string

//go:embed dist/agent_tokens.js
var agentTokensJS []byte

var (
	agentTokensTmpl = template.Must(template.New("agent-tokens").Funcs(localFuncs).Funcs(template.FuncMap{
		"short": short, "deref": derefTime, "join": strings.Join, "ttlLabel": ttlLabel, "callerWords": caller.Words,
		"plural": plural, "workflowName": workflowName,
	}).Parse(agentTokensHTML + layoutHTML))
	agentTokensScript = asset("agent_tokens.js", "text/javascript; charset=utf-8", agentTokensJS)
)

const (
	endedTokensShown = 30 // ended tokens the page lists; any other opens from its link
	usesShown        = 50 // uses the history lists, of every token together
	usesFirst        = 10 // how many of them before "earlier"
	tokenUsesShown   = 20 // uses a token's own details list
	workflowsShown   = 4  // more workflows than this fold
)

// agentTokenGrantShown is what a token was asked to carry, or was granted, in plain words.
type agentTokenGrantShown struct {
	Scope, Value string
	RunTitle     string // of a run scope, when the run is known
	Target       string // the name of a settings scope's bot, model group or provider
	Session      bool
	Actions      []string
	Powers       []agentTokenPower
	Workflows    []workflow.AgentTokenWorkflow
	LaunchRepos  []string
	TTLSeconds   int
}

func (g agentTokenGrantShown) Has(action string) bool { return slices.Contains(g.Actions, action) }

func (g agentTokenGrantShown) Launch() bool { return g.Has(workflow.AgentTokenLaunch) }

// RunName is the run of a run scope.
func (g agentTokenGrantShown) RunName() string {
	if g.RunTitle != "" {
		return g.RunTitle
	}
	return "run " + short(g.Value)
}

// Does lists up to three things the token does as a phrase, or counts them; every one is spelled
// out below it.
func (g agentTokenGrantShown) Does() string {
	if len(g.Powers) > 3 {
		return strconv.Itoa(len(g.Powers)) + " permissions"
	}
	do := make([]string, len(g.Powers))
	for i, p := range g.Powers {
		do[i] = p.Do
	}
	return joinAnd(do)
}

func (g agentTokenGrantShown) Many() bool { return len(g.Powers) > 3 }

// Brief is Does for a list row: the riskiest two, and how many more.
func (g agentTokenGrantShown) Brief() string {
	if !g.Many() {
		return capitalized(g.Does())
	}
	return capitalized(g.Powers[0].Do) + ", " + g.Powers[1].Do + " and " + strconv.Itoa(len(g.Powers)-2) + " more"
}

// Where is what the token reaches, after "wants to ...".
func (g agentTokenGrantShown) Where() string {
	switch g.Scope {
	case workflow.AgentTokenScopeAll:
		return "anywhere in your account"
	case workflow.AgentTokenScopeRepo:
		return "in " + g.Value
	case workflow.AgentTokenScopeWorkflow, workflow.AgentTokenScopeWorkflows:
		switch {
		case len(g.Workflows) == 1:
			return "in " + workflowName(g.Workflows[0].Name)
		case len(g.Workflows) == 0 && g.Value != "":
			return "in the workflow " + short(g.Value)
		}
		return "in " + strconv.Itoa(len(g.Workflows)) + " workflows"
	case workflow.AgentTokenScopeBot, workflow.AgentTokenScopeModelGroup, workflow.AgentTokenScopeProvider:
		name := g.Target
		if name == "" {
			name = short(g.Value)
		}
		return map[string]string{workflow.AgentTokenScopeBot: "for just one bot, ", workflow.AgentTokenScopeModelGroup: "for just one model group, ",
			workflow.AgentTokenScopeProvider: "for just one provider, "}[g.Scope] + name
	case workflow.AgentTokenScopeRun:
		return "on just one run, “" + g.RunName() + "”"
	}
	return "in the scope " + g.Scope + " " + g.Value
}

func (g agentTokenGrantShown) FoldWorkflows() bool { return len(g.Workflows) > workflowsShown }

func (g agentTokenGrantShown) WorkflowNames() string {
	names := make([]string, len(g.Workflows))
	for i, w := range g.Workflows {
		names[i] = workflowName(w.Name)
	}
	return firstNames(names)
}

func (g agentTokenGrantShown) DeletedWorkflows() int {
	n := 0
	for _, w := range g.Workflows {
		if w.Deleted {
			n++
		}
	}
	return n
}

// Open names the workflows a launch could start in any repository the agent names: with launch, no
// launch repositories and a matched project. "" when nothing is open.
func (g agentTokenGrantShown) Open() string {
	if !g.Launch() || len(g.LaunchRepos) > 0 {
		return ""
	}
	var names []string
	for _, w := range g.Workflows {
		if w.AnyRepository {
			names = append(names, workflowName(w.Name))
		}
	}
	return firstNames(names)
}

// Beyond reports whether launch repositories leave something the token does unlimited by them.
func (g agentTokenGrantShown) Beyond() bool { return len(g.LaunchRepos) > 0 && len(g.Actions) > 1 }

func workflowName(name string) string {
	if name == "" {
		return "(unknown workflow)"
	}
	return name
}

func joinAnd(s []string) string {
	if len(s) < 2 {
		return strings.Join(s, "")
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}

// firstNames are the first three names, and how many more there are.
func firstNames(names []string) string {
	if len(names) > workflowsShown {
		return strings.Join(names[:3], ", ") + " and " + strconv.Itoa(len(names)-3) + " more"
	}
	return joinAnd(names)
}

// projectWords says where a launch of a workflow works, from workflow.ProjectReach's.
func projectWords(reach string) string {
	if dir, ok := strings.CutPrefix(reach, "fixed: "); ok {
		return "works only in " + dir
	}
	if dirs, ok := strings.CutPrefix(reach, "routes: "); ok {
		return "works only in " + dirs
	}
	if any, ok := strings.CutPrefix(reach, "match: "); ok {
		if host, _, named := strings.Cut(strings.TrimPrefix(any, "any repository host "), " reports"); named {
			return "works in any repository " + host + " reports"
		}
		return "works in any repository"
	}
	return reach
}

// agentTokenView is one row of agent_approval_token_status as the page shows it.
type agentTokenView struct {
	ID, EffectiveStatus                                    string
	RequestedHost, RequestedAgentID, AgentTitle, Reason    string
	BotSlug, BotName                                       string // the bot whose own agent session this is
	Asked                                                  agentTokenGrantShown
	Granted                                                *agentTokenGrantShown // nil until approved
	UseCount                                               int
	CreatedAt, RequestExpiresAt                            time.Time
	DecidedAt, ExpiresAt, ClaimedAt, RevokedAt, LastUsedAt *time.Time
	DecidedBy, DecisionNote, RevokedBy, RevokeReason       string
	AdviceBotName, AdviceVerdict, AdviceReason             string
	FromPrimaryBot                                         bool

	Now      time.Time
	Choices  []agentTokenChoice // workflows the approve form offers: asked for first, then the others
	Uses     []agentTokenUseView
	UseTotal int  // every use recorded, refusals too
	Opened   bool // the page was asked for this one
}

func (t agentTokenView) AdviceVerdictLabel() string { return bot.AdviceVerdictLabel(t.AdviceVerdict) }

// Who asked, by name where one is known.
func (t agentTokenView) Who() string {
	switch {
	case t.BotName != "":
		return t.BotName
	case t.AgentTitle != "":
		return t.AgentTitle
	case t.RequestedAgentID != "":
		return caller.Words(t.RequestedAgentID)
	}
	return "An agent on " + t.RequestedHost
}

// Named reports whether Who is a name. Without one, rows are told apart by the reason they gave.
func (t agentTokenView) Named() bool { return t.BotName != "" || t.AgentTitle != "" }

// WhoSaysAll reports whether Who already says all that is known of who asked.
func (t agentTokenView) WhoSaysAll() bool {
	return !t.Named() && t.BotSlug == "" && t.RequestedAgentID == ""
}

// Risk is the highest risk of what the token carries, or "".
func (t agentTokenView) Risk() string {
	if p := t.Carries().Powers; len(p) > 0 {
		return p[0].Risk
	}
	return ""
}

// High reports whether Risk is the higher of the two.
func (t agentTokenView) High() bool { return t.Risk() == tokenHighRisk }

func (t agentTokenView) Pending() bool { return t.EffectiveStatus == "pending" }

func (t agentTokenView) Live() bool {
	return t.EffectiveStatus == "approved" || t.EffectiveStatus == "active"
}

// Unclaimed is a token that was approved and that its agent has not picked up.
func (t agentTokenView) Unclaimed() bool { return t.EffectiveStatus == "approved" }

// Carries is what the token was granted or, when it never was, what was asked.
func (t agentTokenView) Carries() agentTokenGrantShown {
	if t.Granted != nil {
		return *t.Granted
	}
	return t.Asked
}

// Left is how long a live token, or a request, still has.
func (t agentTokenView) Left() string {
	end := t.RequestExpiresAt
	if t.ExpiresAt != nil {
		end = *t.ExpiresAt
	}
	return timeLeft(end.Sub(t.Now))
}

func timeLeft(d time.Duration) string {
	count := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return strconv.Itoa(n) + " " + unit + "s"
	}
	switch {
	case d >= 48*time.Hour:
		return count(int(d/(24*time.Hour)), "day")
	case d >= time.Hour:
		return count(int(d/time.Hour), "hour")
	case d >= time.Minute:
		return count(int(d/time.Minute), "minute")
	}
	return "under a minute"
}

// agentTokenEnd is how a token or request ended.
type agentTokenEnd struct {
	Label, Tone string
	At          time.Time
	Why         string
}

// tokenActorWords says who by, an actor as the server records it, is; never by its id.
func tokenActorWords(by string) string {
	switch {
	case strings.HasPrefix(by, "account:"):
		return "you"
	case by == "agent" || strings.HasPrefix(by, "agent:"):
		return "the agent itself"
	case strings.HasPrefix(by, "agent-token:"):
		return "an agent using another token"
	case by == "system" || by == "":
		return "Intelligence"
	}
	return "someone this page does not know"
}

// tokenEndWhy is the reason given, or "" when it is the stock one that same says already.
func tokenEndWhy(reason, same string) string {
	if reason == same {
		return ""
	}
	return reason
}

func (t agentTokenView) End() agentTokenEnd {
	switch t.EffectiveStatus {
	case "denied":
		if strings.HasPrefix(t.DecidedBy, "turn:") {
			return agentTokenEnd{"Withdrawn by the bot itself", "", derefTime(t.DecidedAt), tokenEndWhy(t.DecisionNote, "withdrawn by the bot")}
		}
		label := "You said not now"
		if who := tokenActorWords(t.DecidedBy); who != "you" && t.DecidedBy != "" {
			label = "Turned down by " + who
		}
		return agentTokenEnd{label, "", derefTime(t.DecidedAt), t.DecisionNote}
	case "revoked":
		label, why := "Revoked by "+tokenActorWords(t.RevokedBy), t.RevokeReason
		if strings.HasPrefix(t.RevokedBy, "turn:") {
			label, why = "Given up by the bot itself", tokenEndWhy(why, "given up by the bot")
		} else if t.RevokedBy == "agent" || strings.HasPrefix(t.RevokedBy, "agent:") {
			why = tokenEndWhy(why, "revoked by the agent holding it")
		}
		return agentTokenEnd{label, "red", derefTime(t.RevokedAt), why}
	case "expired":
		why := ""
		if t.ClaimedAt == nil {
			why = "The agent never picked it up."
		}
		return agentTokenEnd{"Expired", "", derefTime(t.ExpiresAt), why}
	case "request_expired":
		return agentTokenEnd{"No one decided in time", "", t.RequestExpiresAt, ""}
	}
	return agentTokenEnd{Label: t.EffectiveStatus}
}

// Changed is what the owner granted differently from what was asked.
func (t agentTokenView) Changed() bool {
	g := t.Granted
	if g == nil {
		return false
	}
	ids := func(ws []workflow.AgentTokenWorkflow) []string {
		var out []string
		for _, w := range ws {
			out = append(out, w.ID)
		}
		return out
	}
	differ := func(a, b []string) bool {
		return !slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
	}
	a := t.Asked
	return a.Scope != g.Scope || a.Value != g.Value || a.TTLSeconds != g.TTLSeconds || differ(a.Actions, g.Actions) ||
		differ(a.LaunchRepos, g.LaunchRepos) || differ(ids(a.Workflows), ids(g.Workflows))
}

func (t agentTokenView) UsesHidden() int { return t.UseTotal - len(t.Uses) }

// Unasked are the actions the form can add: not asked for, and not ones a bot's session never carries.
func (t agentTokenView) Unasked() []agentTokenPower {
	var out []string
	for _, a := range workflow.AgentTokenActions {
		never := t.Asked.Session && neverForSessions(a)
		goes := t.Asked.Scope == workflow.AgentTokenScopeAll || workflow.IsSettingsAction(a) == workflow.IsSettingsScope(t.Asked.Scope) && !workflow.IsSettingsAction(a)
		if !never && goes && !t.Asked.Has(a) {
			out = append(out, a)
		}
	}
	return agentTokenPowers(out, t.Asked.Scope, t.Asked.Session)
}

func (t agentTokenView) AskedChoices() []agentTokenChoice { return t.choices(true) }

func (t agentTokenView) OtherChoices() []agentTokenChoice { return t.choices(false) }

func (t agentTokenView) choices(asked bool) []agentTokenChoice {
	var out []agentTokenChoice
	for _, c := range t.Choices {
		if c.Requested == asked {
			out = append(out, c)
		}
	}
	return out
}

// agentTokenOption is a choice of a select in the form. Wider ones than what was asked are offered
// only once the owner says so.
type agentTokenOption struct {
	Value, Label    string
	Selected, Wider bool
}

func (t agentTokenView) ScopeOptions() []agentTokenOption {
	narrower := map[string][]string{
		workflow.AgentTokenScopeAll:       agentTokenScopes,
		workflow.AgentTokenScopeRepo:      {workflow.AgentTokenScopeRun},
		workflow.AgentTokenScopeWorkflows: {workflow.AgentTokenScopeWorkflow, workflow.AgentTokenScopeRun},
		workflow.AgentTokenScopeWorkflow:  {workflow.AgentTokenScopeRun},
	}[t.Asked.Scope]
	label := map[string]string{
		workflow.AgentTokenScopeAll: "Anywhere in your account", workflow.AgentTokenScopeRepo: "One repository", workflow.AgentTokenScopeWorkflows: "Selected workflows",
		workflow.AgentTokenScopeWorkflow: "One workflow", workflow.AgentTokenScopeRun: "One run",
	}
	if workflow.IsSettingsScope(t.Asked.Scope) {
		return []agentTokenOption{{Value: t.Asked.Scope, Label: settingsScopeLabels[t.Asked.Scope], Selected: true}}
	}
	var out []agentTokenOption
	for _, s := range agentTokenScopes {
		out = append(out, agentTokenOption{Value: s, Label: label[s], Selected: s == t.Asked.Scope, Wider: s != t.Asked.Scope && !slices.Contains(narrower, s)})
	}
	return out
}

func (t agentTokenView) TTLOptions() []agentTokenOption {
	out := []agentTokenOption{{Label: ttlLabel(t.Asked.TTLSeconds) + " (as asked)", Selected: true}}
	for _, o := range []struct {
		v    string
		secs int
	}{{"1h", 3600}, {"8h", 8 * 3600}, {"24h", 24 * 3600}, {"7d", 7 * 24 * 3600}, {"30d", 30 * 24 * 3600}} {
		if o.secs != t.Asked.TTLSeconds {
			out = append(out, agentTokenOption{Value: o.v, Label: ttlLabel(o.secs), Wider: o.secs > t.Asked.TTLSeconds})
		}
	}
	return out
}

// agentTokenChoice is one workflow the approve form offers to select.
type agentTokenChoice struct {
	ID, Name, Project                 string
	Requested, Deleted, AnyRepository bool
}

// agentTokenUseView is one use of a token, allowed or refused, by the names of what it touched.
type agentTokenUseView struct {
	TokenID, Who, Action, Refusal string
	At                            time.Time
	Allowed                       bool

	RunID, RunName, WorkflowID, WorkflowName, ProposalID, ProposalName, BotID, BotSlug, BotName string
}

// On is what the use touched, as one of run, workflow, proposal, bot or "" (nothing recorded).
func (u agentTokenUseView) On() string {
	on := agentTokenUseWords[u.Action].On
	if on == "launch" {
		on = "run"
		if u.RunID == "" {
			on = "workflow"
		}
	}
	id := map[string]string{"run": u.RunID, "workflow": u.WorkflowID, "proposal": u.ProposalID, "bot": u.BotID}
	if id[on] != "" {
		return on
	}
	for _, k := range []string{"proposal", "run", "bot", "workflow"} {
		if id[k] != "" {
			return k
		}
	}
	return ""
}

// Verb is what it did, or tried to; an action the page has no words for keeps its raw name.
func (u agentTokenUseView) Verb() string {
	w, ok := agentTokenUseWords[u.Action]
	switch {
	case ok && u.Allowed:
		return w.Did
	case ok:
		return "Tried to " + w.Try
	case u.Allowed:
		return "Used " + u.Action + " on"
	}
	return "Tried to use " + u.Action + " on"
}

// Nothing stands for the name of what a use touched when none is recorded.
func (u agentTokenUseView) Nothing() string {
	switch u.Action {
	case workflow.AgentTokenCreate, workflow.AgentTokenPropose, bot.ActionBotCreate, bot.ActionBotHostTurns, bot.ActionBotOwnerRulesEdit, bot.ActionBotOwnerRulesRead:
		return ""
	}
	return "(no record of which)"
}

// nameLine is the start of the first line of s, for a name.
func nameLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > 120 {
		return strings.TrimSpace(string(r[:119])) + "…"
	}
	return s
}

// agentTokenUses are uses u of tokens in audit (grant.use), from (a FROM item and what follows it),
// with the names of what each touched.
func agentTokenUses(ctx context.Context, pool *pgxpool.Pool, from string, args ...any) ([]agentTokenUseView, error) {
	rows, err := pool.Query(ctx, `SELECT u.grant_id::text, u.permission, coalesce(u.data->>'refusal', ''), u.at, u.result = 'done',
			coalesce(nullif(tb.name, ''), (SELECT a.title FROM recorded_agents a WHERE a.host = t.requested_host AND a.id = nullif(u.agent_id, '') LIMIT 1), ''),
			u.agent_id, coalesce(u.run_id::text, ''), coalesce(nullif(btrim(r.task_summary), ''), r.title, ''),
			coalesce(u.data->>'workflow_id', ''), coalesce(w.name, ''), coalesce(u.request_id::text, ''), coalesce(p.summary, ''),
			coalesce(u.bot_id::text, ''), coalesce(b.slug, ''), coalesce(b.name, '')
		FROM `+from+`
		JOIN agent_approval_tokens t ON t.id = u.grant_id
		LEFT JOIN bots tb ON tb.id = t.bot_id
		LEFT JOIN workflow_runs r ON r.id = u.run_id
		LEFT JOIN workflows w ON w.id = (u.data->>'workflow_id')::uuid
		LEFT JOIN workflow_proposals p ON p.id = u.request_id
		LEFT JOIN bots b ON b.id = u.bot_id
		ORDER BY u.at DESC, u.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentTokenUseView, error) {
		var u agentTokenUseView
		var agent string
		err := row.Scan(&u.TokenID, &u.Action, &u.Refusal, &u.At, &u.Allowed, &u.Who, &agent, &u.RunID, &u.RunName,
			&u.WorkflowID, &u.WorkflowName, &u.ProposalID, &u.ProposalName, &u.BotID, &u.BotSlug, &u.BotName)
		if u.Who == "" {
			u.Who = caller.Words(agent)
		}
		name := func(s, kind, id string) string {
			if s = nameLine(s); s == "" && id != "" {
				return kind + " " + short(id)
			}
			return s
		}
		u.RunName, u.WorkflowName = name(u.RunName, "run", u.RunID), name(u.WorkflowName, "workflow", u.WorkflowID)
		u.ProposalName, u.BotName = name(u.ProposalName, "proposal", u.ProposalID), name(u.BotName, "bot", u.BotID)
		return u, err
	})
}

// agentTokenViews reads the tokens the page lists: every one waiting or live, the newest that have
// ended, and opened (a token's id, or "").
func agentTokenViews(ctx context.Context, pool *pgxpool.Pool, now time.Time, opened string) ([]agentTokenView, error) {
	rows, err := pool.Query(ctx, `SELECT s.id::text, s.effective_status, s.requested_host, s.requested_agent_id, s.reason,
			coalesce((SELECT a.title FROM recorded_agents a WHERE a.host = s.requested_host AND a.id = nullif(s.requested_agent_id, '') LIMIT 1), ''),
			s.requested_scope, s.requested_scope_value, s.requested_actions, s.requested_ttl_seconds, s.requested_launch_repos,
			coalesce((SELECT coalesce(nullif(btrim(r.task_summary), ''), r.title) FROM workflow_runs r WHERE s.requested_scope = 'run' AND r.id::text = s.requested_scope_value), ''),
			coalesce(s.scope, ''), coalesce(s.scope_value, ''), coalesce(s.actions, '{}'), coalesce(s.ttl_seconds, 0), s.launch_repos,
			coalesce((SELECT coalesce(nullif(btrim(r.task_summary), ''), r.title) FROM workflow_runs r WHERE s.scope = 'run' AND r.id::text = s.scope_value), ''),
			s.use_count, s.created_at, s.request_expires_at, s.decided_at, s.expires_at, s.claimed_at, s.revoked_at, s.last_used_at,
			s.decided_by, s.decision_note, s.revoked_by, s.revoke_reason, s.bot_id IS NOT NULL, s.bot_slug, s.bot_name,
			coalesce(adv.bot_name, ''), coalesce(adv.recommendation, ''), coalesce(adv.note, ''),
			s.effective_status = 'pending' AND EXISTS (SELECT 1
				FROM asking_bot(s.account_id, s.bot_id, s.requested_host, s.requested_agent_id, s.requested_agent_id, s.created_at, s.id) k
				JOIN bots b ON b.id = k.bot_id AND b.is_primary AND b.deleted_at IS NULL)
		FROM agent_approval_token_status s
		LEFT JOIN LATERAL (
			SELECT pf.bot_name, pf.recommendation, pf.note
			FROM workflow_prefills pf
			WHERE s.effective_status = 'pending' AND pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'permission' AND pf.token_id = s.id AND pf.revision = 0
			ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1
		) adv ON true
		WHERE s.effective_status IN ('pending', 'approved', 'active') OR s.id::text = $1
			OR s.id IN (SELECT e.id FROM agent_approval_token_status e WHERE e.effective_status NOT IN ('pending', 'approved', 'active')
				ORDER BY e.created_at DESC, e.id DESC LIMIT $2)
		ORDER BY s.created_at DESC, s.id DESC`, opened, endedTokensShown)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentTokenView, error) {
		t := agentTokenView{Now: now}
		var g agentTokenGrantShown
		var session bool
		err := row.Scan(&t.ID, &t.EffectiveStatus, &t.RequestedHost, &t.RequestedAgentID, &t.Reason, &t.AgentTitle,
			&t.Asked.Scope, &t.Asked.Value, &t.Asked.Actions, &t.Asked.TTLSeconds, &t.Asked.LaunchRepos, &t.Asked.RunTitle,
			&g.Scope, &g.Value, &g.Actions, &g.TTLSeconds, &g.LaunchRepos, &g.RunTitle,
			&t.UseCount, &t.CreatedAt, &t.RequestExpiresAt, &t.DecidedAt, &t.ExpiresAt, &t.ClaimedAt, &t.RevokedAt, &t.LastUsedAt,
			&t.DecidedBy, &t.DecisionNote, &t.RevokedBy, &t.RevokeReason, &session, &t.BotSlug, &t.BotName,
			&t.AdviceBotName, &t.AdviceVerdict, &t.AdviceReason, &t.FromPrimaryBot)
		t.Opened = t.ID == opened
		t.Asked.Session, g.Session = session, session
		t.Asked.RunTitle, g.RunTitle = nameLine(t.Asked.RunTitle), nameLine(g.RunTitle)
		t.Asked.Powers = agentTokenPowers(t.Asked.Actions, t.Asked.Scope, session)
		if g.Scope != "" {
			g.Powers = agentTokenPowers(g.Actions, g.Scope, session)
			t.Granted = &g
		}
		return t, err
	})
	if err != nil {
		return nil, err
	}

	for i := range all {
		for _, g := range []*agentTokenGrantShown{&all[i].Asked, all[i].Granted} {
			if g != nil && workflow.IsSettingsScope(g.Scope) {
				if err := pool.QueryRow(ctx, settingsTargetSQL, g.Scope, g.Value).Scan(&g.Target); err != nil {
					return nil, err
				}
				g.Target = nameLine(g.Target)
			}
		}
	}
	ids := make([]string, len(all))
	at := map[string]*agentTokenView{}
	for i := range all {
		ids[i], at[all[i].ID] = all[i].ID, &all[i]
	}
	nrows, err := pool.Query(ctx, `SELECT token_id::text, `+workflow.AgentTokenWorkflowColumns+`
		FROM agent_approval_token_workflows WHERE token_id = ANY($1::uuid[]) ORDER BY lower(workflow_name), workflow_id`, ids)
	if err != nil {
		return nil, err
	}
	if _, err := pgx.CollectRows(nrows, func(row pgx.CollectableRow) (struct{}, error) {
		var id string
		w, err := workflow.ScanAgentTokenWorkflow(row, &id)
		if t := at[id]; err == nil && t != nil {
			if w.Requested {
				t.Asked.Workflows = append(t.Asked.Workflows, w)
			}
			if w.Granted && t.Granted != nil {
				t.Granted.Workflows = append(t.Granted.Workflows, w)
			}
		}
		return struct{}{}, err
	}); err != nil {
		return nil, err
	}

	uses, err := agentTokenUses(ctx, pool, `unnest($1::uuid[]) k(id) CROSS JOIN LATERAL (SELECT * FROM audit x
		WHERE x.grant_id = k.id AND x.action = 'grant.use' ORDER BY x.at DESC, x.id DESC LIMIT `+strconv.Itoa(tokenUsesShown)+`) u`, ids)
	if err != nil {
		return nil, err
	}
	for _, u := range uses {
		if t := at[u.TokenID]; t != nil {
			t.Uses = append(t.Uses, u)
		}
	}
	crows, err := pool.Query(ctx, `SELECT grant_id::text, count(*)::int FROM audit WHERE grant_id = ANY($1::uuid[]) AND action = 'grant.use' GROUP BY grant_id`, ids)
	if err != nil {
		return nil, err
	}
	_, err = pgx.CollectRows(crows, func(row pgx.CollectableRow) (struct{}, error) {
		var id string
		var n int
		err := row.Scan(&id, &n)
		if t := at[id]; t != nil {
			t.UseTotal = n
		}
		return struct{}{}, err
	})
	return all, err
}

func agentTokenChoices(ctx context.Context, pool *pgxpool.Pool) ([]agentTokenChoice, error) {
	rows, err := pool.Query(ctx, `SELECT w.id::text, w.name, coalesce(v.definition -> 'project', '{}'::jsonb),
			coalesce(v.definition ->> 'host', ''), coalesce(v.definition ->> 'runtime', '')
		FROM workflows w LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.deleted_at IS NULL ORDER BY lower(w.name), w.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentTokenChoice, error) {
		var c agentTokenChoice
		var project []byte
		var host, runtime string
		err := row.Scan(&c.ID, &c.Name, &project, &host, &runtime)
		reach, open := workflow.ProjectReach(project, host, runtime)
		c.Project, c.AnyRepository = projectWords(reach), open
		return c, err
	})
}

func agentTokensPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		fail := func(err error) { http.Error(w, err.Error(), http.StatusInternalServerError) }
		opened := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("token")))
		all, err := agentTokenViews(ctx, v.pool, cfg.Now(), opened)
		if err != nil {
			fail(err)
			return
		}
		workflows, err := agentTokenChoices(ctx, v.pool)
		if err != nil {
			fail(err)
			return
		}
		var pending, live, past, older []agentTokenView
		found := false
		for _, t := range all {
			found = found || t.Opened
			for _, g := range []*agentTokenGrantShown{&t.Asked, t.Granted} {
				if g == nil {
					continue
				}
				for i := range g.Workflows {
					g.Workflows[i].Project = projectWords(g.Workflows[i].Project)
				}
			}
			switch {
			case t.Pending():
				asked := map[string]bool{}
				for _, n := range t.Asked.Workflows {
					t.Choices = append(t.Choices, agentTokenChoice{ID: n.ID, Name: n.Name, Project: n.Project, Requested: true, Deleted: n.Deleted, AnyRepository: n.AnyRepository})
					asked[n.ID] = true
				}
				for _, c := range workflows {
					if !asked[c.ID] {
						t.Choices = append(t.Choices, c)
					}
				}
				pending = append(pending, t)
			case t.Live():
				live = append(live, t)
			case len(past) < endedTokensShown:
				past = append(past, t)
			default: // the one the link asked for, older than every one listed
				older = append(older, t)
			}
		}
		uses, err := agentTokenUses(ctx, v.pool, `(SELECT * FROM audit WHERE account_id = $1 AND action = 'grant.use' ORDER BY at DESC, id DESC LIMIT `+strconv.Itoa(usesShown)+`) u`, v.acct.ID)
		if err != nil {
			fail(err)
			return
		}
		first, earlier := uses, []agentTokenUseView(nil)
		if len(uses) > usesFirst {
			first, earlier = uses[:usesFirst], uses[usesFirst:]
		}
		earlierRefused := 0
		for _, u := range earlier {
			if !u.Allowed {
				earlierRefused++
			}
		}
		missing := ""
		if opened != "" && !found {
			missing = opened
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := agentTokensTmpl.ExecuteTemplate(w, "agent-tokens", map[string]any{
			"Version": cfg.Version, "Now": cfg.Now(), "Pending": pending, "Live": live, "Past": past, "Older": older, "Missing": missing,
			"Uses": first, "Earlier": earlier, "EarlierRefused": earlierRefused, "UsesFull": len(uses) == usesShown, "Workflows": workflows,
		}); err != nil {
			fail(err)
		}
	}
}
