package devbox

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

const (
	// endedByOwner is devbox_instances.delete_reason of a box that its owner ended (RequestEnd).
	endedByOwner = "manual"
	// ownerEndSave is how long the runs' work may take to be saved off a box that its owner ends. Unlike at a
	// cap, no limit is near, so there is time to try a save again.
	ownerEndSave = 15 * time.Minute
)

// RequestEnd ends one of the account's boxes, named by its id or host name, for its owner. It takes nothing new
// from now on. The next ticks save the work of each run on it, move the runs to the account's own hosts, upload
// the box's sessions, and wipe and return it. Asked again, it goes on. ErrDevboxNotActive when it is not up yet
// or already on its way out for another reason. One that its provider would not sell, and that would be ordered
// again by itself (orderAgain), is not.
func (r *Reconciler) RequestEnd(ctx context.Context, accountID int64, by, idOrHost string) (Instance, error) {
	inst := Instance{AccountID: accountID}
	err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		id, host, state, _, err := lookupDevboxTx(ctx, tx, accountID, idOrHost)
		if err != nil {
			return err
		}
		inst.ID, inst.HostName, inst.State = id, host, state
		var asked, ending, waits bool
		if err := tx.QueryRow(ctx, `SELECT end_requested_at IS NOT NULL, final_upload_started_at IS NOT NULL OR evacuation_started_at IS NOT NULL, not_sold_at IS NOT NULL
			FROM devbox_instances WHERE id = $1`, id).Scan(&asked, &ending, &waits); err != nil {
			return err
		}
		recorded := func(now time.Time) error {
			return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: now, AccountID: audit.AccountID(accountID), Action: "devbox.end",
				ObjectType: "devbox", ObjectID: id, Summary: map[string]any{"host": host, "by": by}})
		}
		switch {
		case state == "failed" && waits:
			if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET not_sold_at = NULL, end_requested_at = $2 WHERE id = $1`, id, r.now()); err != nil {
				return err
			}
			return recorded(r.now())
		case asked:
			return nil
		case ending || state != "verifying" && state != "ready" && state != "draining":
			return ErrDevboxNotActive
		}
		now := r.now()
		inst.State = "draining"
		if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET end_requested_at = $2, state = 'draining' WHERE id = $1`, id, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE hosts SET draining = true WHERE name = $1`, host); err != nil {
			return err
		}
		return recorded(now)
	})
	return inst, err
}
