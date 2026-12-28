package workflow

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// auditRelease records an act on k's releases in tx, the transaction that makes the change: when it cannot
// be recorded, the change is not made. Who acted comes with ctx, from the request.
func (e *Engine) auditRelease(ctx context.Context, tx pgx.Tx, k queueRepo, action string, summary map[string]any) error {
	return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: e.Now(), AccountID: audit.AccountID(k.account), Actor: audit.ActorFrom(ctx),
		Action: action, ObjectType: "merge_queue", ObjectID: k.repo, Result: audit.ResultDone, Summary: summary})
}
