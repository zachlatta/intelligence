package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// How long a turn may run. The messages of a chat wait behind its running turn, so one that takes on
// heavy work itself keeps the owner waiting: at wrapUpAfter, and once more at wrapUpFirmAfter, it is told
// to save what it found, hand the rest on and answer, so that it ends within 10 minutes. At its limit it is
// stopped and the owner hears of it. A goal's round is told the same, as its next round goes on from its
// checkpoint. A reflection is meant to take long, with nobody waiting for it: it is told nothing.
const (
	chatTurnLimit    = 20 * time.Minute // a chat, routine or topic turn, unless it or its bot has a limit of its own
	goalTurnLimit    = 30 * time.Minute // a goal's round, unless it has a limit of its own
	reflectTurnLimit = 2 * time.Hour
	wrapUpAfter      = 5 * time.Minute // or, once, half a limit of its own that is above the usual one (wrapUpTimes)
	wrapUpFirmAfter  = 8 * time.Minute // told again, more firmly
	wrapUpRetry      = 2 * time.Minute // word to wrap up is not sent sooner than this after the last, whether that arrived or not

	minTurnLimitMinutes = 15
	maxTurnLimitMinutes = 240
)

func checkTurnLimit(name string, minutes int) error {
	if minutes != 0 && (minutes < minTurnLimitMinutes || minutes > maxTurnLimitMinutes) {
		return bad("%s is %d to %d minutes, or 0 for the default (%d), not %d", name, minTurnLimitMinutes, maxTurnLimitMinutes, int(chatTurnLimit.Minutes()), minutes)
	}
	return nil
}

// round: x is a goal's round.
func (x running) round() bool { return x.kind != KindReflect && (x.ofGoal || x.kind == "goal") }

// usualLimit is how long a turn of x's kind may run, with no limit of its own or its bot's.
func (x running) usualLimit() time.Duration {
	switch {
	case x.kind == KindReflect:
		return reflectTurnLimit
	case x.round():
		return goalTurnLimit
	}
	return chatTurnLimit
}

// limit is how long x may run.
func (e *Engine) limit(x running) time.Duration {
	switch {
	case x.limitMinutes > 0:
		return time.Duration(x.limitMinutes) * time.Minute
	case e.TurnTimeout > 0:
		return e.TurnTimeout
	}
	return x.usualLimit()
}

// late: x is past its limit and is to be stopped. One whose agent has ended it by itself is not: it ends as any
// other once its transcript is whole, so an answer given just before the limit is not lost.
func (e *Engine) late(x running, now time.Time) bool {
	return now.Sub(x.since) > e.limit(x) && !x.ended()
}

const timedOutPrefix = "timed out after "

// timedOutAfter is the error of a turn stopped at its limit.
func timedOutAfter(limit time.Duration) string {
	return fmt.Sprintf(timedOutPrefix+"%d minutes", int(limit.Minutes()))
}

// wrapUpTimes are when a turn is told to wrap up, by how long it has run: twice, or once at half its limit when
// that is longer than is usual for its kind (own).
func wrapUpTimes(limit time.Duration, own bool) []time.Duration {
	if own {
		return []time.Duration{limit / 2}
	}
	return []time.Duration{wrapUpAfter, wrapUpFirmAfter}
}

// wrapUpDue: x has run long enough to be told to wrap up, and its agent, still at work, was not yet, or not
// again. A container's is at work until its host says that the turn is over (FinishContainer); the host does not pass
// the word on to one that is idle. What the turn did so far is no reason to leave it be: one that replied, notified or
// kept quiet holds up its lane as long as its agent works on.
func (e *Engine) wrapUpDue(x running, now time.Time) bool {
	ran, limit := now.Sub(x.since), e.limit(x)
	working := x.agentStatus == "running"
	if x.runtime == RuntimeContainer {
		working = x.idleSince == nil
	}
	if x.kind == KindReflect || x.agentID == "" || !working || x.steerPending ||
		x.wrapUpTried != nil && now.Sub(*x.wrapUpTried) < wrapUpRetry || ran >= limit {
		return false
	}
	for _, at := range slices.Backward(wrapUpTimes(limit, limit > x.usualLimit())) {
		if ran >= at { // the last one due: one that was missed is not made up for
			return x.toldFor() < at
		}
	}
	return false
}

// toldFor is how long x had run when it was sent the last word to wrap up that arrived, or -1. A later one that did
// not arrive has a wrapUpTried after wrapUpAt.
func (x running) toldFor() time.Duration {
	switch {
	case x.wrapUpAt == nil:
		return -1
	case x.wrapUpTried == nil || x.wrapUpTried.After(*x.wrapUpAt):
		return x.wrapUpAt.Sub(x.since)
	}
	return x.wrapUpTried.Sub(x.since)
}

// wrapUp steers word to wrap up into x's agent, once it is due.
func (e *Engine) wrapUp(ctx context.Context, x running, now time.Time) error {
	if !e.wrapUpDue(x, now) {
		return nil
	}
	return e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		t, y, ok, err := lockRunning(ctx, tx, x.account, x.id)
		if err != nil || !ok || !e.wrapUpDue(y, now) {
			return nil, err // it moved since it was read
		}
		// A last word to an agent that is done would keep its turn open: it is left its finishedQuiet first, which waits for its host.
		if quiet, done, err := e.looksFinished(ctx, tx, y, now); err != nil || done && quiet < finishedQuiet {
			return nil, err
		}
		b, err := loadBotAny(ctx, tx, x.account, t.BotID)
		if err != nil {
			return nil, err
		}
		text := wrapUpText(b, t, y.round(), y.wrapUpAt != nil, now.Sub(y.since), e.limit(y))
		args := steerInto(y.runtime, t.ID, t.AgentID, text)
		args.OnlyIfRunning = args.BotTurnID != ""
		var command *string
		if err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint: a refused command is tried again later
			d, err := enqueue(ctx, sp, t.Host, hostclient.SendMessageKind, args, steerTTL, now)
			command = &d.CommandID
			return err
		}); err != nil {
			e.logf("bot %s: turn %s not told to wrap up: %v", b.ID, t.ID, err)
			command = nil
		}
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET wrap_up_command_id = $2::uuid, wrap_up_tried_at = $3 WHERE id = $1`, t.ID, command, now)
		return nil, err
	})
}

// wrapUpText is word to wrap up. round: t is a goal's round; again: it was told before.
func wrapUpText(b Bot, t Turn, round, again bool, ran, limit time.Duration) string {
	now, last := "Wrap up now, to end before 10 minutes", "Then reply now: what is done, what is not, and what you handed on."
	if ran >= 10*time.Minute {
		now = "Wrap up now"
	}
	if again {
		now = "You were told before and still work. Stop now: finish the step you are in and end the turn"
	}
	if round {
		last = "Record the checkpoint (`intelligence bot goal checkpoint`) with what is done and what is next, and end this round: the next round goes on from it."
	}
	return fmt.Sprintf("--- Time check for your turn %s (bot %s) ---\n\n"+
		"This turn has run for %d minutes, and other messages may be waiting behind it. It is stopped at %d minutes, and what you have not posted by then is lost. %s:\n\n"+
		"- First finish an urgent safety step (heat, locks, a guest who cannot get in) or an owner's decision you are carrying out or passing on. Never drop one for this. Your own rules on notices, nights included, still hold.\n"+
		"- Save what you found so far, and start nothing else new here.\n"+
		"- Hand longer work (a build, a merge, a long browser task) to a workflow run, with what you found; if you cannot start one, leave it undone and say so.\n"+
		"- Leave nothing half changed.\n"+
		"- %s If your whole answer is already sent, or a routine or round has nothing to tell, answer exactly "+NoReply+".\n\n"+
		"Your last message of the turn is posted, after a `bot reply` too: give your answer in full.\n",
		t.ID, b.Slug, int(ran.Minutes()), int(limit.Minutes()), now, last)
}

// toldToWrapUp follows the send_message of wrapUp commandID, if it is one: once delivered, it keeps the
// turn open a moment, as any follow-up does (reconcile). A container's idle_since is its host's word that it is over.
func (e *Engine) toldToWrapUp(ctx context.Context, commandID string, c commandRow) error {
	_, err := e.Store.DB.Exec(ctx, `UPDATE bot_turns SET wrap_up_command_id = NULL,
			wrap_up_at = CASE WHEN $2 AND status = 'running' THEN $3 ELSE wrap_up_at END,
			idle_since = CASE WHEN $2 AND runtime = 'paseo' THEN NULL ELSE idle_since END
		WHERE wrap_up_command_id = $1`, commandID, c.status == hostclient.CommandSucceeded, e.Store.now())
	return err
}

// tellTimeoutNotPauseTx: timed-out turn t paused its routine, and the pause's own notice will not go out: the
// bot's policy is urgent_only, or a notice the turn sent before stands for it. The owner is then told that
// the turn was stopped, which says of the pause too; it is true when that is so.
func tellTimeoutNotPauseTx(ctx context.Context, tx pgx.Tx, t Turn, now time.Time) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE bot_routines r SET pause_alerted_at = coalesce(r.pause_alerted_at, $2) FROM bots b
		WHERE r.id = $1 AND b.id = r.bot_id AND (r.pause_alerted_at IS NOT NULL OR b.notify_policy = 'urgent_only')`, t.RoutineID, now)
	return tag.RowsAffected() > 0, err
}

// timedOutNotice is what the owner is told of a turn that was stopped at its limit; unanswered: it leaves
// a message of theirs without an answer.
func timedOutNotice(ctx context.Context, tx pgx.Tx, b Bot, t Turn, why string, unanswered bool) (title, body string, err error) {
	what := "A turn"
	if t.RoutineID != nil {
		var name string
		if err := tx.QueryRow(ctx, `SELECT name FROM bot_routines WHERE id = $1`, *t.RoutineID).Scan(&name); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", "", err
		}
		if what = "A routine"; name != "" {
			what = fmt.Sprintf("The routine %q", name)
		}
	}
	body = what + " ran too long and was stopped: it " + why + "."
	if unanswered {
		body = "Your message was not answered. " + body
	}
	if t.RoutineID != nil {
		var paused bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_routines WHERE id = $1 AND status = 'auto_paused')`, *t.RoutineID).Scan(&paused); err != nil {
			return "", "", err
		}
		if paused {
			body += " It kept failing, so it is paused: fix it, then resume it."
		}
	}
	ran, _, _ := strings.Cut(strings.TrimPrefix(why, timedOutPrefix), ";") // without its host's outage (diedAwayTx)
	return b.Name + " was stopped after " + ran, body + " What it had already done stays done.", nil
}

// LimitTurn gives the account's unfinished turn turnID of the bot ref names minutes to run, counted from
// when it began to, in place of its bot's limit; 0 takes that back.
func (s *Store) LimitTurn(ctx context.Context, account int64, actor Actor, ref, turnID string, minutes int) (Turn, error) {
	if err := checkTurnLimit("minutes", minutes); err != nil {
		return Turn{}, err
	}
	return s.changeBotTurn(ctx, account, actor, "", ref, turnID, false, func(tx pgx.Tx, _ Bot, t Turn, _ time.Time) error {
		switch t.Status {
		case TurnQueued, TurnStarting, TurnRunning:
		default:
			return conflict("turn %s already %s", t.ID, t.Status)
		}
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET turn_limit_minutes = nullif($2, 0) WHERE id = $1`, t.ID, minutes)
		return err
	})
}
