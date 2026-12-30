package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/audit"
)

// The delayed-start alert (README, Bots: a turn that cannot start): what has been unable to start
// for alertAfter is told to the owner, urgently, since a notice held back by quiet hours is dropped,
// and once per outage (bot_start_outages), not once per message or routine.

const (
	alertAfter = 10 * time.Minute
	// recoverGrace is how long what was already waiting when an outage passed has to start: longer
	// than the longest gap between tries.
	recoverGrace = oneTimeRetryGap + 5*time.Minute
	outageStale  = 48 * time.Hour // an outage nothing was seen of for this long is over
	alertNames   = 5              // the other bots an alert names
)

// noHostTx notes that turn t waits because no host can take it: since when, and why (an ErrNoHost's words), as that
// is now. What it waited for before, or why its last start failed, no longer holds it.
func noHostTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, why string, now time.Time) error {
	if decision, err := decisionWakeTx(ctx, tx, t); err != nil {
		return err
	} else if decision {
		_, err = failTurnTx(ctx, tx, account, t.ID, couldNotStart+why, now)
		return err
	}
	if t.Kind == KindReflect { // nobody waits for it
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE bot_turns SET start_delayed_since = coalesce(start_delayed_since, $2), agent_wait_since = NULL, error = $3
		WHERE id = $1 AND (start_delayed_since IS NULL OR error <> $3)`, t.ID, now, couldNotStart+why)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if err := oneTimeWaitsTx(ctx, tx, t.RoutineID, couldNotStart+why+"; it is being retried", false, now); err != nil {
		return err
	}
	return publish(ctx, tx, account, t.BotID)
}

// waitTheirTurn forgets the delay of the queued turns that wait for others of their bot to end (their
// lane's, or for a place): they are not, or no longer, ones that cannot start. Only a turn that has an
// agent counts as one to wait for. One that is starting may fail too, and turns that all fail to start,
// tried by turns, would forget each other's delay for ever. bot "" is every bot's.
func waitTheirTurn(ctx context.Context, q interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}, bot string, now time.Time) error {
	const places = "coalesce(b.max_turns, $3::int)"
	_, err := q.Exec(ctx, `UPDATE bot_turns t SET start_delayed_since = NULL, agent_wait_since = NULL FROM bots b
		WHERE b.id = t.bot_id AND t.status = 'queued' AND t.start_delayed_since IS NOT NULL AND ($1 = '' OR t.bot_id::text = $1)
		  AND CASE WHEN t.kind = 'comms' THEN `+topicWaitsForWork(places, "$2")+` ELSE `+waitsForWork("t", places, "$2")+` END`,
		bot, now, DefaultMaxTurns)
	return err
}

// waitsItsTurnTx is waitTheirTurn of turn id, which waits for the bot's main folder.
func waitsItsTurnTx(ctx context.Context, tx pgx.Tx, id string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_turns t SET start_delayed_since = NULL, agent_wait_since = NULL WHERE t.id = $1 AND t.start_delayed_since IS NOT NULL
		AND EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND NOT a.own_folder AND a.runtime <> 'container' AND `+heldByWork("$2")+`)`, id, now)
	return err
}

// outagePassedTx: the bot of turn id started it, so the account's outage is over. What else of its
// lane waits, or waits for a place the bot has not left, counts its delay from its next failure. What
// could start beside it and still cannot (its model has run out, say) goes on being delayed, and
// while it does the bot, once told of, stays told of. Once nothing of the bot is delayed, its next
// outage is a new one. What was given up on in the last is forgotten if the owner was told of it.
// An away turn says nothing of the outage: it runs on another computer than the bot, for when that is dead.
func outagePassedTx(ctx context.Context, tx pgx.Tx, id string, now time.Time) error {
	var routine string
	err := tx.QueryRow(ctx, `UPDATE bot_turns w SET start_delayed_since = NULL, agent_wait_since = NULL FROM bot_turns t WHERE t.id = $1 AND t.away AND w.id IN (
			SELECT x.id FROM bot_turns x WHERE x.id = t.id OR x.bot_id = t.bot_id AND x.lane_id = t.lane_id AND x.start_delayed_since IS NOT NULL)
		RETURNING t.lane_id::text`, id).Scan(&routine)
	if err == nil {
		return ranAwayTx(ctx, tx, routine)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns w SET start_delayed_since = NULL, agent_wait_since = NULL FROM bot_turns t
		WHERE t.id = $1 AND w.bot_id = t.bot_id AND w.start_delayed_since IS NOT NULL
		  AND (w.lane_id = t.lane_id OR w.status = 'failed' AND NOT w.away AND EXISTS (SELECT 1 FROM bot_start_outages o WHERE o.bot_id = t.bot_id AND o.told_at IS NOT NULL))`, id); err != nil {
		return err
	}
	var bot string
	if err := tx.QueryRow(ctx, `SELECT bot_id::text FROM bot_turns WHERE id = $1`, id).Scan(&bot); err != nil {
		return err
	}
	if err := waitTheirTurn(ctx, tx, bot, now); err != nil {
		return err
	}
	var waits bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns WHERE bot_id = $1 AND start_delayed_since IS NOT NULL AND status IN ('queued', 'starting') AND NOT `+awayTurn("bot_turns")+`)`,
		bot).Scan(&waits); err != nil {
		return err
	}
	return passOutageTx(ctx, tx, bot, !waits, now)
}

// passOutageTx ends the outage of the account of bot. What its alert covered has recoverGrace to
// start. The bots it named stay told until they start themselves: bot has, with itself.
func passOutageTx(ctx context.Context, tx pgx.Tx, bot string, itself bool, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_start_outages o SET
			told_at = CASE WHEN o.bot_id = b.id AND $2 THEN NULL ELSE o.told_at END,
			passed_at = CASE WHEN o.bot_id = b.id AND $2 THEN $3 ELSE coalesce(o.passed_at, $3) END
		FROM bots b WHERE b.id = $1 AND o.account_id = b.account_id AND (o.bot_id = b.id OR o.passed_at IS NULL)`, bot, itself, now)
	return err
}

// delayedTurn is the condition on a turn t that it has been unable to start since before $1 (as of $2).
const delayedTurn = `(t.status = 'queued' AND t.start_delayed_since <= $1
		     OR t.status = 'failed' AND t.start_failed AND t.start_delayed_since <= $1 AND t.finished_at > $2::timestamptz - interval '1 day'
		     OR t.status = 'starting' AND coalesce(t.start_delayed_since, t.started_at) <= $1
		        AND EXISTS (SELECT 1 FROM commands c WHERE c.id = t.start_command_id AND c.status = 'queued' AND c.sent_at IS NULL))`

// An outage still matters if even one message was not withdrawn.
// Leave unrelated work, including pre-upgrade messages, alone.
const withdrawnStart = `(t.kind='message' AND t.asked_message_id IS NOT NULL AND NOT EXISTS (
 SELECT 1 FROM (` + turnQuestions + `) m
 WHERE NOT EXISTS (SELECT 1 FROM bot_requests q WHERE q.asked_message_id=m.id AND q.ended_by_kind='owner')))`

// delayedSQL is what has been unable to start since before $1 (as of $2), and the owner may not
// know: turns that wait or were given up on untold, and gates no host could run. A start its host
// has not taken yet waits too, but not a gate whose next try is only its next slot, far off: whether
// a host can run it is not known until then. What waits for a routine's own host is alertAway's. A goal's round counts while it holds a message, and a
// reflection never: nobody waits for it. A retry carrying both notice stamps
// shares its original's failure alert even while it waits for a host.
var delayedSQL = `SELECT d.account_id, d.bot_id, d.since, d.gate, d.thread, d.msg_id, d.topic, d.failed FROM (
		SELECT t.account_id, t.bot_id, coalesce(t.start_delayed_since, t.started_at) AS since, '' AS gate, t.thread_id::text AS thread,
			coalesce(t.trigger_message_id, (SELECT id FROM bot_messages m WHERE m.turn_id = t.id AND m.role = 'user' ORDER BY m.id DESC LIMIT 1), 0) AS msg_id, t.kind = 'comms' AS topic,
			CASE WHEN t.kind='message' AND EXISTS(SELECT 1 FROM bot_messages u WHERE u.turn_id=t.id AND u.role='user' AND u.origin_class='owner') THEN t.id END AS failed,
			t.status='failed' AS finished FROM bot_turns t
		 WHERE ` + delayedTurn + `
		   AND NOT ` + withdrawnStart + `
		   AND t.created_by <> '` + ownerCancelAuthor + `'
		   AND NOT (t.retry_of_turn_id IS NOT NULL AND t.start_alerted AND t.retry_alerted_at IS NOT NULL)
		   AND NOT EXISTS (SELECT 1 FROM workflow_proposal_routes d WHERE d.wake_message_id=t.trigger_message_id)
		   AND NOT ` + awayTurn("t") + ` AND t.kind <> 'reflect' AND (t.kind <> 'goal' OR EXISTS (SELECT 1 FROM bot_messages m WHERE m.turn_id = t.id AND m.role = 'user'))
		UNION ALL
		SELECT r.account_id, r.bot_id, r.gate_failing_since, r.name, '', 0::bigint, false, NULL::uuid, false FROM bot_routines r
		 WHERE r.status IN ('active', 'ended') AND r.gate_failing_since <= $1 AND r.gate_alerted_at IS NULL
		   AND NOT EXISTS (SELECT 1 FROM bots ab WHERE ab.id = r.bot_id AND r.host <> ab.host)
		   AND (r.next_at IS NULL OR r.next_at <= $2::timestamptz + interval '20 minutes'
		     OR EXISTS (SELECT 1 FROM bot_routine_firings f WHERE f.routine_id = r.id AND f.status = 'gating'))) d
	JOIN bots b ON b.id = d.bot_id AND b.status = 'active' AND b.deleted_at IS NULL
 AND (NOT d.finished OR d.failed IS NULL OR EXISTS (SELECT 1 FROM needs_you_candidates n WHERE n.kind='failed' AND n.id=d.failed))`

// An outage can also cover a terminal start failure. Keep the original
// decision time and leave still-waiting turns without a failure receipt.
const startAlertReceipt = `start_alerted = true, start_event_id = $3,
	failure_notice_state = CASE WHEN start_failed THEN 'sent' ELSE failure_notice_state END,
	failure_notice_recorded_at = CASE WHEN start_failed THEN coalesce(failure_notice_recorded_at, $2) ELSE failure_notice_recorded_at END`

// alertDelayed alerts the owner of each account with something delayed (delayedSQL) that no alert
// of the outage covers yet, and of the expired routines a bot has been unable to hear of (alertMissedTx).
func (e *Engine) alertDelayed(ctx context.Context) error {
	now := e.Store.now()
	// An outage that goes on is kept whole: the bot its alert named may be paused, and the others not.
	if err := pgx.BeginFunc(ctx, e.Store.DB, func(tx pgx.Tx) error {
		_, err := audit.PruneTx(ctx, tx, "server_cleanup.prune_bot_outages", nil, map[string]string{
			"bot_start_outages": `DELETE FROM bot_start_outages o WHERE seen_at < $1 AND (passed_at IS NOT NULL OR NOT EXISTS (
				SELECT 1 FROM bot_start_outages a WHERE a.account_id = o.account_id AND a.passed_at IS NULL AND a.seen_at >= $1))
				RETURNING account_id`,
		}, now.Add(-outageStale))
		return err
	}); err != nil {
		return err
	}
	if err := waitTheirTurn(ctx, e.Store.DB, "", now); err != nil {
		return err
	}
	rows, err := e.Store.DB.Query(ctx, `SELECT DISTINCT account_id FROM (`+delayedSQL+`) x`, now.Add(-alertAfter), now)
	if err != nil {
		return err
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range accounts {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) { return alertAccountTx(ctx, tx, a, now) }))
	}
	return errors.Join(errs...)
}

// delayedBot is a bot with something delayed: since when, the gate it is, if it is one, and the
// thread the turn it else is posts to, whose chat says why.
type delayedBot struct {
	failed           string
	id, gate, thread string
	msgID            int64
	since            time.Time
	topic            bool // the turn answers in a topic, not in the bot's chat
}

func alertAccountTx(ctx context.Context, tx pgx.Tx, account int64, now time.Time) ([]pending, error) {
	// one alert at a time: a second replica finds this one's
	if _, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR NO KEY UPDATE`, account); err != nil {
		return nil, err
	}
	ps, named, err := alertMissedTx(ctx, tx, account, now)
	if err != nil {
		return nil, err
	}
	// Each bot's newest delay decides: one that began after an outage passed is of another.
	rows, err := tx.Query(ctx, `SELECT x.bot_id::text, x.since, x.gate, x.thread, x.msg_id, x.topic,coalesce(x.failed::text,''), o.bot_id IS NOT NULL, o.told_at IS NOT NULL, o.passed_at,
			EXISTS (SELECT 1 FROM bot_start_outages a WHERE a.account_id = $3 AND a.told_at IS NOT NULL AND a.passed_at IS NULL)
		FROM (SELECT DISTINCT ON (bot_id) * FROM (`+delayedSQL+`) d WHERE account_id = $3 ORDER BY bot_id, since DESC) x
		LEFT JOIN bot_start_outages o ON o.bot_id = x.bot_id ORDER BY x.since, x.bot_id`, now.Add(-alertAfter), now, account)
	if err != nil {
		return nil, err
	}
	var tell []delayedBot
	var seen []string
	var open bool
	for rows.Next() {
		var d delayedBot
		var known, told bool
		var passed *time.Time
		if err := rows.Scan(&d.id, &d.since, &d.gate, &d.thread, &d.msgID, &d.topic, &d.failed, &known, &told, &passed, &open); err != nil {
			rows.Close()
			return nil, err
		}
		seen = append(seen, d.id)
		if !told && (!known || passed == nil || d.since.After(*passed) || !now.Before(passed.Add(recoverGrace))) {
			tell = append(tell, d)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_start_outages SET seen_at = $2 WHERE bot_id = ANY($1::uuid[]) AND seen_at < $2::timestamptz - interval '1 hour'`, seen, now); err != nil {
		return nil, err
	}
	var ids []string
	mark := func(told, passed any) error {
		_, err := tx.Exec(ctx, `INSERT INTO bot_start_outages (bot_id, account_id, told_at, passed_at, seen_at)
			SELECT id, $2, $3, $4, $5 FROM unnest($1::uuid[]) id
			ON CONFLICT (bot_id) DO UPDATE SET told_at = excluded.told_at, passed_at = excluded.passed_at, seen_at = excluded.seen_at`,
			ids, account, told, passed, now)
		return err
	}
	if !open && len(named) > 0 { // the alert that named a bot's expired routines says that it cannot start
		tell = slices.DeleteFunc(tell, func(d delayedBot) bool { return slices.Contains(named, d.id) })
		ids = named
		if err := mark(now, nil); err != nil {
			return nil, err
		}
	}
	if len(tell) == 0 {
		return ps, nil
	}
	ids = make([]string, len(tell))
	for i, d := range tell {
		ids[i] = d.id
	}
	if open { // the outage's alert covers them
		return ps, mark(nil, nil)
	}
	bots := make([]Bot, len(tell))
	for i, d := range tell {
		if bots[i], err = loadBotAny(ctx, tx, account, d.id); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_routines SET gate_alerted_at = $2 WHERE bot_id = ANY($1::uuid[]) AND gate_failing_since <= $3`,
		ids, now, now.Add(-alertAfter)); err != nil {
		return nil, err
	}
	// The first bot whose notify policy lets it speaks for them all.
	for i, b := range bots {
		title, body := delayedNotice(b, tell[i], slices.Delete(slices.Clone(bots), i, i+1))
		p, err := noticeMessageTx(ctx, tx, b, tell[i].thread, tell[i].msgID, "bot_alert", title, body, UrgencyUrgent, now)
		if err != nil {
			return nil, err
		}
		if p != nil {
			if len(tell) == 1 {
				if err := p.linkCardTx(ctx, tx, "failed", tell[i].failed, ""); err != nil {
					return nil, err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_turns
				SET `+startAlertReceipt+`,
				    retry_alerted_at = CASE WHEN retry_of_turn_id IS NOT NULL AND status = 'failed' THEN $2 ELSE retry_alerted_at END
				WHERE bot_id = ANY($1::uuid[])
				  AND (status IN ('queued', 'starting') OR (status = 'failed' AND start_failed))
				  AND start_delayed_since IS NOT NULL AND NOT `+awayTurn("bot_turns"), ids, now, p.eventID); err != nil {
				return nil, err
			}
			// One event may name several bots. Attribute it only to their
			// missed gate attempts within this outage, never to a verdict.
			if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings f
				SET notice_kind = 'outage', notice_state = 'sent', notice_event_id = $3,
				    notice_recorded_at = $2, notice_sent_at = $2
				FROM bot_routines r
				WHERE r.bot_id = ANY($1::uuid[]) AND r.gate_alerted_at = $2
				  AND f.routine_id = r.id AND f.at >= r.gate_failing_since AND f.notice_state IS NULL
				  AND (f.status = 'skipped' AND starts_with(f.reason, $4)
				       OR f.status = 'gate_failed' AND NOT EXISTS (
				           SELECT 1 FROM commands c WHERE c.id = f.gate_command_id AND c.result->'gate' IS NOT NULL))`,
				ids, now, p.eventID, gateRefused); err != nil {
				return nil, err
			}
			return addPending(ps, p), mark(now, nil)
		}
	}
	return ps, mark(now, now) // none may notify: they hold back no other bot's alert
}

// delayedNotice is the alert of bot b, delayed as d, and of the others.
func delayedNotice(b Bot, d delayedBot, others []Bot) (title, body string) {
	title = b.Name + " cannot start"
	body = "It has been unable to start for over 10 minutes. What it was asked is kept: open the chat to see why, and whether it is being retried."
	if d.topic {
		body = "It has been unable to start for over 10 minutes, so it has not answered in the topic. It is being retried: open the topic to see what it was asked."
	}
	if d.gate != "" {
		title = b.Name + ": routine cannot run"
		body = fmt.Sprintf("The gate of %q has been unable to run for over 10 minutes, so the routine has not run. It is being retried.", d.gate)
	}
	if len(others) == 0 {
		return title, body
	}
	var names []string
	for _, o := range others[:min(len(others), alertNames)] {
		names = append(names, o.Name)
	}
	if n := len(others) - alertNames; n > 0 {
		names = append(names, fmt.Sprintf("%d more", n))
	}
	return title, body + " The same goes for: " + strings.Join(names, ", ") + "."
}
