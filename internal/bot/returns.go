package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What comes back (README, Bots: The main chat). A bot's answer to another bot goes back to it by itself,
// once, wanting no answer; and the outcome of what the owner asked for reaches them in the main chat of
// the bot they asked, whichever bot, goal or run it went through (the asked_message_id each carries along).

// askingTurnTx is the bot's turn an agent with a token sends a message from, if it is one, and the
// owner's message that turn works for.
func askingTurnTx(ctx context.Context, tx pgx.Tx, account int64, actor Actor) (turn string, asked int64, err error) {
	if actor.TokenID == "" || !uuidRe.MatchString(actor.TokenID) {
		return "", 0, nil
	}
	err = tx.QueryRow(ctx, `SELECT t.id::text, coalesce(t.asked_message_id, 0) FROM agent_approval_tokens k JOIN bot_turns t ON t.account_id = k.account_id
			AND (t.bot_id = k.bot_id OR t.agent_id <> '' AND t.host = k.requested_host AND t.agent_id = k.requested_agent_id)
		WHERE k.id = $1::uuid AND k.account_id = $2 AND t.status IN ('starting', 'running')
		ORDER BY t.agent_id <> '' AND t.agent_id = $3 DESC, t.started_at DESC LIMIT 1`, actor.TokenID, account, cleanAgentID(actor.AgentID)).Scan(&turn, &asked)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, nil
	}
	return turn, asked, err
}

// askedOfTx is the bot the owner sent message id to ("" when it is gone).
func askedOfTx(ctx context.Context, tx pgx.Tx, id int64) (string, error) {
	var bot string
	err := tx.QueryRow(ctx, `SELECT bot_id::text FROM bot_messages WHERE id = $1 AND role = 'user' AND origin_class = 'owner'`, id).Scan(&bot)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return bot, err
}

// turnSaidTx is what finished turn t, or the try before it, said last, and that message. "": it kept quiet.
func turnSaidTx(ctx context.Context, tx pgx.Tx, t Turn) (string, int64, error) {
	var body string
	var id int64
	err := tx.QueryRow(ctx, `SELECT body, id FROM bot_messages WHERE role = 'bot' AND turn_id IN ($1::uuid, $2::uuid) AND author <> 'goal-engine' ORDER BY id DESC LIMIT 1`,
		t.ID, t.RetryOfTurnID).Scan(&body, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, nil
	}
	return clipText(body, maxReportRunes), id, err
}

// triedAgainTx reports whether failed turn t has a retry, which has its messages now.
func triedAgainTx(ctx context.Context, tx pgx.Tx, t Turn) (bool, error) {
	var again bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns WHERE retry_of_turn_id = $1::uuid)`, t.ID).Scan(&again)
	return again, err
}

// toBotTx sends text from bot b's turn to account's bot id, in thread beside its main chat, when that bot has
// OwnerMain (else it reads the answer where it always did). It wants no answer.
func toBotTx(ctx context.Context, tx pgx.Tx, b Bot, turn, id, thread, text string, m Message, now time.Time) (bool, error) {
	a, err := loadBot(ctx, tx, b.Account, id, true)
	if errors.Is(err, ErrNotFound) || err == nil && !a.OwnerMain {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if m.ThreadID, err = liveThreadTx(ctx, tx, a, thread); err != nil {
		return false, err
	}
	m.Origin, m.Author, m.Body, m.fromTurn, m.noAnswer = OriginBot, "bot:"+b.Slug+":turn:"+turn, text, turn, true
	if _, err := postUserMessage(ctx, tx, b.Account, a, m, "", true, nil, now); err != nil {
		return false, err
	}
	return true, publish(ctx, tx, b.Account, a.ID)
}

// returnAnswersTx sends what finished turn t of b answered back to the bots whose messages it had, each
// once: to the thread each asked from. Not to one that wants no answer, that b wrote to itself in the
// turn, or whose message was itself an answer. A turn that kept quiet returns nothing; one that failed, why.
func returnAnswersTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, now time.Time) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (s.bot_id, s.thread_id, coalesce(m.asked_message_id, 0)) m.id, s.bot_id::text, s.thread_id::text,
			coalesce(m.asked_message_id, 0), s.goal_id IS NULL
		FROM bot_messages m JOIN bot_turns s ON s.id = m.from_turn_id JOIN bots a ON a.id = s.bot_id
		WHERE m.turn_id = $1 AND m.role = 'user' AND NOT m.no_answer AND m.answer_to_message_id IS NULL AND s.bot_id <> m.bot_id
		  AND a.owner_main AND a.deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM bot_messages r WHERE r.answer_to_message_id = m.id)
		  AND NOT EXISTS (SELECT 1 FROM bot_messages r WHERE r.from_turn_id = $1 AND r.bot_id = s.bot_id)
		ORDER BY s.bot_id, s.thread_id, coalesce(m.asked_message_id, 0), m.id DESC`, t.ID)
	if err != nil {
		return false, err
	}
	type back struct {
		Message     int64
		Bot, Thread string
		Asked       int64
		Reports     bool
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[back])
	if err != nil || len(list) == 0 {
		return false, err
	}
	text, _, err := turnSaidTx(ctx, tx, t)
	if err != nil {
		return false, err
	}
	if t.Status == TurnFailed {
		again, err := triedAgainTx(ctx, tx, t)
		if err != nil || again {
			return false, err
		}
		if text == "" {
			text = "I could not answer this. My turn failed: " + clipText(oneLineText(t.Error), 500)
		}
	}
	if text == "" {
		return false, nil
	}
	var sent bool
	for _, x := range list {
		ok, err := toBotTx(ctx, tx, b, t.ID, x.Bot, x.Thread, text, Message{askedID: x.Asked, answerTo: x.Message, reports: x.Asked != 0 && x.Reports}, now)
		if err != nil {
			return false, err
		}
		sent = sent || ok
	}
	return sent, nil
}

// reportTx sees that the outcome turn t of b heard (Turn.Reports) reaches the owner: its answer is a post
// in the main chat, unless it posted one itself or kept quiet. Asked of another bot, it goes on to that
// one. A turn that failed says so, with what it was to tell.
func reportTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, now time.Time) (*pending, bool, error) {
	if !t.Reports || t.AskedMessageID == 0 || t.GoalID != nil || t.ThreadID == b.DefaultThreadID {
		return nil, false, nil
	}
	var posted bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_owner_posts WHERE turn_id IN ($1::uuid, $2::uuid))`, t.ID, t.RetryOfTurnID).Scan(&posted); err != nil || posted {
		return nil, false, err
	}
	text, said, err := turnSaidTx(ctx, tx, t)
	if err != nil {
		return nil, false, err
	}
	if t.Status == TurnFailed {
		again, err := triedAgainTx(ctx, tx, t)
		if err != nil || again {
			return nil, false, err
		}
		if text == "" {
			var heard string
			if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'user' ORDER BY id DESC LIMIT 1), '')`, t.ID).Scan(&heard); err != nil {
				return nil, false, err
			}
			text = "There is news on this, but my turn to tell you of it failed (" + clipText(oneLineText(t.Error), 200) + ")."
			if heard = clipText(heard, 1500); heard != "" {
				text += " What came in:\n\n> " + strings.ReplaceAll(heard, "\n", "\n> ")
			}
		}
	}
	if text == "" {
		return nil, false, nil
	}
	of, err := askedOfTx(ctx, tx, t.AskedMessageID)
	if err != nil || of == "" {
		return nil, false, err
	}
	if of != b.ID {
		sent, err := toBotTx(ctx, tx, b, t.ID, of, "", text, Message{askedID: t.AskedMessageID, reports: true}, now)
		return nil, sent, err
	}
	if !b.OwnerMain {
		return nil, false, nil
	}
	p, err := askedPostTx(ctx, tx, b, t, ownerPost{ThreadID: t.ThreadID, Asked: t.AskedMessageID, About: []int64{said}}, text, now)
	return p, false, err
}

// askedPostTx posts text as the outcome of what the owner asked b for in p.Asked, and tells them.
func askedPostTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, p ownerPost, text string, now time.Time) (*pending, error) {
	p.Reason, p.TurnID = ReasonAsked, t.ID
	if p.Title == "" {
		var asked string
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT body FROM bot_messages WHERE id = $1), '')`, p.Asked).Scan(&asked); err != nil {
			return nil, err
		}
		p.Title = "You asked: " + clipText(oneLineText(neutralizeAttachments(asked)), 120)
	}
	p.Body = clipText(text, maxReportRunes)
	p, err := newPostTx(ctx, tx, b, p, text, now)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET asked_owner = true WHERE id = $1`, t.ID); err != nil {
		return nil, err
	}
	return turnNoticeMessageTx(ctx, tx, b, t.ID, b.DefaultThreadID, p.Message, "bot_alert", b.Name, text, now)
}

// Who goalOutcomeTx told.
const (
	toldNobody = ""      // it is told of as without OwnerMain
	toldBot    = "bot"   // the one that handed it over, which goes on with it
	toldOwner  = "owner" // by a post
	toldNone   = "none"  // nobody asked for it
)

// goalEnd is how a goal stopped: finished, paused or canceled.
type goalEnd struct{ Title, Said string }

var (
	goalFinished = goalEnd{"Finished", "is done"}
	goalPaused   = goalEnd{"Paused", "is paused, and goes on only when it is resumed"}
	goalCanceled = goalEnd{"Canceled", "was canceled"}
)

// goalOutcomeTx sees that the end of goal g, reached in turn t, is told: to the bot that handed it over, or
// to the owner, as a post, when they asked for it or gave it. A goal that nobody asked for ends in the
// background alone. A pause may be followed by another or by the end, so it is not the one answer of a handed-over goal.
func goalOutcomeTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, g Goal, end goalEnd, summary string, now time.Time) (told string, p *pending, err error) {
	var asked int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(asked_message_id, 0) FROM bot_goals WHERE id = $1::uuid`, g.ID).Scan(&asked); err != nil {
		return "", nil, err
	}
	handed := g.CreatedBy == GoalCreatedByDelegate && g.SourceTurnID != nil
	if handed {
		var from, thread string
		var opening int64
		var quiet, reports bool
		err := tx.QueryRow(ctx, `SELECT s.bot_id::text, s.thread_id::text, m.id, m.no_answer, s.goal_id IS NULL FROM bot_messages m JOIN bot_turns s ON s.id = m.from_turn_id
			WHERE m.thread_id = $1::uuid AND m.from_turn_id = $2::uuid AND m.role = 'user' AND NOT EXISTS (SELECT 1 FROM bot_messages r WHERE r.answer_to_message_id = m.id)
			ORDER BY m.id LIMIT 1`, g.ThreadID, *g.SourceTurnID).Scan(&from, &thread, &opening, &quiet, &reports)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", nil, err
		}
		if err == nil && quiet {
			handed = false // it wants to hear nothing
		} else if err == nil {
			m := Message{askedID: asked, answerTo: opening, reports: asked != 0 && reports}
			if end == goalPaused {
				m.answerTo = 0
			}
			sent, err := toBotTx(ctx, tx, b, t.ID, from, thread, fmt.Sprintf("The goal you gave me, %q, %s. %s", g.Title, end.Said, clipText(summary, maxReportRunes)), m, now)
			if err != nil {
				return "", nil, err
			}
			if sent {
				return toldBot, nil, nil
			}
		}
	}
	if !b.OwnerMain || g.ThreadID == b.DefaultThreadID {
		return toldNobody, nil, nil
	}
	of := b.ID
	if asked != 0 {
		if of, err = askedOfTx(ctx, tx, asked); err != nil {
			return "", nil, err
		}
	}
	switch {
	case of != "" && of != b.ID, asked == 0 && handed:
		return toldNobody, nil, nil // of a bot whose chat hears it as before
	case asked == 0 && g.CreatedBy != GoalCreatedByOwner:
		return toldNone, nil, nil
	}
	if end == goalFinished {
		var posted bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_owner_posts WHERE turn_id = $1 AND reason = 'asked')`, t.ID).Scan(&posted); err != nil || posted {
			return toldOwner, nil, err
		}
	}
	title := end.Title + ": " + g.Title
	p, err = askedPostTx(ctx, tx, b, t, ownerPost{Title: title, ThreadID: g.ThreadID, GoalID: g.ID, Asked: asked,
		About: []int64{turnMessageIDTx(ctx, tx, t.ID)}}, postText(title, clipText(summary, maxReportRunes)), now)
	return toldOwner, p, err
}

// stoppedItselfTx tells of goal g that its bot stopped itself, in turn t at work beside the main chat.
func stoppedItselfTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, g Goal, end goalEnd, reason string, now time.Time) (*pending, error) {
	b, err := loadBot(ctx, tx, account, t.BotID, true)
	if err != nil || b.OwnerMain && t.ThreadID == b.DefaultThreadID {
		return nil, err // the owner has its answer
	}
	why := "It gave no reason."
	if reason = strings.TrimSpace(reason); reason != "" {
		why = "Why: " + reason
	}
	_, p, err := goalOutcomeTx(ctx, tx, b, t, g, end, "I stopped it myself. "+why, now)
	return p, err
}

// runTold is how far back an ended run's end is still news to the bot that started it.
const runTold = "6 hours"

// tellRunOutcomes tells each bot with OwnerMain of the end of the runs it started for something the owner
// asked for, once each, in the thread it started them from: a run ends hours later, and wakes nobody.
func (e *Engine) tellRunOutcomes(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT r.id::text, r.account_id, r.title, r.status, r.error, t.bot_id::text, t.thread_id::text, t.asked_message_id, t.goal_id IS NULL
		FROM workflow_runs r CROSS JOIN LATERAL (
			SELECT t.bot_id, t.thread_id, t.asked_message_id, t.goal_id FROM (
				SELECT coalesce(u.bot_turn_id, (SELECT bt.id FROM bot_turns bt WHERE bt.account_id = u.account_id AND bt.agent_id <> '' AND bt.agent_id = u.agent_id
					AND bt.created_at <= u.at ORDER BY bt.created_at DESC LIMIT 1)) AS id
				FROM agent_approval_token_uses u WHERE u.run_id = r.id AND u.action = 'launch' AND u.allowed
				UNION ALL
				SELECT k.turn_id FROM workflow_proposals p CROSS JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
					CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at) k
				WHERE p.started_run_id = r.id) s
			JOIN bot_turns t ON t.id = s.id WHERE t.asked_message_id IS NOT NULL LIMIT 1) t
		JOIN bots b ON b.id = t.bot_id AND b.owner_main AND b.deleted_at IS NULL
		WHERE r.status IN ('succeeded', 'failed', 'canceled') AND r.finished_at > $1::timestamptz - interval '`+runTold+`'
		  AND EXISTS (SELECT 1 FROM bots WHERE owner_main)
		  AND NOT EXISTS (SELECT 1 FROM bot_run_outcomes o WHERE o.run_id = r.id)
		ORDER BY r.finished_at LIMIT $2`, e.Store.now(), engineBatch)
	if err != nil {
		return err
	}
	type ended struct {
		Run                string
		Account            int64
		Title, Status, Err string
		Bot, Thread        string
		Asked              int64
		Reports            bool
	}
	runs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ended])
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range runs {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			b, err := loadBot(ctx, tx, r.Account, r.Bot, true)
			if err != nil {
				return nil, err
			}
			tag, err := tx.Exec(ctx, `INSERT INTO bot_run_outcomes (run_id, account_id, bot_id, told_at) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, r.Run, r.Account, b.ID, now)
			if err != nil || tag.RowsAffected() == 0 {
				return nil, err
			}
			m := Message{Origin: OriginSystem, Author: decisionAuthor, askedID: r.Asked, reports: r.Reports}
			if m.ThreadID, err = liveThreadTx(ctx, tx, b, r.Thread); err != nil {
				return nil, err
			}
			end := map[string]string{"succeeded": "finished", "failed": "failed", "canceled": "was canceled"}[r.Status]
			m.Body = fmt.Sprintf("The run you started, %q (%s), %s.", clipText(oneLineText(r.Title), 200), r.Run, end)
			if r.Err != "" {
				m.Body += " Its error: " + clipText(oneLineText(r.Err), 400)
			}
			m.Body += " Read what came of it before you say so."
			if m, err = postUserMessage(ctx, tx, r.Account, b, m, "", true, nil, now); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_run_outcomes SET message_id = $2 WHERE run_id = $1`, r.Run, m.ID); err != nil {
				return nil, err
			}
			return nil, publish(ctx, tx, r.Account, b.ID)
		}))
	}
	return errors.Join(errs...)
}

// silentAfter is how long after the last work for something the owner asked ended it counts as over without a
// word, and silentWithin how far back that is looked for.
const (
	silentAfter  = 10 * time.Minute
	silentWithin = 24 * time.Hour
)

// tellSilentEnds tells the owner, once, that what a bot handed on for them is over and nothing came of it that
// they saw: a turn that heard the outcome and kept quiet, another bot that answered nothing. While any of the
// work is still open (a turn, a goal, a one-time routine, a run, an ask that waits for them), and where a post
// told them of it, there is nothing to tell.
func (e *Engine) tellSilentEnds(ctx context.Context) error {
	// of: a turn t that works for message m beside the main chat, and not only for messages that want no answer
	const of = `t.asked_message_id = m.id AND NOT (t.bot_id = m.bot_id AND t.lane_id = m.thread_id)
		AND (t.kind <> 'message' OR EXISTS (SELECT 1 FROM bot_messages u WHERE u.turn_id = t.id AND u.role = 'user' AND NOT u.no_answer
			OR u.turn_id = t.id AND u.answer_to_message_id IS NOT NULL OR u.turn_id = t.id AND t.reports))`
	now := e.Store.now()
	rows, err := e.Store.DB.Query(ctx, `SELECT m.id, m.account_id, m.bot_id::text, last.id::text
		FROM (SELECT DISTINCT asked_message_id AS id FROM bot_turns WHERE asked_message_id IS NOT NULL AND finished_at BETWEEN $1 AND $2) c
		JOIN bot_messages m ON m.id = c.id
		JOIN bots b ON b.id = m.bot_id AND b.owner_main AND b.deleted_at IS NULL
		CROSS JOIN LATERAL (SELECT t.id, t.finished_at FROM bot_turns t WHERE `+of+` ORDER BY t.finished_at DESC NULLS FIRST, t.id LIMIT 1) last
		WHERE last.finished_at BETWEEN $1 AND $2
		  AND EXISTS (SELECT 1 FROM bot_turns s WHERE s.asked_message_id = m.id AND s.bot_id = m.bot_id AND s.main_seen_id IS NOT NULL)
		  AND NOT EXISTS (SELECT 1 FROM bot_owner_posts p LEFT JOIN bot_turns s ON s.id = p.turn_id WHERE p.account_id = m.account_id AND (p.asked_message_id = m.id OR s.asked_message_id = m.id))
		  AND NOT EXISTS (SELECT 1 FROM bot_turns s WHERE s.asked_message_id = m.id AND s.status IN ('queued', 'starting', 'running'))
		  AND NOT EXISTS (SELECT 1 FROM bot_goals g WHERE g.asked_message_id = m.id AND g.status IN ('queued', 'active', 'auditing', 'needs_input'))
		  AND NOT EXISTS (SELECT 1 FROM bot_routines r WHERE r.asked_message_id = m.id AND r.status IN ('active', 'pending_approval') AND r.next_at IS NOT NULL)
		  AND NOT EXISTS (SELECT 1 FROM agent_approval_tokens k JOIN bot_turns s ON s.id = k.requested_bot_turn_id WHERE s.asked_message_id = m.id AND k.status = 'pending' AND k.request_expires_at > $3)
		  AND NOT EXISTS (SELECT 1 FROM agent_approval_token_uses u JOIN bot_turns s ON s.account_id = u.account_id AND (s.id = u.bot_turn_id OR u.bot_turn_id IS NULL AND s.agent_id <> '' AND s.agent_id = u.agent_id)
			JOIN workflow_runs r ON r.id = u.run_id WHERE s.asked_message_id = m.id AND u.action = 'launch' AND u.allowed AND r.status NOT IN ('succeeded', 'failed', 'canceled'))
		  AND NOT EXISTS (SELECT 1 FROM workflow_proposals p CROSS JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
				CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at) k
			JOIN bot_turns s ON s.id = k.turn_id LEFT JOIN workflow_runs r ON r.id = p.started_run_id
			WHERE p.account_id = m.account_id AND p.created_at >= m.created_at AND s.asked_message_id = m.id
			  AND (p.status = 'pending' OR r.status NOT IN ('succeeded', 'failed', 'canceled')))
		LIMIT $4`, now.Add(-silentWithin), now.Add(-silentAfter), now, engineBatch)
	if err != nil {
		return err
	}
	type over struct {
		Asked     int64
		Account   int64
		Bot, Turn string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[over])
	if err != nil {
		return err
	}
	var errs []error
	for _, x := range list {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			b, err := loadBot(ctx, tx, x.Account, x.Bot, true)
			if err != nil {
				return nil, err
			}
			var asked, who, errText string
			var told bool
			if err := tx.QueryRow(ctx, `SELECT m.body, o.name, t.error, EXISTS (SELECT 1 FROM bot_owner_posts p WHERE p.asked_message_id = m.id)
				FROM bot_messages m, bot_turns t JOIN bots o ON o.id = t.bot_id WHERE m.id = $1 AND t.id = $2`, x.Asked, x.Turn).Scan(&asked, &who, &errText, &told); err != nil || told {
				return nil, err
			}
			t, err := scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns WHERE id = $1`, x.Turn))
			if err != nil {
				return nil, err
			}
			said, about, err := turnSaidTx(ctx, tx, t)
			if err != nil {
				return nil, err
			}
			text := "The work on this in the background is over, and nothing came of it that you were told. "
			switch {
			case said != "":
				text += who + " said last:\n\n> " + strings.ReplaceAll(clipText(said, 1500), "\n", "\n> ")
			case errText != "":
				text += who + "'s last turn on it failed: " + clipText(oneLineText(errText), 300)
			default:
				text += who + " had the last turn on it, and said nothing."
			}
			p := ownerPost{Reason: ReasonAsked, Title: "You asked: " + clipText(oneLineText(neutralizeAttachments(asked)), 120), Body: text,
				ThreadID: b.BackgroundThreadID, Asked: x.Asked}
			if t.BotID == b.ID {
				p.ThreadID, p.About = t.ThreadID, []int64{about}
			}
			if p, err = newPostTx(ctx, tx, b, p, text, now); err != nil {
				return nil, err
			}
			n, err := noticeMessageTx(ctx, tx, b, b.DefaultThreadID, p.Message, "bot_alert", b.Name, text, UrgencyNormal, now)
			if err != nil {
				return nil, err
			}
			return addPending(nil, n), publish(ctx, tx, x.Account, b.ID)
		}))
	}
	return errors.Join(errs...)
}
