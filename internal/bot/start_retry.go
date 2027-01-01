package bot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/needshistory"
)

// A turn that cannot start (README, Bots: a turn that cannot start). While it is certain that no
// agent got it, it goes back to the queue and is tried again for a limited time. When that runs
// out, or it is not certain, it fails with start_failed set, the owner is told, and only the
// owner (RetryTurn) has it tried again. None of it counts against a routine or uses one up.

// How long a turn's start is retried, and how far apart.
const (
	startRetryFor     = 24 * time.Hour   // from its first failure
	startRetryFirst   = 15 * time.Second // the first gap; it doubles
	startRetryGap     = 5 * time.Minute  // the longest gap
	oneTimeRetryGap   = 15 * time.Minute // a one-time routine's, or a gate's, once it has failed for slowAfter
	slowAfter         = time.Hour
	lateAfter         = 5 * time.Minute // a turn this far behind its time is told so
	couldNotStart     = "could not start: "
	oneTimeNotDone    = "its run could not start, so its job was not done: retry it in the chat, or use Run now"
	oneTimeGateFailed = "its gate could not run, so its job was not done: use Run now"
)

// startFailure is why a turn's start failed. certain: no agent can have got the turn. permanent:
// the same start would be refused again.
type startFailure struct {
	why                string
	certain, permanent bool
}

// retryGap is how long to wait before the next try, waited being how long tries have failed: the
// gaps double up to a limit.
func retryGap(waited time.Duration, oneTime bool) time.Duration {
	limit := startRetryGap
	if oneTime && waited >= slowAfter {
		limit = oneTimeRetryGap
	}
	return min(max(waited, startRetryFirst), limit)
}

// startFailedTx records that the start of the account's turn id failed: it is queued again for
// another try, or fails.
func startFailedTx(ctx context.Context, tx pgx.Tx, account int64, id string, f startFailure, now time.Time) (*pending, error) {
	t, err := lockTurn(ctx, tx, account, id)
	if err != nil {
		return nil, err
	}
	switch t.Status {
	case TurnQueued, TurnStarting, TurnRunning:
	default:
		return nil, nil
	}
	why, err := diedAwayTx(ctx, tx, t.ID, f.why, now)
	if err != nil {
		return nil, err
	}
	why = clipText(couldNotStart+why, maxSummaryBytes/4)
	if decision, err := decisionWakeTx(ctx, tx, t); err != nil {
		return nil, err
	} else if decision {
		return failTurnTx(ctx, tx, account, id, why, now)
	}
	var until, deadline *time.Time
	var oneTime bool
	if err := tx.QueryRow(ctx, `SELECT t.start_retry_until, coalesce(t.created_by = 'scheduler' AND r.run_at IS NOT NULL, false),
			CASE WHEN t.created_by = 'scheduler' AND r.too_late_after > r.run_at THEN r.too_late_after END
		FROM bot_turns t LEFT JOIN bot_routines r ON r.id = t.routine_id WHERE t.id = $1`, t.ID).Scan(&until, &oneTime, &deadline); err != nil {
		return nil, err
	}
	var delayedSince time.Time // a reflection keeps none: nobody waits for it
	if err := tx.QueryRow(ctx, `UPDATE bot_turns SET start_delayed_since = CASE WHEN kind <> 'reflect' THEN coalesce(start_delayed_since, started_at, $2) END
		WHERE id = $1 RETURNING coalesce(start_delayed_since, $2)`, t.ID, now).Scan(&delayedSince); err != nil {
		return nil, err
	}
	if until == nil {
		u := now.Add(startRetryFor)
		until = &u
	}
	waited := startRetryFor - until.Sub(now)
	if deadline != nil && !deadline.After(*until) {
		until, waited = deadline, now.Sub(delayedSince) // it says nothing of how long it has waited
	}
	acted := t.AgentID != "" || t.Replied || t.Held || t.NotifyCount > 0 || t.Outcome != ""
	again := f.certain && !f.permanent && !acted && now.Before(*until)
	if again && t.Kind == "message" {
		if again, err = hasRetryInputTx(ctx, tx, t.ID); err != nil {
			return nil, err
		}
	}
	at := now.Add(retryGap(waited, oneTime))
	if deadline != nil && !acted && (!now.Before(*deadline) || again && !at.Before(*deadline)) {
		return nil, expireStartingTx(ctx, tx, account, t, why, !f.certain, now)
	}
	if again {
		if at.After(*until) {
			at = *until
		}
		if err := requeueTurnTx(ctx, tx, t.ID, why, &at, *until, now); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET start_failures = start_failures + 1 WHERE id = $1`, t.ID); err != nil {
			return nil, err
		}
		if err := oneTimeWaitsTx(ctx, tx, t.RoutineID, why+"; it is being retried", false, now); err != nil {
			return nil, err
		}
		return nil, publish(ctx, tx, account, t.BotID)
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = $2, finished_at = $3,
			start_failures = start_failures + 1, start_retry_at = NULL, start_failed = true, start_uncertain = $4
		WHERE id = $1`, t.ID, why, now, !f.certain || acted); err != nil {
		return nil, err
	}
	if t.RoutineID != nil {
		if err := moveRoutineTx(ctx, tx, false, now, `UPDATE bot_routines r SET status = 'paused', status_reason = $2, updated_at = $3
			FROM old WHERE r.id = old.id AND r.run_at IS NOT NULL AND r.next_at IS NULL AND r.run_at <= $3`, *t.RoutineID, oneTimeNotDone, now); err != nil {
			return nil, err
		}
	}
	if err := publish(ctx, tx, account, t.BotID); err != nil {
		return nil, err
	}
	// An informational wake may wait for delivery, but giving up on
	// that start is never an unanswered owner message.
	if silent, err := oneShotWakeTx(ctx, tx, t, true); err != nil || silent {
		return nil, err
	}
	p, err := startFailedNoticeTx(ctx, tx, account, t, now)
	if err != nil || p == nil {
		return nil, err // not told (in quiet hours, say): alertDelayed tells it within 10 minutes
	}
	_, err = tx.Exec(ctx, `UPDATE bot_turns SET start_delayed_since = NULL WHERE id = $1`, t.ID)
	return p, err
}

// startFailedNoticeTx tells the owner of a turn given up on: a message's, a one-time routine's, or
// a recurring routine's first in a row. A goal says so itself when it pauses. Of a message's that worked for
// something they asked another chat, the bot they asked hears first. One that was to tell the bot of
// expired one-time routines (too_late.go) names those.
func startFailedNoticeTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, now time.Time) (*pending, error) {
	if t.Kind == "goal" {
		return nil, nil
	}
	if t.Kind == KindComms { // the topic says so, and alertDelayed tells the owner of what lasts
		return nil, topicTurnFailedTx(ctx, tx, account, t, "it could not start", now)
	}
	body := "Your message was not answered: the bot could not start. Open the chat to retry it."
	var missed, untold []string // the expired routines it was to tell the bot of
	var withdrawn bool
	if t.Kind == "message" {
		var err error
		if missed, untold, err = missedOfTurnTx(ctx, tx, t.ID); err != nil {
			return nil, err
		}
		if err := tx.QueryRow(ctx, `SELECT `+withdrawnStart+` FROM bot_turns t WHERE t.id=$1`, t.ID).Scan(&withdrawn); err != nil {
			return nil, err
		}
		if withdrawn && len(missed) == 0 {
			_, err = tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at=$2,start_delayed_since=NULL WHERE id=$1`, t.ID, now)
			return nil, err
		}
	}
	if t.Kind == "message" && (t.AskedMessageID != 0 || len(missed) > 0) {
		own, err := hasUnansweredOwnerMessageTx(ctx, tx, t)
		if err != nil {
			return nil, err
		}
		more := true // there is what else to say of the expired ones
		switch {
		case withdrawn:
			body, more = missedNotice(missed, missedNotStarted), false
		case own:
		case t.AskedMessageID != 0: // it worked behind the chat they wrote to
			heard, err := askedBotHearsOfStartTx(ctx, tx, account, t.ID, now)
			if err != nil || heard && len(untold) == 0 {
				return nil, err
			}
			if heard {
				body, more = missedNotice(untold, missedNotStarted), false
				break
			}
			if body, err = workNotStartedTx(ctx, tx, t.AskedMessageID); err != nil {
				return nil, err
			}
			body += " Open the chat to retry it."
		default:
			body, more = missedNotice(missed, missedNotStarted), false
		}
		if more && len(untold) > 0 {
			body += " " + missedWords(untold)
		}
	}
	if t.Kind != "message" {
		if t.RoutineID == nil {
			return nil, nil
		}
		var name string
		var again bool
		err := tx.QueryRow(ctx, `SELECT r.name, r.run_at IS NULL AND coalesce((SELECT p.start_failed FROM bot_turns p
				WHERE p.routine_id = r.id AND p.id <> $2 AND p.created_at <= $3 ORDER BY p.created_at DESC LIMIT 1), false)
			FROM bot_routines r WHERE r.id = $1`, *t.RoutineID, t.ID, t.CreatedAt).Scan(&name, &again)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && again {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		body = fmt.Sprintf("The routine %q did not run: the bot could not start. Open the chat to retry it.", name)
	}
	if t.NotifyCount > 0 {
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now); err != nil {
			return nil, err
		}
		return nil, nil
	}
	var startAlerted bool
	if err := tx.QueryRow(ctx, `SELECT start_alerted FROM bot_turns WHERE id = $1`, t.ID).Scan(&startAlerted); err != nil {
		return nil, err
	}
	if startAlerted && len(untold) > 0 { // the alert was of the rest
		body, startAlerted = missedNotice(untold, missedNotStarted), false
	}
	if startAlerted {
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2,
			failure_notice_state = CASE WHEN start_event_id IS NULL THEN 'covered' ELSE 'sent' END,
			failure_notice_recorded_at = coalesce(failure_notice_recorded_at, $2) WHERE id = $1`, t.ID, now)
		return nil, err
	}
	b, err := loadBotAny(ctx, tx, account, t.BotID)
	if err != nil {
		return nil, err
	}
	card, settled, err := failureCardTx(ctx, tx, t)
	if err != nil || settled {
		return nil, err
	}
	p, err := noticeMessageTx(ctx, tx, b, t.ThreadID, turnMessageIDTx(ctx, tx, t.ID), "bot_alert", b.Name+" could not start", body, UrgencyNormal, now)
	if err != nil {
		return nil, err
	}
	if p == nil {
		state := "deferred"
		if !passes(b.NotifyPolicy, UrgencyNormal) {
			state = "suppressed"
		}
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET failure_notice_state=$2,
			failure_notice_recorded_at=coalesce(failure_notice_recorded_at,$3) WHERE id=$1`, t.ID, state, now)
		return nil, err
	}
	if err := p.linkCardTx(ctx, tx, "failed", card, ""); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET start_alerted = true, retry_alerted_at = $2, failure_event_id = $3,
		failure_notice_state='sent', failure_notice_recorded_at=coalesce(failure_notice_recorded_at,$2) WHERE id = $1`, t.ID, now, p.eventID); err != nil {
		return nil, err
	}
	if len(untold) == 0 {
		return p, nil
	}
	return p, missedToldTx(ctx, tx, []string{t.ID}, p, now)
}

// askedBotHearsOfStartTx reports whether the bot the owner asked hears that turn id, at work on it, could not
// start, before they do: by itself (askedBotHearsTx), or woken here. Nothing of the turn is then left to tell of.
func askedBotHearsOfStartTx(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) (bool, error) {
	t, err := lockTurn(ctx, tx, account, id) // with why it failed
	if err != nil {
		return false, err
	}
	hears, err := askedBotHearsTx(ctx, tx, t)
	if err != nil {
		return false, err
	}
	if hears && !t.Reports { // only if it goes back to the bot that wrote to it (returnAnswersTx); else nothing says so at once
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages m JOIN bot_turns s ON s.id = m.from_turn_id JOIN bots a ON a.id = s.bot_id
			WHERE m.turn_id = $1 AND `+answerGoesBack+`)`, t.ID).Scan(&hears); err != nil {
			return false, err
		}
	}
	if !hears {
		b, err := loadBotAny(ctx, tx, account, t.BotID)
		if err != nil {
			return false, err
		}
		words, err := untoldWordsTx(ctx, tx, b.Name, t)
		if err != nil {
			return false, err
		}
		if hears, err = wakeAskedTx(ctx, tx, account, t.AskedMessageID, words, now); err != nil || !hears {
			return false, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2, start_delayed_since = NULL WHERE id = $1`, t.ID, now)
	return true, err
}

// workNotStartedTx tells the owner that work on their message asked could not start, and whether the chat they
// wrote it in answered them.
func workNotStartedTx(ctx context.Context, tx pgx.Tx, asked int64) (string, error) {
	var answered bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages m JOIN bot_messages r ON r.turn_id = m.turn_id AND r.role = 'bot' WHERE m.id = $1)`, asked).Scan(&answered); err != nil {
		return "", err
	}
	if answered {
		return "Your message was answered, but the work behind it could not start.", nil
	}
	return "The work behind your message could not start.", nil
}

// requeueTurnTx puts turn id back in the queue as if it had never started, to be tried at at (nil:
// as soon as its bot is free), with nothing left of its last start but the count of them, why it
// failed, and its command, in case that started an agent after all (strayStartTx).
func requeueTurnTx(ctx context.Context, tx pgx.Tx, id, why string, at *time.Time, until, now time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO bot_turn_replaced_starts (command_id, account_id, turn_id, replaced_at)
		SELECT start_command_id, account_id, id, $2 FROM bot_turns WHERE id = $1 AND start_command_id IS NOT NULL
		ON CONFLICT DO NOTHING`, id, now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'queued', outcome = '', error = $2, start_retry_at = $3, start_retry_until = $4,
			start_failed = false, start_uncertain = false, finished_at = NULL, settled_at = NULL, started_at = NULL, running_at = NULL,
			idle_since = NULL, host = '', runtime = '', provider = '', model = '', thinking = '', isolated_session = false,
			start_command_id = NULL, workspace_id = '', container_id = '', base_files = '{}', transcript_seq = -1,
			model_group_id = NULL, model_suggestion_id = NULL, backup_for = '',
			session_break_reason = '', handoff_included = false, prompt_rules_hash = '', agent_wait_since = NULL, idle_topic_ids = '{}',
			replaced_agent_id = '', replaced_agent_host = ''
		WHERE id = $1`, id, why, at, until)
	return err
}

// oneTimeWaitsTx keeps a one-time routine whose slot has come active while its run waits to
// start (FireDue leaves it alone meanwhile), saying why. asked: someone asked for the retry, so it
// is their change.
func oneTimeWaitsTx(ctx context.Context, tx pgx.Tx, routine *string, why string, asked bool, now time.Time) error {
	if routine == nil {
		return nil
	}
	return moveRoutineTx(ctx, tx, asked, now, `UPDATE bot_routines r SET status = 'active', status_reason = $2, updated_at = $3
		FROM old WHERE r.id = old.id AND r.run_at IS NOT NULL AND r.run_at <= $3 AND r.next_at IS NULL`, *routine, why, now)
}

// moveRoutineTx runs update, which moves the routine named by its first argument (locked as old) to
// another status, and audits the move if it made one, as asked for or as the server's own.
func moveRoutineTx(ctx context.Context, tx pgx.Tx, asked bool, now time.Time, update string, args ...any) error {
	var id, was string
	err := tx.QueryRow(ctx, `WITH old AS (SELECT id, status FROM bot_routines WHERE id = $1 FOR UPDATE) `+update+` RETURNING r.id::text, old.status`, args...).Scan(&id, &was)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return auditRoutineMove(ctx, tx, id, was, asked, now)
}

// oneTimeRanTx ends a one-time routine whose run has an agent now.
func oneTimeRanTx(ctx context.Context, tx pgx.Tx, turn string, now time.Time) error {
	var routine *string
	if err := tx.QueryRow(ctx, `SELECT routine_id::text FROM bot_turns WHERE id = $1`, turn).Scan(&routine); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if routine == nil {
		return nil
	}
	return moveRoutineTx(ctx, tx, false, now, `UPDATE bot_routines r SET status = 'ended', status_reason = 'fired its one time', updated_at = $2
		FROM old WHERE r.id = old.id AND r.run_at IS NOT NULL AND r.run_at <= $2 AND r.next_at IS NULL
		  AND r.status IN ('active', 'paused')`, *routine, now)
}

// dropWaitingRunsTx cancels the runs of routine id that wait to be tried again: the owner (or the
// bot) paused or rescheduled the routine, so they are not wanted.
func dropWaitingRunsTx(ctx context.Context, tx pgx.Tx, id, by string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', canceled_by = $2, finished_at = $3, start_retry_at = NULL
		WHERE routine_id = $1 AND status = 'queued' AND (start_failures > 0 OR start_delayed_since IS NOT NULL)`, id, by, now)
	return err
}

// gateRetryTx follows a gate of routine id that could not run at all: it is tried again, further and
// further apart, for startRetryFor from its slot, a recurring routine's until its next slot at most.
// A recurring routine then waits for that slot, still active; a one-time one is paused and the owner
// told. alertDelayed tells the owner of either once it has gone on for 10 minutes. A one-time one whose
// next try would come at its TooLateAfter or later expires instead: it is returned, for the caller to wake
// its bot (wakeForExpiredTx).
func gateRetryTx(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) (*pending, *expired, error) {
	r, err := scanRoutine(tx.QueryRow(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, ErrNotFound) {
		return nil, nil, nil
	}
	recurring := r.RunAt == nil
	if err != nil || recurring && r.Status != RoutineActive || !recurring && r.Status != RoutineEnded {
		return nil, nil, err // changed since by the owner
	}
	if !recurring && r.tooLateAt(now.Add(max(retryGap(now.Sub(*r.RunAt), true), time.Minute))) {
		x, err := expireRoutineTx(ctx, tx, account, r, "", now)
		return nil, &x, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_routines SET gate_failing_since = coalesce(gate_failing_since, last_fired_at, $2) WHERE id = $1`, r.ID, now); err != nil {
		return nil, nil, err
	}
	if recurring {
		r.StatusReason = "its gate could not run; it is tried again at its next slot"
		if slot, ok := lastSlot(r, now); ok && r.NextAt != nil {
			if at := now.Add(max(retryGap(now.Sub(slot), true), time.Minute)); at.Before(*r.NextAt) {
				r.StatusReason, r.NextAt = "its gate could not run; it is being retried", &at
			}
		}
		return nil, nil, saveRoutine(ctx, tx, r, now)
	}
	waited := now.Sub(*r.RunAt)
	if waited < startRetryFor {
		at := now.Add(max(retryGap(waited, true), time.Minute))
		r.Status, r.StatusReason, r.NextAt = RoutineActive, "its gate could not run; it is being retried", &at
		return nil, nil, saveRoutine(ctx, tx, r, now)
	}
	was := r.Status
	r.Status, r.StatusReason = RoutinePaused, oneTimeGateFailed
	if err := saveMovedRoutine(ctx, tx, r, was, now); err != nil {
		return nil, nil, err
	}
	b, err := loadBotAny(ctx, tx, account, r.BotID)
	if err != nil {
		return nil, nil, err
	}
	p, err := noticeTx(ctx, tx, b, "", "bot_alert", b.Name+" could not start",
		fmt.Sprintf("The routine %q did not run: its gate could not run. Run it from the bot's page if you still want it.", r.Name), UrgencyNormal, now)
	return p, nil, err
}

// lastSlot is the newest slot of recurring routine r in the startRetryFor before now, if any.
func lastSlot(r Routine, now time.Time) (time.Time, bool) {
	c, err := cadenceOf(r)
	if err != nil {
		return time.Time{}, false
	}
	var last time.Time
	for s, ok := c.next(now.Add(-startRetryFor)); ok && !s.After(now); s, ok = c.next(s) {
		last = s
	}
	return last, !last.IsZero()
}

// gateRanTx: a host ran the gate of routine id. If it had been failing to, or its bot was told of, the
// account's outage is over, as when a turn starts (outagePassedTx).
func gateRanTx(ctx context.Context, tx pgx.Tx, id, botID string, now time.Time) error {
	failing, err := gateAfreshTx(ctx, tx, id)
	if err != nil {
		return err
	}
	var away bool // it says nothing of the bot's own host
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_routines r JOIN bots b ON b.id = r.bot_id WHERE r.id = $1 AND r.host <> b.host)`, id).Scan(&away); err != nil {
		return err
	}
	if away {
		return ranAwayTx(ctx, tx, id)
	}
	// A bot whose turns still cannot start is not over its own outage (no model, say).
	var waits, held bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns WHERE bot_id = $1 AND start_delayed_since IS NOT NULL AND status IN ('queued', 'starting') AND NOT `+awayTurn("bot_turns")+`),
		EXISTS (SELECT 1 FROM bot_start_outages WHERE bot_id = $1 AND (told_at IS NOT NULL OR passed_at IS NULL))`, botID).Scan(&waits, &held); err != nil {
		return err
	}
	if !failing && (waits || !held) {
		return nil
	}
	return passOutageTx(ctx, tx, botID, !waits, now)
}

// gateAfreshTx forgets that the gate of routine id has been failing to run, and says whether it had
// been. On its own (the routine was changed, or its bot is paused) it ends no outage: no host ran it.
func gateAfreshTx(ctx context.Context, tx pgx.Tx, id string) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE bot_routines SET gate_failing_since = NULL, gate_alerted_at = NULL,
			status_reason = CASE WHEN run_at IS NULL AND status = 'active' THEN '' ELSE status_reason END
		WHERE id = $1 AND gate_failing_since IS NOT NULL`, id)
	return tag.RowsAffected() > 0, err
}

// startFailureOf is what a finished bot_turn_start with no agent says. It is certain that nothing
// started when the command never left the server (a start still undelivered is expired here, under
// its row lock, so no host can take it afterwards), or when the host says so: of every delivery of it
// (neverGiven; a command keeps its host), or, from an older host, of the only one.
func startFailureOf(ctx context.Context, tx pgx.Tx, commandID string, c commandRow, now time.Time) (startFailure, error) {
	f := startFailure{why: c.errText}
	if f.why == "" {
		f.why = "the host started no agent"
	}
	var sent *time.Time
	var status string
	var attempts int
	err := tx.QueryRow(ctx, `SELECT status, sent_at, attempts FROM commands WHERE id = $1 FOR UPDATE`, commandID).Scan(&status, &sent, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if sent == nil && status == hostclient.CommandQueued {
		if _, err := tx.Exec(ctx, `UPDATE commands SET status = 'expired', finished_at = $2 WHERE id = $1`, commandID, now); err != nil {
			return f, err
		}
		status = hostclient.CommandExpired
	}
	if sent == nil && status == hostclient.CommandExpired {
		f.why = "expired before the host was connected to receive it"
	}
	f.certain = sent == nil && status == hostclient.CommandExpired ||
		c.status == hostclient.CommandFailed && (c.result.NeverGiven || c.result.NotStarted && attempts <= 1)
	return f, nil
}

// lateStartTx follows a start that succeeded after its turn had been given up on: the turn runs
// after all, unless its lane runs another by now (or it was a goal's round, which has a next one,
// or a container's, already removed); then its agent is stopped, and the turn stays failed. A turn
// of another lane is no reason to stop it, unless both work in the bot's main folder: a bot that
// runs one turn at a time has only that. An away one is also too late once its routine has run again, or
// another away turn runs.
func (e *Engine) lateStartTx(ctx context.Context, tx pgx.Tx, t Turn, c commandRow, now time.Time) error {
	var host, runtime string
	var uncertain, busy bool
	if err := tx.QueryRow(ctx, `SELECT t.host, t.runtime, t.start_failed AND t.start_uncertain,
			EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.id <> t.id
				AND ((a.lane_id = t.lane_id OR NOT a.own_folder AND NOT t.own_folder) AND `+blocksNextTurn("$2")+`
				  OR t.away AND (a.away AND a.status IN ('starting', 'running') OR a.lane_id = t.lane_id AND a.created_at > t.created_at AND a.agent_id <> '')))
		FROM bot_turns t WHERE t.id = $1`, t.ID, now).Scan(&host, &runtime, &uncertain, &busy); err != nil {
		return err
	}
	if !uncertain || t.AgentID != "" || runtime != RuntimePaseo {
		return nil
	}
	agent := caller.Clean(c.result.AgentID)
	if busy || t.Kind == "goal" {
		if err := stopAgentTx(ctx, tx, host, agent, now); err != nil {
			return err
		}
		// Nothing of the start is left to come: a retry is free to start another.
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET start_command_id = NULL WHERE id = $1`, t.ID)
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'starting', outcome = '', finished_at = NULL, settled_at = NULL WHERE id = $1`, t.ID); err != nil {
		return err
	}
	return turnRunsTx(ctx, tx, t.ID, c, now)
}

// strayStartTx follows a start that succeeded after a retry had replaced it: the retry does the
// turn's work, so what this one started is stopped.
func (e *Engine) strayStartTx(ctx context.Context, tx pgx.Tx, commandID string, c commandRow, now time.Time) error {
	if c.status != hostclient.CommandSucceeded {
		return nil
	}
	var account int64
	var turn, bot, status, turnHost, host string
	var container bool
	err := tx.QueryRow(ctx, `SELECT r.account_id, t.id::text, t.bot_id::text, t.status, t.host, c.host, coalesce(c.args->'container', 'null'::jsonb) <> 'null'::jsonb
		FROM bot_turn_replaced_starts r JOIN bot_turns t ON t.id = r.turn_id JOIN commands c ON c.id = r.command_id
		WHERE r.command_id = $1 AND r.settled_at IS NULL FOR UPDATE OF r`, commandID).
		Scan(&account, &turn, &bot, &status, &turnHost, &host, &container)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	e.logf("bot %s turn %s: start %s worked after a retry had replaced it: stopping agent %s", bot, turn, commandID, c.result.AgentID)
	switch {
	case c.result.AgentID == "":
	case !container:
		err = stopAgentTx(ctx, tx, host, caller.Clean(c.result.AgentID), now)
	case host != turnHost:
		// On the turn's own host the retry's container replaces this one.
		_, err = e.launcher(RuntimeContainer).CollectWorkspace(ctx, tx, CollectSpec{Account: account, Host: host, Now: now,
			Args: hostclient.BotWorkspaceCollectArgs{BotID: bot, TurnID: turn, Discard: true}})
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_turn_replaced_starts SET settled_at = $2 WHERE command_id = $1`, commandID, now)
	return err
}

// agentInUse is the condition that an unfinished turn runs on agent of host (SQL expressions), or is starting on it.
func agentInUse(host, agent string) string {
	return `EXISTS (SELECT 1 FROM bot_turns u LEFT JOIN commands uc ON uc.id = u.start_command_id
		WHERE u.host = ` + host + ` AND u.status IN ('starting', 'running')
		  AND (u.agent_id = ` + agent + ` OR u.agent_id = '' AND uc.args->>'reuseAgentId' = ` + agent + `))`
}

// stopAgentTx stops agent on host, unless an unfinished turn runs on it: a retry, or a later turn,
// may continue the same warm agent.
func stopAgentTx(ctx context.Context, tx pgx.Tx, host, agent string, now time.Time) error {
	var used bool
	if err := tx.QueryRow(ctx, `SELECT `+agentInUse("$1", "$2"), host, agent).Scan(&used); err != nil || used {
		return err
	}
	_, err := enqueue(ctx, tx, host, hostclient.CancelAgentKind, hostclient.AgentArgs{AgentID: agent}, startTTL, now)
	return err
}

// turnRunsTx records turn id's agent, from its start's result, and that its bot starts again.
func turnRunsTx(ctx context.Context, tx pgx.Tx, id string, c commandRow, now time.Time) error {
	skipReason := clipText(c.result.ReuseSkipReason, 64)
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'running', agent_id = $2, workspace_id = $3, reused_agent = $4,
			transcript_seq = CASE WHEN $4 THEN transcript_seq ELSE -1 END, running_at = coalesce(running_at, $5),
			session_break_reason = CASE WHEN $4 THEN '' WHEN $6 <> '' THEN $6 ELSE session_break_reason END,
			handoff_included = handoff_included AND NOT $4,
			error = '', start_retry_at = NULL, start_failed = false, start_uncertain = false, start_delayed_since = NULL
		WHERE id = $1`, id, caller.Clean(c.result.AgentID), c.result.WorkspaceID, c.result.Reused, now, skipReason); err != nil {
		return err
	}
	if err := oneTimeRanTx(ctx, tx, id, now); err != nil {
		return err
	}
	return outagePassedTx(ctx, tx, id, now)
}

// endedStartTx records the agent of container turn t, from its start's result, if the turn's end came first, and reports
// whether it had: nothing else of the turn changes, and what its end said of its session stands.
func endedStartTx(ctx context.Context, tx pgx.Tx, t Turn, c commandRow, now time.Time) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE bot_turns SET agent_id = coalesce(nullif(agent_id, ''), $2), workspace_id = $3,
			reused_agent = $4 AND session_break_reason = '', handoff_included = handoff_included AND NOT $4,
			session_break_reason = CASE WHEN $4 OR $5 = '' THEN session_break_reason ELSE $5 END,
			transcript_seq = CASE WHEN $4 THEN transcript_seq ELSE -1 END, start_delayed_since = NULL
		WHERE id = $1 AND runtime = 'container' AND NOT start_failed AND (finished_at IS NOT NULL OR idle_since IS NOT NULL)`,
		t.ID, caller.Clean(c.result.AgentID), c.result.WorkspaceID, c.result.Reused, clipText(c.result.ReuseSkipReason, 64))
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if t.Status == TurnCanceled {
		return true, nil
	}
	if err := oneTimeRanTx(ctx, tx, t.ID, now); err != nil {
		return false, err
	}
	return true, outagePassedTx(ctx, tx, t.ID, now)
}

// RetryTurn has the account's turn turnID of the bot ref names, which failed, tried again. One that
// could not start is the same turn, tried now and, if need be, for another while: its messages, or
// its routine's instructions, are done once. One that ran and failed without a reply keeps its
// failure, and a new turn (the one returned) takes its messages, so they are answered once.
func (s *Store) RetryTurn(ctx context.Context, account int64, actor Actor, ref, turnID string) (Turn, error) {
	return s.RetryTurnWithResume(ctx, account, actor, ref, turnID, false)
}

// RetryTurnWithResume is RetryTurn, also resuming a paused bot atomically when resume is true.
// Resuming requires the signed-in owner or an agent approval token that also carries bot_edit
// (ActionBotUpdate); tokens without it are refused with 403 before anything changes.
func (s *Store) RetryTurnWithResume(ctx context.Context, account int64, actor Actor, ref, turnID string, resume bool) (Turn, error) {
	retry := ""
	out, err := s.changeBotTurn(ctx, account, actor, ActionBotTurnRetry, ref, turnID, resume, func(tx pgx.Tx, b Bot, t Turn, now time.Time) error {
		// changeBotTurn holds the row for both kinds of retry.
		var dismissed bool
		if err := tx.QueryRow(ctx, `SELECT dismissed_at IS NOT NULL FROM bot_turns WHERE id=$1`, t.ID).Scan(&dismissed); err != nil {
			return err
		}
		if dismissed {
			return conflict("this turn was dismissed")
		}
		if resume {
			actions, err := s.checkToken(ctx, tx, account, actor, ActionBotUpdate, b.ID)
			if err != nil {
				return err
			}
			if b.Status == StatusPaused {
				was := b
				b.Status = StatusActive
				if err := saveSettings(ctx, tx, b, now); err != nil {
					return err
				}
				if b, err = loadBot(ctx, tx, account, b.ID, false); err != nil {
					return err
				}
				if err := auditBot(ctx, tx, "bot.update", &was, b, now); err != nil {
					return err
				}
				before := snapshotFromBot(was, false, nil)
				if err := s.recordDirect(ctx, tx, account, actor, actions, ActionBotUpdate, ActionBotUpdate, "Resume the bot "+b.Name, &before, snapshotFromBot(b, false, nil)); err != nil {
					return err
				}
			} else if err := s.recordUse(ctx, tx, account, actor, ActionBotUpdate, b.ID); err != nil {
				return err
			}
		}
		if t.Kind == KindReflect {
			return conflict("turn %s is a reflection, which is not retried: have the bot reflect now instead", t.ID)
		}
		if decision, err := oneShotWakeTx(ctx, tx, t, true); err != nil {
			return err
		} else if decision {
			return conflict("this wake is delivered only once")
		}
		if t.Status == TurnFailed && !t.StartFailed {
			var err error
			retry, err = retryFailedTx(ctx, tx, b, t, now)
			return err
		}
		if t.Status != TurnFailed {
			return conflict("turn %s is %s: only a turn that failed is retried", t.ID, t.Status)
		}
		if t.Kind == KindComms {
			return conflict("this was a topic's turn: post in the topic to wake the bot again")
		}
		if t.Kind == "goal" {
			return conflict("this was a goal's round: resume the goal, and its next round takes the message")
		}
		if b.Status != StatusActive {
			return conflict("the bot is %s: resume it first", b.Status)
		}
		var started bool
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT c.status = 'succeeded' FROM commands c WHERE c.id = t.start_command_id), false)
			FROM bot_turns t WHERE t.id = $1`, t.ID).Scan(&started); err != nil {
			return err
		}
		if started {
			return conflict("turn %s did start: its host said so late", t.ID)
		}
		if t.Kind != "message" {
			if t.RoutineID == nil {
				return conflict("the routine of this run was deleted")
			}
			r, err := lockRoutine(ctx, tx, account, b.ID, *t.RoutineID)
			if err != nil {
				return err
			}
			var scheduled bool
			if err := tx.QueryRow(ctx, `SELECT created_by = 'scheduler' FROM bot_turns WHERE id = $1`, t.ID).Scan(&scheduled); err != nil {
				return err
			}
			if scheduled && r.tooLateAt(now) {
				return conflict("the routine is past its too-late time: use Run now if it is still wanted")
			}
			if _, reason, err := routineBlocked(ctx, tx, r, true); err != nil || reason != "" {
				if err == nil {
					err = conflict("%s", reason)
				}
				return err
			}
		} else if ok, err := hasRetryInputTx(ctx, tx, t.ID); err != nil {
			return err
		} else if !ok {
			return conflict("there are no messages left to retry")
		}
		// Why it failed stays until it runs: the chat shows it meanwhile.
		if err := requeueTurnTx(ctx, tx, t.ID, t.Error, nil, now.Add(startRetryFor), now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET start_delayed_since = NULL, start_alerted = false, retry_alerted_at = NULL,
			failure_event_id = NULL, start_event_id = NULL, failure_notice_state = NULL, failure_notice_recorded_at = NULL
			WHERE id = $1`, t.ID); err != nil {
			return err
		}
		return oneTimeWaitsTx(ctx, tx, t.RoutineID, "its run is being retried", true, now)
	})
	if err != nil || retry == "" {
		return out, err
	}
	return s.GetTurn(ctx, account, retry)
}

// A reminder or recovery can quote an instruction that ended while it
// waited. Use the same check on dispatch, provider retry and recall.
// A copy of the owner's answer is conversation history, not a wake.
const closedWakeSQL = `(m.role='user' AND m.origin_class='system' AND m.copy_of_message_id IS NULL AND m.asked_message_id IS NOT NULL
 AND EXISTS (SELECT 1 FROM bot_requests w WHERE w.asked_message_id=m.asked_message_id AND w.ended_at IS NOT NULL))`

// Unknown historical messages, like messages without a record, have no
// end. An independent run result survives, but only as a plain ending.
const messageInputSQL = `NOT EXISTS (SELECT 1 FROM bot_requests q
 WHERE q.asked_message_id=coalesce(m.copy_of_message_id,m.id) AND q.ended_at IS NOT NULL)
 AND (NOT ` + closedWakeSQL + ` OR EXISTS (SELECT 1 FROM bot_run_outcomes o WHERE o.message_id=m.id))`

const inputBodySQL = `CASE WHEN ` + closedWakeSQL + ` THEN (
 SELECT string_agg('Run '||o.run_id::text||' '||CASE r.status WHEN 'succeeded' THEN 'finished'
   WHEN 'canceled' THEN 'was canceled' ELSE r.status END||'.', E'\n' ORDER BY o.run_id)
 FROM bot_run_outcomes o JOIN workflow_runs r ON r.id=o.run_id WHERE o.message_id=m.id
) ELSE m.body END`

const hasRetryInputSQL = `EXISTS (SELECT 1 FROM bot_messages m WHERE m.turn_id=$1 AND m.role='user' AND ` + messageInputSQL + `)`

func hasRetryInputTx(ctx context.Context, tx pgx.Tx, turn string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, "SELECT "+hasRetryInputSQL, turn).Scan(&ok)
	return ok, err
}

// The message trigger includes closed questions. If one of them won,
// point to the newest remaining owner message, or the remaining work.
func refreshQuestionTx(ctx context.Context, tx pgx.Tx, t *Turn) error {
	err := tx.QueryRow(ctx, `UPDATE bot_turns t SET asked_message_id=i.asked,from_owner=i.owner
 FROM (SELECT coalesce(max(m.id) FILTER (WHERE m.origin_class='owner'),max(m.copy_of_message_id),min(m.asked_message_id)) AS asked,
              bool_or(m.origin_class='owner') AS owner
       FROM bot_messages m WHERE m.turn_id=$1 AND m.role='user' AND `+messageInputSQL+`) i
 WHERE t.id=$1 AND i.owner IS NOT NULL AND EXISTS (
     SELECT 1 FROM bot_messages m JOIN bot_requests q ON q.asked_message_id=coalesce(m.copy_of_message_id,m.id)
     WHERE m.turn_id=t.id AND m.role='user' AND q.asked_message_id=t.asked_message_id AND q.ended_at IS NOT NULL)
 RETURNING coalesce(t.asked_message_id,0),t.from_owner`, t.ID).Scan(&t.AskedMessageID, &t.FromOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// retryFailedTx queues a turn that answers the messages of failed turn t, which ran, and returns it.
func retryFailedTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, now time.Time) (string, error) {
	if t.Kind != "message" {
		return "", conflict("turn %s answers no message: a goal goes on by itself, and a routine has Run now", t.ID)
	}
	if t.Replied {
		return "", conflict("turn %s did reply before it failed", t.ID)
	}
	if b.Status != StatusActive {
		return "", conflict("the bot is %s: resume it first", b.Status)
	}
	var waiting bool // its messages move to its retry
	if err := tx.QueryRow(ctx, `SELECT `+hasRetryInputSQL+`
		AND NOT EXISTS (SELECT 1 FROM bot_turns WHERE retry_of_turn_id = $1)`, t.ID).Scan(&waiting); err != nil {
		return "", err
	}
	if !waiting {
		return "", conflict("turn %s has been retried already or has no messages left to retry", t.ID)
	}
	exclude := ""
	if _, provider := DetectProviderError("", t.Error); provider && t.Provider != "" && t.Model != "" {
		exclude = t.Provider + "/" + t.Model
	}
	// An alert of this failure that quiet hours held back has nothing left to say.
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = coalesce(retry_alerted_at, $2) WHERE id = $1`, t.ID, now); err != nil {
		return "", err
	}
	return queueRetryTx(ctx, tx, t.ID, exclude, now)
}

// DismissTurn takes the account's turn turnID of the bot ref names, which failed to answer a message,
// off the owner's Needs you list: they need no answer any more. Doing it again changes nothing.
func (s *Store) DismissTurn(ctx context.Context, account int64, actor Actor, ref, turnID string) (Turn, error) {
	return s.changeBotTurn(ctx, account, actor, "", ref, turnID, false, func(tx pgx.Tx, _ Bot, t Turn, now time.Time) error {
		if t.Status != TurnFailed || t.Kind != "message" {
			return conflict("turn %s is a %s that is %s: only a message that a bot failed to answer is dismissed", t.ID, t.Kind, t.Status)
		}
		// A retry may have won this turn's lock and taken its messages.
		// Undo that transfer before recording Never mind. Never cancel
		// work already starting or discard a new message on the retry.
		var retry string
		err := tx.QueryRow(ctx, `SELECT r.id::text FROM bot_turns r JOIN bot_turns failed ON failed.id=r.retry_of_turn_id
 WHERE failed.id=$1 AND failed.dismissed_at IS NULL`, t.ID).Scan(&retry)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if retry != "" {
			// Serialize with a new post joining the queue. Our failed
			// turn is already locked, so never wait for the bot here.
			locked, err := tx.Exec(ctx, `SELECT 1 FROM bots WHERE id=$1 FOR NO KEY UPDATE SKIP LOCKED`, t.BotID)
			if err != nil {
				return err
			}
			if locked.RowsAffected() == 0 {
				return conflict("the bot is busy, try Never mind again")
			}
			tag, err := tx.Exec(ctx, `UPDATE bot_turns SET status='canceled',outcome='canceled',canceled_by=$2,
 finished_at=$3,start_retry_at=NULL WHERE id=(SELECT id FROM bot_turns
 WHERE id=$1 AND status='queued' AND NOT EXISTS (
   SELECT 1 FROM bot_messages m WHERE m.turn_id=$1 AND m.role='user' AND m.created_at>$4)
 FOR UPDATE SKIP LOCKED)`, retry, actor.Name, now, t.FinishedAt)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return conflict("the retry of turn %s has changed, check the chat", t.ID)
			}
		}
		source := t.ID
		if retry != "" {
			source = retry
		}
		if err := takeMessagesTx(ctx, tx, source, 0, now); err != nil {
			return err
		}
		if retry != "" {
			if _, err := tx.Exec(ctx, `UPDATE bot_messages SET turn_id=$1 WHERE turn_id=$2 AND role='user'`, t.ID, retry); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET dismissed_at = coalesce(dismissed_at, $2) WHERE id = $1`, t.ID, now)
		return requestLockError(err)
	})
}

// changeBotTurn runs fn on the account's turn turnID of the bot ref names, under the turn's row
// lock, as actor (whose token, if any, must allow action), and returns the turn as fn left it. The bot
// comes before the turn (workflow.LockForBotChange): locked when fn changesBot, else by the share that the record of a
// token's use, or a retry, takes of it too.
func (s *Store) changeBotTurn(ctx context.Context, account int64, actor Actor, action, ref, turnID string, changesBot bool,
	fn func(tx pgx.Tx, b Bot, t Turn, now time.Time) error) (Turn, error) {
	var out Turn
	err := s.change(ctx, account, actor, func(tx pgx.Tx) error {
		var b Bot
		var err error
		if changesBot {
			b, err = loadBot(ctx, tx, account, ref, true)
		} else {
			b, err = loadBotShared(ctx, tx, account, ref)
		}
		if err != nil {
			return err
		}
		t, err := lockTurn(ctx, tx, account, turnID)
		if err != nil {
			return err
		}
		if t.BotID != b.ID {
			return ErrNotFound
		}
		if err := fn(tx, b, t, s.now()); err != nil {
			return err
		}
		if action == ActionBotTurnRetry && t.Kind == "message" {
			if err := needshistory.Retried(ctx, tx, account, t.ID, actor.TokenID != "", s.now()); err != nil {
				return err
			}
		}
		if err := s.useToken(ctx, tx, account, actor, action, b.ID); err != nil {
			return err
		}
		if err := publish(ctx, tx, account, b.ID); err != nil {
			return err
		}
		out, err = scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns WHERE id = $1`, t.ID))
		return err
	})
	return out, err
}
