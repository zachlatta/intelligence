package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// link of an old request: the bot's message that answered it.
var _ = addOldRequestOp("link", oldRequestOp{
	check: func(in RequestDecision) error {
		if in.ID <= 0 || in.Answer <= 0 || len(in.Why) > 1000 || in.Carrier != "" {
			return bad("link needs a positive message id, --answer <message id> and at most 1000 bytes of reason")
		}
		return nil
	},
	already: func(r oldRequest, in RequestDecision) bool {
		return r.closedAs("answer") && r.evidence == strconv.FormatInt(in.Answer, 10)
	},
	settle: func(ctx context.Context, tx pgx.Tx, s settling) error {
		at, err := answerAtTx(ctx, tx, s)
		if err != nil {
			return err
		}
		id := strconv.FormatInt(s.in.Answer, 10)
		return closeOldRequestTx(ctx, tx, s, "answer", id, at, cmp.Or(s.in.Why, "Answered in message #"+id))
	},
})

// answerAtTx is when the message named as the answer was written. It must
// be one the owner can have read as such: a bot's own words, later than the
// request by number and by time, in a main chat or a thread the owner has
// written in.
func answerAtTx(ctx context.Context, tx pgx.Tx, s settling) (at time.Time, err error) {
	var bots, ack, seen bool
	id := s.in.Answer
	err = tx.QueryRow(ctx, `SELECT m.role='bot' AND m.author<>'goal-engine',m.ack,m.created_at,
 h.is_default OR EXISTS (SELECT 1 FROM bot_messages o WHERE o.thread_id=m.thread_id AND o.role='user'
   AND o.origin_class='owner' AND o.copy_of_message_id IS NULL)
 FROM bot_messages m JOIN bot_threads h ON h.id=m.thread_id WHERE m.id=$1 AND m.account_id=$2`, id, s.account).Scan(&bots, &ack, &at, &seen)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return at, &Error{Status: 404, Msg: fmt.Sprintf("there is no message %d", id)}
	case err != nil:
		return at, err
	case !bots:
		return at, bad("message %d is not a bot's answer", id)
	case ack:
		return at, bad("message %d is an acknowledgment, not an answer", id)
	case id < s.in.ID || !at.After(s.askedAt):
		return at, bad("message %d is not newer than the request", id)
	case !seen:
		return at, bad("message %d is in a thread the owner has not written in, and no bot's main chat", id)
	}
	return at, nil
}
