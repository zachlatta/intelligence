package bot

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// An old request is one from before requests were kept whose end no link
// shows: historical and unknown. Any bot of the account that has read one
// settles it from its own turn, as its reader is not always its carrier.
// Each way to settle one is a file of its own that adds itself to
// oldRequestOps (request_settle_<op>.go).
type oldRequestOp struct {
	check func(in RequestDecision) error
	// already reports whether in took effect on r before.
	already func(r oldRequest, in RequestDecision) bool
	// settle writes the decision on the row, which is locked, old and unknown.
	settle func(ctx context.Context, tx pgx.Tx, s settling) error
}

var oldRequestOps = map[string]oldRequestOp{}

func addOldRequestOp(name string, op oldRequestOp) bool {
	oldRequestOps[name] = op
	return true
}

// settling is one decision under way: of which account, turn and request.
type settling struct {
	account int64
	turn    string
	in      RequestDecision
	askedAt time.Time
	now     time.Time
}

// oldRequest is the row of a request, as far as settling it needs.
type oldRequest struct {
	state, kind, evidence string
	historical, settled   bool
	opened, openedSlug    string // the bot it was opened again with, and its slug unless a live bot has that since
	askedAt               time.Time
}

func (r oldRequest) unknown() bool { return r.historical && r.state == "unknown" }

// closedAs: a turn settled the request with this end.
func (r oldRequest) closedAs(kind string) bool {
	return r.settled && r.opened == "" && r.state == "done" && r.kind == kind
}

func readOldRequestTx(ctx context.Context, tx pgx.Tx, account, id int64, lock string) (r oldRequest, err error) {
	err = tx.QueryRow(ctx, `SELECT r.state,coalesce(r.ended_by_kind,''),coalesce(r.ended_by_id,''),r.historical,r.settled_at IS NOT NULL,
 coalesce(r.opened_carrier_bot_id::text,''),coalesce((SELECT b.slug FROM bots b WHERE b.id=r.opened_carrier_bot_id
   AND NOT EXISTS (SELECT 1 FROM bots n WHERE n.account_id=b.account_id AND n.slug=b.slug AND n.deleted_at IS NULL AND n.id<>b.id)),''),r.asked_at
 FROM bot_requests r WHERE r.asked_message_id=$1 AND r.account_id=$2`+lock, id, account).
		Scan(&r.state, &r.kind, &r.evidence, &r.historical, &r.settled, &r.opened, &r.openedSlug, &r.askedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return r, err
}

// settleOldRequestTx settles an old request. handled is false for what only
// its carrier may decide: a done that no list sent, on any other request.
func settleOldRequestTx(ctx context.Context, tx pgx.Tx, account int64, turn string, op oldRequestOp, in RequestDecision, now time.Time) (handled, already bool, err error) {
	r, err := readOldRequestTx(ctx, tx, account, in.ID, "")
	if err != nil {
		return true, false, err
	}
	if in.Op == "done" && !in.Old && !r.unknown() && !op.already(r, in) {
		return false, false, nil
	}
	// Two turns can settle it at once. Never wait with a turn locked.
	r, err = readOldRequestTx(ctx, tx, account, in.ID, " FOR UPDATE OF r SKIP LOCKED")
	switch {
	case errors.Is(err, ErrNotFound):
		return true, false, conflict("the request is busy, try again")
	case err != nil:
		return true, false, err
	case op.already(r, in):
		return true, true, nil
	case !r.unknown():
		return true, false, conflict("request %d is %s: only an old one whose end is unknown can be settled", in.ID, r.state)
	}
	return true, false, op.settle(ctx, tx, settling{account: account, turn: turn, in: in, askedAt: r.askedAt, now: now})
}

// closeOldRequestTx ends the request as done, by kind and evidence at time at.
func closeOldRequestTx(ctx context.Context, tx pgx.Tx, s settling, kind, evidence string, at time.Time, why string) error {
	if err := takeMessagesTx(ctx, tx, "", s.in.ID, s.now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_requests SET state='done',ended_by_kind=$2,ended_by_id=$3,ended_at=$4,why=$5,
 settled_by_turn_id=$6,settled_at=$7,settled_why=$5,opened_carrier_bot_id=NULL WHERE asked_message_id=$1`, s.in.ID, kind, evidence, at, why, s.turn, s.now)
	return err
}

// oldRequestOpNames are the ways to settle an old request, in words.
func oldRequestOpNames() string {
	return strings.Join(slices.Sorted(maps.Keys(oldRequestOps)), ", ")
}

// openedSince is that a bot opened request q again at or after the time that
// follows it: what ended by then is no news of the request, and none of its work.
const openedSince = `q.opened_carrier_bot_id IS NOT NULL AND q.settled_at>=`

// holdOldRequestTx keeps request asked as it is until tx ends, if it is one
// that a bot can open again, or reports false when it is busy.
func holdOldRequestTx(ctx context.Context, tx pgx.Tx, asked int64) (ok bool, err error) {
	err = tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM bot_requests WHERE asked_message_id=$1 AND historical)
 = (SELECT count(*) FROM (SELECT 1 FROM bot_requests WHERE asked_message_id=$1 AND historical FOR UPDATE SKIP LOCKED) held)`, asked).Scan(&ok)
	return ok, err
}

// openedSinceTx reports whether that is so of request asked since turn ended.
// A turn that still runs is work on it, and no turn ("") is none.
func openedSinceTx(ctx context.Context, tx pgx.Tx, asked int64, turn string) (opened bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_requests q LEFT JOIN bot_turns t ON t.id=nullif($2,'')::uuid
 WHERE q.asked_message_id=$1 AND `+openedSince+`CASE WHEN t.id IS NULL THEN '-infinity' ELSE t.finished_at END)`, asked, turn).Scan(&opened)
	return opened, err
}
