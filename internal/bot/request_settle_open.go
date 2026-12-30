package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// open of an old request: it still needs an end, and a live bot takes it.
var _ = addOldRequestOp("open", oldRequestOp{
	check: func(in RequestDecision) error {
		if in.ID <= 0 || in.Carrier == "" || in.Why == "" || len(in.Why) > 1000 || in.Answer != 0 {
			return bad("open needs a positive message id, --carrier <slug> and a reason of up to 1000 bytes")
		}
		return nil
	},
	// One opened with that bot can have ended since, or the bot can be archived: no reason to open it again. An id
	// names the bot for good. A short name does until the bot comes back from the archive under another.
	already: func(r oldRequest, in RequestDecision) bool {
		return r.settled && r.opened != "" && r.state != "unknown" && (strings.EqualFold(in.Carrier, r.opened) || in.Carrier == r.openedSlug)
	},
	settle: openOldRequestTx,
})

// openOldRequestTx gives the request to the bot named. The rule of the facts
// keeps it there (bot_request_facts_for), unless another bot is at work on
// it: then only that one can carry it. The bot is not locked, as an archive
// can hold it and wait for our turn. One archived just after is as one
// archived later: the next pass finds another carrier.
func openOldRequestTx(ctx context.Context, tx pgx.Tx, s settling) error {
	b, err := loadBot(ctx, tx, s.account, s.in.Carrier, false)
	if errors.Is(err, ErrNotFound) {
		return &Error{Status: 404, Msg: fmt.Sprintf("there is no live bot %q", s.in.Carrier)}
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_requests SET state='open',carrier_bot_id=$2,opened_carrier_bot_id=$2,
 settled_by_turn_id=$3,settled_at=$4,settled_why=$5 WHERE asked_message_id=$1`, s.in.ID, b.ID, s.turn, s.now, s.in.Why); err != nil {
		return err
	}
	var at, slug string
	if err := tx.QueryRow(ctx, `SELECT b.id::text,b.slug FROM public.bot_request_facts_for(ARRAY[$1::bigint],false) f
 JOIN bots b ON b.id=f.carrier_bot_id`, s.in.ID).Scan(&at, &slug); err != nil {
		return err
	}
	if at != b.ID {
		return conflict("%s is at work on request %d: open it with --carrier %s", slug, s.in.ID, slug)
	}
	return nil
}
