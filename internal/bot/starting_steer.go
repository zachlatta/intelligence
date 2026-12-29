package bot

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Record successful startup sends at the first answer, even if the result
// listener has not run yet. The caller holds the turn lock. Lock the commands
// before testing success so a concurrent result falls on one side of the
// answer or the other, even if their timestamps are identical.
func recordAnsweredSteersTx(ctx context.Context, tx pgx.Tx, t Turn, now time.Time) error {
	if t.Kind != "message" || t.Replied || t.Held || t.Outcome != "" {
		return nil
	}
	_, err := tx.Exec(ctx, `WITH sends AS MATERIALIZED (
			SELECT c.id, c.status, c.finished_at FROM commands c
			JOIN bot_turns t ON t.start_command_id::text=c.args->>'afterCommand'
			WHERE t.id=$1 AND c.kind='send_message' AND c.id IN (
				SELECT steer_command_id FROM bot_messages WHERE turn_id=$1 AND steer_command_id IS NOT NULL AND steered_at IS NULL)
			FOR SHARE OF c)
		UPDATE bot_messages m SET steered_at=coalesce(s.finished_at,$2)
		FROM sends s WHERE m.turn_id=$1 AND m.steer_command_id=s.id AND m.steered_at IS NULL AND s.status='succeeded'`, t.ID, now)
	return err
}

// A request can end while its start or send is in flight. Lock the batch
// and detach closed inputs without moving them off their original turn.
// Use the same input and run-outcome rules as prompt dispatch.
func steerInputsTx(ctx context.Context, tx pgx.Tx, command, turn string) ([]Message, error) {
	rows, err := tx.Query(ctx, `WITH batch AS MATERIALIZED (
			SELECT m.*, m.role='user' AND `+messageInputSQL+` AS wanted
			FROM bot_messages m WHERE steer_command_id=$1 AND steered_at IS NULL
			  AND ($2='' OR turn_id=nullif($2,'')::uuid) ORDER BY id FOR UPDATE
		), detached AS (
			UPDATE bot_messages SET steer_command_id=NULL WHERE id IN (SELECT id FROM batch WHERE NOT wanted)
		)
		SELECT id, origin_class, author, `+inputBodySQL+`, created_at, coalesce(asked_message_id,0), coalesce(copy_of_message_id,0)
		FROM batch m WHERE wanted ORDER BY id`, command, turn)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Message, error) {
		var m Message
		return m, r.Scan(&m.ID, &m.Origin, &m.Author, &m.Body, &m.CreatedAt, &m.askedID, &m.copyOf)
	})
}

// A message posted during startup follows the start command until the transaction
// recording its result. No agent report is needed: it can lag a successful start.
// The bot and turn are locked, as on a post, so a concurrent post or second
// completion sees either the start or the new send, never a gap between them.
func startingSteersTx(ctx context.Context, tx pgx.Tx, t Turn, start, agent string, now time.Time) error {
	messages, err := steerInputsTx(ctx, tx, start, t.ID)
	if err != nil || len(messages) == 0 {
		return err
	}
	b, err := loadBotAny(ctx, tx, t.Account, t.BotID)
	if err != nil {
		return err
	}
	// Hosts run independent commands concurrently. One send preserves the post
	// order both at the agent and on fallback, even for equal timestamps.
	var command string
	if agent != "" && (t.Status == TurnStarting || t.Status == TurnRunning) && !t.Replied && !t.Held && t.Outcome == "" {
		_, command, err = sendFollowUpTx(ctx, tx, b, t.ThreadID, messages, t.ID, t.Host, agent, &start, now)
		if err != nil {
			return err
		}
	}
	if command != "" {
		if _, err := tx.Exec(ctx, `UPDATE bot_messages SET steer_command_id=$3 WHERE turn_id=$1 AND steer_command_id=$2 AND steered_at IS NULL`, t.ID, start, command); err != nil {
			return err
		}
	} else if _, err := queueFollowUpsTx(ctx, tx, t.Account, t.BotID, t.ThreadID, start, now); err != nil {
		return err
	}
	return publish(ctx, tx, t.Account, t.BotID)
}

// Queue the remaining attachment-free messages from this thread together.
// The first eligible message triggers the turn, even if earlier ones ended.
func queueFollowUpsTx(ctx context.Context, tx pgx.Tx, account int64, botID, thread, command string, now time.Time) (bool, error) {
	// The engine can observe a timeout before fleet records it. Retire the
	// send in the same transaction that removes its binding, so even a replay
	// using a pre-expiry clock sample cannot mistake it for an ordinary send.
	if _, err := tx.Exec(ctx, `UPDATE commands SET status='expired', finished_at=expires_at, error='startup steer expired'
		WHERE id=$1 AND kind='send_message' AND status IN ('queued','sent','running')
		  AND expires_at<=$2 AND args ? 'afterCommand'`, command, now); err != nil {
		return false, err
	}
	messages, err := steerInputsTx(ctx, tx, command, "")
	if err != nil || len(messages) == 0 {
		return false, err
	}
	turn, err := queueMessageTurn(ctx, tx, account, botID, thread, messages[0].ID, messages[0].Author, nil, false, false, now)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_messages SET turn_id=$2, steer_command_id=NULL WHERE steer_command_id=$1 AND steered_at IS NULL`, command, turn)
	return err == nil, err
}

// A cancellation or replacement can retire a start before its result arrives.
// Recover those bindings even if the command itself has disappeared. Recheck
// under the bot lock in case a live completion won the race with this pass.
func (e *Engine) recoverSteers(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT DISTINCT ON (m.steer_command_id) m.id, m.account_id, m.bot_id::text, m.thread_id::text, m.steer_command_id::text,
				coalesce(c.id IS NULL AND t.start_command_id=m.steer_command_id AND t.status='starting',false),
				coalesce(c.kind='send_message' AND c.status='queued',false)
			FROM bot_messages m LEFT JOIN commands c ON c.id=m.steer_command_id LEFT JOIN bot_turns t ON t.id=m.turn_id
			WHERE m.steer_command_id IS NOT NULL AND m.steered_at IS NULL AND
				(c.id IS NULL OR t.id IS NULL AND (c.status NOT IN ('sent','running') OR c.expires_at<=$1)
				OR c.kind='bot_turn_start' AND
					(t.start_command_id IS DISTINCT FROM c.id OR t.status NOT IN ('starting','running')
					 OR t.replied OR t.reply_held_at IS NOT NULL OR t.outcome<>'')
				OR c.kind='send_message' AND c.status='queued' AND c.args ? 'afterCommand' AND
					(t.start_command_id::text IS DISTINCT FROM c.args->>'afterCommand' OR t.status<>'running'
					 OR t.host<>c.host OR t.agent_id IS DISTINCT FROM c.args->>'agentId'
					 OR t.replied OR t.reply_held_at IS NOT NULL OR t.outcome<>''))
			ORDER BY m.steer_command_id,m.id LIMIT 500`, e.Store.now())
	if err != nil {
		return err
	}
	type followUp struct {
		ID, Account          int64
		Bot, Thread, Command string
		MissingStart, Send   bool
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[followUp])
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range list {
		if m.MissingStart {
			// Releasing just the follow-up would leave it behind an active
			// turn that has no command to advance or expire it.
			errs = append(errs, e.turnStarted(ctx, m.Command, commandRow{status: hostclient.CommandExpired, errText: "missing start command"}))
			continue
		}
		errs = append(errs, pgx.BeginFunc(ctx, e.Store.DB, func(tx pgx.Tx) error {
			if err := lockBot(ctx, tx, m.Bot); err != nil {
				return err
			}
			if m.Send {
				// Claim locks the eligible turn. A send already claimed stays
				// bound until its result or expiry, even across a reconnect.
				tag, err := tx.Exec(ctx, `UPDATE commands SET status='expired', finished_at=$2, error='turn no longer accepts follow-ups'
					WHERE id=$1 AND status='queued'`, m.Command, e.Store.now())
				if err != nil || tag.RowsAffected() == 0 {
					return err
				}
			}
			tag, err := tx.Exec(ctx, `SELECT 1 FROM bot_messages WHERE id=$1 AND steer_command_id=$2 AND steered_at IS NULL FOR UPDATE`, m.ID, m.Command)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return nil
			}
			if _, err := queueFollowUpsTx(ctx, tx, m.Account, m.Bot, m.Thread, m.Command, e.Store.now()); err != nil {
				return err
			}
			return publish(ctx, tx, m.Account, m.Bot)
		}))
	}
	return errors.Join(errs...)
}
