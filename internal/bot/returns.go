package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/caller"
)

// What comes back (README, Bots: The main chat). A bot's answer to another bot goes back to it by itself,
// once, wanting no answer; and the outcome of what the owner asked for reaches them in the main chat of
// the bot they asked, whichever bot, goal or run it went through (the asked_message_id each carries along).

// askingTurnTx is the bot's turn an agent with a token sends a message to bot to from, the owner's message
// that turn works for, and, with no turn or none its answer can go back to, why. The turn is the one the agent
// names, and only when all else fits it: the host whose key came with the token runs it now, on that agent (or
// has not said yet on which), and no other bot's agent asked for the token. A bot's token outlives the agent
// that asked for it, so its bot is the one asking_bot finds. A container's turn is never named here:
// it needs its run token (botTurnBound in internal/web).
func askingTurnTx(ctx context.Context, tx pgx.Tx, account int64, actor Actor, to string) (turn string, asked int64, lost string, err error) {
	if !uuidRe.MatchString(actor.TokenID) {
		return "", 0, "", nil
	}
	if actor.Host == "" || actor.SendingTurn == "" {
		return "", 0, "the server was not shown which bot's turn sent it, if one did", nil
	}
	notRunning := "the turn it names is not running on this host"
	if !uuidRe.MatchString(actor.SendingTurn) {
		return "", 0, notRunning, nil
	}
	var bot, name, agent string
	var live, ownerMain, others bool
	err = tx.QueryRow(ctx, `SELECT t.id::text, coalesce(t.asked_message_id, 0), t.bot_id::text, b.name, b.owner_main, t.agent_id, t.status IN ('starting', 'running'),
			coalesce(asker.bot_id, t.bot_id) <> t.bot_id
		FROM bot_turns t JOIN bots b ON b.id = t.bot_id JOIN agent_approval_tokens k ON k.id = $1::uuid AND k.account_id = t.account_id
		LEFT JOIN LATERAL asking_bot(k.account_id, k.bot_id, k.requested_host, k.requested_agent_id, k.requested_agent_id, k.created_at) asker ON true
		WHERE t.id = $2::uuid AND t.account_id = $3 AND t.host = $4 AND t.runtime <> 'container'`, actor.TokenID, actor.SendingTurn, account, actor.Host).
		Scan(&turn, &asked, &bot, &name, &ownerMain, &agent, &live, &others)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", 0, notRunning, nil
	case err != nil:
		return "", 0, "", err
	case others:
		return "", 0, "its token was asked for by another bot than the one whose turn it names", nil
	case agent != "" && agent != caller.Clean(actor.AgentID):
		return "", 0, "the turn it names is another agent's", nil
	case !live:
		return "", 0, "the turn it names has ended", nil
	case bot == to:
		lost = "a bot's message to itself is not sent an answer"
	case !ownerMain:
		lost = name + " does not have \"Only you and the bot in the main chat\" on"
	}
	return turn, asked, lost, nil
}

// lostAnswerNote tells the sender of message id, which wants an answer, that none will come back and why.
func lostAnswerNote(id int64, why string) string {
	return fmt.Sprintf("The answer will not come back by itself: %s. The message was sent. Read what comes of it with: "+
		`intelligence sql "SELECT a.body FROM bot_messages m JOIN bot_messages a ON a.turn_id = m.turn_id AND a.role = 'bot' WHERE m.id = %d ORDER BY a.id"`, why, id)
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
	if t.Kind == KindComms { // it speaks in its topic, whose messages are no links of the chat's
		err := tx.QueryRow(ctx, `SELECT coalesce((SELECT body FROM comms_messages WHERE sender_type = 'bot' AND turn_id IN ($1::uuid, $2::uuid) ORDER BY id DESC LIMIT 1), '')`,
			t.ID, t.RetryOfTurnID).Scan(&body)
		return clipText(body, maxReportRunes), 0, err
	}
	err := tx.QueryRow(ctx, `SELECT body, id FROM bot_messages WHERE role = 'bot' AND NOT ack AND turn_id IN ($1::uuid, $2::uuid) AND author <> 'goal-engine' ORDER BY id DESC LIMIT 1`,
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
// OwnerMain (else it reads the answer where it always did). It wants no answer. What a turn says that ended before
// a bot opened the request again is no work on it, and names no request.
func toBotTx(ctx context.Context, tx pgx.Tx, b Bot, turn, id, thread, text string, m Message, now time.Time) (bool, error) {
	a, err := loadBot(ctx, tx, b.Account, id, true)
	if errors.Is(err, ErrNotFound) || err == nil && !a.OwnerMain {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if before, err := openedSinceTx(ctx, tx, m.askedID, turn); err != nil {
		return false, err
	} else if before {
		m.askedID, m.reports = 0, false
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

// answerGoesBack: message m, which turn s of bot a sent, wants the answer of the turn that has it sent back.
const answerGoesBack = `m.role = 'user' AND NOT m.no_answer AND m.answer_to_message_id IS NULL AND s.bot_id <> m.bot_id
	AND a.owner_main AND a.deleted_at IS NULL`

// returnAnswersTx sends what finished turn t of b answered back to the bots whose messages it had, each
// once: to the thread each asked from. Not to one that wants no answer, that b wrote to itself in the
// turn, or whose message was itself an answer. A turn that kept quiet returns nothing; one that failed, why.
func returnAnswersTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, now time.Time) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (s.bot_id, s.thread_id, coalesce(m.asked_message_id, 0)) m.id, s.bot_id::text, s.thread_id::text,
			coalesce(m.asked_message_id, 0), s.goal_id IS NULL
		FROM bot_messages m JOIN bot_turns s ON s.id = m.from_turn_id JOIN bots a ON a.id = s.bot_id
		WHERE m.turn_id = $1 AND `+answerGoesBack+`
		  AND NOT EXISTS (SELECT 1 FROM bot_messages r WHERE r.answer_to_message_id = m.id)
		  AND NOT EXISTS (SELECT 1 FROM bot_messages r WHERE r.from_turn_id = $1 AND r.bot_id = s.bot_id)
		  AND NOT EXISTS (SELECT 1 FROM bot_turns k JOIN comms_messages c ON c.turn_id = $1 AND c.topic_id = k.topic_id AND c.mentions @> ARRAY[k.bot_id]
			WHERE k.kind = 'comms' AND k.bot_id = s.bot_id AND k.created_by LIKE 'bot:%:turn:' || $1::text) -- its answer in a topic woke that bot there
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
// in the main chat, unless it posted one itself or kept quiet, or took the next step (handedOnTx). Asked of another bot, it goes on to that
// one. When it failed, what it was to tell first wakes the bot the owner asked (wakeAskedTx); when that
// was done before, it goes the way of an answer.
func reportTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, now time.Time) (*pending, bool, error) {
	if !t.Reports || t.AskedMessageID == 0 || t.GoalID != nil || t.ThreadID == b.DefaultThreadID {
		return nil, false, nil
	}
	var posted bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_owner_posts WHERE turn_id IN ($1::uuid, $2::uuid) AND topic_message_id IS NULL)
		OR EXISTS (SELECT 1 FROM comms_topics WHERE id = $3::uuid AND status = 'waiting_owner')`, t.ID, t.RetryOfTurnID, t.TopicID).Scan(&posted); err != nil || posted {
		return nil, false, err // a topic that waits on them is where they are asked; what one asked before is no outcome
	}
	if t.Status == TurnSucceeded && b.OwnerMain {
		if on, err := handedOnTx(ctx, tx, t); err != nil || on {
			return nil, false, err
		}
	}
	text, said, err := turnSaidTx(ctx, tx, t)
	if err != nil {
		return nil, false, err
	}
	var lost string // text, for the owner, when t could not even start
	if t.Status == TurnFailed {
		again, err := triedAgainTx(ctx, tx, t)
		if err != nil || again {
			return nil, false, err
		}
		if text == "" {
			// This was itself the chance to recover a stopped run.
			var recovery bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages m JOIN bot_run_outcomes o ON o.message_id=m.id
			    JOIN workflow_runs r ON r.id=o.run_id WHERE m.turn_id=$1 AND r.status IN ('failed','canceled'))`, t.ID).Scan(&recovery); err != nil || recovery {
				return nil, false, err
			}
			words, err := untoldWordsTx(ctx, tx, b.Name, t)
			if err != nil {
				return nil, false, err
			}
			woken, err := wakeAskedTx(ctx, tx, b.Account, t.AskedMessageID, words, now)
			if err != nil || woken {
				return nil, woken, err
			}
			text = "There is news on this, but my turn to tell you of it failed. " + words
			if t.StartFailed {
				if lost, err = workNotStartedTx(ctx, tx, t.AskedMessageID); err != nil {
					return nil, false, err
				}
				lost += " " + words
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
	p, err := askedPostTx(ctx, tx, b, t, ownerPost{ThreadID: t.ThreadID, Asked: t.AskedMessageID, About: []int64{said}}, cmp.Or(lost, text), now)
	return p, false, err
}

// handedOnTx reports whether turn t took the answer it had from one bot on to another, whose answer it wants:
// the outcome is still to come then, and what t said is not it.
func handedOnTx(ctx context.Context, tx pgx.Tx, t Turn) (bool, error) {
	var on bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages WHERE turn_id = $1 AND role = 'user' AND answer_to_message_id IS NOT NULL)
		AND EXISTS (SELECT 1 FROM bot_messages WHERE from_turn_id IN ($1::uuid, $2::uuid) AND answer_to_message_id IS NULL AND NOT no_answer AND bot_id <> $3)`,
		t.ID, t.RetryOfTurnID, t.BotID).Scan(&on)
	return on, err
}

// untoldLead begins the message that wakes the bot the owner asked for something (bot_messages.untold).
const untoldLead = "The owner asked for this and has not been told. You decide, once: tell them what came of it, or keep quiet and say why."

// A skip must leave the calling settlement or start command pending.
var errRecoveryBusy = errors.New("request recovery is busy")

// A carrier can close the request without locking the original bot.
// Hold its row until recovery commits. Older, unrecorded messages and
// undecided history keep the original recovery path. One that a bot has
// settled wakes nobody, and tells the owner nothing, even if it is open.
func lockRecoveryTx(ctx context.Context, tx pgx.Tx, asked int64) (bool, error) {
	var state string
	err := tx.QueryRow(ctx, `SELECT coalesce(
   (SELECT CASE WHEN settled_at IS NOT NULL THEN 'settled' ELSE state END FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE SKIP LOCKED),
   CASE WHEN EXISTS (SELECT 1 FROM bot_requests WHERE asked_message_id=$1) THEN 'busy' ELSE '' END)`, asked).Scan(&state)
	if err != nil {
		return false, err
	}
	if state == "busy" {
		return false, errRecoveryBusy
	}
	return state == "" || state == "open" || state == "unknown", nil
}

// wakeAskedTx wakes the bot the owner sent message asked to, in its background, with words that reached
// nobody: once for each thing they asked. It reports false when that was done before, or the bot has no OwnerMain,
// and true for a request that has closed: that needs no fallback post or alert either.
func wakeAskedTx(ctx context.Context, tx pgx.Tx, account, asked int64, words string, now time.Time) (bool, error) {
	of, err := askedOfTx(ctx, tx, asked)
	if err != nil || of == "" {
		return false, err
	}
	a, err := loadBot(ctx, tx, account, of, true)
	if errors.Is(err, ErrNotFound) || err == nil && !a.OwnerMain {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if ok, err := lockRecoveryTx(ctx, tx, asked); err != nil || !ok {
		return err == nil, err
	}
	var done bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages WHERE asked_message_id = $1 AND untold)`, asked).Scan(&done); err != nil || done {
		return false, err
	}
	m := Message{ThreadID: a.workThread(), Origin: OriginSystem, Author: decisionAuthor, Body: untoldLead + "\n\n" + words, askedID: asked, reports: true, untold: true}
	if _, err := postUserMessage(ctx, tx, account, a, m, "", true, nil, now); err != nil {
		return false, err
	}
	return true, publish(ctx, tx, account, a.ID)
}

// untoldWordsTx is what came of turn t, of the bot called who, for one that has not heard it: what it said,
// or how it ended with why, and what had come in to it for the owner.
func untoldWordsTx(ctx context.Context, tx pgx.Tx, who string, t Turn) (string, error) {
	const most = 3000
	said, _, err := turnSaidTx(ctx, tx, t)
	if err != nil {
		return "", err
	}
	if said != "" {
		return who + " said last:\n\n" + quoted(said, most), nil
	}
	var text string
	switch {
	case t.Status == TurnFailed:
		text = who + "'s last turn on it failed: " + clipText(oneLineText(cmp.Or(t.Error, "it gave no reason")), 300) + "."
	case t.Status == TurnCanceled:
		text = who + "'s last turn on it was stopped."
	case t.Summary != "":
		text = who + " had the last turn on it, and kept quiet. Its reason: " + clipText(oneLineText(t.Summary), 500)
	default:
		text = who + " had the last turn on it, and said nothing."
	}
	var heard string
	if t.Reports {
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT `+inputBodySQL+` FROM bot_messages m WHERE turn_id = $1 AND role = 'user' AND `+messageInputSQL+` ORDER BY id DESC LIMIT 1), '')`, t.ID).Scan(&heard); err != nil {
			return "", err
		}
	}
	if heard = strings.TrimSpace(strings.TrimPrefix(heard, untoldLead)); heard != "" {
		text += " What came in:\n\n" + quoted(heard, most)
	}
	return text, nil
}

// askedBotHearsTx reports whether the failure of turn t, at work on something the owner asked for, is heard by the
// bot they asked: as an answer, or as what wakes it (wakeAskedTx). They are told only if that comes to nothing.
func askedBotHearsTx(ctx context.Context, tx pgx.Tx, t Turn) (bool, error) {
	var hears bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns t JOIN bot_messages m ON m.id = t.asked_message_id JOIN bots b ON b.id = m.bot_id AND b.owner_main AND b.deleted_at IS NULL
		WHERE t.id = $1 AND `+worksForAsked+` AND `+askedWithOwnerMain+`)`, t.ID).Scan(&hears)
	return hears, err
}

// askedPostTx posts text as the outcome of what the owner asked b for in p.Asked, and tells them. With no
// title, text is turn t's final answer, whose first sentence is the title (answerPost).
func askedPostTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, p ownerPost, text string, now time.Time) (*pending, error) {
	p.Reason, p.TurnID = ReasonAsked, t.ID
	text = clipText(text, maxReportRunes)
	if p.Title == "" {
		p.Title, p.Body, text = answerPost(text)
	} else {
		p.Body = text
	}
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
	x, given, err := goalGiverTx(ctx, tx, g)
	if err != nil {
		return "", nil, err
	}
	handed := g.CreatedBy == GoalCreatedByDelegate && g.SourceTurnID != nil && !x.Quiet // also when its end has been told
	if given && handed {
		sent, err := tellGiverTx(ctx, tx, b, t.ID, g, end, summary, now)
		if err != nil {
			return "", nil, err
		}
		if sent {
			return toldBot, nil, nil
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

// stoppedItselfTx tells of goal g that its bot stopped itself, in turn t at work beside the main chat, and says whom (goalOutcomeTx).
// waitsFor is what a paused one waits for, "" when that was not said.
func stoppedItselfTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, g Goal, end goalEnd, waitsFor, reason string, now time.Time) (told string, p *pending, err error) {
	b, err := loadBot(ctx, tx, account, t.BotID, true)
	if err != nil || b.OwnerMain && t.ThreadID == b.DefaultThreadID {
		return toldNobody, nil, err // the owner has its answer
	}
	if end == goalPaused {
		if quiet, err := waitsQuietlyTx(ctx, tx, b, g, waitsFor, reason, now); err != nil || quiet {
			return toldNobody, nil, err
		}
	}
	return goalOutcomeTx(ctx, tx, b, t, g, end, stoppedWords(reason), now)
}

// runTold is how far back an ended run's end is still news to the bot that started it.
const runTold = "6 hours"

const stoppedLauncher = `(t.status='canceled' AND coalesce(t.canceled_by LIKE 'account:%',false))`

// openForRun is that request q waits for news of run r. The end of one from
// before a bot opened q again is no news of it.
const openForRun = `(q.state='open' AND NOT coalesce(` + openedSince + `r.finished_at,false))`

// askedTurnOfRun is the turn, at work on something the owner asked for, that started run r (an alias of workflow_runs).
// Use the same links and inclusive start time as the facts. A run has
// one outcome key. Choose among open questions first, preferring the
// turn's own, then the newest. Retain the launcher if none are open.
const askedTurnOfRun = `SELECT t.id AS launch_id, t.bot_id, t.thread_id, l.asked_message_id, t.goal_id,
				` + stoppedLauncher + ` AS stopped FROM (
				SELECT coalesce(u.turn_id, (SELECT bt.id FROM bot_turns bt WHERE bt.account_id = u.account_id AND bt.agent_id <> '' AND bt.agent_id = u.agent_id
					AND bt.created_at <= u.at ORDER BY bt.created_at DESC,bt.id LIMIT 1)) AS id, u.at
				FROM audit u WHERE u.run_id = r.id AND u.action = 'grant.use' AND u.permission = 'launch' AND u.result = 'done'
				UNION ALL
				SELECT k.turn_id,p.created_at FROM workflow_proposals p CROSS JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
					CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k
				WHERE p.started_run_id = r.id) s
			JOIN bot_turns t ON t.id = s.id
			JOIN LATERAL public.bot_request_turn_links(NULL,t.id) l ON l.work_from<=s.at
			LEFT JOIN bot_requests q ON q.asked_message_id=l.asked_message_id
			ORDER BY coalesce(` + openForRun + `,false) DESC,
				(l.asked_message_id=t.asked_message_id) DESC NULLS LAST,
				l.asked_at DESC,l.asked_message_id DESC,t.id LIMIT 1`

// runEnd says how a run ended, by its status.
var runEnd = map[string]string{"succeeded": "finished", "failed": "failed", "canceled": "was canceled"}

// Only probe the launcher of each recent, untold run and of the actual
// runs of live requests. One old request must not extend the time window.
const runOutcomesSQL = `WITH candidates AS MATERIALIZED (
    SELECT id FROM workflow_runs
    WHERE status IN ('succeeded','failed','canceled') AND finished_at > $1::timestamptz - interval '` + runTold + `'
    UNION
    SELECT unnest($3::uuid[])
)` + runOutcomeRows + runOutcomeOrder

// Repeat the same route, recipient and delivery checks under the bot
// lock, restricted to the runs selected for this group.
// CancelTurn locks the launcher independently of the bot. Hold it
// through delivery of retry advice or leave the run for the next pass.
const runOutcomeBatch = `WITH candidates AS MATERIALIZED (SELECT unnest($3::uuid[]) AS id)` + runOutcomeRows + `
  AND (r.owner_stop OR EXISTS (SELECT 1 FROM bot_turns t WHERE t.id=launcher.launch_id
      AND NOT ` + stoppedLauncher + ` FOR NO KEY UPDATE SKIP LOCKED))` + runOutcomeOrder

const runOutcomeOrder = ` ORDER BY r.finished_at, r.id LIMIT $2`

const runOutcomeRows = `, untold AS MATERIALIZED (
    SELECT r.id,r.title,r.status,r.error,r.finished_at,r.account_id,r.owner_bot_id, ` + ownerCanceledRun + ` AS owner_stop FROM candidates c JOIN workflow_runs r ON r.id=c.id
    WHERE r.status IN ('succeeded','failed','canceled')
      AND NOT EXISTS (SELECT 1 FROM bot_run_outcomes o WHERE o.run_id=r.id)
)
SELECT r.id::text, r.title, r.status, ` + runWhy + `, r.finished_at, r.account_id, launcher.bot_id::text, launcher.thread_id::text, launcher.asked_message_id, launcher.goal_id IS NULL, r.owner_stop, r.owner_bot_id IS NULL,
	coalesce(` + openedSince + `r.finished_at,false)
FROM untold r CROSS JOIN LATERAL (` + askedTurnOfRun + `) launcher
JOIN bots b ON b.id=launcher.bot_id AND b.deleted_at IS NULL AND b.status='active'
LEFT JOIN bot_requests q ON q.asked_message_id=launcher.asked_message_id
WHERE CASE WHEN r.owner_stop THEN b.owner_main AND (r.owner_bot_id IS NULL OR r.owner_bot_id=b.id)
           ELSE NOT launcher.stopped AND (` + openForRun + ` OR (q.state IS NULL OR r.owner_bot_id IS NULL) AND b.owner_main) END
  AND (r.finished_at > $1::timestamptz - interval '` + runTold + `' OR q.state='open' AND NOT q.historical)
  AND NOT EXISTS (SELECT 1 FROM bot_archives v WHERE v.bot_id=b.id AND v.restored_at>=r.finished_at)
  AND NOT EXISTS (SELECT 1 FROM bot_run_wakes w WHERE w.run_id=r.id AND w.kind='ended' AND w.bot_id=b.id
      AND w.event_id=(extract(epoch FROM r.finished_at)*1000000)::bigint)`

// tellRunOutcomes groups the ends of runs started for one request in
// their original thread. wakeForRuns takes over when the request closes.
func (e *Engine) tellRunOutcomes(ctx context.Context, older []string) error {
	rows, err := e.Store.DB.Query(ctx, runOutcomesSQL, e.Store.now(), engineBatch, older)
	if err != nil {
		return err
	}
	type from struct {
		Account     int64
		Bot, Thread string
		Asked       int64
		Reports     bool
		OwnerStop   bool
		Before      bool // they ended before the request was opened again, and are told as runs of no request
	}
	type ended struct {
		Run, Title, Status, Why string
		At                      time.Time
		Unowned                 bool
	}
	read := func(rows pgx.Rows, visit func(from, ended)) error {
		var r ended
		var k from
		_, err := pgx.ForEachRow(rows, []any{&r.Run, &r.Title, &r.Status, &r.Why, &r.At, &k.Account, &k.Bot, &k.Thread, &k.Asked, &k.Reports, &k.OwnerStop, &r.Unowned, &k.Before}, func() error {
			visit(k, r)
			return nil
		})
		return err
	}
	var order []from
	runs := map[from][]ended{}
	if err := read(rows, func(k from, r ended) {
		if runs[k] == nil {
			order = append(order, k)
		}
		runs[k] = append(runs[k], r)
	}); err != nil {
		return err
	}
	var errs []error
	for _, k := range order {
		list := runs[k] // in the order they ended
		if len(list) == 0 {
			continue
		}
		if wait := untilRunsQuiet(list[0].At, list[len(list)-1].At, e.Store.now()); wait > 0 {
			e.wakeIn(wait)
			continue
		}
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			b, err := loadBot(ctx, tx, k.Account, k.Bot, true)
			if errors.Is(err, ErrNotFound) {
				return nil, nil
			}
			if err != nil || b.Status != StatusActive {
				return nil, err
			}
			batch := make([]string, len(list))
			for i, r := range list {
				batch[i] = r.Run
			}
			// So that nobody opens it again between the check and the message.
			if ok, err := holdOldRequestTx(ctx, tx, k.Asked); err != nil || !ok {
				return nil, err
			}
			rows, err := tx.Query(ctx, runOutcomeBatch, now, engineBatch, batch)
			if err != nil {
				return nil, err
			}
			var fresh []ended
			if err := read(rows, func(recipient from, r ended) {
				if recipient == k {
					fresh = append(fresh, r)
				}
			}); err != nil || len(fresh) == 0 {
				return nil, err
			}
			var state, words string
			err = tx.QueryRow(ctx, `SELECT coalesce(q.state,''),m.body FROM bot_messages m
				LEFT JOIN bot_requests q ON q.asked_message_id=m.id WHERE m.id=$1 AND m.account_id=$2`,
				k.Asked, k.Account).Scan(&state, &words)
			if err != nil {
				return nil, err
			}
			if k.Before {
				k.Asked, k.Reports, state = 0, false, ""
			}
			var ids, says []string
			for _, r := range fresh {
				// A run with no owner bot has no fallback in wakeForRuns.
				// Keep delivering its result to the launching bot as before.
				if !k.OwnerStop && state != "" && state != "open" && !(r.Unowned && b.OwnerMain) {
					continue
				}
				tag, err := tx.Exec(ctx, `INSERT INTO bot_run_outcomes (run_id, account_id, bot_id, told_at) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, r.Run, k.Account, b.ID, now)
				if err != nil {
					return nil, err
				}
				if tag.RowsAffected() == 0 {
					continue
				}
				if k.OwnerStop {
					ids, says = append(ids, r.Run), append(says, ownerCancelLine(r.Run))
					continue
				}
				say := fmt.Sprintf("The run you started, %q (%s), %s.", clipText(oneLineText(r.Title), 200), r.Run, runEnd[r.Status])
				if r.Why != "" {
					say += " " + runWhyLabel(r.Status) + ": " + clipText(oneLineText(r.Why), 400)
				}
				if state == "open" {
					if r.Status != "succeeded" {
						say += fmt.Sprintf(" Check what already ran for %q before you try again.", clipText(oneLineText(RedactSecrets(neutralizeAttachments(words))), 160))
					}
					hint := fmt.Sprintf(" Request #%d is still open. Read the result, then tell the owner or, if finished, run intelligence bot request done --id %d --why <text>", k.Asked, k.Asked)
					// Even a full batch must fit in the new-message budget.
					if len(say)+len(hint)+1 > messageBudget/len(fresh) {
						say = fmt.Sprintf("Run %s %s.", r.Run, runEnd[r.Status])
					}
					say += hint
				}
				ids, says = append(ids, r.Run), append(says, say)
			}
			if len(ids) == 0 {
				return nil, nil
			}
			m := Message{Origin: OriginSystem, Author: decisionAuthor, askedID: k.Asked, reports: k.Reports}
			if m.ThreadID, err = liveThreadTx(ctx, tx, b, k.Thread); err != nil {
				return nil, err
			}
			if state == "open" {
				m.Body = strings.Join(says, "\n")
			} else if len(says) == 1 {
				m.Body = says[0] + " Read what came of it before you say so."
			} else {
				m.Body = strings.Join(says, "\n\n") + "\n\nRead what came of each before you say so."
			}
			if k.OwnerStop {
				m, err = postOwnerCancelTx(ctx, tx, b, m.ThreadID, says, now)
			} else {
				m, err = postUserMessage(ctx, tx, k.Account, b, m, "", true, nil, now)
			}
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_run_outcomes SET message_id = $2 WHERE run_id = ANY($1::uuid[])`, ids, m.ID); err != nil {
				return nil, err
			}
			if len(older) > 0 {
				e.wakeIn(0)
			}
			return nil, publish(ctx, tx, k.Account, b.ID)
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

// worksForAsked: turn t works for the owner's message m beside the main chat, and not only for messages that want no answer.
const worksForAsked = `t.asked_message_id = m.id AND NOT (t.bot_id = m.bot_id AND t.lane_id = m.thread_id)
	AND (t.kind <> 'message' OR EXISTS (SELECT 1 FROM bot_messages u WHERE u.turn_id = t.id AND u.role = 'user' AND NOT u.no_answer
		OR u.turn_id = t.id AND u.answer_to_message_id IS NOT NULL OR u.turn_id = t.id AND t.reports))`

// askedWithOwnerMain: the bot the owner sent m to had OwnerMain on as it worked on it.
const askedWithOwnerMain = `EXISTS (SELECT 1 FROM bot_turns s WHERE s.asked_message_id = m.id AND s.bot_id = m.bot_id AND s.main_seen_id IS NOT NULL)`

// runOpen: run r (an alias of workflow_runs) goes on as of $3, or its end may still wait to be told with others (tellRunOutcomes).
var runOpen = fmt.Sprintf(`(r.status NOT IN ('succeeded', 'failed', 'canceled') OR r.finished_at > $3::timestamptz - interval '%d seconds'
	AND NOT EXISTS (SELECT 1 FROM bot_run_outcomes o WHERE o.run_id = r.id))`, int((2 * runWakeMost).Seconds()))

// Paused work still holds a request open. Only the active work
// checked by the silent-end query should delay the recovery.
const silentFacts = `f.owner_stopped_at IS NULL AND f.ended_by_kind IS NULL AND f.waiting_on<>'question' AND NOT f.later_routine`

// tellSilentEnds sees to what the owner asked for whose work is over with nothing told: a turn that ended
// without a word, another bot that answered nothing. First, once, it wakes the bot they asked, which tells them
// or keeps quiet; only when that comes to nothing too are they told by a post. When that bot itself had the
// last turn and kept quiet on purpose, that is its decision: the main chat's next turn is told of it
// (backgroundWorkTx), and the owner of nothing. While any of the work is still open (a turn, a goal, a one-time
// routine, a run, an ask, a topic that waits for them or a question it joined), and where a post told them of it, there is nothing to do,
// nor for work canceled by an archive. An unanswered hand-on that finished before the
// archive still needs its ordinary recovery if the owner undid the archive in time.
func (e *Engine) tellSilentEnds(ctx context.Context, ids []int64) error {
	now := e.Store.now()
	candidates := `WITH restored AS MATERIALIZED (
			SELECT q.asked_message_id AS id, max(v.archived_at) AS archived_at
			FROM bot_requests q JOIN bot_archives v ON v.bot_id=q.bot_id AND v.restored_at >= $1
			WHERE q.state='open' AND q.asked_message_id=ANY($5::bigint[]) AND q.asked_at<=v.archived_at
			GROUP BY q.asked_message_id)
		SELECT m.id, m.account_id, m.bot_id::text, last.id::text,
			EXISTS (SELECT 1 FROM bot_messages u WHERE u.asked_message_id = m.id AND u.untold)
		FROM (SELECT asked_message_id AS id FROM bot_turns WHERE asked_message_id IS NOT NULL AND finished_at BETWEEN $1 AND $2
		      UNION SELECT id FROM restored) c
		JOIN bot_messages m ON m.id = c.id
		JOIN bots b ON b.id = m.bot_id AND b.owner_main AND b.deleted_at IS NULL
		CROSS JOIN LATERAL (SELECT t.id, t.bot_id, t.status, t.outcome, t.finished_at FROM bot_turns t WHERE ` + worksForAsked + ` ORDER BY t.finished_at DESC NULLS FIRST, t.created_at DESC, t.id LIMIT 1) last
		WHERE last.finished_at <= $2 AND (
		    last.finished_at >= $1 AND NOT EXISTS (
		        SELECT 1 FROM bot_archives v WHERE v.bot_id=b.id AND v.restored_at>=last.finished_at)
		    OR last.bot_id<>m.bot_id AND EXISTS (
		        SELECT 1 FROM restored v WHERE v.id=m.id AND last.finished_at<=v.archived_at))
		  AND NOT EXISTS (SELECT 1 FROM bot_requests d WHERE d.asked_message_id = m.id AND (d.ended_at IS NOT NULL OR d.settled_at IS NOT NULL OR d.alerted_at IS NOT NULL OR d.alert_suppressed_at IS NOT NULL
		    OR d.state='open' AND NOT (m.id=ANY(coalesce($5::bigint[],'{}')))))
		  AND NOT EXISTS (SELECT 1 FROM bot_followups f WHERE f.asked_message_id = m.id AND (f.closed_at IS NULL OR f.alerted_at IS NOT NULL))
		  AND NOT EXISTS (SELECT 1 FROM bot_messages z JOIN bot_run_outcomes o ON o.message_id = z.id
		    JOIN workflow_runs r ON r.id=o.run_id WHERE z.turn_id = last.id AND r.status IN ('failed','canceled'))
		  AND NOT (last.bot_id = m.bot_id AND last.status = 'succeeded' AND last.outcome = 'no_change')
		  AND NOT EXISTS (SELECT 1 FROM bot_routine_firings f WHERE f.turn_id = last.id AND f.status = 'expired') -- its bot was woken for that (too_late.go)
		  AND ` + askedWithOwnerMain + `
		  AND NOT EXISTS (SELECT 1 FROM bot_owner_posts p LEFT JOIN bot_turns s ON s.id = p.turn_id WHERE p.account_id = m.account_id AND p.topic_message_id IS NULL AND (p.asked_message_id = m.id OR s.asked_message_id = m.id))
		  AND NOT EXISTS (SELECT 1 FROM bot_turns s WHERE s.asked_message_id = m.id AND s.status IN ('queued', 'starting', 'running'))
		  AND NOT EXISTS (SELECT 1 FROM bot_turns s JOIN comms_messages c ON c.turn_id = s.id JOIN comms_topics o ON o.id = c.topic_id WHERE s.asked_message_id = m.id AND o.status = 'waiting_owner')
		  AND NOT EXISTS (SELECT 1 FROM bot_turns s JOIN bot_owner_post_joins j ON j.turn_id = s.id WHERE s.asked_message_id = m.id AND j.told_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM bot_goals g WHERE g.asked_message_id = m.id AND (g.status IN ('queued', 'active', 'auditing', 'needs_input')
		    OR ` + stillThatPause + `)) -- it only waits, and its giver hears that by itself (goal_waits.go)
		  AND NOT EXISTS (SELECT 1 FROM bot_routines r WHERE r.asked_message_id = m.id AND r.status IN ('active', 'pending_approval') AND r.next_at IS NOT NULL)
		  AND NOT EXISTS (SELECT 1 FROM agent_approval_tokens k JOIN bot_turns s ON s.id = k.requested_bot_turn_id WHERE s.asked_message_id = m.id AND k.status = 'pending' AND k.request_expires_at > $3)
		  AND NOT EXISTS (SELECT 1 FROM public.bot_request_turn_links(m.id,NULL) l JOIN bot_turns s ON s.id=l.turn_id
			JOIN audit u ON s.account_id=u.account_id AND (s.id=u.turn_id OR u.turn_id IS NULL
				AND s.agent_id<>'' AND s.agent_id=u.agent_id AND s.id=(SELECT a.id FROM bot_turns a
					WHERE a.account_id=u.account_id AND a.agent_id=u.agent_id AND a.agent_id<>'' AND a.created_at<=u.at
					ORDER BY a.created_at DESC,a.id LIMIT 1))
			JOIN workflow_runs r ON r.id=u.run_id WHERE l.work_from<=u.at AND u.action='grant.use' AND u.permission='launch' AND u.result='done' AND ` + runOpen + `)
		  AND NOT EXISTS (SELECT 1 FROM workflow_proposals p CROSS JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
				CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k
			JOIN public.bot_request_turn_links(m.id,NULL) l ON l.turn_id=k.turn_id LEFT JOIN workflow_runs r ON r.id=p.started_run_id
			WHERE p.account_id=m.account_id AND l.work_from<=p.created_at
			  AND (p.status = 'pending' OR ` + runOpen + `))`
	rows, err := e.Store.DB.Query(ctx, candidates+` LIMIT $4`, now.Add(-silentWithin), now.Add(-silentAfter), now, engineBatch, ids)
	if err != nil {
		return err
	}
	type over struct {
		Asked     int64
		Account   int64
		Bot, Turn string
		Woken     bool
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
			// Also handle messages predating the backfill. Recheck
			// recorded questions only, after locking their original bot.
			var state string
			err = tx.QueryRow(ctx, `SELECT state FROM bot_requests WHERE asked_message_id=$1`, x.Asked).Scan(&state)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
			if state != "" && state != "unknown" {
				// A later failed check can look like a silent end even when
				// the run already woke the bot. Leave its unanswered recovery
				// to tellEmptyRecoveries, including during quiet hours.
				var eligible bool
				err = tx.QueryRow(ctx, `SELECT EXISTS (`+candidates+`
		  AND m.id=$4 AND last.id=$6 AND EXISTS (
		    SELECT 1 FROM public.bot_request_facts_for(ARRAY[$4::bigint]) f WHERE `+silentFacts+`
		    AND NOT (`+alertFacts+` AND EXISTS (SELECT 1 `+emptyRecoveryFrom+`
		      AND q.asked_message_id=$4 AND t.finished_at <= $2))))`,
					now.Add(-silentWithin), now.Add(-silentAfter), now, x.Asked, []int64{x.Asked}, x.Turn).Scan(&eligible)
				if err != nil || !eligible {
					return nil, err
				}
			}
			var asked, who string
			var told bool
			if err := tx.QueryRow(ctx, `SELECT m.body, o.name, EXISTS (SELECT 1 FROM bot_owner_posts p WHERE p.asked_message_id = m.id)
				FROM bot_messages m, bot_turns t JOIN bots o ON o.id = t.bot_id WHERE m.id = $1 AND t.id = $2`, x.Asked, x.Turn).Scan(&asked, &who, &told); err != nil || told {
				return nil, err
			}
			t, err := scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM bot_turns WHERE id = $1`, x.Turn))
			if err != nil {
				return nil, err
			}
			words, err := untoldWordsTx(ctx, tx, who, t)
			if err != nil {
				return nil, err
			}
			if !x.Woken {
				woken, err := wakeAskedTx(ctx, tx, x.Account, x.Asked, words, now)
				if woken {
					e.wakeIn(0)
				}
				return nil, err
			}
			_, about, err := turnSaidTx(ctx, tx, t)
			if err != nil {
				return nil, err
			}
			if ok, err := lockRecoveryTx(ctx, tx, x.Asked); err != nil || !ok {
				return nil, err
			}
			text := "The work on this in the background is over, and nothing came of it that you were told. " + words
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
