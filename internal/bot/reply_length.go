package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The length of a reply (README, Bots: Length of a reply). A reply to the owner whose part in view has more
// than Store.ReplyWords words is sent back to the bot once, and kept (bot_turns.held_reply). Its second try
// is posted whatever its length, and so is a final text written after it (answerAfterRepliesTx), and a reply that
// promises to come back (ReplyLater). With no second try the first is posted: as the turn ends, by a trigger (bot_turn_post_held_reply), so that no way to end a
// turn can lose it, and after replyHeldFor by postHeld.

// ReplyWords is the most words the owner is to see at once, as the shared rules say.
const ReplyWords = 60

// replyHeldFor is how long a reply that was sent back waits for the second try.
const replyHeldFor = 2 * time.Minute

// tooLongTx sends text, turn t's reply, back when it is the first answer to a message of the owner's own and
// too long: it is kept, and the error says why and what to do. The caller commits before it answers with it.
func (s *Store) tooLongTx(ctx context.Context, tx pgx.Tx, t Turn, text string, now time.Time) (refusal, err error) {
	if s.ReplyWords <= 0 || t.Replied || t.Held || !t.FromOwner {
		return nil, nil
	}
	n := wordsInView(text)
	if n <= s.ReplyWords {
		return nil, nil
	}
	// Not a bot with its legacy prompt, which was not told of this, nor an answer only to the owner's words
	// passed on, which the background reads.
	var checked bool
	if err := tx.QueryRow(ctx, `SELECT NOT legacy_prompt AND EXISTS (SELECT 1 FROM bot_messages WHERE turn_id = $1 AND role = 'user' AND origin_class = 'owner' AND copy_of_message_id IS NULL)
		FROM bots WHERE id = $2`, t.ID, t.BotID).Scan(&checked); err != nil || !checked {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET held_reply = $2, reply_held_at = $3 WHERE id = $1`, t.ID, text, now); err != nil {
		return nil, err
	}
	return &Error{Status: 422, Msg: fmt.Sprintf(hostclient.ReplySentBack+" %d words at once, and at most %d fit. Send it again now with `intelligence bot reply`: "+
		"the answer in one to three sentences, with any mistake of yours, who can wrongly get in or is locked out, what is unsafe or broken, and your question; then a line with only `Details`; then the rest. "+
		"If it is a draft to approve or a list they asked for, send it again as it is. The next one is posted whatever its length. If you send none, this one is posted", n, s.ReplyWords)}, nil
}

// wordsInView counts the words of a reply that the owner sees at once, but for quoted lines and blocks of
// code, which a draft comes in.
func wordsInView(text string) int {
	n, fence := 0, ""
	for line := range strings.Lines(InView(text)) {
		marks := fenceMarks(line)
		switch {
		case fence != "":
			if len(marks) >= len(fence) && marks[0] == fence[0] && strings.TrimSpace(line) == marks {
				fence = ""
			}
		case marks != "":
			fence = marks
		case !strings.HasPrefix(strings.TrimSpace(line), ">"):
			for _, w := range strings.Fields(line) {
				if hasWords(w) {
					n++
				}
			}
		}
	}
	return n
}

// postHeld posts each reply that was sent back replyHeldFor ago to a turn still running, whose bot goes on
// with something else.
func (e *Engine) postHeld(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT id::text, account_id FROM bot_turns WHERE status = 'running' AND NOT replied AND reply_held_at <= $1 LIMIT $2`,
		e.Store.now().Add(-replyHeldFor), engineBatch)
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
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			t, err := lockTurn(ctx, tx, x.Account, x.ID)
			if err != nil || t.Status != TurnRunning || !t.Held {
				return nil, err // it ended, or replied, since it was read
			}
			var text string
			if err := tx.QueryRow(ctx, `SELECT held_reply FROM bot_turns WHERE id = $1`, t.ID).Scan(&text); err != nil {
				return nil, err
			}
			m, err := postReplyTx(ctx, tx, t, text, false, now)
			if err != nil {
				return nil, err
			}
			if _, asks, ok := e.Store.replyAskTx(ctx, tx, t, text, now); ok {
				recordReplyTx(ctx, tx, t, pathHeld, m.ID, asks, false, now)
			}
			return nil, publish(ctx, tx, t.Account, t.BotID)
		}))
	}
	return errors.Join(errs...)
}
