package workflow

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// The lock order of every change to a bot, made directly (internal/bot) or by a proposal, and of every use of an agent
// token. Each takes what it needs of these, in this order, and never goes back:
//
//  1. agent token rows, by id: the acting token, and the sessions of a bot that is archived, which end with it;
//  2. the account row, for a proposal and for anything that may touch a second bot (the primary title) or a bot's name;
//  3. the bot row;
//  4. what is the bot's: its files, routines, turns and goals.
//
// A foreign key counts too: a record that names a token or bot takes a share of its row. So a direct change locks its
// token first, though it checks it later, and a change to a routine or a turn first takes a share of its bot.

// LockForBotChange takes the first two for a direct change to a bot: the token tokenID ("" for none), the sessions of
// bot archived (its id or slug, "" for none), and the account.
func LockForBotChange(ctx context.Context, tx pgx.Tx, account int64, tokenID, archived string) error {
	if err := lockAgentTokens(ctx, tx, account, tokenID, archived); err != nil {
		return err
	}
	return lockWorkflowAccount(ctx, tx, account)
}

// LockAgentToken takes the first alone, for a change to one bot's files, routines, chat, goals or turns.
func LockAgentToken(ctx context.Context, tx pgx.Tx, account int64, tokenID string) error {
	return lockAgentTokens(ctx, tx, account, tokenID, "")
}

const lockAgentTokensSQL = `SELECT id FROM agent_approval_tokens WHERE account_id = $1 AND (id = $2 OR
	bot_id = ANY ($3::uuid[]) AND status IN ('pending', 'approved') AND revoked_at IS NULL) ORDER BY id FOR NO KEY UPDATE`

// lockAgentTokens locks token tokenID and the sessions and requests of bot (its id or slug) that have not ended. It
// checks nothing: a token that is gone or over is refused where it is used.
func lockAgentTokens(ctx context.Context, tx pgx.Tx, account int64, tokenID, bot string) error {
	var bots []string
	if bot != "" {
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(id::text), '{}') FROM bots
			WHERE account_id = $1 AND (id::text = lower($2) OR slug = $2 AND deleted_at IS NULL)`, account, bot).Scan(&bots); err != nil {
			return err
		}
	}
	return lockTokensOf(ctx, tx, account, tokenID, bots)
}

func lockTokensOf(ctx context.Context, tx pgx.Tx, account int64, tokenID string, bots []string) error {
	if !uuidRe.MatchString(tokenID) {
		tokenID = ""
	}
	if tokenID == "" && len(bots) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, lockAgentTokensSQL, account, nullableUUID(tokenID), bots)
	return err
}

// lockSessionsOfProposal is lockAgentTokens for a decision on proposal id with token tokenID ("" for none), which may
// archive the proposal's bot: by applying a bot_delete, or undoing what made or brought back the bot.
func lockSessionsOfProposal(ctx context.Context, tx pgx.Tx, account int64, tokenID, id string) error {
	var bots []string
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(bot_id::text), '{}') FROM workflow_proposals
		WHERE id = $1 AND account_id = $2 AND bot_id IS NOT NULL AND operation IN ('bot_create', 'bot_delete', 'bot_unarchive')`, id, account).Scan(&bots); err != nil {
		return err
	}
	return lockTokensOf(ctx, tx, account, tokenID, bots)
}

// lockSessionsBeside is lockAgentTokens for approving token id: when that is a bot's session, the one before it ends.
func lockSessionsBeside(ctx context.Context, tx pgx.Tx, account int64, id string) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	var bots []string
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(bot_id::text), '{}') FROM agent_approval_tokens
		WHERE id = $1 AND account_id = $2 AND bot_id IS NOT NULL`, id, account).Scan(&bots); err != nil {
		return err
	}
	return lockTokensOf(ctx, tx, account, id, bots)
}
