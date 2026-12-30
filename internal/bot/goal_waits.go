package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A goal that waits (README, Bots: Goals). A bot that pauses a goal another bot gave it, and names the run, routine or time
// it waits for (goal_waits_for.go), wakes nobody: the notice waits on the goal (bot_goals.giver_notice_event) and is
// told in the giver's next turn, or by a turn of its own when it has had none for a day. Naming it resumes nothing: when it is
// over and nobody has resumed the goal, the giver is woken, told before or not. One pause wakes it once at most. Any other
// pause wakes the giver at once.

// giverNoticeWait is how long the giver's own next turn is waited for.
const giverNoticeWait = 24 * time.Hour

// waitOverGrace is how long after what a goal waited for is over its giver is woken, if the goal has not gone on: time for a
// routine that looks every hour, or for the turn that the end of a run wakes, behind the bot's other work.
const waitOverGrace = 2 * time.Hour

// giverNoticesMost is how many of them one turn is told; the next has the rest.
const giverNoticesMost = 10

// goalGiver is where word of a goal that another bot gave goes: that bot, the thread it asked in, and the
// message that opened the goal, which its end answers.
type goalGiver struct {
	Bot, Thread    string
	Opening        int64
	Quiet, Reports bool // it wants to hear nothing; its turn there tells the owner
}

// goalGiverTx is the giver of goal g, or false when no bot gave it or its end has been told.
func goalGiverTx(ctx context.Context, tx pgx.Tx, g Goal) (goalGiver, bool, error) {
	var x goalGiver
	if g.CreatedBy != GoalCreatedByDelegate || g.SourceTurnID == nil {
		return x, false, nil
	}
	err := tx.QueryRow(ctx, `SELECT s.bot_id::text, s.thread_id::text, m.id, m.no_answer, s.goal_id IS NULL FROM bot_messages m JOIN bot_turns s ON s.id = m.from_turn_id
		WHERE m.thread_id = $1::uuid AND m.from_turn_id = $2::uuid AND m.role = 'user' AND NOT EXISTS (SELECT 1 FROM bot_messages r WHERE r.answer_to_message_id = m.id)
		ORDER BY m.id LIMIT 1`, g.ThreadID, *g.SourceTurnID).Scan(&x.Bot, &x.Thread, &x.Opening, &x.Quiet, &x.Reports)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, false, nil
	}
	return x, err == nil, err
}

// waitsQuietlyTx keeps the notice that b just paused goal g, to wait for waitsFor (waitsForTx), for the giver's next turn. It
// reports true when a bot gave the goal, would be told, and reason asks for nothing more. The giver is not locked: its start
// takes its own lock before the goal's.
func waitsQuietlyTx(ctx context.Context, tx pgx.Tx, b Bot, g Goal, waitsFor, reason string, now time.Time) (bool, error) {
	if waitsFor == "" || reasonAsksMore(reason) {
		return false, nil
	}
	x, given, err := goalGiverTx(ctx, tx, g)
	if err != nil || !given || x.Quiet {
		return false, err
	}
	a, err := loadBot(ctx, tx, b.Account, x.Bot, false)
	if errors.Is(err, ErrNotFound) || err == nil && !a.OwnerMain {
		return false, nil // told as before
	}
	if err != nil {
		return false, err
	}
	// One that still waits is replaced by this one, and its day goes on. The event is the pause that was just recorded.
	_, err = tx.Exec(ctx, `UPDATE bot_goals g SET giver_notice_event = (SELECT max(id) FROM bot_goal_events WHERE goal_id = g.id AND kind = 'paused'),
			giver_notice_told = NULL, giver_notice_since = CASE WHEN `+giverNoticeWaits+` THEN giver_notice_since ELSE $2 END
		WHERE id = $1::uuid`, g.ID, now)
	return err == nil, err
}

// giverNoticeWaits: goal g has a notice that its giver has not been told: no turn had it, or the one that did
// came to nothing.
const giverNoticeWaits = `(g.giver_notice_since IS NOT NULL AND NOT EXISTS (SELECT 1 FROM bot_turns h
	WHERE h.id = g.giver_notice_told AND h.status IN ('starting', 'running', 'succeeded')))`

// stillThatPause: goal g is in the pause its notice is of. Whatever makes it go on, or stop another way, is an event of its own.
const stillThatPause = `(g.status = 'paused' AND g.giver_notice_since IS NOT NULL
	AND NOT EXISTS (SELECT 1 FROM bot_goal_events v WHERE v.goal_id = g.id AND v.id > g.giver_notice_event AND v.kind <> 'checkpoint'))`

// waitOver: what pause n (its bot_goal_events row) of goal g waits for has been over for waitOverGrace as of $1. A run is over when it
// ended or stalled, a routine when it is not active (or deleted, at the time the audit log has) and no turn of it is on its way.
var waitOver = `(n.created_at <= ` + graceBefore + ` AND CASE split_part(n.decision, ' ', 2)
	WHEN 'run' THEN NOT EXISTS (SELECT 1 FROM workflow_runs r WHERE r.id = split_part(n.decision, ' ', 3)::uuid
		AND NOT (r.status IN ('succeeded', 'failed', 'canceled', 'stalled') AND coalesce(r.finished_at, r.updated_at) <= ` + graceBefore + `))
	WHEN 'routine' THEN NOT EXISTS (SELECT 1 FROM bot_routines r WHERE r.id = split_part(n.decision, ' ', 3)::uuid AND (r.status = 'active' OR r.updated_at > ` + graceBefore + `))
		AND NOT EXISTS (SELECT 1 FROM bot_turns t WHERE t.routine_id = split_part(n.decision, ' ', 3)::uuid AND t.status IN ('queued', 'starting', 'running'))
		AND NOT EXISTS (SELECT 1 FROM audit_events a WHERE a.account_id = g.account_id AND a.object_type = 'bot_routine' AND a.object_id = split_part(n.decision, ' ', 3)
			AND a.action = 'bot_routine.delete' AND a.created_at > ` + graceBefore + `)
	ELSE split_part(n.decision, ' ', 2)::timestamptz <= ` + graceBefore + ` END)`

var graceBefore = fmt.Sprintf(`$1::timestamptz - interval '%d seconds'`, int(waitOverGrace.Seconds()))

// giverDue: the giver of goal g, in pause n, is to be woken for it as of $1.
var giverDue = stillThatPause + fmt.Sprintf(` AND (g.giver_notice_since <= $1::timestamptz - interval '%d seconds' AND `, int(giverNoticeWait.Seconds())) + giverNoticeWaits + ` OR ` + waitOver + `)`

// goalsWaitTx reports whether one of goals is paused for what its bot named and that is not over yet (waitOver), whoever gave it.
func goalsWaitTx(ctx context.Context, tx pgx.Tx, goals []string, now time.Time) (bool, error) {
	var waits bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_goals g CROSS JOIN LATERAL (
			SELECT v.kind, v.decision, v.created_at FROM bot_goal_events v WHERE v.goal_id = g.id AND v.kind <> 'checkpoint' ORDER BY v.id DESC LIMIT 1) n
		WHERE g.id = ANY($2::uuid[]) AND g.status = 'paused'
		  AND CASE WHEN n.kind = 'paused' AND n.decision LIKE '`+waitsForPrefix+`%' THEN NOT `+waitOver+` ELSE false END)`, now, goals).Scan(&waits)
	return waits, err
}

// dropGiverNoticeTx forgets goal's notice: its giver is told something newer.
func dropGiverNoticeTx(ctx context.Context, tx pgx.Tx, goal string) error {
	_, err := tx.Exec(ctx, `UPDATE bot_goals SET giver_notice_since = NULL WHERE id = $1::uuid AND giver_notice_since IS NOT NULL`, goal)
	return err
}

// giverNotice is a goal that bot b gave another, which paused it to wait.
type giverNotice struct {
	Goal, Title, Status, Reason, Bot string
	WaitsFor                         string
	At                               time.Time // when it paused
	Same                             bool      // it is in that pause still
	Now                              string    // why it is paused now
}

// giverNoticesTx are those b has not been told, oldest first. It locks them until the turn has started; one at work
// on right now is left to the next turn, as whoever pauses a goal may lock b after it.
func giverNoticesTx(ctx context.Context, tx pgx.Tx, b Bot) ([]giverNotice, error) {
	rows, err := tx.Query(ctx, `SELECT g.id::text, g.title, g.status, n.reason, w.slug, substr(n.decision, length('`+waitsForPrefix+`') + 1), n.created_at, `+stillThatPause+`, g.pause_reason
		FROM bot_goals g JOIN bots w ON w.id = g.bot_id JOIN bot_goal_events n ON n.id = g.giver_notice_event
		WHERE g.account_id = $1 AND g.created_by = 'delegate' AND g.created_by_bot_id = $2::uuid AND `+giverNoticeWaits+`
		ORDER BY g.giver_notice_since, g.id LIMIT $3 FOR UPDATE OF g SKIP LOCKED`, b.Account, b.ID, giverNoticesMost)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[giverNotice])
}

// giverNoticesToldTx: turn has them in its prompt.
func giverNoticesToldTx(ctx context.Context, tx pgx.Tx, turn string, list []giverNotice) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]string, len(list))
	for i, n := range list {
		ids[i] = n.Goal
	}
	_, err := tx.Exec(ctx, `UPDATE bot_goals SET giver_notice_told = $1::uuid WHERE id = ANY($2::uuid[])`, turn, ids)
	return err
}

func writeGiverNotices(b *strings.Builder, list []giverNotice) {
	if len(list) == 0 {
		return
	}
	b.WriteString("\nGoals you gave other bots that they paused to wait for something (only so that you know: there is nothing to do or to answer now). Such a goal goes on only when it is resumed; if it is not once its wait is over, you are woken:\n")
	for _, n := range list {
		since := noticeStatus[n.Status]
		if n.Status == GoalPaused && !n.Same {
			since = fmt.Sprintf(" (It was resumed since, and paused again for another reason: %s)", oneLineText(clipText(neutralizeAttachments(n.Now), 200)))
		}
		fmt.Fprintf(b, "- @%s, %q, paused at %s, waits for %s: %s%s\n", n.Bot, oneLineText(neutralizeAttachments(n.Title)), n.At.UTC().Format(time.RFC3339), n.WaitsFor,
			oneLineText(clipText(neutralizeAttachments(n.Reason), 500)), since)
	}
}

// noticeStatus says what became of the goal since.
var noticeStatus = map[string]string{
	GoalQueued:     " (It has been resumed since.)",
	GoalActive:     " (It has been resumed since.)",
	GoalAuditing:   " (It has been resumed since.)",
	GoalNeedsInput: " (It has been resumed since, and now waits for an answer.)",
	GoalCompleted:  " (It is done now.)",
	GoalCanceled:   " (It was canceled since.)",
}

// tellGiverNotices wakes the giver of a goal that only waits, once for each pause: when it had no turn for a day to be told
// in, or when what the goal waited for is over and the goal has not gone on. One that went on since is left to its next turn,
// also when it is paused again: that pause told whoever it tells.
func (e *Engine) tellGiverNotices(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT g.id::text, g.account_id, a.id::text FROM bot_goals g JOIN bots a ON a.id = g.created_by_bot_id JOIN bot_goal_events n ON n.id = g.giver_notice_event
		WHERE a.status = 'active' AND a.deleted_at IS NULL AND a.owner_main AND `+giverDue+` ORDER BY g.giver_notice_since LIMIT $2`, e.Store.now(), engineBatch)
	if err != nil {
		return err
	}
	type ref struct {
		Goal    string
		Account int64
		Giver   string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ref])
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range list {
		var woken bool
		err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			woken = false
			// The giver first, as its start does: that may be telling it just now.
			if a, err := loadBot(ctx, tx, r.Account, r.Giver, true); errors.Is(err, ErrNotFound) || err == nil && (a.Status != StatusActive || !a.OwnerMain) {
				return nil, nil
			} else if err != nil {
				return nil, err
			}
			var id, notice, waitsFor, from string
			var over bool
			err := tx.QueryRow(ctx, `SELECT g.id::text, n.reason, substr(n.decision, length('`+waitsForPrefix+`') + 1),
					coalesce((SELECT t.id::text FROM bot_turns t WHERE t.goal_id = g.id AND t.created_at <= n.created_at ORDER BY t.created_at DESC LIMIT 1), ''), `+waitOver+`
				FROM bot_goals g JOIN bot_goal_events n ON n.id = g.giver_notice_event
				WHERE g.id = $2::uuid AND `+giverDue+` FOR UPDATE OF g SKIP LOCKED`,
				now, r.Goal).Scan(&id, &notice, &waitsFor, &from, &over)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE id = $1::uuid`, id))
			if err != nil {
				return nil, err
			}
			b, err := loadBotAny(ctx, tx, r.Account, g.BotID)
			if err != nil {
				return nil, err
			}
			words := "\n\nIt waits for " + waitsFor + "."
			if over {
				words = "\n\nIt waited for " + waitsFor + ". That is over, and nobody has resumed the goal. If it is still wanted, have me go on with it."
			}
			if woken, err = tellGiverTx(ctx, tx, b, from, g, goalPaused, stoppedWords(notice)+words, now); err != nil {
				return nil, err
			}
			return nil, dropGiverNoticeTx(ctx, tx, g.ID)
		})
		if err == nil && woken {
			e.Kick()
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// tellGiverTx wakes the bot that gave goal g with how it stopped, in turn, and reports whether it did.
func tellGiverTx(ctx context.Context, tx pgx.Tx, b Bot, turn string, g Goal, end goalEnd, summary string, now time.Time) (bool, error) {
	x, given, err := goalGiverTx(ctx, tx, g)
	if err != nil || !given || x.Quiet {
		return false, err
	}
	var asked int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(asked_message_id, 0) FROM bot_goals WHERE id = $1::uuid`, g.ID).Scan(&asked); err != nil {
		return false, err
	}
	m := Message{askedID: asked, answerTo: x.Opening, reports: asked != 0 && x.Reports}
	if end == goalPaused {
		m.answerTo = 0 // another pause or the end may follow
	}
	sent, err := toBotTx(ctx, tx, b, turn, x.Bot, x.Thread, fmt.Sprintf("The goal you gave me, %q, %s. %s", g.Title, end.Said, clipText(summary, maxReportRunes)), m, now)
	if err != nil || !sent {
		return false, err
	}
	return true, dropGiverNoticeTx(ctx, tx, g.ID)
}

// stoppedWords is what is told of a goal that its bot stopped itself, for reason.
func stoppedWords(reason string) string {
	why := "It gave no reason."
	if reason = strings.TrimSpace(reason); reason != "" {
		why = "Why: " + reason
	}
	return "I stopped it myself. " + why
}
