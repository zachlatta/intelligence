package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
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
		return "", "", bad("bot %s is %s, so it answers nothing", slug, audit.Words(status))
	}
	return id, slug, err
}

// handWithAgentToken gives run runID, which token t started, to the bot that ref names. Its questions and
// sign-offs then wait on that bot, as those of a run the bot started do, and no longer on Zach at once: an agent
// that may launch often may not answer. It gives nobody a permission. The bot answers only with the session Zach
// gave it, for what that covers; without one, or for what is Zach's alone, the run waits on Zach as before.
func (e *Engine) handWithAgentToken(ctx context.Context, t AgentToken, runID, ref, agentID string) error {
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, r, err := e.ownRunForToken(ctx, tx, t, runID, agentID, "give away")
		if err != nil {
			return err
		}
		var owner string
		if err := tx.QueryRow(ctx, `SELECT coalesce(nullif(owner_bot_slug, ''), owner_bot_id::text, '') FROM workflow_runs WHERE id = $1`, r.ID).Scan(&owner); err != nil {
			return err
		}
		switch {
		case owner != "":
			return conflict("this run already belongs to the bot %s", owner)
		case r.Status == Succeeded || r.Status == Failed || r.Status == Canceled:
			return conflict("this run is over (%s)", audit.Words(r.Status))
		}
		id, slug, err := liveBot(ctx, tx, cur.Account, ref)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET owner_bot_id = $2, owner_bot_slug = $3, updated_at = $4 WHERE id = $1`, r.ID, id, slug, e.Now()); err != nil {
			return err
		}
		actx := withAgentTokenActor(ctx, agentTokenActor{TokenID: cur.ID, AgentID: agentID})
		if err := e.event(actx, tx, r, "status", ptr(r.Step), nil, fmt.Sprintf("The agent that started this run gave it to the bot %s, which answers its questions and sign-offs.", slug)); err != nil {
			return err
		}
		if err := e.refreshActivity(ctx, tx, r); err != nil {
			return err
		}
		return e.usedAgentToken(ctx, tx, cur, r, AgentTokenHand, agentID)
	})
	return e.refusedAgentToken(ctx, t, AgentTokenHand, agentID, runID, err)
}
