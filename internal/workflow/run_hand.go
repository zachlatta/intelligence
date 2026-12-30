package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// AgentTokenHand is the run action with which an agent gives a run that its approval token started to a bot.
const AgentTokenHand = "hand"

// liveBot is the bot of account that ref names, by slug (with or without an @) or id: one that is not deleted,
// archived or paused.
func liveBot(ctx context.Context, tx pgx.Tx, account int64, ref string) (id, slug string, err error) {
	ref = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ref), "@"))
	if ref == "" {
		return "", "", bad("name the bot to give the run to")
	}
	var status string
	err = tx.QueryRow(ctx, `SELECT id::text, slug, status FROM bots WHERE account_id = $1 AND deleted_at IS NULL AND (slug = $2 OR id::text = $2)`, account, ref).Scan(&id, &slug, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", bad("no bot %q in this account", ref)
	}
	if err == nil && status != "active" {
		return "", "", bad("bot %s is %s, so it answers nothing", slug, status)
	}
	return id, slug, err
}

// handWithAgentToken gives run runID, which token t started, to the bot that ref names. Its questions and
// sign-offs then wait on that bot, as those of a run the bot started do, and no longer on Zach at once: an agent
// that may launch often may not answer. It gives nobody a permission. The bot answers only with the session Zach
// gave it, for what that covers; without one, or for what is Zach's alone, the run waits on Zach as before.
func (e *Engine) handWithAgentToken(ctx context.Context, t AgentToken, runID, ref, agentID string) error {
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		if !cur.HasAction(AgentTokenLaunch) {
			return forbidden("this agent approval token does not allow %s (needed to give a run it started to a bot; it allows %s)", AgentTokenLaunch, strings.Join(cur.Actions, ", "))
		}
		r, err := e.lockQueueAndRun(ctx, tx, cur.Account, runID)
		if err != nil {
			return err
		}
		if err := r.checkAgentInput(agentID); err != nil {
			return err
		}
		var owner, token string
		if err := tx.QueryRow(ctx, `SELECT coalesce(nullif(owner_bot_slug, ''), owner_bot_id::text, ''), coalesce(agent_token_id::text, '') FROM workflow_runs WHERE id = $1`, r.ID).Scan(&owner, &token); err != nil {
			return err
		}
		switch {
		case token != cur.ID || cur.BotID != "":
			return forbidden("this agent approval token can only give away runs it started")
		case owner != "":
			return conflict("this run already belongs to the bot %s", owner)
		case r.Status == Succeeded || r.Status == Failed || r.Status == Canceled:
			return conflict("this run is over (%s)", r.Status)
		}
		id, slug, err := liveBot(ctx, tx, cur.Account, ref)
		if err != nil {
			return err
		}
		now := e.Now()
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET owner_bot_id = $2, owner_bot_slug = $3, updated_at = $4 WHERE id = $1`, r.ID, id, slug, now); err != nil {
			return err
		}
		actx := withAgentTokenActor(ctx, agentTokenActor{TokenID: cur.ID, AgentID: agentID})
		if err := e.event(actx, tx, r, "status", ptr(r.Step), nil, fmt.Sprintf("The agent that started this run gave it to the bot %s, which answers its questions and sign-offs.", slug)); err != nil {
			return err
		}
		if err := e.refreshActivity(ctx, tx, r); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, workflow_id, action, agent_id, at, allowed, bot_turn_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)`, cur.ID, cur.Account, r.ID, r.WorkflowID, AgentTokenHand, agentID, now, botTurnOf(ctx))
		return err
	})
	if err != nil {
		var runRef, wfRef any
		if uuidRe.MatchString(runID) {
			var wf string
			if qerr := e.p.QueryRow(ctx, `SELECT workflow_id::text FROM workflow_runs WHERE id = $1 AND account_id = $2`, runID, t.Account).Scan(&wf); qerr == nil {
				runRef, wfRef = runID, wf
			}
		}
		return e.recordAgentTokenRefusal(ctx, t, AgentTokenHand, agentID, runRef, wfRef, "", err, "no such run in this account")
	}
	return nil
}
