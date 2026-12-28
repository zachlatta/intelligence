package bot

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// decisionWakeTx identifies a turn by its original system message. The
// association survives settlement, renames and changes of primary bot.
func decisionWakeTx(ctx context.Context, tx pgx.Tx, t Turn) (bool, error) {
	return oneShotWakeTx(ctx, tx, t, false)
}

// A stop may wait for a host or retry a start known to have failed.
// Once delivered it cannot be replayed by a provider or manual retry.
func oneShotWakeTx(ctx context.Context, tx pgx.Tx, t Turn, includeStops bool) (bool, error) {
	if t.Kind != "message" {
		return false, nil
	}
	var decision bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM bot_turns t JOIN workflow_proposal_routes d
 ON t.account_id=d.account_id AND t.trigger_message_id=d.wake_message_id
 WHERE t.id=$1) OR ($2 AND EXISTS (SELECT 1 FROM bot_turns WHERE id=$1 AND created_by=$3))`, t.ID, includeStops, ownerCancelAuthor).Scan(&decision)
	return decision, err
}

// A stale queued wake may still reach dispatch before the watchdog sees it.
// Bound host delivery as well, in case the start itself has to queue.
func decisionDeadlineTx(ctx context.Context, tx pgx.Tx, t Turn, now time.Time) (*time.Time, error) {
	var due time.Time
	err := tx.QueryRow(ctx, `SELECT least(w.due_at,s.expires_at,p.expires_at)
 FROM workflow_proposal_routes d JOIN workflow_proposal_bot_waits w USING(proposal_id,revision)
 JOIN workflow_proposal_status p ON p.id=d.proposal_id
 JOIN agent_approval_tokens s ON s.id=d.session_id
 JOIN bot_turns t ON t.account_id=d.account_id AND t.trigger_message_id=d.wake_message_id
 WHERE t.id=$1 AND w.bot_id=t.bot_id AND p.effective_status='pending'`, t.ID).Scan(&due)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !now.Before(due) {
		return nil, nil
	}
	return &due, err
}

// BuildPrompt clips chat history and long new messages. Give this one
// system message its normal envelope, inserting the full request only
// afterwards. PostgreSQL text cannot contain the NUL placeholder.
func decisionPrompt(in PromptInput) (string, string) {
	if len(in.Messages) != 1 || len(in.Messages[0].Body) <= messageBudget {
		return BuildPrompt(in)
	}
	msg := in.Messages[0]
	body := msg.Body
	msg.Body = "\x00"
	in.Messages = []Message{msg}
	system, turn := BuildPrompt(in)
	return system, strings.Replace(turn, msg.Body, body, 1)
}
