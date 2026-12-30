package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A one-time routine may say when it is too late to run (Routine.TooLateAfter; README, Bots: One-time
// routines that expire). From then on the scheduler starts no run or gate of it: not a first one
// (FireDue), a queued one (startTurn), one tried again (startFailedTx, gateRetryTx) or one its gate
// asks for (gated); and the command of one queued before goes to no host from then on (StartSpec.Before),
// though one that a host has by then goes on. The routine ends, its firing is expired, and its bot is woken to decide whether
// anything still needs doing: once for all that expired by the time it starts. The owner hears of it
// only when that wake cannot start (startFailedNoticeTx, alertMissedTx). Run now works all the same.

// tooLate is why a routine, its run and its firing ended so.
const tooLate = "expired past its too-late time"

// maxExpiredWords is how much of an expired routine's instructions its bot is reminded of.
const maxExpiredWords = 300

// deadline is r's TooLateAfter, or nil. One that is not after the routine's time is none: an older
// server moved the routine and kept it.
func (r Routine) deadline() *time.Time {
	if r.RunAt == nil || r.TooLateAfter == nil || !r.TooLateAfter.After(*r.RunAt) {
		return nil
	}
	return r.TooLateAfter
}

// tooLateAt reports whether r is not to be run at at any more.
func (r Routine) tooLateAt(at time.Time) bool {
	d := r.deadline()
	return d != nil && !at.Before(*d)
}

// pastTooLate is tooLateAt of the bot_routines row r in SQL, at now (an SQL expression).
func pastTooLate(r, now string) string {
	return strings.NewReplacer("~", r, "$now", now).Replace(`(~.run_at IS NOT NULL AND coalesce(~.too_late_after > ~.run_at AND ~.too_late_after <= $now, false))`)
}

// applyTooLate sets the deadline spec gives on r, whose cadence is set, and checks it. A routine that
// recurs by now keeps none. One after the time an active routine runs, itself to come, is to come too.
func (spec RoutineSpec) applyTooLate(r *Routine) error {
	given := ""
	if spec.TooLateAfter != nil {
		given = strings.TrimSpace(*spec.TooLateAfter)
		r.TooLateAfter = nil
	}
	if r.RunAt == nil {
		if given != "" {
			return bad("tooLateAfter is only for a routine that runs once (at)")
		}
		r.TooLateAfter = nil
		return nil
	}
	if given != "" {
		t, err := time.Parse(time.RFC3339, given)
		if err != nil {
			return bad("tooLateAfter is an RFC 3339 time (2026-12-21T09:30:00-05:00), not %q", given)
		}
		t = t.UTC()
		r.TooLateAfter = &t
	}
	if r.TooLateAfter != nil && !r.TooLateAfter.After(*r.RunAt) {
		return bad("tooLateAfter %s is not after the time the routine runs, %s: give a later one, or \"\" for none",
			r.TooLateAfter.UTC().Format(time.RFC3339), r.RunAt.UTC().Format(time.RFC3339))
	}
	return nil
}

// expired is a one-time routine that has just expired.
type expired struct {
	Routine
	account int64
	firing  int64 // its bot_routine_firings row
	began   bool  // a try of it may have begun, or did and failed
}

// expireDue ends the one-time routines that are past their TooLateAfter with a slot due or a run
// queued, and wakes their bots, each once. A bot is a transaction of its own, so what is wrong with
// one keeps no other's from expiring. It returns how many expired.
func (s *Store) expireDue(ctx context.Context, now time.Time) (int, error) {
	const waits = `t.routine_id = r.id AND t.status = 'queued' AND t.created_by = 'scheduler'`
	past := pastTooLate("r", "$1")
	rows, err := s.DB.Query(ctx, `SELECT r.account_id, r.bot_id::text FROM bot_routines r WHERE r.status = 'active' AND r.next_at <= $1 AND `+past+`
		UNION SELECT r.account_id, r.bot_id::text FROM bot_turns t JOIN bot_routines r ON `+waits+` WHERE `+past+` ORDER BY 1, 2`, now)
	if err != nil {
		return 0, err
	}
	type owned struct {
		Account int64
		Bot     string
	}
	bots, err := pgx.CollectRows(rows, pgx.RowToStructByPos[owned])
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, b := range bots {
		var list []expired
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			// the bot's row first, as whatever starts its turns does
			if _, err := loadBot(ctx, tx, b.Account, b.Bot, true); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT `+routineColumns+` FROM bot_routines r WHERE bot_id = $2 AND `+past+`
				AND (status = 'active' AND next_at <= $1 OR EXISTS (SELECT 1 FROM bot_turns t WHERE `+waits+`))
				ORDER BY run_at, id LIMIT $3 FOR UPDATE`, now, b.Bot, fireBatch)
			if err != nil {
				return err
			}
			due, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Routine, error) { return scanRoutine(row) })
			if err != nil {
				return err
			}
			for _, r := range due {
				x, err := expireRoutineTx(ctx, tx, b.Account, r, "", now)
				if err != nil {
					return err
				}
				list = append(list, x)
			}
			return wakeForExpiredTx(ctx, tx, b.Account, b.Bot, list, now)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("expire one-time routines of bot %s: %w", b.Bot, err))
			continue
		}
		n += len(list)
	}
	return n, errors.Join(errs...)
}

// expireRoutineTx ends one-time routine r (locked), which is not to be run any more: it cancels its
// scheduled runs that wait, and turn ("" for none), whose start has just failed, and has the firing of
// its slot say expired. Whoever calls it wakes the bot (wakeForExpiredTx).
func expireRoutineTx(ctx context.Context, tx pgx.Tx, account int64, r Routine, turn string, now time.Time) (expired, error) {
	x := expired{Routine: r, account: account}
	// The firing keeps why its run waited, which the turn's own error no longer says.
	const runs = `t.routine_id = $1 AND t.created_by = 'scheduler' AND (t.status = 'queued' OR t.id = nullif($2, '')::uuid)`
	if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings f SET status = 'expired', reason = $3 || CASE WHEN t.error <> '' THEN ': ' || t.error ELSE '' END
		FROM bot_turns t WHERE f.turn_id = t.id AND `+runs, r.ID, turn, tooLate); err != nil {
		return x, err
	}
	var canceled int
	if err := tx.QueryRow(ctx, `WITH gone AS (UPDATE bot_turns t SET status = 'canceled', outcome = 'canceled', canceled_by = 'scheduler', error = $3,
				finished_at = $4, start_retry_at = NULL, start_delayed_since = NULL
			WHERE `+runs+` RETURNING t.retry_of_turn_id IS NOT NULL OR t.start_uncertain AS began)
		SELECT count(*), coalesce(bool_or(began), false) FROM gone`, r.ID, turn, tooLate, now).Scan(&canceled, &x.began); err != nil {
		return x, err
	}
	switch {
	case r.Status == RoutineActive && r.NextAt != nil && !r.NextAt.After(now): // a slot that never fired
		if _, err := tx.Exec(ctx, `INSERT INTO bot_routine_firings (account_id, bot_id, routine_id, kind, slot, status, reason, fired_by, at)
			VALUES ($1, $2, $3, 'scheduled', $4, 'expired', $5, 'scheduler', $6)`, account, r.BotID, r.ID, *r.NextAt, tooLate, now); err != nil {
			return x, err
		}
	case canceled == 0: // its gate has run, or could not
		if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET status = 'expired', reason = $2 || CASE WHEN reason IN ('', $3) THEN '' ELSE ': ' || reason END
			WHERE id = (SELECT id FROM bot_routine_firings WHERE routine_id = $1 AND kind = 'scheduled' ORDER BY at DESC, id DESC LIMIT 1)`, r.ID, tooLate, gateWaits); err != nil {
			return x, err
		}
	}
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM bot_routine_firings WHERE routine_id = $1 AND status = 'expired'`, r.ID).Scan(&x.firing); err != nil {
		return x, err
	}
	if _, err := gateAfreshTx(ctx, tx, r.ID); err != nil { // no gate of it is left to alert of
		return x, err
	}
	was := r.Status
	r.Status, r.StatusReason, r.NextAt = RoutineEnded, tooLate, nil
	x.Routine = r
	return x, saveMovedRoutine(ctx, tx, r, was, now)
}

// expireStartingTx expires the one-time routine of scheduled turn t, whose start failed with why and is
// not to be tried again in time, and wakes its bot. unsure: an agent may have got it all the same (one
// that turns up is stopped, as a canceled turn's: turnStarted).
func expireStartingTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, why string, unsure bool, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET error = $2, start_failures = start_failures + 1, start_uncertain = $3 WHERE id = $1`, t.ID, why, unsure); err != nil {
		return err
	}
	r, err := scanRoutine(tx.QueryRow(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1 FOR UPDATE`, t.RoutineID))
	if err != nil {
		return err
	}
	x, err := expireRoutineTx(ctx, tx, account, r, t.ID, now)
	if err != nil {
		return err
	}
	return wakeForExpiredTx(ctx, tx, account, t.BotID, []expired{x}, now)
}

// wakeForExpiredTx tells the account's bot botID of its routines list, which have expired: one message, in
// the turn that waits where messages of Intelligence go, if any, else in one of its own. What expires while
// that one waits joins it. A paused or deleted bot is not woken.
func wakeForExpiredTx(ctx context.Context, tx pgx.Tx, account int64, botID string, list []expired, now time.Time) error {
	if len(list) == 0 {
		return nil
	}
	b, err := loadBot(ctx, tx, account, botID, true)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if b.Status == StatusActive {
		m, err := postUserMessage(ctx, tx, account, b, Message{ThreadID: b.threadFor(OriginSystem), Origin: OriginSystem, Author: decisionAuthor,
			Body: expiredWords(list), aside: true}, "", true, nil, now)
		if err != nil {
			return err
		}
		firings := make([]int64, len(list))
		for i, x := range list {
			firings[i] = x.firing
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET expiry_message_id = $2 WHERE id = ANY($1)`, firings, m.ID); err != nil {
			return err
		}
	}
	return publish(ctx, tx, account, b.ID)
}

// expiredWords is what a bot is told of its routines that expired together.
func expiredWords(list []expired) string {
	var b strings.Builder
	if len(list) == 1 {
		b.WriteString("A one-time routine of yours expired: it could not run before its too-late time, and will not run now.\n")
	} else {
		fmt.Fprintf(&b, "%d one-time routines of yours expired: they could not run before their too-late times, and will not run now.\n", len(list))
	}
	for _, x := range list {
		fmt.Fprintf(&b, "\n- %q (routine %s), due %s, too late after %s.", oneLineText(x.Name), x.ID, x.RunAt.UTC().Format(time.RFC3339), x.TooLateAfter.UTC().Format(time.RFC3339))
		if x.began {
			b.WriteString(" A try of it may have begun before: check what that did.")
		}
		b.WriteString(" Its instructions: " + clipText(oneLineText(neutralizeAttachments(x.Instructions)), maxExpiredWords))
	}
	b.WriteString("\n\nDo not just run them late. Look at how things are now and decide whether anything still needs doing: if so, do that; if not, " +
		"end with `intelligence bot quiet`. The owner has not been told: tell them only of what needs them.")
	return b.String()
}

// missedOfTurnTx is the names of the expired routines turn id is to tell its bot of, and of those the
// ones the owner has not been told of.
func missedOfTurnTx(ctx context.Context, tx pgx.Tx, id string) (all, untold []string, err error) {
	rows, err := tx.Query(ctx, `SELECT r.name, f.expiry_alerted_at IS NULL FROM bot_routine_firings f JOIN bot_messages m ON m.id = f.expiry_message_id
		JOIN bot_routines r ON r.id = f.routine_id WHERE m.turn_id = $1 ORDER BY f.id`, id)
	if err != nil {
		return nil, nil, err
	}
	var name string
	var fresh bool
	_, err = pgx.ForEachRow(rows, []any{&name, &fresh}, func() error {
		all = append(all, name)
		if fresh {
			untold = append(untold, name)
		}
		return nil
	})
	return all, untold, err
}

// missedToldTx notes that the owner has been told of the expired routines that turns were to tell their bot of.
func missedToldTx(ctx context.Context, tx pgx.Tx, turns []string, p *pending, now time.Time) error {
	var event any
	if p != nil {
		event = p.eventID
	}
	_, err := tx.Exec(ctx, `UPDATE bot_routine_firings f
		SET expiry_alerted_at = $2, notice_recorded_at = $2, notice_kind = 'expiry', notice_event_id = $3,
		    notice_state = CASE WHEN $3::bigint IS NULL THEN 'suppressed' ELSE 'sent' END,
		    notice_sent_at = CASE WHEN $3::bigint IS NOT NULL THEN $2::timestamptz END
		FROM bot_messages m
		WHERE m.id = f.expiry_message_id AND m.turn_id = ANY($1::uuid[]) AND f.expiry_alerted_at IS NULL`, turns, now, event)
	return err
}

// Why the owner, not the bot, is told of routines that expired.
const (
	missedNotStarted = "The bot could not start to decide what still needs doing. Open the chat to check."
	missedDelayed    = "The bot has been unable to start for over 10 minutes to decide what still needs doing. Open the chat to see why, and whether it is being retried."
)

func missedNotice(names []string, why string) string { return missedWords(names) + " " + why }

// missedWords tells the owner of the one-time routines names, which expired.
func missedWords(names []string) string {
	if len(names) == 1 {
		return fmt.Sprintf("The one-time routine %q did not run before it was too late.", names[0])
	}
	var quoted []string
	for _, n := range names[:min(len(names), alertNames)] {
		quoted = append(quoted, fmt.Sprintf("%q", n))
	}
	if n := len(names) - alertNames; n > 0 {
		quoted = append(quoted, fmt.Sprintf("%d more", n))
	}
	return "These one-time routines did not run before it was too late: " + strings.Join(quoted, ", ") + "."
}

// alertMissedTx alerts the owner of the account, once for each bot, of expired routines whose bot has been
// unable to start for alertAfter to hear of them. It names them, so it is sent whether or not an alert of the
// outage is out, and then not again for the same ones: one that expires later into the same turn has its own
// alertAfter. It returns the bots it alerted of.
func alertMissedTx(ctx context.Context, tx pgx.Tx, account int64, now time.Time) (ps []pending, bots []string, err error) {
	rows, err := tx.Query(ctx, `SELECT f.bot_id::text, t.id::text, t.thread_id::text, m.id, r.name, m.created_at <= $1
		FROM bot_routine_firings f JOIN bot_routines r ON r.id = f.routine_id JOIN bot_messages m ON m.id = f.expiry_message_id
		JOIN bot_turns t ON t.id = m.turn_id JOIN bots b ON b.id = f.bot_id AND b.status = 'active' AND b.deleted_at IS NULL
		WHERE f.account_id = $3 AND f.expiry_alerted_at IS NULL AND `+delayedTurn+` ORDER BY f.bot_id, f.id`, now.Add(-alertAfter), now, account)
	if err != nil {
		return nil, nil, err
	}
	type row struct {
		Bot, Turn, Thread string
		Message           int64
		Name              string
		Due               bool
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return nil, nil, err
	}
	for len(list) > 0 {
		n := slices.IndexFunc(list, func(r row) bool { return r.Bot != list[0].Bot })
		if n < 0 {
			n = len(list)
		}
		of := list[:n]
		list = list[n:]
		if !slices.ContainsFunc(of, func(r row) bool { return r.Due }) {
			continue
		}
		var names, turns []string
		for _, r := range of {
			names, turns = append(names, r.Name), append(turns, r.Turn)
		}
		b, err := loadBotAny(ctx, tx, account, of[0].Bot)
		if err != nil {
			return nil, nil, err
		}
		last := of[len(of)-1]
		p, err := noticeMessageTx(ctx, tx, b, last.Thread, last.Message, "bot_alert", b.Name+" cannot start", missedNotice(names, missedDelayed), UrgencyUrgent, now)
		if err != nil {
			return nil, nil, err
		}
		if err := missedToldTx(ctx, tx, turns, p, now); err != nil { // also of a bot that may send none
			return nil, nil, err
		}
		if p == nil {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET start_alerted = true, start_event_id = $3, retry_alerted_at = CASE WHEN status = 'failed' THEN $2 ELSE retry_alerted_at END
			WHERE id = ANY($1::uuid[])`, turns, now, p.eventID); err != nil {
			return nil, nil, err
		}
		ps, bots = addPending(ps, p), append(bots, b.ID)
	}
	return ps, bots, nil
}
