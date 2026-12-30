package bot

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// done of an old request: its message asked for nothing. It is the carrier's
// command too, for a request that is open (decideRequestTx).
var _ = addOldRequestOp("done", oldRequestOp{
	check:   RequestDecision.checkClose,
	already: func(r oldRequest, _ RequestDecision) bool { return r.closedAs("bot") },
	settle: func(ctx context.Context, tx pgx.Tx, s settling) error {
		return closeOldRequestTx(ctx, tx, s, "bot", s.turn, s.now, s.in.Why)
	},
})
