package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// An answer that was read before all of it was here (README, Bots: Reconciling). A turn waits for its
// host's word that the transcript is whole (isWhole), but not for ever: an older host never says it, and a sync
// can fail for longer than lateGrace. What was posted cut off all the same is put right here.

const (
	cutWindow = 10 * time.Minute // how long after its post the rest of an answer still counts
	cutLook   = 15 * time.Minute // how long after a turn settled it is looked at: cutWindow, and lateGrace and more to be sure
	wholeMark = "whole-"         // client_message_id of a message that was put right, which is once
)

// cutOff ends the summary of a turn that posted nothing because its last words, as far as they had come, may
// have been the beginning of a word for keeping quiet, or of a provider's error. mendCut takes it away.
const cutOff = "The end of its answer had not come when the turn ended."

// errorBeginnings are how the provider errors that DetectProviderError knows begin.
var errorBeginnings = func() []string {
	list := []string{systemErrorPrefix, "API Error: ", "Failed to authenticate", "Invalid API key", "Not logged in", "OAuth token revoked",
		"Credit balance is too low", "Prompt is too long", "You've hit your limit", "You've hit your usage limit",
		"stream error: unexpected status ", "unexpected status ", "stream disconnected before completion:",
		"You exceeded your current quota", "Your access token could not be refreshed",
		"⚠ agent executor error:", "⚠ failed to construct executor:", "⚠ API error (attempt ", "⚠ Our servers are experiencing high traffic right now"}
	for _, code := range []string{"NOT_FOUND", "UNAVAILABLE", "INTERNAL", "RESOURCE_EXHAUSTED", "DEADLINE_EXCEEDED", "PERMISSION_DENIED",
		"UNAUTHENTICATED", "INVALID_ARGUMENT", "FAILED_PRECONDITION", "ABORTED", "CANCELLED"} {
		list = append(list, "⚠ "+code+" (code ")
	}
	return list
}()

// beginsUnposted reports whether text, which may be cut off, can be the beginning of what is never posted:
// a quiet word (any part of one), or an error (enough of it to tell it from "You" or "Your").
func beginsUnposted(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	for _, word := range []string{HeartbeatOK, NoReply} {
		if text != word && strings.HasPrefix(word, text) {
			return true
		}
	}
	for _, e := range errorBeginnings {
		if strings.HasPrefix(e, text) && (len(text) >= len("You'v") || strings.HasPrefix(text, "⚠")) {
			return true
		}
	}
	// "API Error: 50": DetectProviderError knows it only by what follows
	for _, e := range []string{"API Error: ", "unexpected status "} {
		if strings.HasPrefix(text, e) && len(text) <= len(e)+len("Service Unavailable") && !strings.Contains(text, "\n") {
			return true
		}
	}
	return false
}

// finalPost are the messages m that the engine itself posted as the final answer of turn t: in the same
// transaction, and so with the same time, as it ended or settled the turn. What the bot sent with `bot reply` is
// from before that, as a turn that has ended takes no reply; the one that was sent back (held_reply) is its own too.
const finalPost = `(SELECT m.id, m.body, m.created_at, false AS topic FROM bot_messages m
		WHERE m.turn_id = t.id AND m.role = 'bot' AND NOT m.ack AND m.author = 'turn:' || t.id AND m.created_at IN (t.finished_at, t.settled_at)
		  AND m.client_message_id IS NULL AND NOT (t.reply_held_at IS NOT NULL AND m.body = t.held_reply)
	UNION ALL SELECT m.id, m.body, m.created_at, true FROM comms_messages m
		WHERE m.turn_id = t.id AND m.sender_type = 'bot' AND m.topic_id = t.topic_id AND m.created_at IN (t.finished_at, t.settled_at)
		  AND NOT EXISTS (SELECT 1 FROM comms_messages l WHERE l.turn_id = t.id AND l.sender_type = 'bot' AND l.topic_id = m.topic_id AND l.id > m.id))`

// tookForQuiet are the turns t whose last words were read as a quiet answer: not those whose bot itself said it
// keeps quiet (`intelligence bot quiet`), which posts nothing whatever it says after.
const tookForQuiet = `(t.outcome = 'no_change' AND NOT EXISTS (SELECT 1 FROM transcript_entries e
	WHERE ` + ownEntry + ` AND e.kind = 'tool_call' AND e.item->'detail'->>'command' LIKE '%bot quiet%'))`

// mendCut puts right the answers of the turns that ended in the last minutes and turn out to have been cut
// off: one whose posted text is a true beginning of what its transcript has by now, and one that was held back
// (cutOff) or taken for quiet. Each once: what is left to do is read again with the turn locked, and the same
// transaction that does it changes what says so.
func (e *Engine) mendCut(ctx context.Context) error {
	// ownEntry reads all turns for each: here a later turn's entries may be among them, as mendTurnTx leaves those out
	const after = `e.host = t.host AND e.agent_id = t.agent_id AND e.seq_start > t.transcript_seq`
	rows, err := e.Store.DB.Query(ctx, `SELECT t.id::text, t.account_id FROM bot_turns t
		WHERE t.status = 'succeeded' AND t.runtime = 'paseo' AND t.agent_id <> '' AND t.kind <> 'reflect' AND t.settled_at > $1
		  AND (EXISTS (SELECT 1 FROM `+finalPost+` m JOIN transcript_entries e ON `+after+` AND e.kind = 'assistant_message'
				WHERE length(e.text) > length(m.body) AND position(m.body IN e.text) > 0
				  AND e.received_at BETWEEN m.created_at - interval '1 minute' AND m.created_at + $2::interval)
			OR right(t.summary, length($3::text)) = $3::text
			OR t.outcome = 'no_change' AND EXISTS (SELECT 1 FROM transcript_entries e WHERE `+after+` AND e.kind = 'assistant_message'
				AND e.received_at > t.finished_at AND e.text ~ '(NO_REPLY|HEARTBEAT_OK)\s*\S'))
		ORDER BY t.settled_at LIMIT $4`, e.Store.now().Add(-cutLook), cutWindow, cutOff, engineBatch)
	if err != nil {
		return err
	}
	type ref struct {
		ID      string
		Account int64
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ref])
	if err != nil {
		return err
	}
	var errs []error
	for _, x := range list {
		var kick bool
		err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) (ps []pending, err error) {
			kick, ps, err = e.mendTurnTx(ctx, tx, x.Account, x.ID, now)
			return ps, err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("the cut answer of bot turn %s: %w", x.ID, err))
		} else if kick {
			e.Kick()
		}
	}
	return errors.Join(errs...)
}

// saidEntry is a text t's agent wrote, as its transcript has it now.
type saidEntry struct {
	Text         string
	At, Received *time.Time
}

func (e *Engine) mendTurnTx(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) (kick bool, ps []pending, err error) {
	t, err := lockTurn(ctx, tx, account, id)
	if err != nil || t.Status != TurnSucceeded {
		return false, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT e.text, e.at, e.received_at FROM bot_turns t JOIN transcript_entries e ON `+ownEntry+`
		WHERE t.id = $1 AND e.kind = 'assistant_message' AND e.text <> '' ORDER BY e.seq_start`, t.ID)
	if err != nil {
		return false, nil, err
	}
	texts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[saidEntry])
	if err != nil || len(texts) == 0 {
		return false, nil, err
	}
	var post struct {
		ID    int64
		Body  string
		At    time.Time
		Topic bool
	}
	err = tx.QueryRow(ctx, `SELECT m.id, m.body, m.created_at, m.topic FROM bot_turns t CROSS JOIN LATERAL `+finalPost+` m
		WHERE t.id = $1 ORDER BY m.id DESC LIMIT 1`, t.ID).Scan(&post.ID, &post.Body, &post.At, &post.Topic)
	if errors.Is(err, pgx.ErrNoRows) {
		return e.postHeldBackTx(ctx, tx, account, t, texts[len(texts)-1], now)
	}
	if err != nil {
		return false, nil, err
	}
	var grown []saidEntry
	for _, x := range texts {
		if s := strings.TrimSpace(x.Text); len(s) > len(post.Body) && strings.HasPrefix(s, post.Body) && x.Received != nil && !x.Received.After(post.At.Add(cutWindow)) {
			grown = append(grown, x)
		}
	}
	if len(grown) != 1 { // of two that begin alike, nothing says which was posted
		return false, nil, nil
	}
	if ok, err := e.allHereTx(ctx, tx, t, grown[0], now); err != nil || !ok {
		return false, nil, err
	}
	if isQuiet(grown[0].Text) {
		return false, nil, nil
	}
	if _, bad := DetectProviderError(t.Provider, grown[0].Text); bad {
		return false, nil, nil
	}
	said, err := turnTranscriptTx(ctx, tx, t)
	if err != nil || !post.Topic && slices.Contains(said.ReplyIDs, post.ID) {
		return false, nil, err // the bot sent it itself
	}
	b, err := loadBotAny(ctx, tx, account, t.BotID)
	if err != nil {
		return false, nil, err
	}
	if ok, err := stillCutTx(ctx, tx, post.Topic, post.ID, post.Body); err != nil || !ok {
		return false, nil, err
	}
	whole := clipReply(grown[0].Text)
	if post.Topic {
		kick, err = mendTopicPostTx(ctx, tx, account, t, post.ID, post.Body, whole, now)
	} else {
		if err = mendMessageTx(ctx, tx, post.ID, whole); err == nil {
			_, err = captureTurnMCPAppsTx(ctx, tx, account, t, post.ID, now)
		}
	}
	if err != nil {
		return false, nil, err
	}
	sent, err := mendPassedOnTx(ctx, tx, b, t, post.Body, whole, now)
	if err != nil {
		return false, nil, err
	}
	return kick || sent, nil, publish(ctx, tx, account, b.ID)
}

// allHereTx reports whether text x of t is known to be all there: t's host read its agent's timeline to the end
// after x began, or x has not grown for lateGrace. If not, it is looked at again when it may be.
func (e *Engine) allHereTx(ctx context.Context, tx pgx.Tx, t Turn, x saidEntry, now time.Time) (bool, error) {
	st, err := doneAgentStateTx(ctx, tx, t.ID)
	if err != nil {
		return false, err
	}
	if st.wholeAt != nil && x.At != nil && !st.wholeAt.Before(*x.At) || x.Received == nil {
		return true, nil
	}
	left := x.Received.Add(lateGrace).Sub(now)
	if left > 0 {
		e.wakeIn(min(left, idlePoll))
	}
	return left <= 0, nil
}

// stillCutTx locks message id, of a chat or a topic, until tx ends and reports whether it still reads cut and was not
// put right. The turn's own lock (lockTurn) already has engines go one after the other, and what one did (the new text, the
// message that replaces it) is in one transaction with it; this holds also against a writer that has not the turn.
func stillCutTx(ctx context.Context, tx pgx.Tx, topic bool, id int64, cut string) (ok bool, err error) {
	sql := `SELECT body = $2 AND client_message_id IS NULL FROM bot_messages WHERE id = $1 FOR NO KEY UPDATE`
	if topic {
		sql = `SELECT body = $2 FROM comms_messages WHERE id = $1 FOR NO KEY UPDATE`
	}
	err = tx.QueryRow(ctx, sql, id, cut).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return ok, err
}

// mendMessageTx puts text in place of the cut one of chat message id, and marks it as put right.
func mendMessageTx(ctx context.Context, tx pgx.Tx, id int64, text string) error {
	_, err := tx.Exec(ctx, `UPDATE bot_messages SET body = $2, client_message_id = $3 WHERE id = $1`, id, text, fmt.Sprint(wholeMark, id))
	return err
}

// mendTopicPostTx puts whole in place of cut in turn t's message id of its topic. The bots it names, and the
// owner when only the rest names them, get it as a new message, which wakes them as any does: once, as a turn with a
// message after its answer is not put right again (finalPost). A name in code is no mention, here as in any message
// (parseMentions): it makes no new message and wakes no one.
func mendTopicPostTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, id int64, cut, whole string, now time.Time) (bool, error) {
	if _, err := tx.Exec(ctx, `UPDATE comms_messages SET body = $2 WHERE id = $1`, id, clipTopicText(whole)); err != nil {
		return false, err
	}
	if _, err := captureTurnMCPAppsTx(ctx, tx, account, t, 0, now); err != nil {
		return false, err
	}
	names, silent := parseMentions(clipTopicText(whole))
	before, _ := parseMentions(cut)
	known, err := commsBots(ctx, tx, account, append(slices.Clone(names), silent...))
	if err != nil {
		return false, err
	}
	var username string
	if err := tx.QueryRow(ctx, `SELECT lower(username) FROM accounts WHERE id = $1`, account).Scan(&username); err != nil {
		return false, err
	}
	if slices.ContainsFunc(names, func(n string) bool {
		if b, ok := known[n]; ok {
			return b.id != t.BotID
		}
		return (n == SenderOwner || n == username) && !slices.Contains(before, n)
	}) {
		_, err := replyInTopicTx(ctx, tx, account, t, fmt.Sprintf("This replaces my message m%d, which was cut off when it was posted. The whole of it:\n\n%s", id, whole), now)
		return true, err
	}
	var told []string
	for _, n := range silent {
		if b, ok := known[n]; ok && b.id != t.BotID {
			told = append(told, b.id)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE comms_messages SET silent_mentions = coalesce($2::uuid[], '{}') WHERE id = $1`, id, told); err != nil {
		return false, err
	}
	return false, publishComms(ctx, tx, account)
}

// mendPassedOnTx sees to where turn t's cut answer went on to when it settled: a post to the owner made from it
// (reportTx) now reads whole, in place and with no second notice, and each bot that got it (returnAnswersTx,
// reportTx) gets the whole of it as a new message. It is told from other posts and messages of the turn by its words.
func mendPassedOnTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, cut, whole string, now time.Time) (sent bool, err error) {
	cut, whole = clipText(cut, maxReportRunes), clipText(whole, maxReportRunes)
	if cut == whole {
		return false, nil // it went on shortened, and that much of it was there
	}
	title, body, text := answerPost(cut)
	var post string
	var message int64
	err = tx.QueryRow(ctx, `SELECT p.id::text, m.id FROM bot_owner_posts p JOIN bot_messages m ON m.id = p.message_id
		WHERE p.turn_id = $1 AND p.reason = 'asked' AND p.title = $2 AND p.body = $3 AND m.body = $4 ORDER BY p.created_at LIMIT 1`, t.ID, title, body, text).Scan(&post, &message)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if err == nil {
		title, body, text = answerPost(whole)
		if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET title = $2, body = $3 WHERE id = $1`, post, title, body); err != nil {
			return false, err
		}
		if err := mendMessageTx(ctx, tx, message, text); err != nil {
			return false, err
		}
	}
	rows, err := tx.Query(ctx, `SELECT m.bot_id::text, m.thread_id::text, coalesce(m.asked_message_id, 0), coalesce(r.reports, false)
		FROM bot_messages m LEFT JOIN bot_turns r ON r.id = m.turn_id
		WHERE m.from_turn_id = $1 AND m.role = 'user' AND m.no_answer AND m.author = $2 AND m.body = $3 ORDER BY m.id`, t.ID, "bot:"+b.Slug+":turn:"+t.ID, cut)
	if err != nil {
		return false, err
	}
	type got struct {
		Bot, Thread string
		Asked       int64
		Reports     bool
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[got])
	if err != nil {
		return false, err
	}
	for _, x := range list {
		ok, err := toBotTx(ctx, tx, b, t.ID, x.Bot, x.Thread, "This replaces my last message to you, which was cut off when it was sent. The whole of it:\n\n"+whole,
			Message{askedID: x.Asked, reports: x.Reports}, now)
		if err != nil {
			return false, err
		}
		sent = sent || ok
	}
	return sent, nil
}

// postHeldBackTx ends what succeeded turn t left open when its last words, last, were held back (cutOff) or taken
// for a quiet word that they only began with: they are posted, or kept quiet, or fail the turn, as they
// would have been then, and those who wait for them are told.
func (e *Engine) postHeldBackTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, last saidEntry, now time.Time) (kick bool, ps []pending, err error) {
	summary, held := strings.CutSuffix(t.Summary, cutOff)
	var quiet bool
	if err := tx.QueryRow(ctx, `SELECT `+tookForQuiet+` FROM bot_turns t WHERE t.id = $1`, t.ID).Scan(&quiet); err != nil {
		return false, nil, err
	}
	if !held && !quiet || t.FinishedAt == nil || last.Received == nil || last.Received.After(t.FinishedAt.Add(doneWaitMax+cutWindow)) {
		return false, nil, nil
	}
	if ok, err := e.allHereTx(ctx, tx, t, last, now); err != nil || !ok {
		return false, nil, err
	}
	st, err := doneAgentStateTx(ctx, tx, t.ID)
	if err != nil {
		return false, nil, err
	}
	sure := st.wholeAt != nil && last.At != nil && !st.wholeAt.Before(*last.At)
	if !held && (isQuiet(last.Text) || !beganQuiet(last.Text) || !last.Received.After(*t.FinishedAt)) {
		return false, nil, nil
	}
	if !sure && beginsUnposted(last.Text) {
		// With no word from the host, "NO" may still be all of an answer, but "NO_" is none.
		if !strings.HasPrefix(NoReply, strings.TrimSpace(last.Text)) && !strings.HasPrefix(HeartbeatOK, strings.TrimSpace(last.Text)) || strings.Contains(last.Text, "_") {
			return false, nil, nil
		}
		if left := t.FinishedAt.Add(lateGrace).Sub(now); left > 0 {
			e.wakeIn(min(left, idlePoll))
			return false, nil, nil
		}
	}
	t.Summary = strings.TrimSpace(summary)
	if t.Outcome == "no_change" {
		t.Outcome = "done"
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET summary = $2, outcome = $3 WHERE id = $1`, t.ID, t.Summary, t.Outcome); err != nil {
		return false, nil, err
	}
	outcome, why, err := takeFinalAnswer(ctx, tx, account, t, true, now)
	if err != nil {
		return false, nil, err
	}
	if why != "" {
		retried, p, err := providerErrorFailedTx(ctx, tx, account, t, why, now)
		return retried, addPending(nil, p), err
	}
	if outcome == "" {
		return false, nil, publish(ctx, tx, account, t.BotID)
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET outcome = $2 WHERE id = $1`, t.ID, outcome); err != nil {
		return false, nil, err
	}
	t.Outcome, t.Replied = outcome, outcome == "replied"
	b, err := loadBotAny(ctx, tx, account, t.BotID)
	if err != nil {
		return false, nil, err
	}
	returned, err := returnAnswersTx(ctx, tx, b, t, now)
	if err != nil {
		return false, nil, err
	}
	p, passed, err := reportTx(ctx, tx, b, t, now)
	if err != nil {
		return false, nil, err
	}
	if p == nil {
		if p, err = replyNoticeTx(ctx, tx, b, t, now); err != nil {
			return false, nil, err
		}
	}
	return returned || passed, addPending(nil, p), publish(ctx, tx, account, t.BotID)
}

// beganQuiet reports whether some beginning of text, up to a quiet word in it, is a quiet answer.
func beganQuiet(text string) bool {
	for _, word := range []string{HeartbeatOK, NoReply} {
		for from := 0; ; {
			i := strings.Index(text[from:], word)
			if i < 0 {
				break
			}
			from += i + len(word)
			if isQuiet(text[:from]) {
				return true
			}
		}
	}
	return false
}
