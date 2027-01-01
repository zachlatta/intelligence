package web

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// What each agent token action allows, in the plain words of the Agent tokens page. They say what
// the server enforces, not what an action is called: runs in internal/workflow/agent_tokens.go and
// run_owner.go, launch and create in agent_token_grants.go, proposals in agent_token_proposals.go,
// and bots in internal/bot/tokens.go, whose TokenGrants the bot words are composed from. An action
// changes meaning with its scope, so each has its words for every scope.

var agentTokenScopes = []string{workflow.AgentTokenScopeAll, workflow.AgentTokenScopeRepo, workflow.AgentTokenScopeWorkflows,
	workflow.AgentTokenScopeWorkflow, workflow.AgentTokenScopeRun}

// settingsTokenScopes are the scopes of the grants for routines, model groups and plans, which go with no other.
var settingsTokenScopes = []string{workflow.AgentTokenScopeBot, workflow.AgentTokenScopeModelGroup, workflow.AgentTokenScopeProvider}

func allTokenScopes() []string { return slices.Concat(agentTokenScopes, settingsTokenScopes) }

// The risks a permission is marked with.
const (
	tokenRisky    = "Riskier"
	tokenHighRisk = "High risk"
)

// botActionWords is what an agent does to a bot with each of bot.TokenGrants' actions.
var botActionWords = map[string]string{
	bot.ActionBotMessage:         "send it messages and manage its goals",
	bot.ActionBotThread:          "open new threads",
	bot.ActionBotRoutineRun:      "run its routines now",
	bot.ActionBotTurnCancel:      "cancel its turns",
	bot.ActionBotTurnRetry:       "retry its turns",
	bot.ActionBotReflect:         "have it look back on its work now",
	bot.ActionBotGateTest:        "test a routine’s saved gate command",
	bot.ActionBotCreate:          "make a new bot",
	bot.ActionBotUpdate:          "change its settings, model, role and status, and which bot is primary",
	bot.ActionBotDelete:          "archive it",
	bot.ActionBotUnarchive:       "bring it back from the archive",
	bot.ActionBotFilePut:         "write its files",
	bot.ActionBotFileDelete:      "delete its files",
	bot.ActionBotRoutineCreate:   "add routines, which run on their own schedule",
	bot.ActionBotRoutineUpdate:   "change its routines",
	bot.ActionBotRoutineDelete:   "delete its routines",
	bot.ActionBotGateTestCommand: "run a gate command of its own once",
	bot.ActionBotHostTurns:       "say which of your computers bots may run on",
}

var botActionOrder = []string{
	bot.ActionBotCreate, bot.ActionBotMessage, bot.ActionBotThread, bot.ActionBotUpdate, bot.ActionBotFilePut, bot.ActionBotFileDelete,
	bot.ActionBotRoutineCreate, bot.ActionBotRoutineUpdate, bot.ActionBotRoutineDelete, bot.ActionBotRoutineRun,
	bot.ActionBotTurnCancel, bot.ActionBotTurnRetry, bot.ActionBotReflect, bot.ActionBotGateTest, bot.ActionBotGateTestCommand, bot.ActionBotHostTurns, bot.ActionBotDelete, bot.ActionBotUnarchive,
}

// botPowers lists what a token with action may do to a bot, as bot.TokenGrants has it.
func botPowers(action string) string {
	var out []string
	for _, a := range botActionOrder {
		if slices.Contains(bot.TokenGrants[a], action) {
			out = append(out, botActionWords[a])
		}
	}
	return strings.Join(out, "; ")
}

// agentTokenPower is one action in plain words: Do completes "wants to ...", Title is the same as a
// heading.
type agentTokenPower struct {
	Action, Do, Title, Risk string
	Texts                   []agentTokenScopeText
}

// agentTokenScopeText is what the action allows at each of Scopes (space separated).
type agentTokenScopeText struct{ Scopes, Text string }

// At reports whether the text is the one for scope.
func (t agentTokenScopeText) At(scope string) bool {
	return slices.Contains(strings.Fields(t.Scopes), scope)
}

// Text is what the action allows at scope.
func (p agentTokenPower) Text(scope string) string {
	for _, t := range p.Texts {
		if t.At(scope) {
			return t.Text
		}
	}
	return ""
}

// High reports whether the power is marked with the higher of the two risks.
func (p agentTokenPower) High() bool { return p.Risk == tokenHighRisk }

func capitalized(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[n:]
}

// agentTokenPowerOf is action in plain words, for a token of scope; session says it is a bot's own
// agent session, which acts on runs and proposals and never on bots.
func agentTokenPowerOf(action, scope string, session bool) agentTokenPower {
	do, risk := agentTokenDo(action, scope, session)
	p := agentTokenPower{Action: action, Do: do, Risk: risk}
	if do == "" {
		p.Do, p.Title, p.Risk = action, action, tokenHighRisk
		p.Texts = []agentTokenScopeText{{Scopes: strings.Join(allTokenScopes(), " "), Text: "This page does not know what this allows. Do not approve it unless you do."}}
		return p
	}
	p.Title = capitalized(do)
	for _, s := range allTokenScopes() {
		text := agentTokenText(action, s, session)
		if i := slices.IndexFunc(p.Texts, func(t agentTokenScopeText) bool { return t.Text == text }); i >= 0 {
			p.Texts[i].Scopes += " " + s
			continue
		}
		p.Texts = append(p.Texts, agentTokenScopeText{Scopes: s, Text: text})
	}
	return p
}

// agentTokenPowers are actions in plain words, the riskiest first.
func agentTokenPowers(actions []string, scope string, session bool) []agentTokenPower {
	out := make([]agentTokenPower, 0, len(actions))
	for _, a := range actions {
		out = append(out, agentTokenPowerOf(a, scope, session))
	}
	rank := map[string]int{tokenHighRisk: 0, tokenRisky: 1, "": 2}
	slices.SortStableFunc(out, func(a, b agentTokenPower) int { return rank[a.Risk] - rank[b.Risk] })
	return out
}

// agentTokenDo is action as a short phrase after "wants to", and its risk; "" for an unknown one.
func agentTokenDo(action, scope string, session bool) (do, risk string) {
	bots := scope == workflow.AgentTokenScopeAll && !session
	pick := func(with, without string) string {
		if bots {
			return with
		}
		return without
	}
	switch action {
	case workflow.AgentTokenApprove:
		return "approve sign-offs", ""
	case workflow.AgentTokenDeny:
		return "refuse what runs ask", ""
	case workflow.AgentTokenInput:
		return pick("answer and instruct runs and bots", "answer and instruct runs"), ""
	case workflow.AgentTokenLaunch:
		return "start runs", tokenRisky
	case workflow.AgentTokenCreate:
		return pick("make new workflows and bots", "make new workflows"), tokenRisky
	case workflow.AgentTokenBotEdit:
		return "change any bot", tokenHighRisk
	case workflow.AgentTokenBotDelete:
		return "archive any bot", tokenHighRisk
	case workflow.AgentTokenBotUnarchive:
		return "bring back any archived bot", tokenHighRisk
	case workflow.AgentTokenRoutineEdit:
		return pick("change the routines of any bot", "change the routines of a bot"), tokenRisky
	case workflow.AgentTokenModelGroupEdit:
		return pick("change any model group", "change a model group"), tokenRisky
	case workflow.AgentTokenPlanEdit:
		return pick("turn any provider’s plan on or off", "turn a provider’s plan on or off"), tokenRisky
	case workflow.AgentTokenProposalApprove:
		return "approve proposed runs", tokenHighRisk
	case workflow.AgentTokenProposalApprovePrivileged:
		return pick("approve changes to workflows and bots", "approve changes to workflows"), tokenHighRisk
	case workflow.AgentTokenProposalAutoApprove:
		return "start the runs it proposes itself", tokenHighRisk
	case workflow.AgentTokenProposalAutoApprovePrivileged:
		return "make the workflow changes it proposes itself", tokenHighRisk
	case workflow.AgentTokenProposalReject:
		return "reject proposals", ""
	case workflow.AgentTokenProposalEdit:
		return "rewrite proposals", ""
	case workflow.AgentTokenProposalWithdraw:
		return "withdraw proposals", ""
	}
	return "", ""
}

// neverForSessions reports whether the server refuses action to a bot's own agent session.
func neverForSessions(action string) bool {
	return slices.Contains([]string{workflow.AgentTokenCreate, workflow.AgentTokenBotEdit, workflow.AgentTokenBotDelete, workflow.AgentTokenBotUnarchive}, action) || workflow.IsSettingsAction(action)
}

// agentTokenText is what a known action allows at scope.
func agentTokenText(action, scope string, session bool) string {
	runs := map[string]string{
		workflow.AgentTokenScopeAll: "any run", workflow.AgentTokenScopeRepo: "any run that works in that repository",
		workflow.AgentTokenScopeWorkflows: "any run of those workflows", workflow.AgentTokenScopeWorkflow: "any run of that workflow",
		workflow.AgentTokenScopeRun: "that one run",
	}[scope]
	proposals := map[string]string{
		workflow.AgentTokenScopeAll: "any workflow or bot", workflow.AgentTokenScopeRepo: "work in that repository",
		workflow.AgentTokenScopeWorkflows: "those workflows", workflow.AgentTokenScopeWorkflow: "that workflow",
	}[scope]
	all := scope == workflow.AgentTokenScopeAll
	const (
		needsAll    = "Works only with the scope “Anywhere in your account”: the server refuses it with a narrower one."
		noProposals = "Covers nothing here: a scope of one run reaches no proposal."
	)
	if proposals == "" && slices.Contains(workflow.AgentTokenProposalActions, action) {
		return noProposals
	}
	if session && neverForSessions(action) {
		return "Does nothing here: the server never lets a bot’s own session carry it."
	}
	if workflow.IsSettingsAction(action) != workflow.IsSettingsScope(scope) && !all {
		return "Does not go with this scope: the server refuses it."
	}
	switch action {
	case workflow.AgentTokenRoutineEdit:
		which := map[bool]string{true: "Reaches every bot, the primary one too, but only its routines.", false: "Reaches that one bot, and only its routines."}[all]
		return which + " It can " + botPowers(action) + ", without asking you. A routine’s gate command runs on its computer. It cannot choose which routines post to the main chat."
	case workflow.AgentTokenModelGroupEdit:
		if all {
			return "Makes, changes and deletes model groups without asking you, so it chooses which models your runs and bots use."
		}
		return "Changes the name and models of that one group, or deletes it, without asking you, so it chooses which models the runs and bots that use it get."
	case workflow.AgentTokenPlanEdit:
		return "Turns agents of " + map[bool]string{true: "any provider", false: "that one provider"}[all] + " on or off for this whole server, without asking you. Off, what waits to start with it is refused."
	case workflow.AgentTokenApprove:
		return "Approves a sign-off step of " + runs + " in your place, so the run goes on. It can have the run land after another one. It cannot approve one that asks you for secrets or a credential, or about money, something destructive or security."
	case workflow.AgentTokenDeny:
		return "Refuses a question or sign-off from " + runs + ". The run is told not to do what it asked. It cannot refuse one that asks you for secrets or a credential, or about money, something destructive or security."
	case workflow.AgentTokenInput:
		s := "Answers questions from " + runs + " and sends it more instructions while it works. It cannot answer when a run asks you for secrets or a credential, or about money, something destructive or security. It cannot approve a sign-off that needs your explicit approval, but at an ordinary sign-off step the run may take its answer as the go-ahead."
		if all && !session {
			s += " It also reaches every bot. It can " + botPowers(action) + "."
		}
		return s
	case workflow.AgentTokenLaunch:
		which, cancels := "that workflow", "the runs it started"
		if scope == workflow.AgentTokenScopeWorkflows {
			which = "those workflows"
		}
		if session {
			cancels = "the runs this bot owns"
		}
		if scope != workflow.AgentTokenScopeWorkflow && scope != workflow.AgentTokenScopeWorkflows {
			return "Works only with named workflows: the server refuses it with this scope."
		}
		return "Starts runs of " + which + " with its own instructions, without asking you each time. It can also cancel " + cancels + "."
	case workflow.AgentTokenCreate:
		s := "Makes new workflows, whatever the scope. They start nothing by themselves and have no email, voice memo or API trigger."
		if scope == workflow.AgentTokenScopeRepo {
			s += " If you also grant proposal-auto-approve, the agent can start them in that repository."
		}
		if all && !session {
			s += " With bots, except the primary one, it can " + botPowers(action) + "."
		}
		return s
	case workflow.AgentTokenBotEdit:
		if !all {
			return needsAll
		}
		return "Reaches every bot, the primary one too. It can " + botPowers(action) + ". It cannot change your standing rules for bots."
	case workflow.AgentTokenBotDelete:
		if !all {
			return needsAll
		}
		return "Reaches every bot, the primary one too. It can " + botPowers(action) + ": the bot stops until you bring it back, and its history stays readable."
	case workflow.AgentTokenBotUnarchive:
		if !all {
			return needsAll
		}
		return "Reaches every archived bot. It can " + botPowers(action) + ", with its chat, files, settings and routines. It gives back no goals and no access."
	case workflow.AgentTokenProposalApprove:
		of := map[string]string{workflow.AgentTokenScopeAll: "a run of any workflow", workflow.AgentTokenScopeRepo: "a run in that repository"}[scope]
		if of == "" {
			of = "a run of " + proposals
		}
		return "Approves a waiting proposal to start " + of + ", and the run starts. Never a proposal it filed or edited itself, one that Intelligence cannot say who filed, or one that asks you for secrets."
	case workflow.AgentTokenProposalApprovePrivileged:
		never := " Never one it filed or edited itself."
		switch {
		case all && session:
			return "Also approves proposals that create, change or delete any workflow. Never a bot." + never
		case all:
			return "Also approves proposals that create, change or delete any workflow or bot. Never one it filed or edited itself, or one that lets a bot send emergency notices. Your standing rules for bots stay yours to change."
		case scope == workflow.AgentTokenScopeRepo:
			return "Also approves proposals that create, change or delete a workflow that works only in that repository." + never
		}
		return "Also approves proposals that change or delete " + proposals + "." + never
	case workflow.AgentTokenProposalAutoApprove, workflow.AgentTokenProposalAutoApprovePrivileged:
		if all {
			return "Works only for one repository or named workflows: the server refuses it with this scope."
		}
		if action == workflow.AgentTokenProposalAutoApprovePrivileged {
			what := "change or delete " + proposals
			if scope == workflow.AgentTokenScopeRepo {
				what = "create, change or delete a workflow that works only in that repository"
			}
			return "Its own proposals to " + what + " are made at once, without asking you. You can undo each. Never one that changes where the workflow works, what starts it, its secrets and data, or a sign-off."
		}
		of := "a run of " + proposals
		if scope == workflow.AgentTokenScopeRepo {
			of = "a run in that repository"
		}
		return "Its own proposals to start " + of + " start at once, without asking you. Each stays on record with this token. Never one that asks you for secrets or picks its own computer."
	case workflow.AgentTokenProposalReject:
		return "Rejects a waiting proposal for " + proposals + ", with a reason you can read."
	case workflow.AgentTokenProposalEdit:
		return "Rewrites a waiting proposal for " + proposals + ": its summary, instructions, repository or the change it makes. You see the new version, and an earlier approval no longer counts."
	case workflow.AgentTokenProposalWithdraw:
		return "Withdraws a waiting proposal for " + proposals + ", not only its own, with a reason you can read."
	}
	return ""
}

// agentTokenUseWords is a recorded use (audit.permission): what it did, and what it
// tried to do when refused, each before the name of what it touched.
var agentTokenUseWords = map[string]struct{ Did, Try, On string }{
	workflow.AgentTokenApprove:  {"Approved the sign-off of", "approve the sign-off of", "run"},
	workflow.AgentTokenDeny:     {"Refused what was asked by", "refuse what was asked by", "run"},
	"reply":                     {"Answered", "answer", "run"},
	workflow.AgentTokenInput:    {"Sent instructions to", "send instructions to", "run"},
	workflow.AgentTokenEscalate: {"Passed to you the question of", "pass to you the question of", "run"},
	workflow.AgentTokenCancel:   {"Canceled", "cancel", "run"},
	workflow.AgentTokenRaiseCap: {"Raised the token cap of", "raise the token cap of", "run"},
	workflow.AgentTokenHand:     {"Gave a bot the questions of", "give a bot the questions of", "run"},
	workflow.AgentTokenLaunch:   {"Started", "start a run of", "launch"},
	workflow.AgentTokenCreate:   {"Made the workflow", "make a workflow", "workflow"},

	workflow.AgentTokenProposalApprove:  {"Approved the proposal", "approve the proposal", "proposal"},
	workflow.AgentTokenProposalReject:   {"Rejected the proposal", "reject the proposal", "proposal"},
	workflow.AgentTokenProposalEdit:     {"Rewrote the proposal", "rewrite the proposal", "proposal"},
	workflow.AgentTokenProposalWithdraw: {"Withdrew the proposal", "withdraw the proposal", "proposal"},
	"proposal-pass":                     {"Passed to you the proposal", "pass to you the proposal", "proposal"},
	workflow.AgentTokenPropose:          {"", "make a change with its token alone", ""},

	workflow.AgentTokenProposalAutoApprove:           {"Started what it proposed in", "start what it proposed in", "proposal"},
	workflow.AgentTokenProposalAutoApprovePrivileged: {"Made the change it proposed in", "make the change it proposed in", "proposal"},
	workflow.AgentTokenRoutineEdit:                   {"Changed a routine", "change a routine", "proposal"},
	workflow.AgentTokenModelGroupEdit:                {"Changed a model group", "change a model group", "proposal"},
	workflow.AgentTokenPlanEdit:                      {"Changed a provider’s plan", "change a provider’s plan", "proposal"},

	bot.ActionBotCreate:          {"Made the bot", "make a bot", "bot"},
	bot.ActionBotUpdate:          {"Changed the bot", "change the bot", "bot"},
	bot.ActionBotDelete:          {"Archived the bot", "archive the bot", "bot"},
	bot.ActionBotUnarchive:       {"Brought back the bot", "bring back the bot", "bot"},
	bot.ActionBotFilePut:         {"Wrote a file of", "write a file of", "bot"},
	bot.ActionBotFileDelete:      {"Deleted a file of", "delete a file of", "bot"},
	bot.ActionBotRoutineCreate:   {"Added a routine to", "add a routine to", "bot"},
	bot.ActionBotRoutineUpdate:   {"Changed a routine of", "change a routine of", "bot"},
	bot.ActionBotRoutineDelete:   {"Deleted a routine of", "delete a routine of", "bot"},
	bot.ActionBotMessage:         {"Messaged or set a goal for", "message or set a goal for", "bot"},
	bot.ActionBotThread:          {"Opened a thread with", "open a thread with", "bot"},
	bot.ActionBotRoutineRun:      {"Ran a routine of", "run a routine of", "bot"},
	bot.ActionBotTurnCancel:      {"Canceled a turn of", "cancel a turn of", "bot"},
	bot.ActionBotTurnRetry:       {"Retried a turn of", "retry a turn of", "bot"},
	bot.ActionBotReflect:         {"Started a look back by", "start a look back by", "bot"},
	bot.ActionBotGateTest:        {"Tested a gate of", "test a gate of", "bot"},
	bot.ActionBotGateTestCommand: {"Ran a gate command on", "run a gate command on", "bot"},
	bot.ActionBotHostTurns:       {"Said whether bots may run on one of your computers", "say whether bots may run on one of your computers", ""},
	bot.ActionBotOwnerRulesEdit:  {"Changed your standing rules for bots", "change your standing rules for bots", ""},
	bot.ActionBotOwnerRulesRead:  {"Read your standing rules for bots", "read your standing rules for bots", ""},
}
