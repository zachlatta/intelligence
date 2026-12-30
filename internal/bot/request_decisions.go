package bot

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// RequestDecision is what a turn says of the request of message ID.
type RequestDecision struct {
	ID      int64  `json:"id"`
	Op      string `json:"op"`
	Why     string `json:"why"`
	Answer  int64  `json:"answer,omitempty"`  // the bot's message that answers it, of an op that takes one
	Carrier string `json:"carrier,omitempty"` // the live bot that takes it, of an op that takes one
	Old     bool   `json:"old,omitempty"`     // touch the request only if it is an old one whose end is unknown
}

func (in RequestDecision) checkClose() error {
	if in.ID <= 0 || in.Why == "" || len(in.Why) > 1000 || in.Answer != 0 || in.Carrier != "" {
		return bad("give done or drop, a positive message id and a reason of up to 1000 bytes")
	}
	return nil
}

// DecideRequest records a decision of the running carrier, or of any bot
// about an old request (oldRequestOps), including the turn that made it.
// Neither the account nor the bot comes from the body. already says that
// the same decision about an old request took effect before.
func (s *Store) DecideRequest(ctx context.Context, account int64, host, turn string, in RequestDecision) (already bool, err error) {
	in.Why, in.Carrier = hidePairing(strings.TrimSpace(in.Why)), strings.TrimSpace(in.Carrier)
	op, old := oldRequestOps[in.Op]
	carriers := in.Op == "done" || in.Op == "drop"
	switch {
	case old:
		err = op.check(in)
	case in.Old:
		err = bad("%q does not settle an old request: only %s does", in.Op, oldRequestOpNames())
	case carriers:
		err = in.checkClose()
	default:
		err = bad("there is no request command %q", in.Op)
	}
	if err != nil {
		return false, err
	}
	_, err = s.outwardTurn(ctx, account, host, turn, func(tx pgx.Tx, t *Turn, now time.Time) error {
		if old {
			var handled bool
			var err error
			if handled, already, err = settleOldRequestTx(ctx, tx, account, t.ID, op, in, now); err != nil || handled {
				return err
			}
		}
		state := "done"
		if in.Op == "drop" {
			state = "dropped"
		}
		return decideRequestTx(ctx, tx, account, in.ID, t.BotID, state, "bot", t.ID, in.Why, now)
	})
	return already, err
}

// SeeRequestDrop records the owner's Got it without changing the
// carrier's decision or removing the explanation from the chat.
func (s *Store) SeeRequestDrop(ctx context.Context, account int64, ref string, id int64) error {
	tag, err := s.DB.Exec(ctx, `UPDATE bot_requests r SET drop_seen_at=coalesce(drop_seen_at,$4)
    FROM bots b WHERE r.asked_message_id=$1 AND r.account_id=$2 AND r.show_drop
      AND b.id=r.bot_id AND (b.id::text=$3 OR b.slug=$3 AND b.deleted_at IS NULL)`, id, account, ref, s.now())
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// DismissRequest is Never mind on Still open. It withdraws the request,
// without canceling a workflow or another bot's turn on the owner's behalf.
func (s *Store) DismissRequest(ctx context.Context, account int64, ref string, id int64) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var b Bot
		var err error
		if uuidRe.MatchString(ref) {
			// A live helper can still be carrying an archived bot's request.
			b, _, err = loadBotAnyTx(ctx, tx, account, ref)
		} else {
			b, err = loadBot(ctx, tx, account, ref, true)
		}
		if err != nil {
			return err
		}
		if err := decideRequestTx(ctx, tx, account, id, b.ID, "dropped", "owner", strconv.FormatInt(account, 10), "Never mind", s.now()); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
}

func decideRequestTx(ctx context.Context, tx pgx.Tx, account, id int64, botID, state, kind, evidence, why string, now time.Time) error {
	var current string
	const match = ` FROM bot_requests WHERE asked_message_id=$1 AND account_id=$2
 AND CASE WHEN $4::text='owner' THEN bot_id ELSE carrier_bot_id END=$3::uuid`
	err := tx.QueryRow(ctx, `SELECT state`+match+` FOR UPDATE SKIP LOCKED`, id, account, botID, kind).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1`+match+`)`, id, account, botID, kind).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return conflict("the request is busy, try again")
		}
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if current != "open" {
		return conflict("request %d is %s", id, current)
	}
	// A pending repeat prevents an explicit done from hiding remaining
	// work. Never mind and a reasoned drop still take precedence.
	if state == "done" {
		var repeated bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.bot_request_facts_for(ARRAY[$1::bigint])
 WHERE repeat_id IS NOT NULL)`, id).Scan(&repeated); err != nil {
			return err
		}
		if repeated {
			return conflict("request %d was sent again", id)
		}
	}
	if err := takeMessagesTx(ctx, tx, "", id, now); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_requests SET state=$2,ended_by_kind=$3,ended_by_id=$4,why=$5,ended_at=$6
 WHERE asked_message_id=$1`, id, state, kind, evidence, why, now)
	return err
}

func requestLockError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "55P03" {
		return conflict("a request or follow-up is busy, try again")
	}
	return err
}

// Take either one message or the entire input of a turn before withdrawing
// or moving it. A steer callback locks the message first. Never wait for
// it with the turn or request locked. Detach even an in-flight command so
// its late callback cannot reassign the input after this transaction.
func takeMessagesTx(ctx context.Context, tx pgx.Tx, turn string, id int64, now time.Time) error {
	_, err := tx.Exec(ctx, `WITH taken AS MATERIALIZED (
 SELECT id,steer_command_id,steered_at FROM bot_messages
 WHERE role='user' AND (turn_id=nullif($1,'')::uuid OR id=$2)
 FOR UPDATE NOWAIT
), pending AS MATERIALIZED (
 SELECT id,steer_command_id FROM taken WHERE steer_command_id IS NOT NULL AND steered_at IS NULL
), expired AS (
 UPDATE commands SET status='expired',finished_at=$3 WHERE id IN (
   SELECT id FROM commands WHERE id IN (SELECT steer_command_id FROM pending)
   -- A starting turn shares its start with all pending follow-ups.
   -- Only a send contains the withdrawn text.
   AND kind='send_message' AND status='queued' AND sent_at IS NULL FOR UPDATE NOWAIT)
)
UPDATE bot_messages SET steer_command_id=NULL WHERE id IN (SELECT id FROM pending)`, turn, id, now)
	return requestLockError(err)
}
