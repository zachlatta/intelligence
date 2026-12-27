package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// One question is one record (README, Bots: Channels). A question that a bot puts to the owner in a topic
// (comms_topics.asking_message_ids) has a bot_owner_posts row, its record: a decision in the bot's main chat like
// any other, or, of a bot with one chat for all, a released one, whose row of Needs you is its topic's. Whatever ends
// the question in one place ends it in the other.
//
// Every path that answers, takes back, dismisses or settles a record locks the topic, then the bot, then the
// record. What closes a record with no topic held (its request was settled, its bot archived, a server from before
// records answered it) takes no topic after it: endClosedQuestions then ends the question in the topic.

// recordTx makes p the record of question id, which from.bot asked in t.
func recordTx(ctx context.Context, tx pgx.Tx, from commsSender, t *lockedTopic, id int64, p ownerPost, now time.Time) (ownerPost, error) {
	p.Reason, p.TurnID, p.ThreadID = ReasonDecision, from.turn.ID, from.turn.ThreadID
	p.TopicID, p.TopicMessage = t.id, id
	p.About = []int64{turnMessageIDTx(ctx, tx, from.turn.ID)}
	b := from.bot
	// as it is now that it is locked (lockAskersTx)
	if err := tx.QueryRow(ctx, `SELECT owner_main AND deleted_at IS NULL FROM bots WHERE id = $1`, b.ID).Scan(&b.OwnerMain); err != nil {
		return p, err
	}
	p, err := newPostTx(ctx, tx, b, p, "", now)
	if err != nil {
		return p, err
	}
	return p, publish(ctx, tx, b.Account, b.ID)
}

// lockAskersTx locks the bots whose records questions have, and bots, in one order: two posts that ask, answer and
// wake each other's bots in different topics then take turns. Leave the keys alone here and in
// lockBot and loadBot: each post already holds KEY SHARE on its sender through sender_bot_id.
func lockAskersTx(ctx context.Context, tx pgx.Tx, questions []int64, bots ...string) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM bots WHERE id = ANY($2::uuid[]) OR id IN (SELECT bot_id FROM bot_owner_posts WHERE topic_message_id = ANY($1::bigint[])) ORDER BY id FOR NO KEY UPDATE`,
		questions, bots)
	return err
}

// No id is set when no one message ended it: it was taken back, dismissed, or resolved with its topic.
type recordEnd struct {
	status  string // answered, dismissed or withdrawn
	why     string // of a withdrawn one
	topic   int64  // the owner's message in a topic that answered it
	message int64  // the owner's chat message that settled it
	turn    string // the turn that settled it with one of those
}

// maxWithdrawReason is bot_owner_posts.withdraw_reason's limit, in bytes.
const maxWithdrawReason = 500

// endRecordsTx closes the records of questions, whose topic is locked, as those end there. The topic's own trigger,
// for a server that knows of no record, then finds them closed.
func endRecordsTx(ctx context.Context, tx pgx.Tx, questions []int64, e recordEnd, now time.Time) error {
	if len(questions) == 0 {
		return nil
	}
	if err := lockAskersTx(ctx, tx, questions); err != nil {
		return err
	}
	if len(e.why) > maxWithdrawReason {
		e.why = strings.TrimSpace(strings.ToValidUTF8(e.why[:maxWithdrawReason], ""))
	}
	rows, err := tx.Query(ctx, `UPDATE bot_owner_posts SET status = $2, closed_at = $3, withdraw_reason = nullif($4, ''), answer_topic_message_id = nullif($5, 0),
			settled_message_id = nullif($6, 0), settled_turn_id = nullif($7, '')::uuid
		WHERE topic_message_id = ANY($1::bigint[]) AND status IN ('waiting', 'posted', 'released') RETURNING account_id, bot_id::text`,
		questions, e.status, now, e.why, e.topic, e.message, e.turn)
	if err != nil {
		return err
	}
	type of struct {
		Account int64
		Bot     string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[of])
	if err != nil || len(list) == 0 {
		return err
	}
	for _, x := range list {
		if err := publish(ctx, tx, x.Account, x.Bot); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.BotPostsTopic()) // the bot's next question can be posted
	return err
}

// endInTopicTx ends in its topic, whose row is held (lockPostTopicTx), the question of p, which b has just closed,
// and says so there. It answers false when nothing waits there.
func endInTopicTx(ctx context.Context, tx pgx.Tx, account int64, p ownerPost, note string, now time.Time) (bool, error) {
	if p.TopicMessage == 0 || p.TopicID == "" {
		return false, nil
	}
	t, err := lockTopic(ctx, tx, account, p.TopicID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil || t.status != TopicWaitingOwner || !slices.Contains(t.asking, p.TopicMessage) {
		return false, err
	}
	if err := topicNoteTx(ctx, tx, account, t.id, "", note, now); err != nil {
		return false, err
	}
	_, err = endQuestionTx(ctx, tx, account, t, p.TopicMessage, now)
	return true, err
}

// waitsInTopicTx reports whether p's question still waits on the owner in its topic: closed_at of a released
// record says nothing of that, as turning the main chat off stamps it.
func waitsInTopicTx(ctx context.Context, tx pgx.Tx, p ownerPost) (bool, error) {
	if p.TopicMessage == 0 || p.TopicID == "" {
		return false, nil
	}
	var waits bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM comms_topics WHERE id = $1::uuid AND status = 'waiting_owner' AND $2 = ANY(asking_message_ids))`,
		p.TopicID, p.TopicMessage).Scan(&waits)
	return waits, err
}

// noticeOfTx has the notice that told the owner of p while it waited, in its topic, stand for the post it is now:
// it is no notice of the topic's any more, is not sent again, and closes with the post. False when none was sent.
func noticeOfTx(ctx context.Context, tx pgx.Tx, account int64, p ownerPost) (bool, error) {
	if p.TopicMessage == 0 {
		return false, nil
	}
	rows, err := tx.Query(ctx, `SELECT id, card_closed_at IS NULL FROM notification_events WHERE account_id = $1 AND card_post_id = $2::uuid ORDER BY id FOR UPDATE`, account, p.ID)
	if err != nil {
		return false, err
	}
	type sent struct {
		ID   int64
		Open bool
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sent])
	if err != nil {
		return false, err
	}
	kind, id := p.card()
	for _, e := range list {
		if e.Open {
			if _, err := webpush.LinkCard(ctx, tx, account, e.ID, kind, id, p.ID); err != nil {
				return false, err
			}
		}
	}
	return len(list) > 0, nil
}

// endClosedQuestions ends in their topics the questions whose records were closed with no topic held.
func (e *Engine) endClosedQuestions(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT p.id::text, p.account_id FROM comms_topics t JOIN bot_owner_posts p ON p.topic_message_id = ANY(t.asking_message_ids) AND p.topic_id = t.id
		WHERE t.status = 'waiting_owner' AND p.status IN ('answered', 'dismissed', 'withdrawn') ORDER BY p.closed_at, p.id LIMIT $1`, engineBatch)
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
	for _, r := range list {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			if err := lockPostTopicTx(ctx, tx, r.Account, r.ID); err != nil {
				return nil, err
			}
			p, err := scanPost(tx.QueryRow(ctx, `SELECT `+postColumns+` FROM bot_owner_posts WHERE id = $1::uuid`, r.ID))
			if err != nil {
				return nil, err
			}
			var slug string
			if err := tx.QueryRow(ctx, `SELECT b.slug FROM bot_owner_posts p JOIN bots b ON b.id = p.bot_id WHERE p.id = $1::uuid`, r.ID).Scan(&slug); err != nil {
				return nil, err
			}
			_, err = endInTopicTx(ctx, tx, r.Account, p, p.closedNote(slug), now)
			return nil, err
		}))
	}
	return errors.Join(errs...)
}

// closedNote is what the topic is told of p, of the bot slug, which was closed elsewhere.
func (p ownerPost) closedNote(slug string) string {
	who := "The question of @_" + slug + " to the owner"
	switch {
	case p.Outcome != "":
		return who + " is closed: " + p.settledWords() + "."
	case p.Status == PostAnswered:
		return who + " was answered in its main chat."
	case p.Status == PostDismissed:
		return "The owner dismissed the question of @_" + slug + ": they will not answer it."
	}
	return who + " needs no answer any more."
}

// withoutQuestions is asking without those of gone.
func withoutQuestions(asking []int64, gone ...int64) []int64 {
	return slices.DeleteFunc(slices.Clone(asking), func(id int64) bool { return slices.Contains(gone, id) })
}

// topicCard is the card of the notice of a question whose row of Needs you is its topic's: an urgent one that waits
// behind the bot's open decision, or one of a bot with one chat for all. False when the post has the row.
func (p ownerPost) topicCard() (kind, id string, is bool) {
	return "topic", p.TopicID, p.Status != PostPosted
}
