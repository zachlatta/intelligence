package bot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const requestRetryAuthor = "system:request-retry"

// Direct failures already have a Retry button and an owner alert. Give
// the owner the usual silent-end interval to retry or dismiss. A retry
// (including an immediate provider retry) is never itself tried here.
// At the time limit the owner gets the stop notice and chooses Retry.
// Never replay an uncertain start or an old failure from the backfill.
const retryableRequest = ` FROM bot_requests q
 JOIN bot_messages m ON m.id=q.asked_message_id
 JOIN bot_turns t ON t.id=m.turn_id JOIN bots b ON b.id=t.bot_id
 WHERE q.state='open' AND NOT q.historical AND b.status='active' AND b.deleted_at IS NULL
 AND t.kind='message' AND t.status='failed' AND t.settled_at IS NOT NULL AND t.finished_at <= $1 AND t.finished_at > $4
 AND t.retry_of_turn_id IS NULL AND NOT t.start_failed AND NOT t.timed_out AND t.dismissed_at IS NULL AND NOT t.replied
 AND t.stall_command_id IS NULL
 AND NOT EXISTS (SELECT 1 FROM bot_messages r WHERE r.turn_id=t.id AND r.role='bot' AND NOT r.ack)
 AND NOT EXISTS (SELECT 1 FROM bot_messages r LEFT JOIN bot_requests newer ON newer.asked_message_id=r.id
     WHERE r.thread_id=t.thread_id AND r.role='user' AND r.origin_class='owner' AND r.id>m.id
     AND (r.turn_id IS DISTINCT FROM t.id OR newer.ended_at IS NULL))
 AND ` + noLaterOwnerAnswer + `
 AND NOT EXISTS (SELECT 1 FROM bot_turns n WHERE n.retry_of_turn_id=t.id)
 AND NOT EXISTS (SELECT 1 FROM bot_followups f WHERE f.asked_message_id=q.asked_message_id)
`

const alertFacts = `f.owner_stopped_at IS NULL AND f.waiting_on='answer' AND f.ended_by_kind IS NULL`
const retryFacts = alertFacts + ` AND NOT f.later_routine AND NOT f.had_job`
const freshFacts = ` AND EXISTS (SELECT 1 FROM public.bot_request_facts_for(ARRAY[$2::bigint]) f WHERE `

type stoppedRequest struct {
	Account   int64
	Bot, Turn string
	Asked     int64
}

// tendStoppedRequests shares the ordinary failure retry and the outcome
// waker. A silent recovery without a promise, post or other alert needs
// one ordinary notice, subject to the bot's policy and quiet hours.
func (e *Engine) tendStoppedRequests(ctx context.Context, c requestCandidates) error {
	cutoff := e.Store.now().Add(-silentAfter)
	return errors.Join(e.retryStoppedRequests(ctx, cutoff, c.retry), e.tellEmptyRecoveries(ctx, cutoff, c.alert))
}

func (e *Engine) retryStoppedRequests(ctx context.Context, cutoff time.Time, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := e.Store.DB.Query(ctx, `SELECT DISTINCT ON (t.id) q.account_id,q.bot_id::text,t.id::text,q.asked_message_id`+retryableRequest+` AND q.asked_message_id=ANY($3::bigint[])
 ORDER BY t.id,q.asked_message_id LIMIT $2`, cutoff, engineBatch, ids, e.Store.now().Add(-silentWithin))
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stoppedRequest])
	if err != nil {
		return err
	}
	var errs []error
	for _, x := range list {
		queued := false
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			b, err := loadBot(ctx, tx, x.Account, x.Bot, true)
			if errors.Is(err, ErrNotFound) || err == nil && b.Status != StatusActive {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			// Resume and Retry takes the turn before the bot.
			t, err := scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns
 WHERE id=$1 AND bot_id=$2 AND account_id=$3 FOR UPDATE SKIP LOCKED`, x.Turn, b.ID, x.Account))
			if errors.Is(err, ErrNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			var alerted bool
			err = tx.QueryRow(ctx, `SELECT t.retry_alerted_at IS NOT NULL`+retryableRequest+freshFacts+retryFacts+`) AND q.asked_message_id=$2 AND t.id=$3 FOR UPDATE OF q SKIP LOCKED`, cutoff, x.Asked, x.Turn, now.Add(-silentWithin)).Scan(&alerted)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			// retryFailedTx retires the old notice when it moves the messages.
			// Let alertPendingFailures deliver a held notice before we do that.
			if !alerted && passes(b.NotifyPolicy, UrgencyNormal) &&
				noticeHeldBackReason(b.NotifyPolicy, b.QuietHours, UrgencyNormal, now) != "" {
				return nil, nil
			}
			id, err := retryFailedTx(ctx, tx, b, t, now)
			if err != nil {
				return nil, err
			}
			// Isolate the retry even when policy suppressed the notice.
			// Only an actual alert is shared with the original attempt.
			if _, err := tx.Exec(ctx, `UPDATE bot_turns SET created_by=$2,
 retry_alerted_at=CASE WHEN $3 THEN $4::timestamptz END, start_alerted=$3 WHERE id=$1`,
				id, requestRetryAuthor, alerted, now); err != nil {
				return nil, err
			}
			queued = true
			return nil, publish(ctx, tx, x.Account, b.ID)
		}); err != nil {
			errs = append(errs, fmt.Errorf("retry request %d: %w", x.Asked, err))
			continue
		}
		if queued {
			e.Kick()
		}
	}
	return errors.Join(errs...)
}

// A failed retry is already covered by finishFailedRetryNoticeTx. An
// outcome that explained the stop is covered by reportTx. Recheck the
// request under its bot's lock before recording an otherwise missing alert.
const emptyRecoveryFrom = ` FROM bot_requests q JOIN bot_messages m ON m.id=q.asked_message_id
 JOIN bot_turns t ON t.asked_message_id=q.asked_message_id
 WHERE q.state='open' AND q.alerted_at IS NULL AND q.alert_suppressed_at IS NULL AND NOT q.historical
 AND t.settled_at IS NOT NULL AND t.notify_count=0 AND NOT t.start_alerted
 AND NOT t.replied AND NOT EXISTS(SELECT 1 FROM bot_turns s WHERE s.retry_of_turn_id=t.id)
 AND (t.retry_of_turn_id IS NOT NULL AND t.from_owner AND t.status='succeeded'
   AND NOT EXISTS (
     WITH RECURSIVE attempts(id,depth) AS (
       SELECT t.retry_of_turn_id,1
       UNION ALL SELECT p.retry_of_turn_id,a.depth+1 FROM attempts a JOIN bot_turns p ON p.id=a.id
       WHERE p.retry_of_turn_id IS NOT NULL AND a.depth<64
     )
     SELECT 1 FROM attempts a JOIN bot_messages r ON r.turn_id=a.id
     WHERE r.thread_id=m.thread_id AND r.id>m.id AND r.role='bot' AND NOT r.ack)
   OR t.status IN ('succeeded','failed') AND EXISTS(SELECT 1 FROM bot_request_run_stops s
     WHERE s.turn_id=t.id AND s.asked_message_id=q.asked_message_id AND s.quiet_reason IS NULL))
 AND NOT EXISTS (SELECT 1 FROM bot_followups f WHERE f.asked_message_id=q.asked_message_id
   AND (f.closed_at IS NULL OR f.alerted_at IS NOT NULL))
`

const emptyRecovery = emptyRecoveryFrom + ` AND t.finished_at <= $1`

func (e *Engine) tellEmptyRecoveries(ctx context.Context, cutoff time.Time, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := e.Store.DB.Query(ctx, `SELECT q.account_id,q.bot_id::text,t.id::text,q.asked_message_id`+emptyRecovery+` AND q.asked_message_id=ANY($3::bigint[]) ORDER BY t.finished_at LIMIT $2`, cutoff, engineBatch, ids)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stoppedRequest])
	if err != nil {
		return err
	}
	var errs []error
	for _, x := range list {
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			b, err := loadBot(ctx, tx, x.Account, x.Bot, true)
			if err != nil {
				return nil, err
			}
			var thread, body string
			err = tx.QueryRow(ctx, `SELECT m.thread_id::text,m.body`+emptyRecovery+freshFacts+alertFacts+`) AND q.asked_message_id=$2 AND t.id=$3 FOR UPDATE OF q SKIP LOCKED`, cutoff, x.Asked, x.Turn).Scan(&thread, &body)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if !passes(b.NotifyPolicy, UrgencyNormal) {
				_, err = tx.Exec(ctx, `UPDATE bot_requests SET alert_suppressed_at=$2 WHERE asked_message_id=$1`, x.Asked, now)
				return nil, err
			}
			p, err := noticeMessageTx(ctx, tx, b, thread, x.Asked, "bot_alert", b.Name+" could not finish",
				fmt.Sprintf("Work stopped and there was no answer about %q.", clipText(oneLineText(RedactSecrets(neutralizeAttachments(body))), 160)), UrgencyNormal, now)
			if err != nil || p == nil {
				return nil, err
			}
			_, err = tx.Exec(ctx, `UPDATE bot_requests SET alerted_at=$2 WHERE asked_message_id=$1`, x.Asked, now)
			return addPending(nil, p), err
		}); err != nil {
			errs = append(errs, fmt.Errorf("notify request %d: %w", x.Asked, err))
		}
	}
	return errors.Join(errs...)
}
