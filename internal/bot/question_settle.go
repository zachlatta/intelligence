package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

// Settled elsewhere (README, Bots: Channels, *A question is settled by the owner's words*). A bot that reads the
// answer to an open question in something else the owner wrote names that message, and the question ends everywhere.
// Which message it is, the bot says; that it is the owner's own, in this account and later than the question, the
// server looks up. What the bot says of it counts for nothing.

// settlingRef is ref, checked to be of the kind that can settle a question.
func settlingRef(ref Ref) ([]Ref, error) {
	refs, err := checkRefs([]Ref{ref})
	if err == nil && refs[0].Kind != "owner_message" {
		err = bad("a question is settled by the owner's own message: --ref owner_message:<id>, not a %s", refs[0].Kind)
	}
	return refs, err
}

// saidSinceTx refuses message ref (as an owner_message's id) unless the owner wrote it, after asked.
func saidSinceTx(ctx context.Context, tx pgx.Tx, account int64, ref string, asked time.Time) error {
	said, err := ownerSaidAtTx(ctx, tx, account, ref)
	if err == nil && !said.After(asked) {
		err = conflict("owner_message:%s is from before the question: it cannot have answered it", ref)
	}
	return err
}

// settledByButtons refuses to settle with words what the owner decides with the buttons of a request.
func settledByButtons(q postRequest) error {
	if q.ID == "" {
		return nil
	}
	return conflict("this question is about %s, which is settled by its own buttons and by nothing said elsewhere: it closes by itself then", q.words())
}

// settleInTopicTx ends question q of t, which b settles in its turn turnID with refs, the owner's own message.
func settleInTopicTx(ctx context.Context, tx pgx.Tx, b Bot, t lockedTopic, turnID string, q question, refs []Ref, now time.Time) (Topic, error) {
	if err := lockAskersTx(ctx, tx, []int64{q.ID}, b.ID); err != nil {
		return Topic{}, err
	}
	var about postRequest
	err := tx.QueryRow(ctx, `SELECT request_kind, coalesce(request_id::text, ''), request_ask_id FROM bot_owner_posts WHERE topic_message_id = $1 FOR UPDATE`, q.ID).Scan(&about.Kind, &about.ID, &about.Ask)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) { // one from before records has none
		return Topic{}, err
	}
	if err := settledByButtons(about); err != nil {
		return Topic{}, err
	}
	msg := commsRow{sender: SenderBot, bot: b.ID, turn: turnID, refs: refs, body: "The owner settled this elsewhere, in the message below."}
	if q.Bot != "" && q.Bot != b.ID {
		msg.body, msg.silent = "The owner settled the question of @_"+q.Slug+" elsewhere, in the message below.", []string{q.Bot}
	}
	if _, err := insertTopicMessageTx(ctx, tx, b.Account, t.id, msg, now); err != nil {
		return Topic{}, err
	}
	if err := endRecordsTx(ctx, tx, []int64{q.ID}, settledWith(refs[0].ID, turnID), now); err != nil {
		return Topic{}, err
	}
	return endQuestionTx(ctx, tx, b.Account, t, q.ID, now)
}

// SettlePost ends question id of the account, open in a main chat or a topic, which the owner's own message ref
// answered. What asked it, and each bot that joined it, gets that message.
func (s *Store) SettlePost(ctx context.Context, account int64, host, turnID, id string, ref Ref) (Notified, error) {
	refs, err := settlingRef(ref)
	if err != nil {
		return Notified{}, err
	}
	if id = strings.ToLower(strings.TrimSpace(id)); !uuidRe.MatchString(id) {
		return Notified{}, ErrNotFound
	}
	_, err = s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		if err := lockPostTopicTx(ctx, tx, account, id); err != nil {
			return err
		}
		// what settles and what asked, in the order of lockAskersTx
		if _, err := tx.Exec(ctx, `SELECT 1 FROM bots WHERE account_id = $1 AND (id = $2::uuid OR id = (SELECT bot_id FROM bot_owner_posts WHERE id = $3::uuid)) ORDER BY id FOR NO KEY UPDATE`,
			account, t.BotID, id); err != nil {
			return err
		}
		b, err := loadBot(ctx, tx, account, t.BotID, true)
		if err != nil {
			return err
		}
		var asker, askerTopic string
		var open, seen bool
		err = tx.QueryRow(ctx, `SELECT p.bot_id::text, `+openQuestion+`, `+seenBy(3)+`, coalesce((SELECT h.topic_id::text FROM bot_threads h WHERE h.id = p.thread_id), '')
			FROM bot_owner_posts p WHERE p.id = $1::uuid AND p.account_id = $2 AND p.reason = 'decision' FOR UPDATE`,
			id, account, b.Runtime == RuntimeContainer, b.ID).Scan(&asker, &open, &seen, &askerTopic)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case !seen:
			return forbidden("that question is of another bot's chat: settle your own, or one asked in a topic of Channels")
		}
		if err := mayCite(ctx, tx, b, refs); err != nil {
			return err
		}
		p, err := scanPost(tx.QueryRow(ctx, `SELECT `+postColumns+` FROM bot_owner_posts WHERE id = $1::uuid`, id))
		if err != nil {
			return err
		}
		if !open {
			return conflict("this question waits for no answer any more (%s)", p.Status)
		}
		if err := settledByButtons(p.Request); err != nil {
			return err
		}
		if err := saidSinceTx(ctx, tx, account, refs[0].ID, p.CreatedAt); err != nil {
			return err
		}
		if waits, err := waitsInTopicTx(ctx, tx, p); err != nil {
			return err
		} else if waits {
			topic, err := lockTopic(ctx, tx, account, p.TopicID)
			if err != nil {
				return err
			}
			list, err := questionsTx(ctx, tx, topic)
			if err != nil {
				return err
			}
			if i := slices.IndexFunc(list, func(q question) bool { return q.ID == p.TopicMessage }); i >= 0 {
				_, err = settleInTopicTx(ctx, tx, b, topic, t.ID, list[i], refs, now)
				return err
			}
		}
		return s.settleInChatTx(ctx, tx, b, *t, p, asker, askerTopic, refs[0].ID, now)
	})
	if err != nil {
		return Notified{}, err
	}
	return Notified{PostID: id, Post: PostAnswered}, nil
}

// settleInChatTx ends p, which bot asker put in its main chat and no topic asks. The goal that waits for it goes on
// with the owner's words. Any other turn's thread hears them as those of the bots that joined do (tellQuestionJoins).
func (s *Store) settleInChatTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, p ownerPost, asker, askerTopic, ref string, now time.Time) error {
	end := settledWith(ref, t.ID)
	if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET status = 'answered', closed_at = $2, answer_topic_message_id = nullif($3, 0), settled_message_id = nullif($4, 0),
		settled_turn_id = $5::uuid WHERE id = $1::uuid`, p.ID, now, end.topic, end.message, t.ID); err != nil {
		return err
	}
	if err := publish(ctx, tx, b.Account, asker); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.BotPostsTopic()); err != nil { // the next decision can be posted
		return err
	}
	if p.GoalID != "" {
		g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE id = $1::uuid AND status = 'needs_input' FOR UPDATE`, p.GoalID))
		if errors.Is(err, ErrNotFound) { // it went on, or ended, without it
			return nil
		}
		if err != nil {
			return err
		}
		of, err := loadBot(ctx, tx, b.Account, asker, true)
		if err != nil {
			return err
		}
		e, err := questionEndTx(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		e.own = true
		return s.answerWithDecisionTx(ctx, tx, b.Account, of, g, e.words("", true), now)
	}
	if asker == b.ID && p.ThreadID == t.ThreadID {
		return nil // it knows
	}
	_, err := tx.Exec(ctx, `INSERT INTO bot_owner_post_joins (account_id, post_id, bot_id, turn_id, thread_id, topic_id, joined_at)
		SELECT $1, $2::uuid, $3::uuid, nullif($4, '')::uuid, nullif($5, '')::uuid, nullif($6, '')::uuid, $7
		WHERE NOT EXISTS (SELECT 1 FROM bot_owner_post_joins j WHERE j.post_id = $2::uuid AND j.bot_id = $3::uuid AND j.told_at IS NULL
			AND coalesce(j.topic_id, j.thread_id) IS NOT DISTINCT FROM coalesce(nullif($6, ''), nullif($5, ''))::uuid) ON CONFLICT DO NOTHING`,
		b.Account, p.ID, asker, p.TurnID, p.ThreadID, askerTopic, now)
	if err != nil {
		return fmt.Errorf("telling what asked: %w", err)
	}
	return nil
}
