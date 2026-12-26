package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What a topic waits on the owner for (README, Bots: Channels): the messages that ask, by id
// (comms_topics.asking_message_ids), until the owner answers there, the bot that asked takes its question
// back, or a bot names the owner's own message elsewhere that settled it. That bots' turns there are used up
// is no question: the account's primary bot is told (tellTurnsOut), and the owner only where there is none to tell.

// askTx puts message id of from's in front of the owner, beside the questions that wait already. A final answer
// often says again what its turn asked there, so it is no second question. It answers the question's record. The same
// words from the same bot are refused while they wait (askedAgainTx), and are no second question in a final answer.
func askTx(ctx context.Context, tx pgx.Tx, from commsSender, t *lockedTopic, id int64, text string, isNew bool, now time.Time) (ownerPost, error) {
	if from.final {
		var asked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM comms_messages WHERE id = ANY($1::bigint[]) AND sender_type = 'bot' AND turn_id = $2::uuid)`, t.asking, from.turn.ID).Scan(&asked); err != nil || asked {
			return ownerPost{}, err
		}
	}
	p := ownerPost{Title: t.title, Body: clipText(text, maxReportRunes)}
	if from.asks != nil {
		p = *from.asks
	}
	if open, err := askedAgainTx(ctx, tx, from.bot, asking{title: p.Title, body: p.Body, urgency: p.Urgency, isNew: isNew || from.final}, now); err != nil {
		if from.final && open != "" {
			return ownerPost{}, nil
		}
		return ownerPost{}, err
	}
	t.status, t.asking = TopicWaitingOwner, append(t.asking, id)
	return recordTx(ctx, tx, from, t, id, p, now)
}

// question is one that waits on the owner.
type question struct {
	ID        int64
	Bot, Slug string // who asked; "" for the note that the topic is out of turns
	At        time.Time
}

func questionsTx(ctx context.Context, tx pgx.Tx, t lockedTopic) ([]question, error) {
	rows, err := tx.Query(ctx, `SELECT m.id, coalesce(m.sender_bot_id::text, ''), coalesce(b.slug, ''), m.created_at
		FROM comms_messages m LEFT JOIN bots b ON b.id = m.sender_bot_id WHERE m.id = ANY($1::bigint[]) AND m.topic_id = $2::uuid ORDER BY m.id`, t.asking, t.id)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[question])
	if err == nil && len(list) == 0 {
		err = conflict("no question waits on the owner in the topic %q", t.title)
	}
	return list, err
}

// pickQuestion is the one of list that id names; 0 names the only one.
func pickQuestion(list []question, id int64) (question, error) {
	if id == 0 && len(list) == 1 {
		return list[0], nil
	}
	ids := make([]string, len(list))
	for i, q := range list {
		if q.ID == id {
			return q, nil
		}
		ids[i] = fmt.Sprintf("%d (@%s)", q.ID, q.Slug)
		if q.Slug == "" {
			ids[i] = fmt.Sprintf("%d (out of turns)", q.ID)
		}
	}
	if id == 0 {
		return question{}, bad("%d questions wait there: name one with --question <message id>: %s", len(list), strings.Join(ids, ", "))
	}
	return question{}, conflict("message %d is no question that waits there: %s", id, strings.Join(ids, ", "))
}

// endQuestionTx takes question id off what t waits for. With none left the topic is open again.
func endQuestionTx(ctx context.Context, tx pgx.Tx, account int64, t lockedTopic, id int64, now time.Time) (Topic, error) {
	t.asking = slices.DeleteFunc(t.asking, func(q int64) bool { return q == id })
	if len(t.asking) == 0 {
		t.status = TopicOpen
	}
	return savedTopicTx(ctx, tx, account, t, now)
}

func savedTopicTx(ctx context.Context, tx pgx.Tx, account int64, t lockedTopic, now time.Time) (Topic, error) {
	if err := saveTopic(ctx, tx, t, now); err != nil {
		return Topic{}, err
	}
	if err := publishComms(ctx, tx, account); err != nil {
		return Topic{}, err
	}
	return scanTopic(tx.QueryRow(ctx, `SELECT `+topicColumns+` FROM comms_topic_status t WHERE t.id = $1::uuid`, t.id))
}

// inTopic runs fn for the bot whose turn host is running, let into Channels, with the topic locked.
func (s *Store) inTopic(ctx context.Context, account int64, host, turnID, topic string, fn func(tx pgx.Tx, b Bot, t lockedTopic, now time.Time) (Topic, error)) (Topic, error) {
	var out Topic
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, turn *Turn, now time.Time) error {
		b, err := commsBot(ctx, tx, account, turn.BotID)
		if err != nil {
			return err
		}
		t, err := lockTopic(ctx, tx, account, topic)
		if err != nil {
			return err
		}
		out, err = fn(tx, b, t, now)
		return err
	})
	return out, err
}

// HostWithdrawQuestion takes back a question of the bot whose turn host is running, saying why in the topic.
func (s *Store) HostWithdrawQuestion(ctx context.Context, account int64, host, turnID, topic, why string, id int64) (Topic, error) {
	why = strings.TrimSpace(why)
	if why == "" || len(why) > maxDecisionBytes || !utf8Valid(why) {
		return Topic{}, bad("say why the owner is needed no more: UTF-8 text of at most %d bytes", maxDecisionBytes)
	}
	return s.inTopic(ctx, account, host, turnID, topic, func(tx pgx.Tx, b Bot, t lockedTopic, now time.Time) (Topic, error) {
		all, err := questionsTx(ctx, tx, t)
		if err != nil {
			return Topic{}, err
		}
		own := slices.DeleteFunc(slices.Clone(all), func(q question) bool { return q.Bot != b.ID })
		if len(own) == 0 || id != 0 && slices.ContainsFunc(all, func(q question) bool { return q.ID == id && q.Bot != b.ID }) {
			return Topic{}, forbidden("only the bot that asked takes its question back; settle it with the owner's own message (`intelligence bot comms settle`)")
		}
		q, err := pickQuestion(own, id)
		if err != nil {
			return Topic{}, err
		}
		if err := topicNoteTx(ctx, tx, account, t.id, turnID, decisionNote("@"+b.Slug+" took back its question to the owner", why), now); err != nil {
			return Topic{}, err
		}
		if err := endRecordsTx(ctx, tx, []int64{q.ID}, recordEnd{status: PostWithdrawn, why: why}, now); err != nil {
			return Topic{}, err
		}
		return endQuestionTx(ctx, tx, account, t, q.ID, now)
	})
}

// HostSettleQuestion ends a question that the owner's own message ref, in a chat or another topic and later than
// the question, answered. The bot's word for it counts for nothing: the message is looked up, and the topic shows it.
func (s *Store) HostSettleQuestion(ctx context.Context, account int64, host, turnID, topic string, ref Ref, id int64) (Topic, error) {
	refs, err := checkRefs([]Ref{ref})
	if err != nil {
		return Topic{}, err
	}
	if refs[0].Kind != "owner_message" {
		return Topic{}, bad("a question is settled by the owner's own message: --ref owner_message:<id>, not a %s", refs[0].Kind)
	}
	return s.inTopic(ctx, account, host, turnID, topic, func(tx pgx.Tx, b Bot, t lockedTopic, now time.Time) (Topic, error) {
		if err := mayCite(ctx, tx, b, refs); err != nil {
			return Topic{}, err
		}
		list, err := questionsTx(ctx, tx, t)
		if err != nil {
			return Topic{}, err
		}
		q, err := pickQuestion(list, id)
		if err != nil {
			return Topic{}, err
		}
		said, err := ownerSaidAtTx(ctx, tx, account, refs[0].ID)
		if err != nil {
			return Topic{}, err
		}
		if !said.After(q.At) {
			return Topic{}, conflict("owner_message:%s is from before the question: it cannot have answered it", refs[0].ID)
		}
		msg := commsRow{sender: SenderBot, bot: b.ID, turn: turnID, refs: refs, body: "The owner settled this elsewhere, in the message below."}
		if q.Bot != "" && q.Bot != b.ID {
			msg.body, msg.silent = "The owner settled the question of @_"+q.Slug+" elsewhere, in the message below.", []string{q.Bot}
		}
		if _, err := insertTopicMessageTx(ctx, tx, account, t.id, msg, now); err != nil {
			return Topic{}, err
		}
		if err := endRecordsTx(ctx, tx, []int64{q.ID}, settledWith(refs[0].ID, turnID), now); err != nil {
			return Topic{}, err
		}
		return endQuestionTx(ctx, tx, account, t, q.ID, now)
	})
}

// settledWith is the end of a question that turn settled with the owner's message ref (as an owner_message's id).
func settledWith(ref, turn string) recordEnd {
	e := recordEnd{status: PostAnswered, turn: turn}
	of := &e.message
	if m, ok := strings.CutPrefix(ref, "m"); ok {
		ref, of = m, &e.topic
	}
	*of, _ = strconv.ParseInt(ref, 10, 64) // checkRefs has read it as a number
	return e
}

// ownerSaidAtTx is when the account's owner wrote message ref (as an owner_message's id), by the rules of
// comms_message_refs: never what a bot or an agent wrote, nor another account's.
func ownerSaidAtTx(ctx context.Context, tx pgx.Tx, account int64, ref string) (time.Time, error) {
	sql, id := `SELECT created_at FROM bot_messages WHERE id = $1::bigint AND account_id = $2 AND role = 'user' AND origin_class = 'owner' AND author LIKE 'account:%'`, ref
	if m, ok := strings.CutPrefix(ref, "m"); ok {
		sql, id = `SELECT created_at FROM comms_messages WHERE id = $1::bigint AND account_id = $2 AND sender_type = 'owner'`, m
	}
	var at time.Time
	err := tx.QueryRow(ctx, sql, id, account).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		err = conflict("owner_message:%s is no message that the owner wrote in this account: only their own words settle a question", ref)
	}
	return at, err
}

// HostMoreTurns gives a topic that has used its bot turns as many again as the owner's post would. Only the
// account's primary bot may: another could let itself go on for ever.
func (s *Store) HostMoreTurns(ctx context.Context, account int64, host, turnID, topic string) (Topic, error) {
	return s.inTopic(ctx, account, host, turnID, topic, func(tx pgx.Tx, b Bot, t lockedTopic, now time.Time) (Topic, error) {
		switch {
		case !b.Primary || b.Status != StatusActive:
			return Topic{}, forbidden("only the account's primary bot, while active, gives a topic more turns")
		case t.status == TopicResolved:
			return Topic{}, conflict("the topic %q is resolved", t.title)
		case t.used < t.limit:
			return Topic{}, conflict("the topic %q has %d of its %d bot turns left", t.title, t.limit-t.used, t.limit)
		}
		t.limit = t.used + topicHeadroom
		note, err := turnsOutNoteTx(ctx, tx, t) // it asks the owner nothing now
		if err != nil {
			return Topic{}, err
		}
		if err := topicNoteTx(ctx, tx, account, t.id, turnID, fmt.Sprintf("@%s gave this topic %d more bot turns.", b.Slug, topicHeadroom), now); err != nil {
			return Topic{}, err
		}
		if t.status == TopicWaitingOwner {
			return endQuestionTx(ctx, tx, account, t, note, now)
		}
		return savedTopicTx(ctx, tx, account, t, now)
	})
}

// topicsPrimaryBot is the condition that bot b is the account's primary bot and can see to a topic.
const topicsPrimaryBot = `b.is_primary AND b.status = 'active' AND b.deleted_at IS NULL AND b.comms_wakes_enabled`

func hasTopicsPrimaryBot(ctx context.Context, tx pgx.Tx, account int64) (bool, error) {
	var is bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bots b WHERE b.account_id = $1 AND `+topicsPrimaryBot+`)`, account).Scan(&is)
	return is, err
}

// Who a topic out of turns is with, until it has turns again or is resolved: the primary bot, told or to be told,
// while turns_out_message_id is set; the owner while the note that says so is among the questions. Each refused wake
// looks again (postTopicTx), so neither a primary bot that is gone nor a note that was settled leaves it with nobody.

// turnsOutNoteTx is the note among t's questions that asks the owner about its turns, 0 when none does.
func turnsOutNoteTx(ctx context.Context, tx pgx.Tx, t lockedTopic) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM comms_messages WHERE id = ANY($1::bigint[]) AND sender_type = 'system'`, t.asking).Scan(&id)
	return id, err
}

// turnsOutForOwnerTx records that the owner is asked, not a primary bot: one that can see to it later is told then.
func turnsOutForOwnerTx(ctx context.Context, tx pgx.Tx, topic string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE comms_topics SET turns_out_message_id = NULL, turns_out_told_at = $2 WHERE id = $1`, topic, now)
	return err
}

// tellTurnsOut tells each account's primary bot, once, of a topic whose bots' turns are used up. It is not done in the
// post that finds that out: the post holds its turn before the topic, and the primary bot may post there meanwhile.
func (e *Engine) tellTurnsOut(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT id::text FROM comms_topics WHERE turns_out_message_id IS NOT NULL AND turns_out_told_at IS NULL LIMIT $1`, engineBatch)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) { return nil, tellTurnsOutTx(ctx, tx, id, now) }))
	}
	return errors.Join(errs...)
}

// tellTurnsOutTx holds the topic from before it looks whether the bot was told until it has been, so that of two
// servers one tells. Topic, then bot, is the order of a post too, and its message joins no turn at work (aside),
// which would be to wait, with the topic held, for one that posts there. NO KEY, as lockTopic: what only refers
// to the topic, as a turn that starts, waits for none of it.
func tellTurnsOutTx(ctx context.Context, tx pgx.Tx, topic string, now time.Time) error {
	var account int64
	var why string
	err := tx.QueryRow(ctx, `SELECT t.account_id, coalesce(m.body, '') FROM comms_topics t LEFT JOIN comms_messages m ON m.id = t.turns_out_message_id
		WHERE t.id = $1 AND t.turns_out_message_id IS NOT NULL AND t.turns_out_told_at IS NULL FOR NO KEY UPDATE OF t`, topic).Scan(&account, &why)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // told by now, or it has turns again
	}
	if err != nil {
		return err
	}
	t, err := lockTopic(ctx, tx, account, topic)
	if err != nil {
		return err
	}
	var id string
	err = tx.QueryRow(ctx, `SELECT b.id::text FROM bots b WHERE b.account_id = $1 AND `+topicsPrimaryBot+` FOR UPDATE`, account).Scan(&id)
	switch {
	case errors.Is(err, pgx.ErrNoRows): // it was there when the turns ran out: the owner is asked after all
		if _, not, ok := strings.Cut(why, "Not woken: "); ok {
			why = " Not woken: " + not
		}
		note, err := insertTopicMessageTx(ctx, tx, account, t.id, commsRow{sender: SenderSystem,
			body: fmt.Sprintf("Topic paused at %d/%d bot turns: no primary bot can be told now, so it waits for the owner, or for someone to resolve it.", t.used, t.limit) + why}, now)
		if err != nil {
			return err
		}
		t.status, t.asking = TopicWaitingOwner, append(t.asking, note)
		if err := saveTopic(ctx, tx, t, now); err != nil {
			return err
		}
		if err := turnsOutForOwnerTx(ctx, tx, t.id, now); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		b, err := loadBot(ctx, tx, account, id, false)
		if err != nil {
			return err
		}
		if _, err := postUserMessage(ctx, tx, account, b, Message{ThreadID: b.threadFor(OriginSystem), Origin: OriginSystem, Author: decisionAuthor,
			Body: turnsOutWords(t, why), aside: true}, "", true, nil, now); err != nil {
			return err
		}
		if err := publish(ctx, tx, account, b.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE comms_topics SET turns_out_told_at = $2 WHERE id = $1`, t.id, now); err != nil {
			return err
		}
	}
	return publishComms(ctx, tx, account)
}

// turnsOutWords is what the primary bot is told of topic t, whose note why says who was not woken.
func turnsOutWords(t lockedTopic, why string) string {
	if _, not, ok := strings.Cut(why, "Not woken: "); ok {
		why = "Not woken: " + not
	}
	return fmt.Sprintf("A topic in Channels has used its %d bot turns, so bots' posts wake no one there. The owner was not told.\n\n"+
		"- Topic: %q in %s, id %s\n- %s\n\n"+
		"Read it (`intelligence bot comms read %s`). If the work should go on, run `intelligence bot comms turns %s` (12 more turns), then mention in the topic who is to answer. "+
		"If it is settled, `intelligence bot comms resolve %s --decision <summary>`. Then run `intelligence bot quiet`: this needs no answer in a chat.",
		t.limit, oneLineText(neutralizeAttachments(t.title)), t.channel, t.id, why, t.id, t.id, t.id)
}
