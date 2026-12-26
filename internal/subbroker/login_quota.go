package subbroker

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// loginReadingFor is how long a login's quota headers stand without a new response, as usage_current.stale has it.
const loginReadingFor = 15 * time.Minute

// LoginQuota is what routing knows of one broker login, for people and bots to read; Quota ranks logins. It holds no token.
type LoginQuota struct {
	Login        string
	Enabled      bool
	NeedsSignIn  bool
	CoolingUntil time.Time // zero: not cooling
	Windows      []LoginWindow
}

// LoginWindow is a quota window's newest reading.
type LoginWindow struct {
	ID         string
	UsedPct    float64
	ResetsAt   time.Time // zero: not known
	ObservedAt time.Time
	Stale      bool // too old to say what is used now, or of a window that has reset since
}

// Querier is a pool or a transaction.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// LoginQuotas are account's logins for provider with what the gateway's Router reads of them: cooling and the newest
// quota headers (gateway_login_state), and usage_pace. A window the headers and usage_pace both have is
// usage_pace's: the gateway writes the headers' week there with its own time, while last_seen_at also moves
// with a response that had no quota headers. Only the 5h window, which it does not write, is the headers' when
// usage_pace has none that is fresh.
func LoginQuotas(ctx context.Context, q Querier, account int64, provider string, now time.Time) ([]LoginQuota, error) {
	rows, err := q.Query(ctx, `SELECT l.login, l.enabled, l.status = 'needs_enroll', st.cooling_until, coalesce(st.last_headers, '{}'::jsonb), st.last_seen_at
		FROM broker_provider_logins l LEFT JOIN gateway_login_state st ON st.login_id = l.id
		WHERE l.account_id = $1 AND l.provider = $2 ORDER BY l.enabled DESC, l.login, l.id`, account, provider)
	if err != nil {
		return nil, err
	}
	var out []LoginQuota
	var l LoginQuota
	var cooling, seen *time.Time
	var raw []byte
	headers := map[string][]LoginWindow{}
	if _, err := pgx.ForEachRow(rows, []any{&l.Login, &l.Enabled, &l.NeedsSignIn, &cooling, &raw, &seen}, func() error {
		l.CoolingUntil = time.Time{}
		if cooling != nil && cooling.After(now) {
			l.CoolingUntil = *cooling
		}
		var h map[string]string
		_ = json.Unmarshal(raw, &h) // quota headers are strings; anything else is ignored
		if seen != nil {
			for id, w := range headerWindows(provider, h, now) {
				headers[l.Login] = append(headers[l.Login], LoginWindow{ID: id, UsedPct: 100 - w.left, ResetsAt: w.resetsAt, ObservedAt: *seen,
					Stale: now.Sub(*seen) > loginReadingFor || w.passed})
			}
			slices.SortFunc(headers[l.Login], func(a, b LoginWindow) int { return strings.Compare(a.ID, b.ID) })
		}
		out = append(out, l)
		return nil
	}); err != nil || len(out) == 0 {
		return nil, err
	}
	logins := make([]string, len(out))
	for i := range out {
		logins[i] = out[i].Login
	}
	rows, err = q.Query(ctx, `SELECT account, window_id, used_pct::double precision, resets_at, last_observed, stale FROM usage_pace
		WHERE provider = $1 AND account = ANY($2) ORDER BY window_seconds DESC, window_id`, provider, logins)
	if err != nil {
		return nil, err
	}
	paced := map[string][]LoginWindow{}
	var login string
	var w LoginWindow
	if _, err := pgx.ForEachRow(rows, []any{&login, &w.ID, &w.UsedPct, &w.ResetsAt, &w.ObservedAt, &w.Stale}, func() error {
		w.Stale = w.Stale || now.Sub(w.ObservedAt) > loginReadingFor || !w.ResetsAt.After(now)
		paced[login] = append(paced[login], w)
		return nil
	}); err != nil {
		return nil, err
	}
	for i := range out {
		ws := paced[out[i].Login]
		for _, h := range headers[out[i].Login] {
			if h.ID == "5h" && !h.Stale { // in place of a stale one
				ws = slices.DeleteFunc(ws, func(w LoginWindow) bool { return w.ID == h.ID && w.Stale })
			}
			if slices.ContainsFunc(ws, func(w LoginWindow) bool { return w.ID == h.ID }) {
				continue
			}
			if h.ID == "7d" { // the week first, as in usage_pace's order
				ws = append([]LoginWindow{h}, ws...)
			} else {
				ws = append(ws, h)
			}
		}
		out[i].Windows = ws
	}
	return out, nil
}
