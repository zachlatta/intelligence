package subbroker

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ReservePct is the percent left in a login's 5h or 7d window at or below which the login is
// nearly spent: the reserve model groups keep (model_group_reserve_pct() in SQL).
const ReservePct = 5

// Quota is how much of a login's subscription is left, for choosing between logins. It is the one
// rule for the gateway's sessions (gateway.Router) and a devbox's starting logins (Broker.Issue).
//
// Pace is the rule of the usage_pace view, which model_group_candidates also scores by: percent
// left minus percent of the window still to run, the lowest over the 5h and 7d windows. The login
// with the highest pace holds the quota that would go unused first. A window that has reset, or
// whose reset is unknown, has no pace, as in the view, and a login with no window that has one is
// taken as exactly on pace (0): behind quota that would expire unused, ahead of a login spending
// too fast.
//
// Left is the lowest percent left over the same windows. It only gates (Spent): pace ranks. A
// window that has reset is full, and a login nothing has read is not held back.
type Quota struct {
	Left, Pace float64
	LimitPct   *int
	RetryAt    time.Time // last reset among windows at the explicit limit
}

// Spent puts the default reserve last. Callers exclude an explicit limit
// entirely, even if no other login can serve.
func (q Quota) Spent() bool {
	if q.LimitPct != nil {
		return q.Left <= float64(100-*q.LimitPct)
	}
	return q.Left <= ReservePct
}

// Compare is positive when q's login is the better choice: one over the reserve before one that is
// not, then the higher pace, then the most left. Between two at the reserve, the most left first.
func (q Quota) Compare(o Quota) int {
	switch {
	case q.Spent() && o.Spent():
		return cmp.Or(cmp.Compare(q.Left, o.Left), cmp.Compare(q.Pace, o.Pace))
	case q.Spent():
		return -1
	case o.Spent():
		return 1
	}
	return cmp.Or(cmp.Compare(q.Pace, o.Pace), cmp.Compare(q.Left, o.Left))
}

// QuotaHeaders holds a login's per-window observations and the most recent raw headers.
type QuotaHeaders struct {
	Headers   map[string]string
	Windows   map[string]WindowObservation
	SeenAt    time.Time
	LimitPct  *int
	Group     string // model-specific window prefix, if any
	AllGroups bool   // an implicit default or an unclassified generation
}

// WindowObservation keeps the usage and reset from the same observation.
// Reset is Unix seconds, or zero if the response gave no reset.
type WindowObservation struct {
	Used  float64   `json:"used"`
	Reset int64     `json:"reset"`
	At    time.Time `json:"at"`
}

// Read decodes the independent observations and the last raw header set
// (the fallback for logins recorded before the per-window timestamps).
func (h *QuotaHeaders) Read(raw, windows []byte, seen *time.Time) {
	if seen != nil {
		h.SeenAt = *seen
	}
	_ = json.Unmarshal(raw, &h.Headers)
	_ = json.Unmarshal(windows, &h.Windows)
}

// quotaWindow is what is known of one window. paced: it has a pace. passed: its reset has passed.
type quotaWindow struct {
	seen          time.Time
	left, pace    float64
	paced, passed bool
	resetsAt      time.Time // as the headers say (LoginQuotas); zero: they do not
}

// quotaOf is the quota windows, by id, add up to.
func quotaOf(windows map[string]quotaWindow) Quota {
	q, paced := Quota{Left: 100}, false
	for _, w := range windows {
		q.Left = min(q.Left, w.left)
		if w.paced && (!paced || w.pace < q.Pace) {
			q.Pace, paced = w.pace, true
		}
	}
	return q
}

// HeaderQuota is a login's quota by its headers alone.
func HeaderQuota(provider string, headers map[string]string, now time.Time) Quota {
	return QuotaHeaders{Headers: headers}.Quota(provider, now)
}

// Quota is the login's quota before consulting usage_pace.
func (h QuotaHeaders) Quota(provider string, now time.Time) Quota {
	return quotaOf(h.windows(provider, now))
}

var quotaLengths = map[string]time.Duration{"5h": 5 * time.Hour, "7d": 7 * 24 * time.Hour}

func (h QuotaHeaders) windows(provider string, now time.Time) map[string]quotaWindow {
	observations := ObserveWindows(provider, h.Headers, h.SeenAt)
	for id, o := range h.Windows {
		if _, ok := quotaLengths[id]; ok && !o.At.Before(observations[id].At) {
			observations[id] = o
		}
	}
	out := map[string]quotaWindow{}
	for id, o := range observations {
		w := quotaWindow{left: max(100-o.Used, 0), seen: o.At}
		if o.Reset > 0 {
			w.resetsAt = time.Unix(o.Reset, 0)
			if left := w.resetsAt.Sub(now); left > 0 {
				w.pace, w.paced = w.left-100*left.Seconds()/quotaLengths[id].Seconds(), true
			} else {
				w.left, w.passed = 100, true
			}
		}
		out[id] = w
	}
	return out
}

// ObserveWindows reads the 5h and 7d windows quota headers report.
//
// Claude: anthropic-ratelimit-unified-{5h,7d}-utilization (a fraction) and -reset (Unix seconds).
// Codex: x-codex-{primary,secondary}-used-percent, -window-minutes (300 or 10080; an unused one is
// 0) and -reset-at (Unix seconds).
func ObserveWindows(provider string, h map[string]string, at time.Time) map[string]WindowObservation {
	out := map[string]WindowObservation{}
	number := func(name string) (float64, bool) {
		v, err := strconv.ParseFloat(strings.TrimSpace(h[name]), 64)
		return v, err == nil && v >= 0 && !math.IsInf(v, 0) // NaN is not >= 0
	}
	take := func(id string, used float64, reset string) {
		sec, err := strconv.ParseInt(strings.TrimSpace(reset), 10, 64)
		if err != nil || sec < 0 || sec > 253402300799 { // last second of year 9999
			sec = 0
		}
		if !math.IsInf(used, 0) {
			out[id] = WindowObservation{Used: used, Reset: sec, At: at}
		}
	}
	switch provider {
	case Claude:
		for id := range quotaLengths {
			pre := "anthropic-ratelimit-unified-" + id + "-"
			if u, ok := number(pre + "utilization"); ok {
				// to the hundredth of a percent, so 0.95 leaves 5, not 5.000000000000004
				take(id, math.Round(u*10000)/100, h[pre+"reset"])
			}
		}
	case Codex:
		for _, slot := range []string{"primary", "secondary"} {
			pre := "x-codex-" + slot + "-"
			used, ok := number(pre + "used-percent")
			minutes, err := strconv.Atoi(strings.TrimSpace(h[pre+"window-minutes"]))
			if !ok || err != nil {
				continue
			}
			for id, length := range quotaLengths {
				if minutes == int(length/time.Minute) {
					take(id, used, h[pre+"reset-at"])
				}
			}
		}
	}
	return out
}

// AntigravityGroup is the quota group Google meters an Antigravity model in, as its usage windows
// name it ("claude-gpt/5h", "gemini/7d"): "claude-gpt", "gemini", or "" for a model of neither.
func AntigravityGroup(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "gemini"):
		return "gemini"
	case strings.Contains(m, "claude"), strings.Contains(m, "gpt"):
		return "claude-gpt"
	}
	return ""
}

// DefaultQuotaWait is the longest a choice of login waits for usage_pace. The read normally takes
// tens of milliseconds, so this leaves a busy database several times that, and yet is a delay
// nobody notices in front of a model's answer. It only refines what the headers say, so past it the
// headers do.
const DefaultQuotaWait = 300 * time.Millisecond

// Quotas reads the quota of provider's logins, by login name, window by window: from the login's
// newest headers, or from usage_pace (hosts' and the gateway's readings) where the headers lack the
// window, where its reset has passed, or where the reading is newer. Newer headers that lack only
// the reset keep what they say is left, and take from usage_pace how much of the window is to run.
//
// The quotas are good whatever happens: an error only says usage_pace could not be read within wait
// (zero: DefaultQuotaWait), so they are by the headers alone. It takes the pool, never a caller's
// transaction, which a failed or cancelled read would end.
func Quotas(ctx context.Context, db *pgxpool.Pool, provider string, logins map[string]QuotaHeaders, now time.Time, wait time.Duration) (map[string]Quota, error) {
	windows := make(map[string]map[string]quotaWindow, len(logins)) // by login, then window id
	var limited []string
	for name, h := range logins {
		windows[name] = h.windows(provider, now)
		if h.LimitPct != nil {
			limited = append(limited, name)
		}
	}
	readings, err := usagePace(ctx, db, provider, slices.Collect(maps.Keys(logins)), limited, cmp.Or(wait, DefaultQuotaWait))
	for _, r := range readings {
		ws, asked := windows[r.login]
		if !asked {
			continue
		}
		login := logins[r.login]
		if group, _, scoped := strings.Cut(r.window, "/"); scoped && !login.AllGroups && group != login.Group {
			continue
		}
		h, ok := ws[r.window]
		switch {
		case !ok || h.passed || r.seen.After(h.seen):
			w := quotaWindow{left: r.left}
			if r.reset != nil {
				w.resetsAt = *r.reset
			}
			if r.toRun != nil {
				w.pace, w.paced = r.left-*r.toRun, true
			}
			ws[r.window] = w
		case r.toRun == nil:
			continue
		case !h.paced || *r.toRun == 0: // 0: the reset keeps moving, so the view compares what is left to nothing
			h.pace, h.paced = h.left-*r.toRun, true
			if h.resetsAt.IsZero() && r.reset != nil {
				h.resetsAt = *r.reset
			}
			ws[r.window] = h
		}
	}
	out := make(map[string]Quota, len(logins))
	for name, ws := range windows {
		q := quotaOf(ws)
		q.LimitPct = logins[name].LimitPct
		if q.LimitPct != nil && *q.LimitPct > 0 {
			for _, w := range ws {
				if w.left <= float64(100-*q.LimitPct) && w.resetsAt.After(q.RetryAt) {
					q.RetryAt = w.resetsAt
				}
			}
		}
		out[name] = q
	}
	return out, err
}

// paceReading is a usage_pace row: percent left, and percent of the window still to run.
type paceReading struct {
	login, window string
	left          float64
	toRun         *float64
	seen          time.Time
	reset         *time.Time
}

// usagePace reads the logins' 5h and 7d rows of usage_pace: all of them within wait, or none.
func usagePace(ctx context.Context, db *pgxpool.Pool, provider string, logins, limited []string, wait time.Duration) ([]paceReading, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	// A configured ceiling still applies when a reading is too old to
	// establish pace, up to its reset. Keep unconfigured routing unchanged.
	rows, err := db.Query(ctx, `SELECT c.account,c.window_id,c.remaining_pct,p.window_left_pct::double precision,c.last_observed,c.resets_at
 FROM usage_current c LEFT JOIN usage_pace p USING(provider,account,window_id)
 WHERE c.provider=$1 AND c.account=ANY($2) AND c.remaining_pct IS NOT NULL
 AND (c.account=ANY($3) OR (c.window_id IN ('5h','7d') AND p.remaining_pct IS NOT NULL))`, provider, logins, limited)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (paceReading, error) {
		var r paceReading
		return r, row.Scan(&r.login, &r.window, &r.left, &r.toRun, &r.seen, &r.reset)
	})
}
