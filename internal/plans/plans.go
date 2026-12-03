// Package plans is the shared query layer for reading subscription plans, per-host login
// authentication status, disabled providers, and Grimm session quota candidates from Postgres.
//
// The Plans page (internal/fleet, internal/web) and Grimm (internal/grimm, internal/web) both
// read from the same underlying SQL views: usage_current, usage_pace (single headroom/pace
// formula including rolling-window detection), plan_host_auth (per-host active/switchable/broken
// status), model_group_candidates, and grimm_quota.
//
// Chosen behavior where surfaces previously disagreed:
//   - Unpaced or stale meters (stale > 15m, elapsed, missing resets_at, or unknown
//     window_seconds <= 0 such as non-weekly/non-5h Antigravity buckets) have no usage_pace row
//     (Pace == nil on the Plans page) and are ineligible ("Meter unknown or stale") in
//     model_group_candidates and grimm_quota.
//   - A Claude login in a cswap standby slot reports status="standby", switchable=true
//     ("Needs login switch"); a non-cswap claude_cli host reports switchable=false
//     ("Inactive login"). Grimm intentionally skips needs_switch logins on hire rather than
//     switching the host's shared cswap slot.
package plans

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/usage"
)

// unsupportedGrimmProviders are non-subscription Paseo providers that Grimm never picks or offers,
// kept separate from provider_plan_settings (which governs subscription plans such as gemini/muse).
var unsupportedGrimmProviders = []string{"copilot", "opencode", "pi", "omp"}

// IsUnsupportedGrimmProvider reports whether provider is a non-subscription provider Grimm never uses.
func IsUnsupportedGrimmProvider(provider string) bool {
	return IsDisabled(unsupportedGrimmProviders, provider)
}

// GrimmDisabledProviders returns the union of provider_plan_settings disabled providers and
// non-subscription providers that Grimm never picks or offers.
func GrimmDisabledProviders(ctx context.Context, q Querier) ([]string, error) {
	disabled, err := DisabledProviders(ctx, q)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(disabled)
	for _, p := range unsupportedGrimmProviders {
		if !IsDisabled(out, p) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Querier is the pgx query interface implemented by *pgxpool.Pool and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// DisabledProviderError is a terminal launch refusal, not a transient host failure.
type DisabledProviderError struct{ Provider string }

func (e *DisabledProviderError) Error() string {
	return fmt.Sprintf("provider %s is disabled", e.Provider)
}

// DisabledProviders reads deployment plan policy from provider_plan_settings; installed CLIs do
// not imply paid subscriptions.
func DisabledProviders(ctx context.Context, q Querier) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT provider FROM provider_plan_settings WHERE NOT enabled ORDER BY provider`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// IsDisabled reports whether provider is in disabled (case-insensitive).
func IsDisabled(disabled []string, provider string) bool {
	p := strings.TrimSpace(provider)
	for _, d := range disabled {
		if strings.EqualFold(p, d) {
			return true
		}
	}
	return false
}

// CheckProvider refuses provider if it is one of disabled (from DisabledProviders).
func CheckProvider(disabled []string, provider string) error {
	p := strings.TrimSpace(provider)
	for _, d := range disabled {
		if strings.EqualFold(p, d) {
			return &DisabledProviderError{Provider: d}
		}
	}
	return nil
}

// ProviderRule overrides legacy model lists in saved instructions without rewriting history.
func ProviderRule(providers []string) string {
	if len(providers) == 0 {
		return ""
	}
	return "Subscription policy: these providers are disabled: " + strings.Join(providers, ", ") + ". Do not select, suggest or launch them, including through paseo or sub-agents. This overrides any model lists in saved workflow instructions. Pass this policy to every worker."
}

// PlanHost is one host's auth and read state for a login (plan_host_auth).
type PlanHost struct {
	Host            string    `json:"host"`
	Online          bool      `json:"online"`
	Active          bool      `json:"active"`
	Switchable      bool      `json:"switchable,omitempty"`
	Slot            int       `json:"slot,omitempty"`
	AuthSource      string    `json:"authSource,omitempty"`
	Status          string    `json:"status"` // active, standby, broken, expiring, error, stale
	Error           string    `json:"error,omitempty"`
	Note            string    `json:"note,omitempty"`
	ObservedAt      time.Time `json:"observedAt,omitzero"`
	ReceivedAt      time.Time `json:"receivedAt,omitzero"`
	LoginExpiresAt  time.Time `json:"loginExpiresAt,omitzero"`
	IncidentReason  string    `json:"incidentReason,omitempty"`
	IncidentMessage string    `json:"incidentMessage,omitempty"`
}

// Plan is one login's plan as last read: each window, which hosts use it now, and what is wrong.
type Plan struct {
	Provider string       `json:"provider"`
	Account  string       `json:"account"`
	Label    string       `json:"label"`
	Plan     string       `json:"plan,omitempty"`
	Slot     int          `json:"slot,omitempty"`
	LastSeen time.Time    `json:"lastSeen"`
	ActiveOn []string     `json:"activeOn,omitempty"` // hosts whose tool uses this login now
	Hosts    []PlanHost   `json:"hosts,omitempty"`    // each host's auth state for this login
	Error    string       `json:"error,omitempty"`    // the newest read of it failed
	Note     string       `json:"note,omitempty"`
	Windows  []PlanWindow `json:"windows,omitempty"`
}

// PlanWindow is a window's latest value (usage_current, usage_pace).
type PlanWindow struct {
	ID            string    `json:"id"`
	Seconds       int       `json:"seconds,omitempty"`
	UsedPct       float64   `json:"usedPct"`
	RemainingPct  *float64  `json:"remainingPct"` // nil once the window has reset
	ResetsAt      time.Time `json:"resetsAt,omitzero"`
	Elapsed       bool      `json:"elapsed"`
	Stale         bool      `json:"stale"`
	LastObserved  time.Time `json:"lastObserved"`
	WindowLeftPct *float64  `json:"windowLeftPct,omitempty"` // expected % remaining (usage_pace.window_left_pct)
	Pace          *float64  `json:"pace,omitempty"`          // % left minus expected % remaining (usage_pace.pace)
}

// View is every enabled login's plan, and the hosts whose read of a provider failed lately.
type View struct {
	Plans    []Plan   `json:"plans"`
	Problems []string `json:"problems,omitempty"` // "host: provider: error"
}

// recent is how long a host's view of a login (active, failed) stands without a new read.
const recent = "15 minutes"

var providerOrder = map[string]int{usage.Claude: 0, usage.Codex: 1, usage.Muse: 2, usage.Antigravity: 3}

// List reads every enabled login's plan, windows (usage_current + usage_pace), and per-host auth
// state (plan_host_auth), in provider order, then cswap slot.
func List(ctx context.Context, q Querier) (View, error) {
	var v View
	rows, err := q.Query(ctx, `SELECT a.provider, a.account, a.label, a.plan, coalesce(a.slot, 0), a.last_seen
		FROM usage_accounts a
		WHERE NOT EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = a.provider AND NOT ps.enabled)`)
	if err != nil {
		return v, err
	}
	idx := map[[2]string]int{}
	for rows.Next() {
		var p Plan
		if err := rows.Scan(&p.Provider, &p.Account, &p.Label, &p.Plan, &p.Slot, &p.LastSeen); err != nil {
			rows.Close()
			return v, err
		}
		v.Plans = append(v.Plans, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return v, err
	}
	sortPlans(v.Plans)
	for i, p := range v.Plans {
		idx[[2]string{p.Provider, p.Account}] = i
	}

	rows, err = q.Query(ctx, `SELECT c.provider, c.account, c.window_id, coalesce(c.window_seconds, 0), c.used_pct, c.remaining_pct,
		c.resets_at, c.elapsed, c.stale, c.last_observed, p.window_left_pct, p.pace
		FROM usage_current c LEFT JOIN usage_pace p USING (provider, account, window_id)`)
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var prov, acct string
		var w PlanWindow
		var reset *time.Time
		if err := rows.Scan(&prov, &acct, &w.ID, &w.Seconds, &w.UsedPct, &w.RemainingPct, &reset, &w.Elapsed, &w.Stale, &w.LastObserved, &w.WindowLeftPct, &w.Pace); err != nil {
			rows.Close()
			return v, err
		}
		w.ResetsAt = deref(reset)
		if i, ok := idx[[2]string{prov, acct}]; ok {
			v.Plans[i].Windows = append(v.Plans[i].Windows, w)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return v, err
	}
	for i := range v.Plans {
		ws := v.Plans[i].Windows
		sort.SliceStable(ws, func(a, b int) bool { return windowRank(ws[a].ID) < windowRank(ws[b].ID) })
	}

	// Derive per-host auth, ActiveOn, Error, and Note from the single plan_host_auth view.
	rows, err = q.Query(ctx, `SELECT provider, account, host, host_online, active, switchable, coalesce(slot, 0), auth_source,
		ok, stale, status, error, note, observed_at, received_at, login_expires_at, incident_reason, incident_message
		FROM plan_host_auth
		WHERE NOT EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = plan_host_auth.provider AND NOT ps.enabled)
		ORDER BY provider, account, active DESC, host`)
	if err != nil {
		return v, err
	}
	type latestMeta struct {
		errAt  time.Time
		noteAt time.Time
	}
	meta := make([]latestMeta, len(v.Plans))
	for rows.Next() {
		var prov, acct string
		var h PlanHost
		var okFlag, staleFlag bool
		var obs, exp *time.Time
		if err := rows.Scan(&prov, &acct, &h.Host, &h.Online, &h.Active, &h.Switchable, &h.Slot, &h.AuthSource,
			&okFlag, &staleFlag, &h.Status, &h.Error, &h.Note, &obs, &h.ReceivedAt, &exp, &h.IncidentReason, &h.IncidentMessage); err != nil {
			rows.Close()
			return v, err
		}
		h.ObservedAt = deref(obs)
		h.LoginExpiresAt = deref(exp)
		i, ok := idx[[2]string{prov, acct}]
		if !ok {
			continue
		}
		v.Plans[i].Hosts = append(v.Plans[i].Hosts, h)
		if h.Active {
			v.Plans[i].ActiveOn = append(v.Plans[i].ActiveOn, h.Host)
		}
		if !okFlag && !staleFlag && h.Error != "" && h.ReceivedAt.After(meta[i].errAt) {
			v.Plans[i].Error = h.Error
			meta[i].errAt = h.ReceivedAt
		}
		if okFlag && h.Note != "" && h.ReceivedAt.After(meta[i].noteAt) {
			v.Plans[i].Note = h.Note
			meta[i].noteAt = h.ReceivedAt
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return v, err
	}
	for i := range v.Plans {
		sort.Strings(v.Plans[i].ActiveOn)
	}

	rows, err = q.Query(ctx, `SELECT host || ': ' || provider || ': ' || error FROM usage_sources
		WHERE account = '' AND NOT ok AND received_at > now() - interval '`+recent+`'
		AND NOT EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = usage_sources.provider AND NOT ps.enabled)
		ORDER BY host, provider`)
	if err != nil {
		return v, err
	}
	v.Problems, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return v, err
}

// SessionQuotaRow is one plan entry from grimm_quota, backed by model_group_candidates and
// plan_host_auth.
type SessionQuotaRow struct {
	Provider       string     `json:"provider"`
	Model          string     `json:"model"`
	Thinking       string     `json:"thinking"`
	Login          string     `json:"login"`
	LongWindow     string     `json:"longWindow"`
	RemainingPct   *float64   `json:"remainingPct"`
	ExpectedPct    *float64   `json:"expectedRemainingPct"`
	ResetsAt       *time.Time `json:"resetsAt"`
	RawScore       *float64   `json:"rawScore"`
	SpreadPenalty  float64    `json:"spreadPenalty"`
	Score          *float64   `json:"score"`
	LiveWorkers    int        `json:"liveWorkers"`
	Eligible       bool       `json:"eligible"`
	NeedsSwitch    bool       `json:"needsSwitch"`
	HostAuthStatus string     `json:"hostAuthStatus"`
	Reason         string     `json:"reason"`
}

// SessionQuota reads a Grimm session's auto-balanced quota candidates from grimm_quota, best first.
func SessionQuota(ctx context.Context, q Querier, sessionID string) ([]SessionQuotaRow, error) {
	return querySessionQuota(ctx, q, "grimm_quota", sessionID)
}

// SessionOptInQuota reads a Grimm session's opt-in host-catalog quota candidates (models reported
// on the session host that are not in a model group) from grimm_opt_in_quota, best first.
func SessionOptInQuota(ctx context.Context, q Querier, sessionID string) ([]SessionQuotaRow, error) {
	return querySessionQuota(ctx, q, "grimm_opt_in_quota", sessionID)
}

func querySessionQuota(ctx context.Context, q Querier, view, sessionID string) ([]SessionQuotaRow, error) {
	rows, err := q.Query(ctx, `SELECT provider, model, thinking, login, long_window, remaining_pct, expected_remaining_pct,
		resets_at, raw_score, spread_penalty::float8, score, live_workers, eligible, needs_switch, host_auth_status, reason
		FROM `+view+` WHERE session_id = $1
		ORDER BY eligible DESC, score DESC NULLS LAST, provider, model, login`, sessionID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SessionQuotaRow, error) {
		var c SessionQuotaRow
		err := r.Scan(&c.Provider, &c.Model, &c.Thinking, &c.Login, &c.LongWindow, &c.RemainingPct, &c.ExpectedPct, &c.ResetsAt,
			&c.RawScore, &c.SpreadPenalty, &c.Score, &c.LiveWorkers, &c.Eligible, &c.NeedsSwitch, &c.HostAuthStatus, &c.Reason)
		return c, err
	})
}

// SessionQuotaJSON reads a Grimm session's grimm_quota rows as JSON objects, for SSE streaming.
func SessionQuotaJSON(ctx context.Context, q Querier, sessionID string) ([]json.RawMessage, error) {
	rows, err := q.Query(ctx, `SELECT to_jsonb(q) FROM grimm_quota q WHERE session_id = $1
		ORDER BY eligible DESC, score DESC NULLS LAST, provider, model, login`, sessionID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[json.RawMessage])
	if out == nil {
		out = []json.RawMessage{}
	}
	return out, err
}

func sortPlans(ps []Plan) {
	sort.SliceStable(ps, func(i, j int) bool {
		a, b := ps[i], ps[j]
		if oa, ob := order(a.Provider), order(b.Provider); oa != ob {
			return oa < ob
		}
		if a.Slot != b.Slot {
			return a.Slot < b.Slot
		}
		return a.Label < b.Label
	})
}

func order(provider string) int {
	if o, ok := providerOrder[provider]; ok {
		return o
	}
	return len(providerOrder)
}

// windowRank puts a login's own windows first, the week before the short one, then pools by name.
func windowRank(id string) string {
	switch id {
	case "7d":
		return "0"
	case "5h":
		return "1"
	}
	return "2" + id
}

func deref(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

// BrokerLogin is the broker-leased login of provider on host to start an agent on when nothing
// else chose one (a workflow's orchestrator, a proposal answer): of the logins the host reports
// as leased, fresh and working, the one with the most headroom (usage_pace), or "" when the host
// holds no lease of provider, so the agent runs on the host's own login.
func BrokerLogin(ctx context.Context, q Querier, host, provider string) (string, error) {
	rows, err := q.Query(ctx, `SELECT a.account FROM plan_host_auth a
		WHERE a.host = $1 AND a.provider = $2 AND a.auth_source = 'broker' AND a.status = 'active'
		ORDER BY (SELECT min(p.pace) FROM usage_pace p WHERE p.provider = a.provider AND p.account = a.account) DESC NULLS LAST, a.account
		LIMIT 1`, host, provider)
	if err != nil {
		return "", err
	}
	logins, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(logins) == 0 {
		return "", err
	}
	return logins[0], nil
}
