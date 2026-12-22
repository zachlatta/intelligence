package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A turn that cannot start (README, Bots: a turn that cannot start). While it is certain that no
// agent got it, it goes back to the queue and is tried again for a limited time. When that runs
// out, or it is not certain, it fails with start_failed set, the owner is told, and only the
// owner (RetryTurn) has it tried again. None of it counts against a routine or uses one up.

// How long a turn's start is retried, and how far apart.
const (
	startRetryFor     = time.Hour        // from its first failure
	oneTimeRetryFor   = 24 * time.Hour   // a one-time routine's own run: there is no next slot
	startRetryFirst   = 15 * time.Second // the first gap; it doubles
	startRetryGap     = 5 * time.Minute  // the longest gap
	oneTimeRetryGap   = 15 * time.Minute // the longest gap past the first hour
	lateAfter         = 5 * time.Minute  // a turn this far behind its time is told so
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
	if oneTime && waited >= startRetryFor {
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
	why := clipText(couldNotStart+f.why, maxSummaryBytes/4)
	var until *time.Time
	var oneTime bool
	if err := tx.QueryRow(ctx, `SELECT t.start_retry_until, coalesce(t.created_by = 'scheduler' AND r.run_at IS NOT NULL, false)
		FROM bot_turns t LEFT JOIN bot_routines r ON r.id = t.routine_id WHERE t.id = $1`, t.ID).Scan(&until, &oneTime); err != nil {
		return nil, err
	}
	window := startRetryFor
	if oneTime {
		window = oneTimeRetryFor
	}
	if until == nil {
		u := now.Add(window)
		until = &u
	}
	acted := t.AgentID != "" || t.Replied || t.NotifyCount > 0 || t.Outcome != ""
	if f.certain && !f.permanent && !acted && now.Before(*until) {
		at := now.Add(retryGap(window-until.Sub(now), oneTime))
		if at.After(*until) {
			at = *until
		}
		if err := requeueTurnTx(ctx, tx, t.ID, why, &at, *until); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET start_failures = start_failures + 1 WHERE id = $1`, t.ID); err != nil {
			return nil, err
		}
		if err := oneTimeWaitsTx(ctx, tx, t.RoutineID, why+"; it is being retried", now); err != nil {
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
		if _, err := tx.Exec(ctx, `UPDATE bot_routines SET status = 'paused', status_reason = $2, updated_at = $3
			WHERE id = $1 AND run_at IS NOT NULL AND next_at IS NULL AND run_at <= $3`, *t.RoutineID, oneTimeNotDone, now); err != nil {
			return nil, err
		}
	}
	if err := publish(ctx, tx, account, t.BotID); err != nil {
		return nil, err
	}
	return startFailedNoticeTx(ctx, tx, account, t, now)
}

// startFailedNoticeTx tells the owner of a turn given up on: a message's, a one-time routine's, or
// a recurring routine's first in a row. A goal says so itself when it pauses.
func startFailedNoticeTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, now time.Time) (*pending, error) {
	if t.Kind == "goal" {
		return nil, nil
	}
	body := "Your message was not answered: the bot could not start. Open the chat to retry it."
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
	b, err := loadBotAny(ctx, tx, account, t.BotID)
	if err != nil {
		return nil, err
	}
	return noticeTx(ctx, tx, b, "bot_alert", b.Name+" could not start", body, UrgencyNormal, now)
}

// requeueTurnTx puts turn id back in the queue as if it had never started, to be tried at at (nil:
// as soon as its bot is free), with nothing left of its last start but the count of them.
func requeueTurnTx(ctx context.Context, tx pgx.Tx, id, why string, at *time.Time, until time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'queued', outcome = '', error = $2, start_retry_at = $3, start_retry_until = $4,
			start_failed = false, start_uncertain = false, finished_at = NULL, settled_at = NULL, started_at = NULL, running_at = NULL,
			idle_since = NULL, host = '', runtime = '', provider = '', model = '', thinking = '', isolated_session = false,
			start_command_id = NULL, workspace_id = '', container_id = '', base_files = '{}', transcript_seq = -1,
			model_group_id = NULL, model_suggestion_id = NULL
		WHERE id = $1`, id, why, at, until)
	return err
}

// oneTimeWaitsTx keeps a one-time routine whose slot has come active while its run waits to
// start (FireDue leaves it alone meanwhile), saying why.
func oneTimeWaitsTx(ctx context.Context, tx pgx.Tx, routine *string, why string, now time.Time) error {
	if routine == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE bot_routines SET status = 'active', status_reason = $2, updated_at = $3
		WHERE id = $1 AND run_at IS NOT NULL AND run_at <= $3 AND next_at IS NULL`, *routine, why, now)
	return err
}

// oneTimeRanTx ends a one-time routine whose run has an agent now.
func oneTimeRanTx(ctx context.Context, tx pgx.Tx, turn string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_routines r SET status = 'ended', status_reason = 'fired its one time', updated_at = $2
		FROM bot_turns t WHERE t.id = $1 AND r.id = t.routine_id AND r.run_at IS NOT NULL AND r.run_at <= $2 AND r.next_at IS NULL
		  AND r.status IN ('active', 'paused')`, turn, now)
	return err
}

// dropWaitingRunsTx cancels the runs of routine id that wait to be tried again: the owner (or the
// bot) paused, rescheduled or deleted the routine, so they are not wanted.
func dropWaitingRunsTx(ctx context.Context, tx pgx.Tx, id, by string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', canceled_by = $2, finished_at = $3, start_retry_at = NULL
		WHERE routine_id = $1 AND status = 'queued' AND start_failures > 0`, id, by, now)
	return err
}

// gateRetryTx follows a gate of routine id that could not run at all. A recurring routine has its
// next slot. A one-time routine's is tried again, further and further apart, until oneTimeRetryFor
// past its time; then the routine is paused and the owner told.
func gateRetryTx(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) (*pending, error) {
	r, err := scanRoutine(tx.QueryRow(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil || r.RunAt == nil || r.Status != RoutineEnded {
		return nil, err // recurring, or changed since by the owner
	}
	waited := now.Sub(*r.RunAt)
	if waited < oneTimeRetryFor {
		at := now.Add(max(retryGap(waited, true), time.Minute))
		r.Status, r.StatusReason, r.NextAt = RoutineActive, "its gate could not run; it is being retried", &at
		return nil, saveRoutine(ctx, tx, r, now)
	}
	r.Status, r.StatusReason = RoutinePaused, oneTimeGateFailed
	if err := saveRoutine(ctx, tx, r, now); err != nil {
		return nil, err
	}
	b, err := loadBotAny(ctx, tx, account, r.BotID)
	if err != nil {
		return nil, err
	}
	return noticeTx(ctx, tx, b, "bot_alert", b.Name+" could not start",
		fmt.Sprintf("The routine %q did not run: its gate could not run. Run it from the bot's page if you still want it.", r.Name), UrgencyNormal, now)
}

// startFailureOf is what a finished bot_turn_start with no agent says. It is certain that nothing
// started when the command never left the server (a start still undelivered is expired here, under
// its row lock, so no host can take it afterwards), or when the only host delivery of it says so.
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
		c.status == hostclient.CommandFailed && c.result.NotStarted && attempts <= 1
	return f, nil
}

// lateStartTx follows a start that succeeded after its turn had been given up on: the turn runs
// after all, unless its bot runs another by now (or it was a goal's round, which has a next one,
// or a container's, already removed); then its agent is stopped, and the turn stays failed.
func (e *Engine) lateStartTx(ctx context.Context, tx pgx.Tx, t Turn, c commandRow, now time.Time) error {
	var host, runtime string
	var uncertain, busy bool
	if err := tx.QueryRow(ctx, `SELECT t.host, t.runtime, t.start_failed AND t.start_uncertain,
			EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.id <> t.id AND `+strings.ReplaceAll(blocksNextTurn, "$now", "$2")+`)
		FROM bot_turns t WHERE t.id = $1`, t.ID, now).Scan(&host, &runtime, &uncertain, &busy); err != nil {
		return err
	}
	if !uncertain || t.AgentID != "" || runtime != RuntimePaseo {
		return nil
	}
	agent := cleanAgentID(c.result.AgentID)
	if busy || t.Kind == "goal" {
		if _, err := enqueue(ctx, tx, host, hostclient.CancelAgentKind, hostclient.AgentArgs{AgentID: agent}, startTTL, now); err != nil {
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

// turnRunsTx records turn id's agent, from its start's result.
func turnRunsTx(ctx context.Context, tx pgx.Tx, id string, c commandRow, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'running', agent_id = $2, workspace_id = $3, reused_agent = $4,
			transcript_seq = CASE WHEN $4 THEN transcript_seq ELSE -1 END, running_at = coalesce(running_at, $5),
			error = '', start_retry_at = NULL, start_failed = false, start_uncertain = false
		WHERE id = $1`, id, cleanAgentID(c.result.AgentID), c.result.WorkspaceID, c.result.Reused, now); err != nil {
		return err
	}
	return oneTimeRanTx(ctx, tx, id, now)
}

// RetryTurn has the account's turn turnID of the bot ref names, which could not start, tried again
// now and, if need be, for another while. It is the same turn: its messages, or its routine's
// instructions, are done once.
func (s *Store) RetryTurn(ctx context.Context, account int64, actor Actor, ref, turnID string) (Turn, error) {
	return s.changeBotTurn(ctx, account, actor, ActionBotTurnRetry, ref, turnID, func(tx pgx.Tx, b Bot, t Turn, now time.Time) error {
		if t.Status != TurnFailed || !t.StartFailed {
			return conflict("turn %s is %s: only a turn that could not start is retried", t.ID, t.Status)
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
		window := startRetryFor
		if t.Kind != "message" {
			if t.RoutineID == nil {
				return conflict("the routine of this run was deleted")
			}
			r, err := lockRoutine(ctx, tx, account, b.ID, *t.RoutineID)
			if err != nil {
				return err
			}
			if _, reason, err := routineBlocked(ctx, tx, r, true); err != nil || reason != "" {
				if err == nil {
					err = conflict("%s", reason)
				}
				return err
			}
			if r.RunAt != nil {
				window = oneTimeRetryFor
			}
		}
		if err := requeueTurnTx(ctx, tx, t.ID, "", nil, now.Add(window)); err != nil {
			return err
		}
		return oneTimeWaitsTx(ctx, tx, t.RoutineID, "its run is being retried", now)
	})
}

// changeBotTurn runs fn on the account's turn turnID of the bot ref names, under the turn's row
// lock, as actor (whose token, if any, must allow action), and returns the turn as fn left it.
func (s *Store) changeBotTurn(ctx context.Context, account int64, actor Actor, action, ref, turnID string,
	fn func(tx pgx.Tx, b Bot, t Turn, now time.Time) error) (Turn, error) {
	var out Turn
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, false)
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
