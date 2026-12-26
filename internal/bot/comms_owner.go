package bot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Channels and the owner's main chat (README, Bots: Channels; owner_posts.go). What a topic needs the
// owner to decide is asked in the topic (waiting_owner), and its record brings it to the main chat of the bot that
// asked: one question, one row of Needs you, answered in either place (one_question.go). What a topic's turn brings
// the owner for another reason is a post there, as any background turn's is, and what they answer to it goes to the topic.

// askingTopicTx is the topic that b asked from when thread is the hidden one of its turns there, or "": it
// has none, or b is not to be woken there now.
func askingTopicTx(ctx context.Context, tx pgx.Tx, b Bot, thread string) (string, error) {
	if !b.CommsWakesEnabled || b.Status != StatusActive {
		return "", nil
	}
	var topic string
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT topic_id::text FROM bot_threads WHERE id::text = $1), '')`, thread).Scan(&topic)
	return topic, err
}

// lockPostTopicTx locks the topic that post id is a question of (a chat's or a routine's turn asks in one too), and
// the one whose turn posted it, which the answer goes to, before the bot is: a post in a topic holds its topic as it
// takes the bots it wakes. Every path that ends a post which may have a topic calls it first.
func lockPostTopicTx(ctx context.Context, tx pgx.Tx, account int64, id string) error {
	if !uuidRe.MatchString(strings.TrimSpace(id)) {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM comms_topics t WHERE t.account_id = $1 AND t.id IN (SELECT unnest(ARRAY[p.topic_id, h.topic_id]) FROM bot_owner_posts p
		LEFT JOIN bot_threads h ON h.id = p.thread_id WHERE p.id = $2::uuid AND p.account_id = $1) ORDER BY t.id FOR NO KEY UPDATE`, account, strings.TrimSpace(id))
	return err
}

// answerInTopicTx posts in topic the owner's words list, which answer a post in b's main chat, and wakes
// b there: its answer goes to them too, once. They end question there, the post's, and no other bot's; 0 is none. It returns the message's id.
func answerInTopicTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, topic string, question int64, list []Message, now time.Time) (int64, error) {
	said := make([]string, len(list))
	for i, m := range list {
		said[i] = m.Body
	}
	from := commsSender{actor: Actor{Origin: OriginOwner, Name: list[len(list)-1].Author}, carrier: b.ID, asked: list[len(list)-1].ID, answers: question}
	out, err := postTopicTx(ctx, tx, account, from, CommsPost{Topic: topic, Text: strings.Join(said, "\n\n")}, now)
	return out.Message.ID, err
}

// askInTopicTx asks the owner, in the topic that b's turn t answers in, what only they can decide: the answer is
// the question's record.
func askInTopicTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, t Turn, n Notice, now time.Time) (ownerPost, error) {
	if n.Body == "" {
		return ownerPost{}, bad("a decision needs --body: what is to be decided, your advice, and enough to answer it on the spot")
	}
	if t.TopicID == nil {
		return ownerPost{}, conflict("the topic of this turn is gone")
	}
	from := commsSender{actor: turnActor(t), bot: b, turn: &t, asks: &ownerPost{Title: n.Title, Body: n.Body, Urgency: n.Urgency, Kind: namedKind(n.Kind), Named: n.Request}}
	out, err := postTopicTx(ctx, tx, account, from, CommsPost{Topic: *t.TopicID, Text: postText(n.Title, n.Body), Escalate: true, New: n.New}, now)
	return out.record, err
}

// askedElsewhereTx refuses turn t, of no topic, to ask the owner in a topic what it asks them elsewhere: a
// goal's question is its checkpoint's, whose answer goes to the goal, and a decision may be open in the main chat. A
// record of what it asked in a topic is no such decision.
func askedElsewhereTx(ctx context.Context, tx pgx.Tx, t Turn) error {
	if t.Kind == "goal" {
		return conflict("a goal asks the owner with its checkpoint (`--decision needs_input`), and gets the answer: post here without @owner or --escalate")
	}
	var post string
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT id::text FROM bot_owner_posts WHERE turn_id = $1::uuid AND reason = 'decision' AND status IN ('waiting', 'posted') AND topic_message_id IS NULL LIMIT 1), '')`,
		t.ID).Scan(&post)
	if err == nil && post != "" {
		err = conflict("this turn asked the owner already, in your main chat: one question is asked in one place. Take that back first "+
			"(`intelligence bot notify --withdraw %s`), or post here without @owner or --escalate", post)
	}
	return err
}

// askedInTopicTx refuses turn t to ask the owner in the main chat when it has put a topic in front of them.
func askedInTopicTx(ctx context.Context, tx pgx.Tx, t Turn) error {
	var topic string
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT o.title FROM comms_messages m JOIN comms_topics o ON o.id = m.topic_id
		WHERE m.turn_id = $1::uuid AND o.status = 'waiting_owner' AND m.id = ANY(o.asking_message_ids) LIMIT 1), '')`, t.ID).Scan(&topic)
	if err == nil && topic != "" {
		err = conflict("this turn asked the owner already, in the topic %q, which is in their Needs you: one question is asked in one place", topic)
	}
	return err
}

// toldAlreadyTx refuses a second outcome of what the owner asked for in message asked: a topic wakes many
// turns for it, and they are told once.
func toldAlreadyTx(ctx context.Context, tx pgx.Tx, asked int64) error {
	var told bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_owner_posts WHERE asked_message_id = $1)`, asked).Scan(&told)
	if err == nil && told {
		err = conflict("the owner has been told the outcome of this already: say the rest in the topic")
	}
	return err
}

// topicAskedTx is the message of the owner's that the topic's bots worked for last, or 0.
func topicAskedTx(ctx context.Context, tx pgx.Tx, topic string) (int64, error) {
	var asked int64
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT t.asked_message_id FROM comms_messages m JOIN bot_turns t ON t.id = m.turn_id
		WHERE m.topic_id = $1::uuid AND m.sender_type = 'bot' ORDER BY m.id DESC LIMIT 1), 0)`, topic).Scan(&asked)
	return asked, err
}

// topicRules says, to a topic's turn of a bot with OwnerMain, who hears it and how it reaches the owner.
func (in PromptInput) topicRules() string {
	var b strings.Builder
	b.WriteString("\nThe owner can read this topic, and is told of nothing in it unless it waits on them. ")
	b.WriteString("What only they can decide, ask here: write @owner, or run `intelligence bot notify --reason decision --title <t> --body <b>`, " +
		"which tells their phone too" + in.Bot.told(", either with its `--kind`") + ". Either asks it once, in this topic and in your main chat; their answer in either place comes here. " +
		"Once your question needs them no more, `intelligence bot comms withdraw` it, or `settle` it with their message that answers it. ")
	if in.Turn.AskedMessageID != 0 && in.Other.Asked != nil {
		switch {
		case in.Turn.Reports:
			b.WriteString("They answered you in your main chat, and wait for what comes of it: your final answer here is posted there too, so say it for someone who sees only that. ")
		case in.Other.AskedOf != "":
			fmt.Fprintf(&b, "They asked %s for this, and it tells them the outcome: say here what it needs for that. ", oneLiner(in.Other.AskedOf, 80))
		default:
			b.WriteString("They asked you for this: once it is settled, bring them the outcome in your main chat, once, with `intelligence bot notify --reason asked --title <t> --body <b>`. ")
		}
	}
	b.WriteString("For harm or a missed deadline if they do not see it today: `--reason urgent`.\n")
	return b.String()
}
