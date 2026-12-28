package devbox

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// LimitName is one of an account's two devbox spend limits.
type LimitName string

const (
	LimitMonthly LimitName = "monthly" // what all its devboxes may cost in a UTC month
	LimitBox     LimitName = "box"     // what one devbox may cost before it is torn down
)

const (
	// LargeRaiseFactor and LargeRaiseUSD are when raising a limit is asked about once more: to this
	// many times the limit in force, or by this many dollars.
	LargeRaiseFactor = 5
	LargeRaiseUSD    = 500.0
	// maxLimitUSD refuses an amount no one means.
	maxLimitUSD = 1_000_000.0
)

// ErrInvalidLimit is returned when a spend limit is not an amount of dollars one can have.
var ErrInvalidLimit = errors.New("invalid devbox spend limit")

// LargeRaiseError is returned when a limit would rise a lot and no one confirmed it: nothing is saved.
type LargeRaiseError struct{ FromUSD, ToUSD float64 }

func (e *LargeRaiseError) Error() string {
	return fmt.Sprintf("this raises the limit from $%.2f to $%.2f: confirm it to save", e.FromUSD, e.ToUSD)
}

// SpendLimits are an account's devbox limits: MonthlyUSD, BoxUSD and MaxActive (boxes at once) are in
// force, each the one its owner saved (devbox_spend_limits) or else the server's.
type SpendLimits struct {
	MonthlyUSD       float64  `json:"monthlyUsd"`
	BoxUSD           float64  `json:"boxUsd"`
	SavedMonthlyUSD  *float64 `json:"savedMonthlyUsd"`
	SavedBoxUSD      *float64 `json:"savedBoxUsd"`
	ServerMonthlyUSD float64  `json:"serverMonthlyUsd"`
	ServerBoxUSD     float64  `json:"serverBoxUsd"`
	MaxActive        int      `json:"maxActive"`
	SavedMaxActive   *int     `json:"savedMaxActive"`
	ServerMaxActive  int      `json:"serverMaxActive"`
	AutoApprove      bool     `json:"autoApprove"`
}

// maxCap is the most one box may be given. A saved limit per box is a ceiling. The server's is only
// the default cap, which a person who asks for a dearer box goes over (Detector.propose); the
// monthly limit bounds a box either way.
func (l SpendLimits) maxCap() float64 {
	if l.SavedBoxUSD != nil {
		return min(l.BoxUSD, l.MonthlyUSD)
	}
	return l.MonthlyUSD
}

// capFor is the spend cap a new box gets when asked is wanted (0: the default).
func (l SpendLimits) capFor(asked float64) float64 {
	if asked <= 0 {
		asked = l.BoxUSD
	}
	return min(asked, l.maxCap())
}

func (l SpendLimits) checkMonth(spent float64) error {
	if spent >= l.MonthlyUSD {
		return fmt.Errorf("%w ($%.2f / $%.2f)", ErrMonthlyBudgetExceeded, spent, l.MonthlyUSD)
	}
	return nil
}

// SpendLimits reads the account's limits. Every check reads them again, so a saved one applies to
// the next proposal, approval, order and alert with no restart.
func (r *Reconciler) SpendLimits(ctx context.Context, accountID int64) (SpendLimits, error) {
	return r.spendLimits(ctx, r.DB, accountID)
}

func (r *Reconciler) spendLimits(ctx context.Context, q queryRunner, accountID int64) (SpendLimits, error) {
	l := SpendLimits{ServerMonthlyUSD: orDefault(r.MonthlyBudgetUSD, DefaultMonthlyBudgetUSD), ServerBoxUSD: orDefault(r.BoxSpendCapUSD, DefaultBoxSpendCapUSD),
		ServerMaxActive: orDefault(r.MaxActiveBoxes, DefaultMaxActiveBoxes)}
	err := q.QueryRow(ctx, `SELECT monthly_usd, box_usd, max_active, auto_approve FROM devbox_spend_limits WHERE account_id = $1`, accountID).
		Scan(&l.SavedMonthlyUSD, &l.SavedBoxUSD, &l.SavedMaxActive, &l.AutoApprove)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return SpendLimits{}, err
	}
	l.MonthlyUSD, l.BoxUSD = orServer(l.SavedMonthlyUSD, l.ServerMonthlyUSD), orServer(l.SavedBoxUSD, l.ServerBoxUSD)
	l.MaxActive = orServer(l.SavedMaxActive, l.ServerMaxActive)
	return l, nil
}

func orServer[T int | float64](saved *T, server T) T {
	if saved != nil {
		return *saved
	}
	return server
}

func checkLimitUSD(usd float64) error {
	switch {
	case math.IsNaN(usd) || usd < 0.01:
		return fmt.Errorf("%w: give an amount above $0, or clear it for the server's value", ErrInvalidLimit)
	case usd > maxLimitUSD:
		return fmt.Errorf("%w: at most $%.0f", ErrInvalidLimit, maxLimitUSD)
	case math.Abs(usd*100-math.Round(usd*100)) > 1e-6:
		return fmt.Errorf("%w: give whole cents", ErrInvalidLimit)
	}
	return nil
}

// SaveSpendLimit saves one of the account's limits, or with a nil usd clears it, so the server's
// value applies. A large raise (LargeRaiseFactor, LargeRaiseUSD) not confirmed is a LargeRaiseError.
// It records the change in devbox_spend_limit_changes; by names who made it. A running box keeps
// the cap it was ordered with, so lowering a limit never stops one.
func (r *Reconciler) SaveSpendLimit(ctx context.Context, accountID int64, by string, name LimitName, usd *float64, confirmed bool) (SpendLimits, error) {
	if name != LimitMonthly && name != LimitBox {
		return SpendLimits{}, fmt.Errorf("%w: there is no limit %q", ErrInvalidLimit, name)
	}
	if usd != nil {
		if err := checkLimitUSD(*usd); err != nil {
			return SpendLimits{}, err
		}
	}
	var after SpendLimits
	err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		// The per-account lock approvals and orders take: each sees the limits from before this or after it.
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		l, err := r.spendLimits(ctx, tx, accountID)
		if err != nil {
			return err
		}
		saved, inForce, server := &l.SavedMonthlyUSD, &l.MonthlyUSD, l.ServerMonthlyUSD
		if name == LimitBox {
			saved, inForce, server = &l.SavedBoxUSD, &l.BoxUSD, l.ServerBoxUSD
		}
		old, from, to := *saved, *inForce, orServer(usd, server)
		*saved, *inForce = usd, to
		after = l
		if (old == nil) == (usd == nil) && orServer(old, 0) == orServer(usd, 0) {
			return nil
		}
		if !confirmed && (to >= from*LargeRaiseFactor || to-from >= LargeRaiseUSD) {
			return &LargeRaiseError{FromUSD: from, ToUSD: to}
		}
		now := r.now()
		if _, err := tx.Exec(ctx, `INSERT INTO devbox_spend_limits (account_id, monthly_usd, box_usd, updated_at, updated_by)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (account_id) DO UPDATE SET monthly_usd = $2, box_usd = $3, updated_at = $4, updated_by = $5`,
			accountID, l.SavedMonthlyUSD, l.SavedBoxUSD, now, by); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO devbox_spend_limit_changes (account_id, limit_name, old_usd, new_usd, server_usd, changed_by, changed_at, caller)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, accountID, string(name), old, usd, server, by, now, audit.Caller(ctx)); err != nil {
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

// SaveAutoApprove enables or disables guarded auto-approve for burst devbox proposals of
// accountID. Default is off (false). Every change is recorded in audit_events.
func (r *Reconciler) SaveAutoApprove(ctx context.Context, accountID int64, by string, enabled bool) (SpendLimits, error) {
	var after SpendLimits
	err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		l, err := r.spendLimits(ctx, tx, accountID)
		if err != nil {
			return err
		}
		old := l.AutoApprove
		l.AutoApprove = enabled
		after = l
		if old == enabled {
			return nil
		}
		now := r.now()
		if _, err := tx.Exec(ctx, `INSERT INTO devbox_spend_limits (account_id, auto_approve, updated_at, updated_by)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (account_id) DO UPDATE SET auto_approve = $2, updated_at = $3, updated_by = $4`,
			accountID, enabled, now, by); err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(accountID),
			Action:     "spending_limit.update",
			ObjectType: "spending_limit",
			ObjectID:   "devbox_auto_approve",
			Summary: map[string]any{
				"limit":  "auto_approve",
				"before": map[string]any{"auto_approve": old},
				"after":  map[string]any{"auto_approve": enabled},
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

// publishServerLimitsTx writes the server's own limits where SQL can read them
// (devbox_spend_limit_server), when they differ from what is there.
func (r *Reconciler) publishServerLimitsTx(ctx context.Context, tx pgx.Tx, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO devbox_spend_limit_server AS s (monthly_usd, box_usd, updated_at, max_active) VALUES ($1, $2, $3, $4)
		ON CONFLICT (only_row) DO UPDATE SET monthly_usd = $1, box_usd = $2, updated_at = $3, max_active = $4
		WHERE (s.monthly_usd, s.box_usd, s.max_active) IS DISTINCT FROM ($1, $2, $4)`,
		orDefault(r.MonthlyBudgetUSD, DefaultMonthlyBudgetUSD), orDefault(r.BoxSpendCapUSD, DefaultBoxSpendCapUSD), now, orDefault(r.MaxActiveBoxes, DefaultMaxActiveBoxes))
	return err
}
