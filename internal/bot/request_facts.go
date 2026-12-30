package bot

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// These are hints for the rest of this pass only. No decision is made
// from a cached row after the statement that computed it.
type requestCandidates struct {
	older                []string
	retry, alert, silent []int64
}

// Reconcile after settlement and promise handling, also for transactions
// committed by an older server. Only candidate selection uses the shared
// snapshot. Recheck each write after taking the locks for that request.
func (e *Engine) requestPass(ctx context.Context) error {
	var open bool
	if err := e.Store.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_requests WHERE state='open')`).Scan(&open); err != nil || !open {
		// The original silent-end check still covers pre-migration messages.
		return errors.Join(err, e.tellSilentEnds(ctx, nil))
	}
	c, err := e.reconcileRequests(ctx)
	// Normal delivery ran before dispatch. Only a missed, older end
	// needs another look. Both paths recheck their delivery keys.
	if len(c.older) != 0 {
		err = errors.Join(err, e.tellRunOutcomes(ctx, c.older), e.wakeForRuns(ctx, c.older))
	}
	return errors.Join(err, e.tellSilentEnds(ctx, c.silent), e.tendStoppedRequests(ctx, c))
}

func (e *Engine) reconcileRequests(ctx context.Context) (requestCandidates, error) {
	var c requestCandidates
	var changes []int64
	err := e.Store.DB.QueryRow(ctx, `WITH facts AS MATERIALIZED (
 SELECT * FROM bot_request_facts
)
SELECT ARRAY(SELECT r.asked_message_id FROM bot_requests r JOIN facts f USING (asked_message_id)
             WHERE r.state='open' AND (f.ended_by_kind IS NOT NULL OR r.carrier_bot_id<>f.carrier_bot_id
                 OR f.decision='unknown' AND EXISTS (SELECT 1 FROM bots b WHERE b.id=r.bot_id AND b.deleted_at IS NOT NULL))
             ORDER BY r.asked_message_id),
       ARRAY(SELECT DISTINCT u.id::text FROM facts f CROSS JOIN LATERAL unnest(f.untold_run_ids) u(id)
             JOIN workflow_runs r ON r.id=u.id WHERE r.finished_at <= $1::timestamptz - interval '`+runTold+`'),
       ARRAY(SELECT asked_message_id FROM facts f WHERE `+retryFacts+`),
       ARRAY(SELECT asked_message_id FROM facts f WHERE `+alertFacts+`),
       ARRAY(SELECT asked_message_id FROM facts f WHERE `+silentFacts+`)`, e.Store.now()).Scan(&changes, &c.older, &c.retry, &c.alert, &c.silent)
	if err != nil {
		return requestCandidates{}, err
	}
	var errs []error
	for _, id := range changes {
		if err := e.reconcileRequest(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("reconcile request %d: %w", id, err))
		}
	}
	return c, errors.Join(errs...)
}

// Lock one carrier before its request. A hand-on while we were taking
// the locks invalidates that candidate. Never lock the destination bot
// after the request, even implicitly through a carrier foreign key.
// A topic wake or returned answer can already hold this request and
// still need a second bot. Skip its row and reconsider next pass.
func (e *Engine) reconcileRequest(ctx context.Context, id int64) error {
	return pgx.BeginFunc(ctx, e.Store.DB, func(tx pgx.Tx) error {
		var carrier string
		err := tx.QueryRow(ctx, `SELECT b.id::text FROM bots b JOIN bot_requests r
 ON r.carrier_bot_id=b.id AND r.account_id=b.account_id
 WHERE r.asked_message_id=$1 AND r.state='open' FOR NO KEY UPDATE OF b`, id).Scan(&carrier)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `SELECT 1 FROM bot_requests r
 WHERE r.asked_message_id=$1 AND r.carrier_bot_id=$2 AND r.state='open' FOR UPDATE OF r SKIP LOCKED`, id, carrier)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		// A still-open historical row was live at backfill. If the
		// archive skipped its lock, that later archive is a real end. One
		// that a bot opened again has no end to tell of: once no bot is left
		// to carry it, its end is unknown as before, with no drop to show.
		_, err = tx.Exec(ctx, `UPDATE bot_requests r SET
  state = CASE WHEN f.decision <> 'unknown' THEN f.decision WHEN r.opened_carrier_bot_id IS NOT NULL THEN 'unknown'
    WHEN b.deleted_at IS NOT NULL THEN 'dropped' ELSE 'open' END,
  ended_by_kind = CASE WHEN f.decision='unknown' AND b.deleted_at IS NOT NULL AND r.opened_carrier_bot_id IS NULL THEN 'archive' ELSE f.ended_by_kind END,
  ended_by_id = CASE WHEN f.decision='unknown' AND b.deleted_at IS NOT NULL AND r.opened_carrier_bot_id IS NULL THEN b.id::text ELSE f.ended_by_id END,
  ended_at = CASE WHEN f.decision='unknown' AND r.opened_carrier_bot_id IS NULL THEN b.deleted_at ELSE f.ended_at END,
  why = CASE WHEN f.ended_by_kind='archive' OR f.decision='unknown' AND b.deleted_at IS NOT NULL AND r.opened_carrier_bot_id IS NULL THEN 'Bot archived' ELSE r.why END,
  carrier_bot_id = f.carrier_bot_id
 FROM public.bot_request_facts_for(ARRAY[$1::bigint], false) f, bots b
 WHERE f.asked_message_id = r.asked_message_id AND r.state = 'open' AND b.id=r.bot_id
   AND (f.ended_by_kind IS NOT NULL OR r.carrier_bot_id <> f.carrier_bot_id
        OR f.decision='unknown' AND b.deleted_at IS NOT NULL)`, id)
		return err
	})
}
