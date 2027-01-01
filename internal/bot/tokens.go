package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// What an agent approval token does to a bot, as audit.permission records it.
const (
	ActionBotCreate        = "bot_create"
	ActionBotUpdate        = "bot_update"
	ActionBotDelete        = "bot_delete"
	ActionBotUnarchive     = "bot_unarchive"
	ActionBotFilePut       = "bot_file_put"
	ActionBotFileDelete    = "bot_file_delete"
	ActionBotRoutineCreate = "bot_routine_create"
	ActionBotRoutineUpdate = "bot_routine_update"
	ActionBotRoutineDelete = "bot_routine_delete"
	ActionBotMessage       = "bot_message"
	ActionBotThread        = "bot_thread"
	ActionBotRoutineRun    = "bot_routine_run"
	ActionBotTurnCancel    = "bot_turn_cancel"
	ActionBotTurnRetry     = "bot_turn_retry"
	ActionBotReflect       = "bot_reflect"
	// ActionBotGateTest runs a routine's saved gate command once to see what it says (TestGate).
	ActionBotGateTest = "bot_gate_test"
	// ActionBotGateTestCommand runs a gate command of the caller's own once: as much as adding a
	// routine with that gate, so it needs what that needs.
	ActionBotGateTestCommand = "bot_gate_test_command"
	// ActionBotHostTurns says whether bots may run on a host (SetHostBotTurns): no one bot's.
	ActionBotHostTurns = "bot_host_turns"
	// ActionBotOwnerRulesEdit edits or reverts About you (owner_rules.go). No grant allows it (it is not
	// in TokenGrants): every bot is told it, so an agent's token never writes it. It names a refused attempt.
	ActionBotOwnerRulesEdit = "bot_owner_rules_edit"
	// ActionBotOwnerRulesRead reads it, which any token of scope all may; it names a refused attempt.
	ActionBotOwnerRulesRead = "bot_owner_rules_read"
)

// TokenGrants is which token actions (agent_approval_tokens.actions) allow each bot action: making
// a bot takes create; editing a bot, its files or routines (including the primary bot)
// takes bot_edit, or for its routines alone bot_routine_edit, and saying which hosts bots may run on takes bot_edit too;
// archiving a bot takes bot_delete and
// bringing one back bot_unarchive, neither of which gives the other; talking to it and running its routines takes
// launch or input, and having it reflect input or bot_edit.
var TokenGrants = map[string][]string{
	ActionBotCreate:          {"create"},
	ActionBotUpdate:          {"bot_edit"},
	ActionBotDelete:          {"bot_delete"},
	ActionBotUnarchive:       {"bot_unarchive"},
	ActionBotFilePut:         {"create", "bot_edit"},
	ActionBotFileDelete:      {"create", "bot_edit"},
	ActionBotRoutineCreate:   {"create", "bot_edit", "bot_routine_edit"},
	ActionBotRoutineUpdate:   {"bot_edit", "bot_routine_edit"},
	ActionBotRoutineDelete:   {"bot_edit", "bot_routine_edit"},
	ActionBotMessage:         {"launch", "input"},
	ActionBotThread:          {"launch", "input"},
	ActionBotRoutineRun:      {"launch", "input"},
	ActionBotTurnCancel:      {"launch", "input"},
	ActionBotTurnRetry:       {"launch", "input"},
	ActionBotReflect:         {"input", "bot_edit"},
	ActionBotGateTest:        {"launch", "input"},
	ActionBotGateTestCommand: {"create", "bot_edit"},
	ActionBotHostTurns:       {"bot_edit"},
}

// TokenAllows reports whether a token granted actions may do the bot action action.
func TokenAllows(actions []string, action string) bool {
	for _, need := range TokenGrants[action] {
		if slices.Contains(actions, need) {
			return true
		}
	}
	return false
}

// TokenLacks is the refusal of action to a token that TokenAllows does not let do it.
func TokenLacks(action string) *Error {
	return Refuse(403, "this agent approval token does not allow %s: it needs %s", audit.Words(action), audit.Words(strings.Join(TokenGrants[action], " or ")))
}

// TokenScopeAllows refuses a token whose scope is narrower than every run of the account (a
// repository, a workflow, a selection of workflows or one run): such a grant was for those runs
// only, and must not reach any bot. Bot actions need scope all.
func TokenScopeAllows(scope string) error {
	if scope != "all" {
		return forbidden("this agent approval token is scoped to %s; bot actions need a token with scope all", audit.Words(scope))
	}
	return nil
}

// TokenScopeReaches is TokenScopeAllows, but for a scope of one bot, which reaches that bot (value) alone. bot is
// "" while it is not known which one is meant: such a token is then checked once it is.
func TokenScopeReaches(scope, value, bot string) error {
	if scope != "bot" {
		return TokenScopeAllows(scope)
	}
	if bot != "" && bot != value {
		return forbidden("this agent approval token is for another bot's routines")
	}
	return nil
}

// mayChoosePosts refuses an agent's token the choice of what reaches a bot's main chat, unless it has bot_edit.
func mayChoosePosts(actor Actor, spec RoutineSpec, actions []string) error {
	if spec.PostsToMain != nil && actor.TokenID != "" && !slices.Contains(actions, "bot_edit") {
		return forbidden("only the owner or a token with bot_edit chooses which routines post to the main chat")
	}
	return nil
}

// tokenMayChange refuses an agent's change to b's files or routines when b is the primary bot,
// unless the owner explicitly granted bot_edit on the agent approval token.
func tokenMayChange(actor Actor, b Bot, actions []string) error {
	if actor.TokenID == "" || slices.Contains(actions, "bot_edit") {
		return nil
	}
	if b.Primary {
		return forbidden("%s is the primary bot: only the owner or a token with bot_edit changes its files and routines", b.Slug)
	}
	return nil
}

// checkToken, for an agent's actor in change or changeSettings, checks under the token's row lock that it is still
// live and allows action on botID ("": on no bot), counts the use in tx, and returns the token's granted actions. The
// caller records the use, with recordDirect or recordRoutine when it leaves a proposal, else with recordUse. For anyone
// else it does nothing.
func (s *Store) checkToken(ctx context.Context, tx pgx.Tx, account int64, actor Actor, action, botID string) ([]string, error) {
	if actor.TokenID == "" {
		return nil, nil
	}
	var status, scope, value string
	var actions []string
	var claimed, revoked, expires *time.Time
	err := tx.QueryRow(ctx, `SELECT status, coalesce(scope, ''), coalesce(scope_value, ''), coalesce(actions, '{}'), claimed_at, revoked_at, expires_at FROM agent_approval_tokens
		WHERE id = $1::uuid AND account_id = $2 FOR NO KEY UPDATE`, actor.TokenID, account).Scan(&status, &scope, &value, &actions, &claimed, &revoked, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	now := s.now()
	if status != "approved" || claimed == nil || revoked != nil || expires == nil || !expires.After(now) {
		return nil, ErrTokenInvalid
	}
	if err := TokenScopeReaches(scope, value, botID); err != nil {
		return nil, err
	}
	if !TokenAllows(actions, action) {
		return nil, TokenLacks(action)
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, actor.TokenID, now); err != nil {
		return nil, err
	}
	return actions, nil
}

// tokenUse is actor's use of its token for action on botID, as audit has it.
func (s *Store) tokenUse(account int64, actor Actor, action, botID string) audit.GrantUse {
	return audit.GrantUse{At: s.now(), Account: account, TokenID: actor.TokenID, Permission: action, AgentID: caller.Clean(actor.AgentID), BotID: botID}
}

// recordUse records the use that checkToken allowed, which left no proposal.
func (s *Store) recordUse(ctx context.Context, tx pgx.Tx, account int64, actor Actor, action, botID string) error {
	if actor.TokenID == "" {
		return nil
	}
	return audit.RecordUse(ctx, tx, s.tokenUse(account, actor, action, botID))
}

// useToken is checkToken and recordUse, for what leaves no proposal.
func (s *Store) useToken(ctx context.Context, tx pgx.Tx, account int64, actor Actor, action, botID string) error {
	if _, err := s.checkToken(ctx, tx, account, actor, action, botID); err != nil {
		return err
	}
	return s.recordUse(ctx, tx, account, actor, action, botID)
}

// SetHostBotTurns says, for actor, whether bots' turns may run on host, one of the account's (fleet.Registry.SetBotTurnsAllowed).
// The use of an agent's token is recorded with the change.
func (s *Store) SetHostBotTurns(ctx context.Context, account int64, actor Actor, host string, allowed bool) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := s.useToken(ctx, tx, account, actor, ActionBotHostTurns, ""); err != nil {
			return err
		}
		return fleet.SetBotTurnsAllowedTx(ctx, tx, host, allowed)
	})
}

// RecordTokenRefusal records that actor's token was refused action (on the account's bot ref,
// when it names one) and why, and returns err.
func (s *Store) RecordTokenRefusal(ctx context.Context, account int64, actor Actor, action, ref string, err error) error {
	if actor.TokenID == "" || errors.Is(err, ErrTokenInvalid) {
		return err
	}
	bot := ""
	if b, lerr := s.Get(ctx, account, ref); lerr == nil {
		bot = b.ID
	} else if uuidRe.MatchString(ref) { // an archived one
		if b, lerr := loadBotAny(ctx, s.DB, account, ref); lerr == nil {
			bot = b.ID
		}
	}
	use := s.tokenUse(account, actor, action, bot)
	use.Refusal = audit.ReasonOf(err)
	if lerr := audit.RecordUse(ctx, s.DB, use); lerr != nil {
		return errors.Join(err, lerr)
	}
	return err
}
