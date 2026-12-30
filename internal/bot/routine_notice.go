package bot

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// The routine is locked before its firing. Keep one receipt on the firing
// across deferral, recovery, edits and subsequent failures of the same job.
func recordRoutineNotice(ctx context.Context, tx pgx.Tx, id, kind, state string, p *pending, now time.Time) error {
	var event any
	if p != nil {
		event = p.eventID
	}
	_, err := tx.Exec(ctx, `WITH recorded AS (
			UPDATE bot_routine_firings f
			SET notice_recorded_at = coalesce(f.notice_recorded_at, $2), notice_state = $3, notice_kind = $4,
			    notice_event_id = $5, notice_sent_at = CASE WHEN $5::bigint IS NOT NULL THEN $2 END
			FROM bot_routines r
			WHERE r.id = $1 AND f.routine_id = r.id AND f.id = coalesce(r.notice_firing_id,
				-- A pause or failing gate from before receipts were kept.
				(SELECT x.id FROM bot_routine_firings x LEFT JOIN bot_turns t ON t.id = x.turn_id
				 WHERE x.routine_id = r.id AND (x.status = 'gate_failed' OR ($4 = 'pause' AND t.status = 'failed'))
				 ORDER BY x.at DESC, x.id DESC LIMIT 1))
			  AND (f.notice_state IS NULL OR f.notice_state = 'deferred' AND $3 <> 'deferred')
			RETURNING f.id
		)
		UPDATE bot_routines SET notice_firing_id = recorded.id FROM recorded
		WHERE bot_routines.id = $1 AND notice_firing_id IS NULL`, id, now, state, kind, event)
	return err
}

func sendRoutineNotice(ctx context.Context, tx pgx.Tx, b Bot, id, kind, title, body, urgency string, now time.Time) (*pending, error) {
	event, mark := "bot_alert", "gate_error_alerted_at"
	if kind == "pause" {
		event, mark = "bot_routine_paused", "pause_alerted_at"
	}
	// An ordinary notice blocked by policy is terminal. Never escalate it
	// on a later pass or wake an inactive bot to handle its old failures.
	var p *pending
	state := "suppressed"
	if b.Status == StatusActive && passes(b.NotifyPolicy, UrgencyNormal) {
		var err error
		p, err = noticeTx(ctx, tx, b, "", event, title, body, urgency, now)
		if err != nil {
			return nil, err
		}
		state = "sent"
		if p == nil {
			state = "deferred"
		}
	}
	if err := recordRoutineNotice(ctx, tx, id, kind, state, p, now); err != nil {
		return nil, err
	}
	if state == "deferred" {
		return nil, nil
	}
	// The existing marker also closes notices for bots that never notify.
	// Only a receipt with an event id represents delivery to the owner.
	_, err := tx.Exec(ctx, "UPDATE bot_routines SET "+mark+"=$2 WHERE id=$1", id, now)
	return p, err
}

// The routine row serializes a new incident with an engine delivering a
// deferred notice. Do not carry a receipt across recovery or a new pause.
func routineNoticeSource(ctx context.Context, tx pgx.Tx, routine, turn string, firing int64) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET notice_state = 'recovered'
		WHERE id = (SELECT notice_firing_id FROM bot_routines WHERE id = $1) AND notice_state = 'deferred'`, routine); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_routines SET notice_firing_id = coalesce(nullif($2::bigint, 0),
		(SELECT id FROM bot_routine_firings WHERE routine_id = $1 AND turn_id = nullif($3, '')::uuid ORDER BY id DESC LIMIT 1))
		WHERE id = $1`, routine, firing, turn)
	return err
}

// A successful verdict clears a gate's failure streak. A quiet verdict
// completes the job too. Neither can retire a separate pause notice.
func resetGateFailures(ctx context.Context, tx pgx.Tx, id string, wake bool) error {
	_, err := tx.Exec(ctx, `WITH prior AS (
			SELECT id, notice_firing_id FROM bot_routines WHERE id = $1 FOR UPDATE
		), cleared AS (
			UPDATE bot_routines r SET consecutive_gate_errors = 0, gate_error_alerted_at = NULL,
			    consecutive_failures = CASE WHEN $2 THEN r.consecutive_failures ELSE 0 END,
			    notice_firing_id = CASE WHEN r.status = 'auto_paused' THEN r.notice_firing_id END
			FROM prior WHERE r.id = prior.id
			RETURNING prior.notice_firing_id, r.status
		)
		UPDATE bot_routine_firings f SET notice_state = 'recovered' FROM cleared
		WHERE f.id = cleared.notice_firing_id AND cleared.status <> 'auto_paused' AND f.notice_state = 'deferred'`, id, wake)
	return err
}
