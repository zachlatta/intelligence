package workflow

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Bot agent sessions (README, Bots: Agent sessions): a bot asks the owner, from one of its turns,
// for an agent approval token of its own, so it can approve, deny, answer, give input to and
// launch workflow runs itself, within the scope, actions and lifetime the owner grants on
// /agent-tokens, as any agent's token. The token belongs to the bot (agent_approval_tokens.bot_id),
// not to an agent on a host: it is never claimed or shown to anyone, approving it makes it live
// at once, and only the bot's own running turns use it, through /api/bot-turns/{id}/.... A bot
// holds one session at a time: approving a new one revokes the one before it; archiving the bot
// revokes its session and denies a request still waiting (bot.Store.Delete).

// ErrNoBotAgentSession is a bot's turn acting on runs without a live agent session.
var ErrNoBotAgentSession error = audit.Words("this bot has no live agent session: ask the owner for one with intelligence bot session request, and wait for the approval")

// BotSessionAgentID is the agent a bot's session acts as, in its uses and the runs it touches.
func BotSessionAgentID(slug string) string { return "bot:" + slug }

type botTurnKey struct{}

// WithBotTurn marks ctx as bot turn turnID acting with its bot's session, so each use it records
// names the turn (audit.turn_id).
func WithBotTurn(ctx context.Context, turnID string) context.Context {
	return context.WithValue(ctx, botTurnKey{}, turnID)
}

// botTurnOf is the bot turn ctx acts for, or nil (SQL NULL).
func botTurnOf(ctx context.Context) any {
	if id, ok := ctx.Value(botTurnKey{}).(string); ok && uuidRe.MatchString(id) {
		return id
	}
	return nil
}

// botTurnID is botTurnOf as text, "" for none.
func botTurnID(ctx context.Context) string {
	id, _ := botTurnOf(ctx).(string)
	return id
}

// RequestBotAgentSession records bot botID's request, from its turn on host, for an agent session
// shaped as req. It is refused while the bot has a request still waiting for the owner, and for
// create: a bot's session manages runs, it does not make workflows. No claim secret is handed
// out: the session is live once the owner approves it, and the thread of the turn that ctx acts for
// (WithBotTurn) is told of the decision (TellAskers).
func (e *Engine) RequestBotAgentSession(ctx context.Context, account int64, host, botID string, req AgentTokenRequest) (AgentToken, error) {
	now := e.Now().UTC()
	ttl, reason, err := checkAgentTokenAsk(req, now)
	if err != nil {
		return AgentToken{}, err
	}
	// The claim hash is of a secret no one keeps, so the request can never be claimed (and
	// ClaimAgentToken refuses a bot's session before it looks).
	secret, err := RandomSecret("iaptc_")
	if err != nil {
		return AgentToken{}, err
	}
	var out AgentToken
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var slug string
		// Leave the key alone: a notice about the bot, which references it, would wait for this.
		err := tx.QueryRow(ctx, `SELECT slug FROM bots WHERE id = $1 AND account_id = $2 AND deleted_at IS NULL FOR NO KEY UPDATE`, botID, account).Scan(&slug)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var waiting string
		err = tx.QueryRow(ctx, `SELECT id::text FROM agent_approval_tokens WHERE bot_id = $1 AND status = 'pending' AND request_expires_at > $2
			ORDER BY created_at DESC LIMIT 1`, botID, now).Scan(&waiting)
		if err == nil {
			return conflict("this bot's agent session request %s is still waiting for the owner: send them its link instead of asking again", waiting)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := accessStillAsks(ctx, tx, account, botID, req, now); err != nil {
			return err
		}
		shape, err := normalizeAgentTokenShape(ctx, tx, account, req.Scope, req.ScopeValue, req.Workflows, req.Actions, req.LaunchRepos)
		if err != nil {
			return err
		}
		if slices.Contains(shape.actions, AgentTokenCreate) || slices.ContainsFunc(shape.actions, managesBots) || slices.ContainsFunc(shape.actions, IsSettingsAction) {
			return bad("a bot's agent session manages runs and proposals; it does not create workflows, or edit, delete or bring back bots directly: leave create, bot_edit, bot_delete, bot_unarchive, bot_routine_edit, model_group_edit and plan_edit out (a bot changes its own routines without any)")
		}
		out, err = scanAgentToken(tx.QueryRow(ctx, `INSERT INTO agent_approval_tokens
			(account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value,
			 requested_actions, requested_ttl_seconds, claim_hash, created_at, request_expires_at,
			 requested_workflow_ids, requested_launch_repos, bot_id, requested_bot_turn_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::uuid[], $13, $14, $15)
			RETURNING `+agentTokenColumns,
			account, host, BotSessionAgentID(slug), reason, shape.scope, shape.value, shape.actions, ttl, hashSecret(secret), now,
			now.Add(AgentTokenRequestTTL), shape.workflows, shape.launchRepos, botID, botTurnOf(ctx)))
		if err != nil {
			return err
		}
		return auditAgentToken(ctx, tx, out, "agent_token.request", now, map[string]any{
			"scope": out.RequestedScope, "actions": out.RequestedActions, "ttl_seconds": out.RequestedTTLSeconds,
		})
	})
	return out, err
}

// startBotAgentSessionTx makes bot session t, just approved, live: it is claimed now with a token
// no one keeps (so no bearer secret exists for it), and the bot's earlier live session is revoked.
// An archived bot's session, or one granted create, is refused.
func startBotAgentSessionTx(ctx context.Context, tx pgx.Tx, t AgentToken, now time.Time) (AgentToken, error) {
	if slices.Contains(t.Actions, AgentTokenCreate) || slices.ContainsFunc(t.Actions, managesBots) || slices.ContainsFunc(t.Actions, IsSettingsAction) {
		return t, bad("a bot's agent session does not create, edit or delete workflows or bots")
	}
	var live bool
	err := tx.QueryRow(ctx, `SELECT deleted_at IS NULL FROM bots WHERE id = $1 AND account_id = $2 FOR SHARE`, t.BotID, t.Account).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return t, conflict("the bot that asked for this agent session is archived")
	}
	if err != nil {
		return t, err
	}
	unkept, err := RandomSecret(AgentTokenPrefix)
	if err != nil {
		return t, err
	}
	if _, err := endAgentTokensTx(ctx, tx, "agent_token.revoke", now, "replaced", `UPDATE agent_approval_tokens SET revoked_at = $3, revoked_by = 'system', revoke_reason = $4
		WHERE bot_id = $1 AND id <> $2 AND status = 'approved' AND revoked_at IS NULL AND expires_at > $3`,
		t.BotID, t.ID, now, "replaced by the bot's agent session "+t.ID); err != nil {
		return t, err
	}
	return scanAgentToken(tx.QueryRow(ctx, `UPDATE agent_approval_tokens SET claimed_at = $2, token_hash = $3
		WHERE id = $1 RETURNING `+agentTokenColumns, t.ID, now, hashSecret(unkept)))
}

// liveBotSessionSQL is the live agent session of bot $1 of account $2 at $3.
const liveBotSessionSQL = `SELECT ` + agentTokenColumns + ` FROM agent_approval_tokens
		WHERE bot_id = $1 AND account_id = $2 AND status = 'approved' AND revoked_at IS NULL AND claimed_at IS NOT NULL AND expires_at > $3
		ORDER BY decided_at DESC LIMIT 1`

// BotAgentSession is bot botID's live agent session, or ErrNoBotAgentSession.
func (e *Engine) BotAgentSession(ctx context.Context, account int64, botID string) (AgentToken, error) {
	t, err := scanAgentToken(e.p.QueryRow(ctx, liveBotSessionSQL, botID, account, e.Now()))
	if errors.Is(err, ErrNotFound) {
		return t, ErrNoBotAgentSession
	}
	return t, err
}

// EndedBotAgentSession is bot botID's last approved agent session that expired or was revoked, for the log of
// what was tried under it; ErrNotFound when none did.
func (e *Engine) EndedBotAgentSession(ctx context.Context, account int64, botID string) (AgentToken, error) {
	return scanAgentToken(e.p.QueryRow(ctx, `SELECT `+agentTokenColumns+` FROM agent_approval_tokens
		WHERE bot_id = $1 AND account_id = $2 AND status = 'approved' AND (revoked_at IS NOT NULL OR expires_at <= $3)
		ORDER BY decided_at DESC, id DESC LIMIT 1`, botID, account, e.Now()))
}

// LatestBotAgentSession is bot botID's newest agent session or request, whatever its state, with
// its effective status (as agent_approval_token_status says it); ErrNotFound when it never asked.
func (e *Engine) LatestBotAgentSession(ctx context.Context, account int64, botID string) (AgentToken, string, error) {
	t, err := scanAgentToken(e.p.QueryRow(ctx, `SELECT `+agentTokenColumns+` FROM agent_approval_tokens
		WHERE bot_id = $1 AND account_id = $2 ORDER BY created_at DESC, id DESC LIMIT 1`, botID, account))
	if err != nil {
		return t, "", err
	}
	return t, AgentTokenEffectiveStatus(t, e.Now()), nil
}

// AgentTokenEffectiveStatus is t's state at now, as agent_approval_token_status.effective_status
// says it: pending, request_expired, denied, revoked, expired, approved (not claimed yet) or active.
func AgentTokenEffectiveStatus(t AgentToken, now time.Time) string {
	switch {
	case t.Status == "denied":
		return "denied"
	case t.Status == "pending" && !t.RequestExpiresAt.After(now):
		return "request_expired"
	case t.Status == "pending":
		return "pending"
	case t.RevokedAt != nil:
		return "revoked"
	case t.ExpiresAt == nil || !t.ExpiresAt.After(now):
		return "expired"
	case t.ClaimedAt == nil:
		return "approved"
	}
	return "active"
}

// EndBotAgentSession is bot botID giving up its agent session (by names the turn): its live
// session is revoked and a request still waiting is withdrawn (denied). A conflict when there is
// neither.
func (e *Engine) EndBotAgentSession(ctx context.Context, account int64, botID, by string) error {
	now := e.Now().UTC()
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockAgentTokens(ctx, tx, account, "", botID); err != nil {
			return err
		}
		revoked, err := endAgentTokensTx(ctx, tx, "agent_token.revoke", now, "given_up_by_bot", `UPDATE agent_approval_tokens SET revoked_at = $3, revoked_by = $4, revoke_reason = 'given up by the bot'
			WHERE bot_id = $1 AND account_id = $2 AND status = 'approved' AND revoked_at IS NULL AND expires_at > $3`, botID, account, now, by)
		if err != nil {
			return err
		}
		withdrawn, err := endAgentTokensTx(ctx, tx, "agent_token.withdraw", now, "given_up_by_bot", `UPDATE agent_approval_tokens SET status = 'denied', decided_at = $3, decided_by = $4,
			decision_note = 'withdrawn by the bot'
			WHERE bot_id = $1 AND account_id = $2 AND status = 'pending' AND request_expires_at > $3`, botID, account, now, by)
		if err != nil {
			return err
		}
		if revoked+withdrawn == 0 {
			return conflict("this bot has no live agent session or waiting request to give up")
		}
		return e.refreshBotWaitingRunsTx(ctx, tx, account, botID)
	})
}

// endAgentTokensTx runs update, which ends agent approval tokens or requests, and audits each one
// it ended as action. It returns how many.
func endAgentTokensTx(ctx context.Context, tx pgx.Tx, action string, now time.Time, reason, update string, args ...any) (int, error) {
	rows, err := tx.Query(ctx, update+` RETURNING `+agentTokenColumns, args...)
	if err != nil {
		return 0, err
	}
	ended, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AgentToken, error) { return scanAgentToken(row) })
	if err != nil {
		return 0, err
	}
	for _, t := range ended {
		if err := auditAgentToken(ctx, tx, t, action, now, map[string]any{"reason": reason}); err != nil {
			return 0, err
		}
	}
	return len(ended), nil
}

// auditAgentToken records action on t with its host, its bot and more. A change a bot's own turn
// makes (WithBotTurn) is the turn's.
func auditAgentToken(ctx context.Context, tx pgx.Tx, t AgentToken, action string, now time.Time, more map[string]any) error {
	summary := map[string]any{"host": t.RequestedHost}
	if t.BotID != "" {
		summary["bot_id"] = t.BotID
	}
	for k, v := range more {
		summary[k] = v
	}
	actor := audit.ActorFrom(ctx)
	if turn, ok := botTurnOf(ctx).(string); ok && turn != "" {
		actor.Kind, actor.ID = audit.ActorBotTurn, turn
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(t.Account), Actor: actor, Action: action,
		ObjectType: "agent_token", ObjectID: t.ID, Summary: summary,
	})
}
