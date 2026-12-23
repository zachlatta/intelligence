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

// goalOutcomeTx sees that the end of goal g, reached in turn t, is told: to the bot that handed it over, or
// to the owner, as a post, when they asked for it or gave it. told: nobody else need be, so the bot's
// other goals end in the background alone.
func goalOutcomeTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, g Goal, summary string, now time.Time) (told bool, p *pending, err error) {
	var asked int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(asked_message_id, 0) FROM bot_goals WHERE id = $1::uuid`, g.ID).Scan(&asked); err != nil {
		return false, nil, err
	}
	if g.CreatedBy == GoalCreatedByDelegate && g.SourceTurnID != nil {
		var from, thread string
		var opening int64
		var quiet, reports bool
		err := tx.QueryRow(ctx, `SELECT s.bot_id::text, s.thread_id::text, m.id, m.no_answer, s.goal_id IS NULL FROM bot_messages m JOIN bot_turns s ON s.id = m.from_turn_id
			WHERE m.thread_id = $1::uuid AND m.from_turn_id = $2::uuid AND m.role = 'user' AND NOT EXISTS (SELECT 1 FROM bot_messages r WHERE r.answer_to_message_id = m.id)
			ORDER BY m.id LIMIT 1`, g.ThreadID, *g.SourceTurnID).Scan(&from, &thread, &opening, &quiet, &reports)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, nil, err
		}
		if err == nil && !quiet {
			sent, err := toBotTx(ctx, tx, b, t.ID, from, thread, fmt.Sprintf("The goal you gave me, %q, is done. %s", g.Title, clipText(summary, maxReportRunes)),
				Message{askedID: asked, answerTo: opening, reports: asked != 0 && reports}, now)
			if err != nil || sent {
				return sent, nil, err
			}
		}
	}
	if !b.OwnerMain || g.ThreadID == b.DefaultThreadID {
		return false, nil, nil
	}
	of := b.ID
	if asked != 0 {
		if of, err = askedOfTx(ctx, tx, asked); err != nil {
			return false, nil, err
		}
	}
	switch {
	case of != "" && of != b.ID:
		return false, nil, nil // of a bot whose chat hears it as before
	case asked == 0 && g.CreatedBy != GoalCreatedByOwner:
		return true, nil, nil
	}
	var posted bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_owner_posts WHERE turn_id = $1 AND reason = 'asked')`, t.ID).Scan(&posted); err != nil || posted {
		return true, nil, err
	}
	p, err = askedPostTx(ctx, tx, b, t, ownerPost{Title: "Finished: " + g.Title, ThreadID: g.ThreadID, GoalID: g.ID, Asked: asked,
		About: []int64{turnMessageIDTx(ctx, tx, t.ID)}}, postText("Finished: "+g.Title, clipText(summary, maxReportRunes)), now)
	return true, p, err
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
