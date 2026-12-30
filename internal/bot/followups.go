package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Kept promises (README, Bots: Kept promises). A bot that tells the owner it will come back later says so to the
// server too (`intelligence bot reply --later`), which holds it to that (bot_followups): when the time comes and
// nothing more was sent about their message, the bot is woken, once; when still nothing comes, the owner is told,
// once. The server never guesses a promise from the words of a reply.

const (
	minFollowup = time.Minute
	maxFollowup = 30 * 24 * time.Hour
	// followupGrace is how long a bot that was woken for its promise has before the owner is told.
	followupGrace = 10 * time.Minute
)

// What closes a promise (bot_followups.closed_by), beside what followupClosed finds.
const (
	followupReplaced = "replaced" // by a newer one about the same message, or the owner stopped its turn, or its request closed or was opened again
	followupAlerted  = "alerted"  // the owner was told that it was not kept
	followupDropped  = "dropped"  // its bot was archived, or tells the owner nothing (notify policy)
)

// followupTime is when later, a time from now (2h, 45m) or an RFC 3339 one, is.
func followupTime(later string, now time.Time) (time.Time, error) {
	later = strings.TrimSpace(later)
	at, err := time.Parse(time.RFC3339, later)
	if err != nil {
		d, derr := time.ParseDuration(later)
		if derr != nil {
			return at, bad("--later is a time from now, such as 45m or 2h, or an RFC 3339 time, not %q", clipText(later, 60))
		}
		if d > maxFollowup { // before it is added: a very long one is past any time
			return at, bad("--later is at most 30 days from now")
		}
		at = now.Add(d)
	}
	switch {
	case !at.After(now):
		return at, bad("--later is in the past: %s", at.UTC().Format(time.RFC3339))
	case at.Before(now.Add(minFollowup)):
		return at, bad("--later is at least a minute from now")
	case at.After(now.Add(maxFollowup)):
		return at, bad("--later is at most 30 days from now")
	}
	return at, nil
}

// ReplyLater is Reply that promises to come back about the owner's message by later (followupTime).
func (s *Store) ReplyLater(ctx context.Context, account int64, host, turnID, text, later string) (Message, error) {
	if strings.TrimSpace(later) == "" {
		return Message{}, bad("--later needs a time: 45m, 2h, or an RFC 3339 time")
	}
	return s.reply(ctx, account, host, turnID, text, false, later)
}

// mayPromise refuses a promise from turn t when no message of the owner's is in it.
func mayPromise(t Turn) error {
	if t.Kind != "message" || !t.FromOwner || t.AskedMessageID == 0 {
		return conflict("--later is a promise to the owner about their message, and this turn has none of theirs: send the reply without it")
	}
	return nil
}

// promiseTx records that reply m of turn t promises to come back by at, in place of what was promised about the
// same message before.
func promiseTx(ctx context.Context, tx pgx.Tx, t Turn, m *Message, at, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_followups SET closed_at = $2, closed_by = $3 WHERE asked_message_id = $1 AND closed_at IS NULL`, t.AskedMessageID, now, followupReplaced); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bot_followups (account_id, bot_id, asked_message_id, promise_message_id, turn_id, due_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, t.Account, t.BotID, t.AskedMessageID, m.ID, t.ID, at, now); err != nil {
		return err
	}
	m.AnswerNote = fmt.Sprintf("Promise kept for you until %s: if you have sent nothing more about their message by then, you are woken.", at.UTC().Format(time.RFC3339))
	return nil
}

// followupClosed is what has closed open promise f by now, as an SQL expression, NULL for nothing. Only what the
// owner can see closes it: the first thing the bot said since, and no ack, about their message, where they sent it or in
// the main chat, in a turn that works for it or as a post. It is a goal's (goal) when a goal for the message said it, a run's
// (run) when the turn that was told of the end of one did, and else an answer. The text that the turn which promised ends
// with, posted after its reply (takeFinalAnswer), is none: a last remark is not what was promised. What only the bot was told, or only a goal's
// record has, closes nothing, nor does work that goes on: the bot promised to come back by then all the same.
//
// Without OwnerMain a goal's own notices in the chat name no message, so there the goal's record says that it
// told of its end, pause or question: settleGoalTurnTx, which names its turn on the event, does both at once. What the owner, or the bot
// by itself, did to the goal has no turn there, and was told to nobody.
// Nor was a question that another bot reviews first (goalReviewTx): its pause has the question's decision.
const followupClosed = `CASE
	WHEN EXISTS (SELECT 1 FROM bots b WHERE b.id = f.bot_id AND b.deleted_at IS NOT NULL) THEN '` + followupDropped + `'
	-- Provider and owner retries can follow one another. Follow only
	-- this promise's descendants, bounding the walk even on a bad link.
	-- queueRetryTx moves the reminder message to the latest attempt.
	WHEN EXISTS (
		WITH RECURSIVE attempts(id, depth) AS (
			SELECT f.turn_id, 0
			UNION ALL
			SELECT r.id, a.depth+1 FROM attempts a JOIN bot_turns r ON r.retry_of_turn_id=a.id
			WHERE a.depth<64 AND r.bot_id=f.bot_id
		)
		SELECT 1 FROM (
			SELECT id FROM attempts
			UNION ALL SELECT turn_id FROM bot_messages WHERE id=f.wake_message_id
		) linked JOIN bot_turns t ON t.id=linked.id
		WHERE t.status='canceled' AND t.canceled_by LIKE 'account:%'
	) THEN '` + followupReplaced + `'
	WHEN EXISTS (SELECT 1 FROM bot_requests q WHERE q.asked_message_id = f.asked_message_id AND (q.ended_at IS NOT NULL
		OR ` + openedSince + `f.created_at)) THEN '` + followupReplaced + `'
	WHEN EXISTS (SELECT 1 FROM bot_goals g JOIN bots b ON b.id = g.bot_id AND NOT b.owner_main JOIN bot_goal_events e ON e.goal_id = g.id AND e.turn_id IS NOT NULL
		WHERE g.asked_message_id = f.asked_message_id AND g.bot_id = f.bot_id
		  AND e.kind IN ('completed', 'paused', 'stalled', 'needs_input') AND NOT (e.kind = 'paused' AND e.decision = 'needs_input') AND e.created_at >= f.created_at) THEN 'goal'
	ELSE (SELECT CASE
			WHEN EXISTS (SELECT 1 FROM bot_goals g WHERE g.id IN (p.goal_id, t.goal_id) AND g.asked_message_id = f.asked_message_id) THEN 'goal'
			WHEN EXISTS (SELECT 1 FROM bot_messages w JOIN bot_run_outcomes o ON o.message_id = w.id WHERE w.turn_id = t.id AND w.asked_message_id = f.asked_message_id) THEN 'run'
			ELSE 'answer' END
		FROM bot_messages r LEFT JOIN bot_owner_posts p ON p.message_id = r.id LEFT JOIN bot_turns t ON t.id = coalesce(r.turn_id, p.turn_id)
		WHERE r.bot_id = f.bot_id AND r.id > f.promise_message_id AND r.role = 'bot' AND NOT r.ack
		  AND NOT coalesce(r.turn_id = f.turn_id AND t.finished_at IS NOT NULL AND r.created_at >= t.finished_at, false)
		  AND r.thread_id IN (SELECT q.thread_id FROM bot_messages q WHERE q.id = f.asked_message_id UNION ALL SELECT h.id FROM bot_threads h WHERE h.bot_id = f.bot_id AND h.is_default)
		  AND CASE WHEN r.asked_message_id IS NOT NULL THEN r.asked_message_id = f.asked_message_id
			ELSE t.asked_message_id = f.asked_message_id OR EXISTS (SELECT 1 FROM bot_goals g WHERE g.id = p.goal_id AND g.asked_message_id = f.asked_message_id)
				OR t.id IN (SELECT u.turn_id FROM bot_messages u WHERE u.role = 'user' AND (u.id = f.asked_message_id OR u.asked_message_id = f.asked_message_id)) END
		ORDER BY r.id LIMIT 1) END`

// tendFollowups closes the promises that were kept, wakes the bots of those that are due, and tells the owner of
// those that nothing came of even so.
func (e *Engine) tendFollowups(ctx context.Context) error {
	now := e.Store.now()
	rows, err := e.Store.DB.Query(ctx, `SELECT f.id::text, f.account_id, f.bot_id::text FROM bot_followups f WHERE f.closed_at IS NULL
		AND (f.woken_at IS NULL AND f.due_at <= $1 OR f.woken_at <= $2 OR `+followupClosed+` IS NOT NULL) ORDER BY f.due_at LIMIT $3`, now, now.Add(-followupGrace), engineBatch)
	if err != nil {
		return err
	}
	type ref struct {
		ID      string
		Account int64
		Bot     string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ref])
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range list {
		var kick bool
		err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) (ps []pending, err error) {
			var p *pending
			kick, p, err = tendFollowupTx(ctx, tx, r.Account, r.Bot, r.ID, now)
			return addPending(nil, p), err
		})
		if err == nil && kick {
			e.Kick()
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func tendFollowupTx(ctx context.Context, tx pgx.Tx, account int64, bot, id string, now time.Time) (woken bool, p *pending, err error) {
	if err := lockBot(ctx, tx, bot); err != nil { // before its thread and turns, as any message to it
		return false, nil, err
	}
	var asked int64
	var due time.Time
	var wokenAt *time.Time
	var closed, thread, words string
	err = tx.QueryRow(ctx, `SELECT f.asked_message_id, f.due_at, f.woken_at, coalesce(`+followupClosed+`, ''), q.thread_id::text, q.body
		FROM bot_followups f JOIN bot_messages q ON q.id = f.asked_message_id WHERE f.id = $1 AND f.closed_at IS NULL FOR UPDATE OF f`, id).
		Scan(&asked, &due, &wokenAt, &closed, &thread, &words)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	closeAs := func(by string) error {
		_, err := tx.Exec(ctx, `UPDATE bot_followups SET closed_at = $2, closed_by = $3, alerted_at = CASE WHEN $3 = '`+followupAlerted+`' THEN $2::timestamptz END WHERE id = $1`, id, now, by)
		return err
	}
	if closed != "" {
		return false, nil, closeAs(closed)
	}
	b, err := loadBot(ctx, tx, account, bot, true)
	if err != nil {
		return false, nil, err
	}
	words = clipText(oneLineText(neutralizeAttachments(words)), 200)
	switch {
	case wokenAt == nil && !due.After(now):
		m := Message{ThreadID: thread, Origin: OriginSystem, Author: decisionAuthor, askedID: asked,
			Body: fmt.Sprintf("You promised the owner to come back about their message %d by %s, and have sent nothing more about it. They wrote: %q\n\n"+
				"Look at how it stands and tell them now, in this turn's answer: what came of it, or how far it is and what it waits for. "+
				"If you say nothing, they are told in 10 minutes that you did not come back.", asked, due.UTC().Format(time.RFC3339), words)}
		if b.OwnerMain && thread == b.DefaultThreadID { // the owner's alone: its background turn's answer is posted there
			m.ThreadID, m.reports = b.workThread(), true
		} else {
			if m.ThreadID, err = liveThreadTx(ctx, tx, b, thread); err != nil {
				return false, nil, err
			}
			m.Body += " Your answer is no notice on their phone: send one with `intelligence bot notify` if there is something they should see now."
		}
		wake, err := postUserMessage(ctx, tx, account, b, m, "", true, nil, now)
		if err != nil {
			return false, nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_followups SET woken_at = $2, wake_message_id = $3 WHERE id = $1`, id, now, wake.ID); err != nil {
			return false, nil, err
		}
		return true, nil, publish(ctx, tx, account, b.ID)
	case wokenAt != nil && !wokenAt.After(now.Add(-followupGrace)):
		if !passes(b.NotifyPolicy, UrgencyNormal) {
			return false, nil, closeAs(followupDropped)
		}
		p, err := noticeMessageTx(ctx, tx, b, thread, asked, "bot_alert", b.Name+" has not come back to you",
			fmt.Sprintf("It promised to, and has sent nothing more about your message: %q", words), UrgencyNormal, now)
		if err != nil || p == nil { // held back by quiet hours: told once they end, if nothing has come by then
			return false, nil, err
		}
		return false, p, closeAs(followupAlerted)
	}
	return false, nil, nil
}

// dropFollowupsTx closes the promises of an archived bot.
func dropFollowupsTx(ctx context.Context, tx pgx.Tx, bot string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_followups SET closed_at = $2, closed_by = $3 WHERE bot_id = $1 AND closed_at IS NULL`, bot, now, followupDropped)
	return err
}
