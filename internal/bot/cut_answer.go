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

// An answer that was read before all of it was here (README, Bots: Reconciling). A turn waits for its
// host's word that the transcript is whole (isWhole), but not for ever: an older host never says it, and a sync
// can fail for longer than lateGrace. What was posted cut off all the same is put right here.

const (
	cutWindow = 10 * time.Minute // how long after its post the rest of an answer still counts
	cutLook   = 15 * time.Minute // how long after a turn settled it is looked at: cutWindow, and lateGrace and more to be sure
	wholeMark = "whole-"         // client_message_id of a message that was put right, which is once
)

// cutOff ends the summary of a turn whose last words, as far as they had come, were not posted: they may have been the
// beginning of a word for keeping quiet or of a provider's error, or, after a reply, were in it already. mendCut takes it away.
const cutOff = "The end of its answer had not come when the turn ended."

// errorBeginnings are how the provider errors that DetectProviderError knows begin; the long ones are those it knows only
// by words further on than beginsError allows for.
var errorBeginnings = func() []string {
	list := []string{systemErrorPrefix, "API Error: ", "API Error: 429 Too Many Requests", "API Error: 500 Internal Server Error", "API Error: 503 Service Unavailable",
		"API Error: Your computer went to sleep mid-response", "API Error: Unable to connect to API",
		"Failed to authenticate", "Invalid API key", "Not logged in", "Not logged in · Please run /login", "OAuth token revoked", "OAuth token has expired",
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

// beginsUnposted reports whether text, which may be cut off, can be the beginning of what is never posted: a
// quiet word or a provider's error, any part of one. Its last line can also be the beginning of the warning that ends
// an answer which failed on the way.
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
	if beginsError(text) {
		return true
	}
	last := strings.TrimSpace(text[strings.LastIndex(text, "\n")+1:])
	return last != text && strings.HasPrefix(last, "⚠") && beginsError(last)
}

func beginsError(text string) bool {
	return slices.ContainsFunc(errorBeginnings, func(e string) bool {
		// "API Error: 50", "Not logged in ·": DetectProviderError knows it only by what follows
		return strings.HasPrefix(e, text) || strings.HasPrefix(text, e) && len(text) <= len(e)+len("Service Unavailable") && !strings.Contains(text, "\n")
	})
}

// aloneAfter is how long after its turn finished a text that beginsUnposted is taken for all of an answer, when its host
// never says so and no more comes; ok is false when it never is. A word that is an answer in itself ("NO", "Your") has the
// wait of any other; "API", or several words of an error ("Not logged in"), may be one, and has as long as the rest can take.
func aloneAfter(text string) (wait time.Duration, ok bool) {
	text = strings.TrimSpace(text)
	switch {
	case text == "N" || text == "NO":
		return lateGrace, true
	case strings.HasPrefix(HeartbeatOK, text), strings.HasPrefix(NoReply, text), strings.HasPrefix(text, "API "), strings.ContainsAny(text, "⚠["),
		strings.HasPrefix(text, "unexpected s"), strings.HasPrefix(text, "stream "):
		return 0, false
	case strings.Contains(text, " ") || strings.HasPrefix("API", text):
		return cutWindow, true
	}
	return lateGrace, true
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
	AgentTurn    string // which of its own turns it wrote it in (transcript_entries.turn_id)
}

// answeredWith are texts without those of each turn that the agent began by itself and that had ended on a quiet word by
// at, when the answer was posted: it was not read from them (countedAnswerTx).
func answeredWith(texts []saidEntry, at time.Time) []saidEntry {
	quiet := map[string]bool{}
	for _, x := range texts {
		if hostclient.SelfStarted(x.AgentTurn) {
			quiet[x.AgentTurn] = isQuiet(x.Text) && x.Received != nil && !x.Received.After(at)
		}
	}
	return slices.DeleteFunc(slices.Clone(texts), func(x saidEntry) bool { return quiet[x.AgentTurn] })
}

func (e *Engine) mendTurnTx(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) (kick bool, ps []pending, err error) {
	t, err := lockTurn(ctx, tx, account, id)
	if err != nil || t.Status != TurnSucceeded {
		return false, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT e.text, e.at, e.received_at, e.turn_id FROM bot_turns t JOIN transcript_entries e ON `+ownEntry+`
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
	if !isQuiet(post.Body) {
		texts = answeredWith(texts, post.At)
	}
	from, ok := postedFrom(texts, post.Body, post.At)
	if !ok {
		return false, nil, nil
	}
	if ok, err := e.allHereTx(ctx, tx, t, from, now); err != nil || !ok {
		return false, nil, err
	}
	if isQuiet(from.Text) {
		return false, nil, nil
	}
	if _, bad := DetectProviderError(t.Provider, from.Text); bad {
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
	whole := clipReply(from.Text)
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
	sent, err := mendPassedOnTx(ctx, tx, b, t, post.Body, whole, "This replaces my last message to you, which was cut off when it was sent. The whole of it:", now)
	if err != nil {
		return false, nil, err
	}
	return kick || sent, nil, publish(ctx, tx, account, b.ID)
}

// postedFrom is the text, of a turn's in their order, that body was read from when it was posted at at, if it has grown
// since; ok is false when that one was whole, or nothing tells which it is. An answer is read from the last text
// there is. Of those that have not changed since, only the last can be it, and then it is whole; else it is the
// first of those that have. What else of the turn begins as body does counts for nothing.
func postedFrom(texts []saidEntry, body string, at time.Time) (from saidEntry, ok bool) {
	begins := func(x saidEntry) bool { return strings.HasPrefix(strings.TrimSpace(x.Text), body) }
	same := -1 // the last that has not changed since
	for i, x := range texts {
		if x.Received == nil || !x.Received.After(at) {
			same = i
		}
	}
	if slices.ContainsFunc(texts[max(same, 0):], func(x saidEntry) bool { return clipReply(x.Text) == body }) {
		return from, false
	}
	rest := texts[same+1:]
	if same < 0 { // the turn's only text then, or its host has sent all of the transcript again, at one time
		rest = slices.DeleteFunc(slices.Clone(rest), func(x saidEntry) bool { return !begins(x) })
		if len(rest) > 1 && rest[1].Received.Equal(*rest[0].Received) {
			return from, false
		}
	}
	switch {
	case len(rest) > 0 && begins(rest[0]):
		from = rest[0]
	case same >= 0 && begins(texts[same]) && texts[same].Received != nil && at.Sub(*texts[same].Received) <= time.Minute:
		from = texts[same] // the rest came while the answer was being posted
	default:
		return from, false
	}
	return from, !from.Received.After(at.Add(cutWindow))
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
	_, err := tx.Exec(ctx, `UPDATE bot_messages SET body = $2, client_message_id = $3 WHERE id = $1`, id, hidePairing(text), fmt.Sprint(wholeMark, id))
	return err
}

// mendTopicPostTx puts whole in place of cut in turn t's message id of its topic. The bots it names, and the
// owner when only the rest names them, get it as a new message, which wakes them as any does: once, as a turn with a
// message after its answer is not put right again (finalPost). A name in code is no mention, here as in any message
// (parseMentions): it makes no new message and wakes no one.
func mendTopicPostTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, id int64, cut, whole string, now time.Time) (bool, error) {
	if _, err := tx.Exec(ctx, `UPDATE comms_messages SET body = $2 WHERE id = $1`, id, clipTopicText(hidePairing(whole))); err != nil {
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
// reportTx) gets the whole of it as a new message, which begins with lead. It is told from other posts and messages of the turn by its words.
func mendPassedOnTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, cut, whole, lead string, now time.Time) (sent bool, err error) {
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
		if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET title = $2, body = $3 WHERE id = $1`, post, hidePairing(title), hidePairing(body)); err != nil {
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
		ok, err := toBotTx(ctx, tx, b, t.ID, x.Bot, x.Thread, lead+"\n\n"+whole,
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
	replied := t.Replied || t.Held || t.Kind == KindComms && t.Outcome == "replied"
	if !sure {
		wait, ok := time.Duration(0), true
		if beginsUnposted(last.Text) {
			wait, ok = aloneAfter(last.Text)
		} else if replied {
			// what is quiet, or said already, posts nothing for now: nothing is lost by waiting for more
			nothing, err := saidAlreadyTx(ctx, tx, t, last.Text)
			if err != nil {
				return false, nil, err
			}
			if nothing || isQuiet(last.Text) {
				wait = cutWindow
			}
		}
		if left := t.FinishedAt.Add(wait).Sub(now); !ok || left > 0 {
			if ok {
				e.wakeIn(left)
			}
			return false, nil, nil
		}
	}
	before, _, err := turnSaidTx(ctx, tx, t)
	if err != nil {
		return false, nil, err
	}
	t.Summary = strings.TrimSpace(summary)
	if t.Outcome == "no_change" {
		t.Outcome = "done"
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET summary = $2, outcome = $3 WHERE id = $1`, t.ID, t.Summary, t.Outcome); err != nil {
		return false, nil, err
	}
	if t.Kind == KindComms {
		t.Replied = false // what it posted in its topic is no final answer (finalAnswerInTopicTx)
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
	e.Store.lookAtPostedTx(ctx, tx, t, now)
	// settled anew: what is posted now can be put right too, if it was not the whole of it (finalPost)
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET outcome = $2, settled_at = $3 WHERE id = $1`, t.ID, outcome, now); err != nil {
		return false, nil, err
	}
	t.Outcome, t.Replied = outcome, outcome == "replied"
	b, err := loadBotAny(ctx, tx, account, t.BotID)
	if err != nil {
		return false, nil, err
	}
	if replied { // that went where it had to go when the turn settled, and the owner was told: this goes after it
		after, _, err := turnSaidTx(ctx, tx, t)
		if err != nil || after == before {
			return false, nil, err
		}
		sent, err := mendPassedOnTx(ctx, tx, b, t, before, after, "I had more to say after my last message to you:", now)
		return sent, nil, errors.Join(err, publish(ctx, tx, account, t.BotID))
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

// holdBackTx marks turn t's last words as not posted because they may go on (cutOff), once; not when the engine has
// posted its final answer, which is what they are then.
func holdBackTx(ctx context.Context, tx pgx.Tx, t Turn) error {
	_, err := tx.Exec(ctx, `UPDATE bot_turns t SET summary = concat_ws(E'\n', nullif(t.summary, ''), $2::text)
		WHERE t.id = $1 AND right(t.summary, length($2::text)) <> $2::text AND NOT EXISTS (SELECT 1 FROM `+finalPost+` m)`, t.ID, cutOff)
	return err
}

// saidAlreadyTx reports whether text, which turn t ends with, posts nothing as t has said it: in a reply, or as the last
// it posted in its topic.
func saidAlreadyTx(ctx context.Context, tx pgx.Tx, t Turn, text string) (bool, error) {
	if t.Kind != KindComms {
		return alreadyPostedInTurnTx(ctx, tx, t.ID, clipReply(text))
	}
	last, err := lastInTopicTx(ctx, tx, t)
	return last == strings.TrimSpace(text), err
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
