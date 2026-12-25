package bot

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// One request, one job (README, Bots: Channels). A bot that asks another for one thing twice in one turn,
// in a message to it and in a topic that wakes it, would set two of its turns to work on the same thing,
// side by side. So the second joins the turn that the first woke, with a link, and that turn does it once.
//
// What joins is a user message bound to the turn (bot_messages.turn_id): the message itself in a topic's
// turn, or, in a message's turn, one of Intelligence's that brings the post (sameRequestLead). The turn's
// prompt has it when it starts. One at work already is told (tellJoined), and what it never heard gets a
// turn of its own after all (unheardJoinedTx): nothing said is lost.

// sameRequestWindow is how far apart in one turn a message and a post may be and still be one request.
const sameRequestWindow = 2 * time.Minute

// sameRequestLead begins the message that brings a post in a topic to the turn that has the same request.
const sameRequestLead = "The bot that asked you this in a message also posted it in Channels, in the same turn. It is one job: do it once."

// Two texts are one request when the shorter has this many telling words and nearly all of them are in the other.
const (
	sameRequestWords = 4
	sameRequestShare = 0.8
)

// sameRequest reports whether message, which one turn sent a bot, asks for what that turn's post in t asks
// for: it names the topic, or says the same in so many words. Of two that differ in a number or an id, each
// asks for something else.
func sameRequest(message, post string, t lockedTopic) bool {
	low, title := strings.ToLower(oneLineText(message)), strings.ToLower(oneLineText(t.title))
	if strings.Contains(low, t.id) || strings.Contains(title, " ") && strings.Contains(low, title) {
		return true
	}
	few, many := tellingWords(message), tellingWords(post)
	if len(few) > len(many) {
		few, many = many, few
	}
	shared := 0
	for w := range few {
		switch {
		case many[w]:
			shared++
		case strings.ContainsFunc(w, unicode.IsDigit):
			return false
		}
	}
	return len(few) >= sameRequestWords && float64(shared) >= sameRequestShare*float64(len(few))
}

// tellingWords are the words of text that say what it is about: those of four letters or more, and any with a
// digit, but not whom it mentions.
func tellingWords(text string) map[string]bool {
	out := map[string]bool{}
	for w := range strings.FieldsFuncSeq(strings.ToLower(mentionRe.ReplaceAllString(text, " ")), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len([]rune(w)) >= 4 || strings.ContainsFunc(w, unicode.IsDigit) {
			out[w] = true
		}
	}
	return out
}

// takesMore is the condition that turn w can still be given something: it waits to start, is starting, or is
// at work with its answer to come, as steerTx has it. An agent its host has not reported yet has just begun.
const takesMore = `(w.status = 'queued' OR w.runtime = 'paseo' AND (w.status = 'starting' OR w.status = 'running' AND NOT w.replied AND w.reply_held_at IS NULL
	AND w.outcome = '' AND NOT w.reports AND coalesce((SELECT a.status = 'running' FROM agents a WHERE a.host = w.host AND a.id = w.agent_id), true)))`

// broughtAlong is the condition that message m joined turn t beside the thread it is in.
const broughtAlong = `(m.role = 'user' AND (t.kind = 'comms' OR m.origin_class = 'system' AND starts_with(m.body, '` + sameRequestLead + `')))`

// unheard is the condition that turn t was not told of message m, which joined it: it was at work by then, or
// never started, its topic being settled first.
const unheard = `(` + broughtAlong + ` AND (m.steered_at IS NULL AND m.steer_command_id IS NULL OR t.status = 'canceled' AND t.canceled_by LIKE 'topic:%'))`

func topicURL(t lockedTopic) string { return "/bots/channels/" + t.channel + "/" + t.id }

// joinTopicWakeTx binds message m, which another bot's turn sent to b, to the turn that turn's post with the
// same request woke of b, and returns that turn with what the sender is told; "" when there is none. One sent
// as urgent wakes b as ever. b is locked, so a post under way at the same moment has landed or not begun.
func joinTopicWakeTx(ctx context.Context, tx pgx.Tx, b Bot, m Message, now time.Time) (turn, note string, err error) {
	if m.fromTurn == "" || m.answerTo != 0 || m.urgent || m.reports || m.untold || m.aside || m.ThreadID != b.workThread() {
		return "", "", nil
	}
	rows, err := tx.Query(ctx, `SELECT w.id::text, c.body, o.id::text, o.title, h.slug FROM comms_messages c
			JOIN comms_topics o ON o.id = c.topic_id JOIN comms_channels h ON h.id = o.channel_id
			JOIN bot_turns w ON w.bot_id = $2 AND w.topic_id = c.topic_id AND w.kind = 'comms'
		WHERE c.turn_id = $1::uuid AND c.sender_type = 'bot' AND c.mentions @> ARRAY[$2::uuid] AND c.created_at > $3 AND o.status <> 'resolved'
		  AND w.created_at <= c.created_at AND `+takesMore+` AND (w.status = 'queued' OR w.started_at >= c.created_at)
		ORDER BY c.id DESC, w.created_at DESC FOR UPDATE OF w`, m.fromTurn, b.ID, now.Add(-sameRequestWindow))
	if err != nil {
		return "", "", err
	}
	var id, body string
	var t lockedTopic
	_, err = pgx.ForEachRow(rows, []any{&id, &body, &t.id, &t.title, &t.channel}, func() error {
		if turn == "" && sameRequest(m.Body, body, t) {
			turn, note = id, fmt.Sprintf("This is one job with your post in the topic %q (%s): it joined the turn that the post woke, and wakes no other.", t.title, topicURL(t))
		}
		return nil
	})
	return turn, note, err
}

// joinMessageWakeTx has the turn that a message of from's turn to b woke take from's post in t too, when both
// ask for the same: b is told of the post there, with a link, and not woken in the topic. w is then that wake;
// false when there is no such turn. It locks b against a message to it under way, after the topic and before any of
// b's turns, but not its key: b's own post holds that (sender_bot_id), and may be waking from's bot just now.
func joinMessageWakeTx(ctx context.Context, tx pgx.Tx, account int64, from commsSender, t lockedTopic, target wakeTarget, w *Wake, now time.Time) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM bots WHERE id = $1 FOR NO KEY UPDATE`, target.id); err != nil {
		return false, err
	}
	b, err := loadBot(ctx, tx, account, target.id, false)
	if err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, `SELECT w.id::text, d.id, d.thread_id::text, d.body FROM bot_messages d JOIN bot_turns w ON w.id = d.turn_id
		WHERE d.from_turn_id = $1::uuid AND d.bot_id = $2 AND d.role = 'user' AND d.answer_to_message_id IS NULL AND d.created_at > $3
		  AND w.kind = 'message' AND `+takesMore+` ORDER BY d.id DESC FOR UPDATE OF w`, from.turn.ID, b.ID, now.Add(-sameRequestWindow))
	if err != nil {
		return false, err
	}
	var id, thread, body, turn string
	var msg int64
	var m Message
	if _, err := pgx.ForEachRow(rows, []any{&id, &msg, &thread, &body}, func() error {
		if turn == "" && sameRequest(body, from.text, t) {
			turn, m = id, Message{ID: msg, ThreadID: thread}
		}
		return nil
	}); err != nil || turn == "" {
		return false, err
	}
	link := messageURL(b, m.ThreadID, m.ID)
	m = Message{BotID: b.ID, ThreadID: m.ThreadID, Role: "user", Origin: OriginSystem, Author: decisionAuthor, CreatedAt: now, noAnswer: true, askedID: from.turn.AskedMessageID,
		Body: fmt.Sprintf("%s\n\nThe topic is %q: %s (`intelligence bot comms read %s`). You were not woken there. What the others there need to know, post in it. Its post:\n\n%s",
			sameRequestLead, oneLineText(neutralizeAttachments(t.title)), topicURL(t), t.id, quotedLines(from.text, topicMessageCap))}
	if err := insertUserMessageTx(ctx, tx, account, &m); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_messages SET turn_id = $2 WHERE id = $1`, m.ID, turn); err != nil {
		return false, err
	}
	w.Status, w.TurnID = WakeJoined, turn
	w.Reason = "one job with your message to it, which woke this turn: " + link
	return true, publish(ctx, tx, account, b.ID)
}

// joinedNote is what a topic is told of the bots that have its request from a message already.
func joinedNote(wakes []Wake) string {
	var list []string
	for _, w := range wakes {
		if w.Status == WakeJoined && w.Reason != "" {
			_, link, _ := strings.Cut(w.Reason, ": ")
			list = append(list, "@"+w.Bot+" had the same request as a message, in the same turn ("+link+")")
		}
	}
	if len(list) == 0 {
		return ""
	}
	return strings.Join(list, "; ") + ". It is one job, done once, there."
}

// directMessage is a message to the bot that its topic's turn does along (joinTopicWakeTx).
type directMessage struct {
	Message
	from, link string
}

func directMessagesTx(ctx context.Context, tx pgx.Tx, b Bot, turn string) ([]directMessage, error) {
	rows, err := tx.Query(ctx, `SELECT m.id, m.thread_id::text, m.body, m.created_at, coalesce(s.slug, '?') FROM bot_messages m
		LEFT JOIN bot_turns f ON f.id = m.from_turn_id LEFT JOIN bots s ON s.id = f.bot_id WHERE m.turn_id = $1 AND m.role = 'user' ORDER BY m.id`, turn)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (directMessage, error) {
		var d directMessage
		err := r.Scan(&d.ID, &d.ThreadID, &d.Body, &d.CreatedAt, &d.from)
		d.link = messageURL(b, d.ThreadID, d.ID)
		return d, err
	})
}

func writeDirectMessages(b *strings.Builder, list []directMessage) {
	for _, d := range list {
		fmt.Fprintf(b, "\nThe same request came to you as a message too (%s). It is one job: do it once, here.\n\n[bot_messages.id %d, bot @%s, %s]\n%s\n",
			d.link, d.ID, d.from, d.CreatedAt.UTC().Format(time.RFC3339), quotedLines(d.Body, topicMessageCap))
	}
}

// heardAtStartTx: what joined turn t before it started is in its prompt.
func heardAtStartTx(ctx context.Context, tx pgx.Tx, turn string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_messages m SET steered_at = $2 FROM bot_turns t WHERE t.id = $1 AND m.turn_id = t.id AND `+unheard, turn, now)
	return err
}

// tellJoined tells the turns at work what joined them since they started, and gives what a topic's turn that
// was dropped had been brought a turn of its own.
func (e *Engine) tellJoined(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT t.id::text, t.account_id FROM bot_turns t
		WHERE (t.status = 'running' AND t.agent_id <> '' OR t.kind = 'comms' AND t.status = 'canceled' AND t.canceled_by LIKE 'topic:%' AND t.finished_at > $1::timestamptz - interval '1 day')
		  AND EXISTS (SELECT 1 FROM bot_messages m WHERE m.account_id = t.account_id AND m.created_at >= t.created_at AND m.turn_id = t.id AND `+unheard+`) LIMIT $2`, e.Store.now(), engineBatch)
	if err != nil {
		return err
	}
	type ref struct {
		ID      string
		Account int64
	}
	turns, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ref])
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range turns {
		var kick bool
		err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			kick = false
			t, err := lockTurn(ctx, tx, r.Account, r.ID)
			if err != nil {
				return nil, err
			}
			if t.Status == TurnRunning {
				return nil, tellJoinedTx(ctx, tx, t, now)
			}
			kick, err = unheardJoinedTx(ctx, tx, t, now)
			return nil, err
		})
		if err == nil && kick {
			e.Kick()
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// tellJoinedTx steers what joined running turn t into its agent, while that is at work. Undelivered, it is
// queued for a turn as any follow-up is (Engine.steered).
func tellJoinedTx(ctx context.Context, tx pgx.Tx, t Turn, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT m.id, m.origin_class, m.author, m.body, m.created_at FROM bot_messages m JOIN bot_turns t ON t.id = m.turn_id
			JOIN agents a ON a.host = t.host AND a.id = t.agent_id
		WHERE t.id = $1 AND t.runtime = 'paseo' AND NOT t.replied AND t.reply_held_at IS NULL AND t.outcome = '' AND a.status = 'running' AND `+unheard+` ORDER BY m.id`, t.ID)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Message, error) {
		var m Message
		return m, r.Scan(&m.ID, &m.Origin, &m.Author, &m.Body, &m.CreatedAt)
	})
	if err != nil {
		return err
	}
	for _, m := range list {
		text := fmt.Sprintf("--- Follow-up in turn %s ---\n\n[%s, %s]\n%s\n\nThis is the same request as the one you are working on, sent to you a second way. "+
			"Do it once, take in what is new here, and give one final answer.\n", t.ID, saidBy(m), m.CreatedAt.UTC().Format(time.RFC3339), m.Body)
		var d Dispatch
		if err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // a savepoint: a refused command leaves it unheard
			var err error
			d, err = enqueue(ctx, sp, t.Host, hostclient.SendMessageKind, hostclient.AgentArgs{AgentID: t.AgentID, Text: text, Behavior: hostclient.Steer}, steerTTL, now)
			return err
		}); err != nil {
			log.Printf("bot %s: turn %s not told of message %d: %v", t.BotID, t.ID, m.ID, err)
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_messages SET steer_command_id = $2 WHERE id = $1`, m.ID, d.CommandID); err != nil {
			return err
		}
	}
	return nil
}

// unheardJoinedTx queues what joined turn t, which has ended, and was never told to it, for a turn of its own. One
// that could not start is tried again as it is, with all it has.
func unheardJoinedTx(ctx context.Context, tx pgx.Tx, t Turn, now time.Time) (bool, error) {
	if t.StartFailed {
		return false, nil
	}
	rows, err := tx.Query(ctx, `SELECT m.id, m.thread_id::text, m.author FROM bot_messages m JOIN bot_turns t ON t.id = m.turn_id WHERE t.id = $1 AND `+unheard+` ORDER BY m.id`, t.ID)
	if err != nil {
		return false, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Message, error) {
		var m Message
		return m, r.Scan(&m.ID, &m.ThreadID, &m.Author)
	})
	if err != nil || len(list) == 0 {
		return false, err
	}
	for _, m := range list {
		turn, err := queueMessageTurn(ctx, tx, t.Account, t.BotID, m.ThreadID, m.ID, m.Author, nil, false, false, now)
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_messages SET turn_id = $2 WHERE id = $1`, m.ID, turn); err != nil {
			return false, err
		}
	}
	return true, publish(ctx, tx, t.Account, t.BotID)
}
