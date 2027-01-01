package devbox

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/settings"
)

const (
	// MaxMaxActive is the most boxes at once an owner may save: more is no one's intent.
	MaxMaxActive = settings.MaxActiveDevboxes
	// LargeRaiseActive is when raising the count is asked about once more, beside LargeRaiseFactor:
	// by this many boxes.
	LargeRaiseActive = 5
)

// LargeActiveRaiseError is returned when many more boxes at once would be allowed and no one
// confirmed it: nothing is saved.
type LargeActiveRaiseError struct{ From, To int }

func (e *LargeActiveRaiseError) Error() string {
	return fmt.Sprintf("this raises the limit from %d to %d devboxes at once: confirm it to save", e.From, e.To)
}

// ActiveBoxes is how many of the account's boxes count against MaxActive now: running, being set up
// or draining.
func (r *Reconciler) ActiveBoxes(ctx context.Context, accountID int64) (int, error) {
	return activeBoxes(ctx, r.DB, accountID)
}

func activeBoxes(ctx context.Context, q queryRunner, accountID int64) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*)::int FROM devbox_instances
		WHERE account_id = $1 AND state IN ('provisioning', 'bootstrapping', 'verifying', 'ready', 'draining')`, accountID).Scan(&n)
	return n, err
}

func (l SpendLimits) checkActive(ctx context.Context, q queryRunner, accountID int64) error {
	n, err := activeBoxes(ctx, q, accountID)
	if err != nil {
		return err
	}
	if n >= l.MaxActive {
		return fmt.Errorf("%w (%d now, at most %d: Settings)", ErrMaxActiveBoxes, n, l.MaxActive)
	}
	return nil
}

// SaveMaxActive saves how many boxes the account may have active at once, or with a nil n clears
// it, so the server's count applies. A large raise (LargeRaiseFactor, LargeRaiseActive) not
// confirmed is a LargeActiveRaiseError. by names who made it. Every check reads the count again, so
// it applies to the next proposal and approval; it orders nothing, and stops no running box.
//
// The change is recorded in audit as spending_limit.update or .clear, not as the settings.changed of the limits
// in dollars; devbox_spend_limit_history has both.
func (r *Reconciler) SaveMaxActive(ctx context.Context, accountID int64, by string, n *int, confirmed bool) (SpendLimits, error) {
	if n != nil && (*n < 1 || *n > MaxMaxActive) {
		return SpendLimits{}, fmt.Errorf("%w: give a whole number from 1 to %d, or clear it for the server's value", ErrInvalidLimit, MaxMaxActive)
	}
	var after SpendLimits
	err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		// The per-account lock approvals take: each sees the count from before this or after it.
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		l, err := r.spendLimits(ctx, tx, accountID)
		if err != nil {
			return err
		}
		old, from, to := l.SavedMaxActive, l.MaxActive, orServer(n, l.ServerMaxActive)
		l.SavedMaxActive, l.MaxActive = n, to
		after = l
		if (old == nil) == (n == nil) && from == to {
			return nil
		}
		if !confirmed && (to >= from*LargeRaiseFactor || to-from >= LargeRaiseActive) {
			return &LargeActiveRaiseError{From: from, To: to}
		}
		now := r.now()
		if err := settings.PutField(ctx, tx, accountID, l.saved(), "max_active", by, now); err != nil {
			return err
		}
		action := "spending_limit.update"
		if n == nil {
			action = "spending_limit.clear"
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(accountID),
			Action:     action,
			ObjectType: "spending_limit",
			ObjectID:   "devbox_max_active",
			Summary: map[string]any{
				"limit":        "active",
				"before":       map[string]any{"count": old, "in_force_count": from},
				"after":        map[string]any{"count": n, "in_force_count": to},
				"server_count": l.ServerMaxActive,
			},
		}); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.DevboxTopic(accountID))
		return err
	})
	if err != nil {
		return SpendLimits{}, err
	}
	return after, nil
}
