package bot

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// decisionAuthor writes decisions into a bot's chat (origin system: they are Intelligence's
// words, not the owner's).
const decisionAuthor = "intelligence"

// TellDecisionTx has the account's bot botID go on with text, which tells it what was decided of
// something it asked for in turn turnID ("" when that is not known): in the turn's thread, or where
// messages of Intelligence go when that is gone. The turn's goal, when it waits for the owner, goes on with it, as with an
// answer of theirs. Otherwise a turn that works in the thread hears it, or a new one is queued. A
// deleted bot is told nothing.
func (s *Store) TellDecisionTx(ctx context.Context, tx pgx.Tx, account int64, botID, turnID, text string) error {
	b, err := loadBot(ctx, tx, account, botID, true)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	now := s.now()
	if turnID != "" {
		g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals
			WHERE id = (SELECT goal_id FROM bot_turns WHERE id = $1::uuid AND bot_id = $2::uuid) AND status = 'needs_input' FOR UPDATE`, turnID, b.ID))
		switch {
		case err == nil:
			return s.answerWithDecisionTx(ctx, tx, account, b, g, text, now)
		case !errors.Is(err, ErrNotFound):
			return err
		}
	}
	return tellBotTx(ctx, tx, account, b, turnID, text, now)
}

// TellAdviceTx delivers text to bot botID: primary-bot advice on a request of its that is still open, or
// word that a run it owns is blocked or waits long for room (workflow.TellLongWaits). It goes to turn
// turnID's thread when that is still unarchived, else where messages of Intelligence go, without
// answering or resuming any goal waiting on the owner and without recording an owner reply. A deleted
// bot is told nothing.
func (s *Store) TellAdviceTx(ctx context.Context, tx pgx.Tx, account int64, botID, turnID, text string) error {
	b, err := loadBot(ctx, tx, account, botID, true)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return tellBotTx(ctx, tx, account, b, turnID, text, s.now())
}

// tellBotTx posts text, Intelligence's own words, in the thread of b's turn turnID, or where messages
// of Intelligence go (threadFor) when that is gone or not known.
func tellBotTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, turnID, text string, now time.Time) error {
	thread := b.threadFor(OriginSystem)
	if turnID != "" {
		err := tx.QueryRow(ctx, `SELECT h.id::text FROM bot_turns t JOIN bot_threads h ON h.id = t.thread_id
			WHERE t.id = $1::uuid AND t.bot_id = $2::uuid AND h.archived_at IS NULL`, turnID, b.ID).Scan(&thread)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	m := Message{ThreadID: thread, Origin: OriginSystem, Author: decisionAuthor, Body: text}
	if _, err := postUserMessage(ctx, tx, account, b, m, "", true, nil, now); err != nil {
		return err
	}
	return publish(ctx, tx, account, b.ID)
}

// answerWithDecisionTx posts text in goal g's thread and has the goal go on with it.
func (s *Store) answerWithDecisionTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, g Goal, text string, now time.Time) error {
	m := Message{BotID: b.ID, ThreadID: g.ThreadID, Role: "user", Origin: OriginSystem, Author: decisionAuthor, Body: text, CreatedAt: now}
	if err := insertUserMessageTx(ctx, tx, account, &m); err != nil {
		return err
	}
	if err := answerGoalTx(ctx, tx, account, b, g, &m, now); err != nil {
		return err
	}
	return publish(ctx, tx, account, b.ID)
}
