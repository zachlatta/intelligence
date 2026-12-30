package fleet

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/plans"
	"github.com/zachlatta/intelligence/internal/usage"
)

// RecordUsage stores a host's read of its plans' usage, received at at: each login, each window's
// value as a run in usage_readings, which login the host uses, and how each read went.
func (r *Registry) RecordUsage(ctx context.Context, host string, rep usage.Report, at time.Time) error {
	collected := rep.CollectedAt
	if collected.IsZero() {
		collected = at
	}
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		for _, s := range rep.Sources {
			if s.Missing || s.Provider == "" {
				continue
			}
			note := ""
			if s.Gateway {
				note = GatewayNote
			}
			if err := setSource(ctx, tx, host, s.Provider, "", s.Error, note, nil, "", collected, at, time.Time{}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE usage_sources SET gateway = $3 WHERE host = $1 AND provider = $2 AND account = ''`,
				host, s.Provider, s.Gateway); err != nil {
				return err
			}
			if s.Gateway {
				if err := closeGatewayIncidents(ctx, tx, host, s, collected); err != nil {
					return err
				}
			}
			if s.Error != "" {
				continue
			}
			for _, a := range s.Accounts {
				if a.ID == "" {
					continue
				}
				if err := recordAccount(ctx, tx, host, s.Provider, a, collected, at); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// GatewayNote is a gateway-routed provider's row note (usage.Source.Gateway).
const GatewayNote = "on Intelligence's gateway: this host's own sign-in is not read"

// closeGatewayIncidents closes the open incidents on host's own logins for a provider its agents
// now reach through the gateway (resolved_by 'gateway'): the host no longer reads those sign-ins,
// so no reading would ever close them, and its agents no longer use them. Incidents on the leased
// broker logins it still reports are left to their readings.
func closeGatewayIncidents(ctx context.Context, tx pgx.Tx, host string, s usage.Source, at time.Time) error {
	leased := []string{}
	for _, a := range s.Accounts {
		leased = append(leased, a.ID)
	}
	_, err := tx.Exec(ctx, `UPDATE login_incidents SET resolved_at = $4, resolved_by = 'gateway',
		resolved_note = 'its agents run on Intelligence''s gateway, not this login'
		WHERE host = $1 AND provider = $2 AND resolved_at IS NULL AND login <> ALL($3::text[]) AND opened_at <= $4`,
		host, s.Provider, leased, at)
	return err
}

func setSource(ctx context.Context, tx pgx.Tx, host, provider, account, errMsg, note string, slot *int, authSource string, observed, at, expires time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO usage_sources (host, provider, account, ok, error, note, slot, auth_source, observed_at, received_at, login_expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (host, provider, account) DO UPDATE SET ok = EXCLUDED.ok, error = EXCLUDED.error, note = EXCLUDED.note,
		slot = EXCLUDED.slot,
		auth_source = CASE WHEN EXCLUDED.auth_source <> '' THEN EXCLUDED.auth_source ELSE usage_sources.auth_source END,
		observed_at = EXCLUDED.observed_at, received_at = EXCLUDED.received_at,
		login_expires_at = coalesce(EXCLUDED.login_expires_at, usage_sources.login_expires_at)`,
		host, provider, account, errMsg == "", errMsg, note, slot, authSource, nullTime(observed), at, nullTime(expires))
	return err
}

func recordAccount(ctx context.Context, tx pgx.Tx, host, provider string, a usage.Account, collected, at time.Time) error {
	obs := a.ObservedAt
	if obs.IsZero() {
		obs = collected
	}
	var slot *int
	if a.Slot > 0 {
		slot = &a.Slot
	}
	// The upsert also locks the login's row, so two hosts reading one login take turns.
	if _, err := tx.Exec(ctx, `INSERT INTO usage_accounts (provider, account, label, plan, slot, first_seen, last_seen)
		VALUES ($1, $2, $3, $4, $5, $6, $6)
		ON CONFLICT (provider, account) DO UPDATE SET
		label = CASE WHEN EXCLUDED.last_seen >= usage_accounts.last_seen AND EXCLUDED.label <> '' THEN EXCLUDED.label ELSE usage_accounts.label END,
		plan = CASE WHEN EXCLUDED.last_seen >= usage_accounts.last_seen AND EXCLUDED.plan <> '' THEN EXCLUDED.plan ELSE usage_accounts.plan END,
		slot = CASE WHEN EXCLUDED.last_seen >= usage_accounts.last_seen AND EXCLUDED.slot IS NOT NULL THEN EXCLUDED.slot ELSE usage_accounts.slot END,
		first_seen = least(usage_accounts.first_seen, EXCLUDED.first_seen),
		last_seen = greatest(usage_accounts.last_seen, EXCLUDED.last_seen)`,
		provider, a.ID, a.Label, a.Plan, slot, obs); err != nil {
		return err
	}
	var prevExpires *time.Time
	if err := tx.QueryRow(ctx, `SELECT login_expires_at FROM usage_sources WHERE host = $1 AND provider = $2 AND account = $3`,
		host, provider, a.ID).Scan(&prevExpires); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := setSource(ctx, tx, host, provider, a.ID, a.Error, a.Note, slot, a.AuthSource, obs, at, a.LoginExpiresAt); err != nil {
		return err
	}
	if err := noteLoginHealth(ctx, tx, host, provider, a.ID, a.AuthSource, a.Error, a.Active, obs, prevExpires, a.LoginExpiresAt); err != nil {
		return err
	}
	if a.Active {
		if err := markActive(ctx, tx, host, provider, a.ID, collected); err != nil {
			return err
		}
	}
	if a.Error != "" {
		return nil
	}
	for _, w := range a.Windows {
		if w.ID == "" {
			continue
		}
		if err := recordWindow(ctx, tx, provider, a.ID, w, obs); err != nil {
			return err
		}
	}
	return nil
}

// recordWindow extends the window's newest run when the value holds, or starts a new one.
func recordWindow(ctx context.Context, tx pgx.Tx, provider, account string, w usage.Window, obs time.Time) error {
	obs = obs.UTC().Truncate(time.Microsecond)
	var used float64
	var reset *time.Time
	var first, last time.Time
	err := tx.QueryRow(ctx, `SELECT used_pct, resets_at, first_observed, last_observed FROM usage_readings
		WHERE provider = $1 AND account = $2 AND window_id = $3 ORDER BY first_observed DESC LIMIT 1`,
		provider, account, w.ID).Scan(&used, &reset, &first, &last)
	var seconds *int
	if w.Seconds > 0 {
		seconds = &w.Seconds
	}
	newReset := nullTime(w.ResetsAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	case !obs.After(last):
		return nil // no newer than what is stored: another host's older cache, or a repeat
	case used == w.UsedPct && (sameTime(reset, newReset) || w.UsedPct == 0):
		// the same value; at 0% a moving reset is a window not yet started
		_, err := tx.Exec(ctx, `UPDATE usage_readings SET last_observed = $5, observations = observations + 1,
			resets_at = $6, window_seconds = coalesce($7, window_seconds)
			WHERE provider = $1 AND account = $2 AND window_id = $3 AND first_observed = $4`,
			provider, account, w.ID, first, obs, newReset, seconds)
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at,
		first_observed, last_observed) VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`,
		provider, account, w.ID, seconds, w.UsedPct, newReset, obs)
	return err
}

// markActive extends the host's current active-login run, or starts one when the login changed.
func markActive(ctx context.Context, tx pgx.Tx, host, provider, account string, at time.Time) error {
	at = at.UTC().Truncate(time.Microsecond)
	var cur string
	var since, until time.Time
	err := tx.QueryRow(ctx, `SELECT account, since, until FROM usage_active WHERE host = $1 AND provider = $2
		ORDER BY since DESC LIMIT 1`, host, provider).Scan(&cur, &since, &until)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	case !at.After(until):
		return nil
	case cur == account:
		_, err := tx.Exec(ctx, "UPDATE usage_active SET until = $4 WHERE host = $1 AND provider = $2 AND since = $3",
			host, provider, since, at)
		return err
	}
	_, err = tx.Exec(ctx, "INSERT INTO usage_active (host, provider, account, since, until) VALUES ($1, $2, $3, $4, $4) ON CONFLICT (host, provider, since) DO NOTHING",
		host, provider, account, at)
	return err
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// PlanHost, Plan, PlanWindow, and PlansView are aliases of the shared internal/plans types.
type (
	PlanHost   = plans.PlanHost
	Plan       = plans.Plan
	PlanWindow = plans.PlanWindow
	PlansView  = plans.View
)

// Plans is every enabled login's plan, in provider order, then cswap slot.
func (r *Registry) Plans(ctx context.Context) (PlansView, error) {
	return plans.List(ctx, r.p)
}

type Point struct {
	At   time.Time `json:"at"`
	Used float64   `json:"used"`
}

// Series is one login's window over time: each run in the range as a step (its first and last
// reading).
type Series struct {
	Provider string          `json:"provider"`
	Account  string          `json:"account"`
	Window   string          `json:"window"`
	Points   []Point         `json:"points"`
	Weekly   []WeeklyReading `json:"-"`
}

// WeeklyReading retains the run boundaries for distinguishing repeated
// observations from a single suspect value in the chart's pair of points.
type WeeklyReading struct {
	First, Last, Reset time.Time
	Used               float64
	Count              int
}

func (r *Registry) UsageHistory(ctx context.Context, since time.Time) ([]Series, error) {
	return r.PlanHistory(ctx, since, since)
}

// PlanHistory shares the chart read with a fixed lookback for weekly pace.
func (r *Registry) PlanHistory(ctx context.Context, since, weeklySince time.Time) ([]Series, error) {
	rows, err := r.p.Query(ctx, `SELECT provider, account, window_id, used_pct, first_observed, last_observed, resets_at, observations
		FROM usage_readings WHERE last_observed >= $1 OR (window_id='7d' AND last_observed >= $2)
		ORDER BY provider, account, window_id, first_observed`, since, weeklySince)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Series
	for rows.Next() {
		var prov, acct, win string
		var used float64
		var first, last time.Time
		var reset *time.Time
		var count int
		if err := rows.Scan(&prov, &acct, &win, &used, &first, &last, &reset, &count); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].Provider != prov || out[n-1].Account != acct || out[n-1].Window != win {
			out = append(out, Series{Provider: prov, Account: acct, Window: win})
		}
		s := &out[len(out)-1]
		if !last.Before(since) {
			s.Points = append(s.Points, Point{first.UTC(), used}, Point{last.UTC(), used})
		}
		if win == "7d" && !last.Before(weeklySince) {
			run := WeeklyReading{First: first, Last: last, Used: used, Count: count}
			if reset != nil {
				run.Reset = *reset
			}
			s.Weekly = append(s.Weekly, run)
		}
	}
	return out, rows.Err()
}

// Cycle is one week of a login: the most of it used.
type Cycle struct {
	Provider string    `json:"provider"`
	Account  string    `json:"account"`
	Window   string    `json:"window"`
	ResetsAt time.Time `json:"resetsAt"`
	Peak     float64   `json:"peak"`
}

// WeeklyPeaks is each login's weekly windows (7d and pools' /7d) seen since since, newest first.
func (r *Registry) WeeklyPeaks(ctx context.Context, since time.Time) ([]Cycle, error) {
	rows, err := r.p.Query(ctx, `SELECT provider, account, window_id, resets_at, peak_used_pct FROM usage_cycles
		WHERE (window_id = '7d' OR window_id LIKE '%/7d') AND last_observed >= $1
		ORDER BY resets_at DESC, provider, account, window_id`, since)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Cycle, error) {
		var c Cycle
		err := row.Scan(&c.Provider, &c.Account, &c.Window, &c.ResetsAt, &c.Peak)
		c.ResetsAt = c.ResetsAt.UTC()
		return c, err
	})
}
