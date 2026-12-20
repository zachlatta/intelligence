package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What an agent approval token does to a bot, as agent_approval_token_uses.action records it.
const (
	ActionBotCreate        = "bot_create"
	ActionBotFilePut       = "bot_file_put"
	ActionBotFileDelete    = "bot_file_delete"
	ActionBotRoutineCreate = "bot_routine_create"
	ActionBotMessage       = "bot_message"
	ActionBotThread        = "bot_thread"
	ActionBotRoutineRun    = "bot_routine_run"
	ActionBotTurnCancel    = "bot_turn_cancel"
)

// TokenGrants is which token actions (agent_approval_tokens.actions) allow each bot action: making
// and changing a bot's definition, files and routines takes create; talking to it and running
// its routines takes launch or input.
var TokenGrants = map[string][]string{
	ActionBotCreate:        {"create"},
	ActionBotFilePut:       {"create"},
	ActionBotFileDelete:    {"create"},
	ActionBotRoutineCreate: {"create"},
	ActionBotMessage:       {"launch", "input"},
	ActionBotThread:        {"launch", "input"},
	ActionBotRoutineRun:    {"launch", "input"},
	ActionBotTurnCancel:    {"launch", "input"},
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

// useToken, for an agent's actor, checks under the token's row lock that it is still live and
// allows action, and records the use on botID in agent_approval_token_uses, in tx. For anyone
// else it does nothing.
func (s *Store) useToken(ctx context.Context, tx pgx.Tx, account int64, actor Actor, action, botID string) error {
	if actor.TokenID == "" {
		return nil
	}
	var status string
	var actions []string
	var claimed, revoked, expires *time.Time
	err := tx.QueryRow(ctx, `SELECT status, coalesce(actions, '{}'), claimed_at, revoked_at, expires_at FROM agent_approval_tokens
		WHERE id = $1::uuid AND account_id = $2 FOR UPDATE`, actor.TokenID, account).Scan(&status, &actions, &claimed, &revoked, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrTokenInvalid
	}
	if err != nil {
		return err
	}
	now := s.now()
	if status != "approved" || claimed == nil || revoked != nil || expires == nil || !expires.After(now) {
		return ErrTokenInvalid
	}
	if !TokenAllows(actions, action) {
		return forbidden("this agent approval token does not allow %s: it needs %s", action, strings.Join(TokenGrants[action], " or "))
	}
	if _, err := tx.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, bot_id, action, agent_id, at, allowed)
		VALUES ($1, $2, $3, $4, $5, $6, true)`, actor.TokenID, account, botID, action, cleanAgentID(actor.AgentID), now); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, actor.TokenID, now)
	return err
}

// RecordTokenRefusal records that actor's token was refused action (on the account's bot ref,
// when it names one) and why, and returns err.
func (s *Store) RecordTokenRefusal(ctx context.Context, account int64, actor Actor, action, ref string, err error) error {
	if actor.TokenID == "" || errors.Is(err, ErrTokenInvalid) {
		return err
	}
	var botRef any
	if b, lerr := s.Get(ctx, account, ref); lerr == nil {
		botRef = b.ID
	}
	why := err.Error()
	if len(why) > 500 {
		why = why[:500]
	}
	if _, lerr := s.DB.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, bot_id, action, agent_id, at, allowed, refusal)
		VALUES ($1, $2, $3, $4, $5, $6, false, $7)`, actor.TokenID, account, botRef, action, cleanAgentID(actor.AgentID), s.now(), why); lerr != nil {
		return errors.Join(err, lerr)
	}
	return err
}

// cleanAgentID is the PASEO_AGENT_ID an agent named, or "" when it is not one line of at most
// 200 characters.
func cleanAgentID(agentID string) string {
	agentID = strings.TrimSpace(agentID)
	if len(agentID) > 200 || strings.ContainsAny(agentID, "\r\n\x00") {
		return ""
	}
	return agentID
}
