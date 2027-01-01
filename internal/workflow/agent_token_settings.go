package workflow

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// The narrow grants for one bot's routines, one model group or one provider's plan (README, Agent approval
// tokens: Settings). Each has a scope of its own, which takes its action alone, so such a token reaches no run, no
// workflow and nothing else of the bot. With scope all the action covers every bot, group or provider. An agent
// files a change with its token (File, ProposeWithAgentToken), which applies it at once when the token covers it.

const (
	AgentTokenScopeBot        = "bot"         // one bot, by its id
	AgentTokenScopeModelGroup = "model_group" // one model group, by its id
	AgentTokenScopeProvider   = "provider"    // one provider, by its name

	AgentTokenRoutineEdit    = "bot_routine_edit" // add, change, pause, resume and delete routines
	AgentTokenModelGroupEdit = "model_group_edit" // change and delete a model group; with scope all, also make one
	AgentTokenPlanEdit       = "plan_edit"        // turn a provider's plan on and off

	// AgentTokenPropose is no action of a token: it names a refused attempt to file with a token alone what none of
	// these covers, whatever operation the agent gave it.
	AgentTokenPropose = "propose"
)

// settingsScopes is which scope, beside all, each of these actions goes with.
var settingsScopes = map[string]string{
	AgentTokenRoutineEdit: AgentTokenScopeBot, AgentTokenModelGroupEdit: AgentTokenScopeModelGroup, AgentTokenPlanEdit: AgentTokenScopeProvider,
}

// IsSettingsScope reports whether scope is one bot, model group or provider.
func IsSettingsScope(scope string) bool {
	return scope == AgentTokenScopeBot || scope == AgentTokenScopeModelGroup || scope == AgentTokenScopeProvider
}

// IsSettingsAction reports whether action is one of the grants for routines, model groups and plans.
func IsSettingsAction(action string) bool { return settingsScopes[action] != "" }

// checkSettingsShape refuses these actions with a scope they do not go with, and these scopes with another action.
func checkSettingsShape(scope string, actions []string) error {
	for _, a := range actions {
		want := settingsScopes[a]
		if want != "" && scope != AgentTokenScopeAll && scope != want {
			return bad("%s needs scope %s or all, not %s", a, want, scope)
		}
		if IsSettingsScope(scope) && want != scope {
			return bad("a %s scope takes no %s", scope, a)
		}
	}
	return nil
}

// settingsScopeValue is value as a token of scope keeps it: the id of a live bot or model group of account's that
// it names, by id or by slug or token; or a provider.
func settingsScopeValue(ctx context.Context, tx pgx.Tx, account int64, scope, value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", bad("a %s scope needs the one it is for", scope)
	}
	var id string
	var err error
	switch scope {
	case AgentTokenScopeBot:
		err = tx.QueryRow(ctx, `SELECT id::text FROM bots WHERE account_id = $1 AND deleted_at IS NULL AND (id::text = $2 OR slug = $2)`, account, value).Scan(&id)
	case AgentTokenScopeModelGroup:
		err = tx.QueryRow(ctx, `SELECT id::text FROM model_groups WHERE account_id = $1 AND deleted_at IS NULL AND (id::text = $2 OR token = $2 OR $2 = ANY(token_aliases))`, account, value).Scan(&id)
	default:
		return knownProviderTx(ctx, tx, account, value)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", bad("%s %s not found", strings.ReplaceAll(scope, "_", " "), value)
	}
	return id, err
}

// settingsActions are the token actions that allow proposals of op.
func settingsActions(op string) []string {
	switch {
	case IsRoutineOperation(op):
		return []string{AgentTokenRoutineEdit, AgentTokenBotEdit}
	case op == "plan_update":
		return []string{AgentTokenPlanEdit}
	case IsSettingsOperation(op):
		return []string{AgentTokenModelGroupEdit}
	}
	return nil
}

// preapproveSetting is the action of t that covers p, about a routine, a model group or a plan, or why none does.
func preapproveSetting(t AgentToken, p proposalRow) (string, error) {
	if t.BotID != "" {
		return "", forbidden("a bot's own session changes no routine, model group or plan")
	}
	needs := settingsActions(p.op)
	grant := ""
	for _, a := range needs {
		if grant == "" && t.HasAction(a) {
			grant = a
		}
	}
	if grant == "" {
		return "", forbidden("this agent approval token does not allow %s (it allows %s): it needs %s", audit.Words(p.op), t.allows(), audit.Words(strings.Join(needs, " or ")))
	}
	if t.Scope != AgentTokenScopeAll {
		on := targetObjectID(p.op, p.before)
		if IsRoutineOperation(p.op) {
			on = *p.bid
		}
		if on == "" || on != t.ScopeValue {
			return "", forbidden("this change is outside the agent approval token's scope (%s)", AgentTokenScopeLabel(t.Scope, t.ScopeValue))
		}
	}
	return grant, nil
}

// ProposeWithAgentToken files r with token t alone, for a change to a routine, a model group or a plan: applied at
// once when t covers exactly that, else refused, with nothing filed (File).
func (e *Engine) ProposeWithAgentToken(ctx context.Context, t AgentToken, r ProposalRequest, agentID string) (Filing, error) {
	if settingsActions(r.Operation) == nil {
		return Filing{}, e.recordAgentTokenProposalRefusal(ctx, t, AgentTokenPropose, agentID, "", "",
			bad("a token alone files only changes to a bot's routines, a model group or a provider's plan, not %q: propose it with the host's key too (%s)", r.Operation, audit.Words(AgentTokenHeader)), "")
	}
	claimed := true
	r.AutoApprove = &claimed
	name, _ := e.tokenCaller(ctx, agentID) // File refuses one that names nobody
	return e.File(WithProposalFilerAgent(ctx, name), t.Account, "host:"+t.RequestedHost, r, Preapproval{Token: t, AgentID: agentID})
}
