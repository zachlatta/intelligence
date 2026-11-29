package grimm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/plans"
)

// The balancer picks a plan for each hire from Intelligence's own: the account's model groups,
// scored on the session's host by model_group_candidates (using usage_pace for headroom against
// time to reset and plan_host_auth for per-host login status, matching the Plans page and
// workflows). grimm_quota adds Grimm's spread penalty for the session's live workers on the same
// login and window, and Grimm's role policy below decides which entries a role may use.
// Grimm intentionally skips needs_switch (cswap standby) entries rather than switching the host's
// shared Claude login during a hire.

// Candidate is one plan entry the balancer can hire on: a grimm_quota row (via internal/plans),
// judged for a role.
type Candidate plans.SessionQuotaRow

// Spec is provider/model, as `paseo run --provider` takes it.
func (c Candidate) Spec() string { return c.Provider + "/" + c.Model }

// Mode is the never-ask mode the provider's agents run in.
func (c Candidate) Mode() string { return paseo.UnattendedMode(c.Provider) }

// Policy is a role's rule for which plans it may run on.
type Policy struct {
	Providers   []string          // allowed providers; nil allows any
	Pinned      map[string]string // provider -> the only model the role runs on it
	Preferred   string            // provider ranked first among eligible ones
	DenyVendors []string          // vendors the role never runs on
	// DisjointFrom: roles whose live workers' vendors this role avoids (Soft: unless nothing else is eligible)
	DisjointFrom []string
	Soft         bool
	Reason       string
}

var opusOnly = Policy{Providers: []string{OpusProvider}, Pinned: map[string]string{OpusProvider: OpusModel}, Preferred: OpusProvider,
	DenyVendors: []string{"google"}, Reason: "reviewers and checkers run on claude/claude-opus-5-5 only"}

var policies = map[string]Policy{
	"manager":    {Providers: []string{ManagerProvider}, Pinned: map[string]string{ManagerProvider: ManagerModel}, Preferred: ManagerProvider, Reason: "the manager defaults to claude/claude-opus-5-5"},
	"reviewer":   opusOnly,
	"checker":    opusOnly,
	"audit":      opusOnly,
	"auditor":    opusOnly,
	"verifier":   {Providers: []string{OpusProvider, "codex"}, Pinned: map[string]string{OpusProvider: OpusModel}, Preferred: OpusProvider, DenyVendors: []string{"google"}, DisjointFrom: []string{"builder"}, Reason: "verifiers prefer Opus 5.5, never run on Gemini, and never share the builder's vendor"},
	"builder":    {DisjointFrom: []string{"verifier"}, Soft: true, Reason: "a builder avoids a live verifier's vendor when it can"},
	"researcher": {Reason: "researchers run on any eligible non-disabled plan"},
	"analyst":    {Reason: "analysts run on any eligible non-disabled plan"},
	"prototyper": {Reason: "prototypers run on any eligible non-disabled plan"},
}

// PolicyFor is role's policy; an unknown role has none.
func PolicyFor(role string) Policy { return policies[strings.ToLower(strings.TrimSpace(role))] }

// Vendor is who makes the model an entry runs: a Claude model through Antigravity is Anthropic's.
func Vendor(provider, model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "claude"):
		return "anthropic"
	case strings.Contains(m, "gemini"):
		return "google"
	case strings.Contains(m, "gpt"):
		return "openai"
	}
	switch provider {
	case "claude":
		return "anthropic"
	case "codex":
		return "openai"
	case "antigravity", "gemini":
		return "google"
	}
	return provider
}

// quota reads the session's candidates through internal/plans, best first, as the Quota panel shows them.
func quota(ctx context.Context, q pgx.Tx, session string) ([]Candidate, error) {
	rows, err := plans.SessionQuota(ctx, q, session)
	if err != nil {
		return nil, err
	}
	out := make([]Candidate, len(rows))
	for i, r := range rows {
		out[i] = Candidate(r)
	}
	return out, nil
}

// Judge applies role's policy to candidates: it marks what the role may not use (with why),
// avoiding avoidVendors, and ranks the rest. The input is not changed.
func Judge(role string, cands []Candidate, avoidVendors []string) []Candidate {
	p := PolicyFor(role)
	out := make([]Candidate, len(cands))
	copy(out, cands)
	for i := range out {
		c := &out[i]
		if !c.Eligible {
			continue
		}
		vendor := Vendor(c.Provider, c.Model)
		why := ""
		switch {
		case plans.IsUnsupportedGrimmProvider(c.Provider):
			why = "Provider disabled"
		case p.Providers != nil && !slices.Contains(p.Providers, c.Provider):
			why = p.Reason
		case p.Pinned[c.Provider] != "" && p.Pinned[c.Provider] != c.Model:
			why = p.Reason
		case slices.Contains(p.DenyVendors, vendor):
			why = p.Reason
		case slices.Contains(avoidVendors, vendor):
			why = p.Reason
		}
		if why != "" {
			c.Eligible, c.Reason = false, why
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Eligible != b.Eligible {
			return a.Eligible
		}
		if pa, pb := a.Provider == p.Preferred && p.Preferred != "", b.Provider == p.Preferred && p.Preferred != ""; pa != pb {
			return pa
		}
		sa, sb := score(a.Score), score(b.Score)
		if sa != sb {
			return sa > sb
		}
		return score(a.RemainingPct) > score(b.RemainingPct)
	})
	return out
}

func score(p *float64) float64 {
	if p == nil {
		return -1e9
	}
	return *p
}

// sandboxProviders returns the provider IDs configured to route through `intelligence sandbox exec`
// on host, as reported in hosts.container_providers.
func sandboxProviders(ctx context.Context, tx pgx.Tx, host string) ([]string, error) {
	var providers []string
	if err := tx.QueryRow(ctx, `SELECT coalesce(container_providers, '{}') FROM hosts WHERE name = $1`, host).Scan(&providers); err != nil {
		return nil, err
	}
	return providers, nil
}

// pick chooses the plan a role's hire runs on in session s, under s's lock: prefer, if set, is a
// provider or provider/model the hire asked for.
func pick(ctx context.Context, tx pgx.Tx, s Session, role, prefer string) (Candidate, error) {
	cands, err := quota(ctx, tx, s.ID)
	if err != nil {
		return Candidate{}, err
	}
	prefer = strings.ToLower(strings.TrimSpace(prefer))
	provPref, modelPref, _ := strings.Cut(prefer, "/")
	if len(cands) == 0 && modelPref == "" {
		return Candidate{}, conflict("no plan to hire on: %s has no model group entries (add models to a model group on Plans)", s.Host)
	}
	var allowedSandbox []string
	if s.Sandbox {
		allowedSandbox, err = sandboxProviders(ctx, tx, s.Host)
		if err != nil {
			return Candidate{}, err
		}
		if len(allowedSandbox) == 0 {
			return Candidate{}, conflict("no Paseo providers are configured for Docker sandbox on %s (run intelligence sandbox setup-paseo)", s.Host)
		}
		for i := range cands {
			if cands[i].Eligible && !slices.Contains(allowedSandbox, cands[i].Provider) {
				cands[i].Eligible = false
				cands[i].Reason = "not configured for Docker sandbox on " + s.Host
			}
		}
	}
	p := PolicyFor(role)
	var avoid []string
	if len(p.DisjointFrom) > 0 {
		rows, err := tx.Query(ctx, `SELECT provider, model FROM grimm_workers WHERE session_id = $1
			AND status IN ('starting', 'running', 'idle') AND lower(role) = ANY($2)`, s.ID, p.DisjointFrom)
		if err != nil {
			return Candidate{}, err
		}
		for rows.Next() {
			var prov, model string
			if err := rows.Scan(&prov, &model); err != nil {
				rows.Close()
				return Candidate{}, err
			}
			avoid = append(avoid, Vendor(prov, model))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Candidate{}, err
		}
	}
	judged := Judge(role, cands, avoid)
	if p.Soft && len(avoid) > 0 && !anyEligible(judged) {
		judged = Judge(role, cands, nil)
	}
	if prefer != "" {
		prov, model := provPref, modelPref
		disabled, err := plans.GrimmDisabledProviders(ctx, tx)
		if err != nil {
			return Candidate{}, err
		}
		if plans.IsDisabled(disabled, prov) {
			return Candidate{}, badRequest("provider %s is disabled", prov)
		}
		if s.Sandbox && !slices.Contains(allowedSandbox, prov) {
			return Candidate{}, badRequest("provider %s is not configured for Docker sandbox on %s (configured: %s)", prov, s.Host, strings.Join(allowedSandbox, ", "))
		}
		if p.Providers != nil && !slices.Contains(p.Providers, prov) {
			return Candidate{}, badRequest("role %s refused provider %s: %s", role, prefer, p.Reason)
		}
		if model != "" && p.Pinned[prov] != "" && p.Pinned[prov] != model {
			return Candidate{}, badRequest("role %s on %s runs on %s only (refused %s)", role, prov, p.Pinned[prov], model)
		}
		if model != "" && slices.Contains(p.DenyVendors, Vendor(prov, model)) {
			return Candidate{}, badRequest("role %s refused model %s: %s", role, prefer, p.Reason)
		}
		var reasons []string
		for _, c := range judged {
			if c.Provider != prov || (model != "" && c.Model != model) {
				continue
			}
			if c.Eligible {
				return c, nil
			}
			reasons = append(reasons, c.Model+" on "+c.Login+": "+c.Reason)
		}
		if len(reasons) == 0 && model != "" {
			direct, avail, err := directModelCandidate(ctx, tx, s, prov, model)
			if err != nil {
				return Candidate{}, err
			}
			if !avail {
				return Candidate{}, conflict("%s/%s is not available on %s", prov, model, s.Host)
			}
			if direct.Eligible {
				return direct, nil
			}
			who := direct.Model
			if direct.Login != "" {
				who += " on " + direct.Login
			}
			return Candidate{}, conflict("%s is not eligible on %s (%s: %s)", prefer, s.Host, who, direct.Reason)
		}
		if len(reasons) == 0 {
			return Candidate{}, conflict("no model group entry on %s for %s", s.Host, prefer)
		}
		return Candidate{}, conflict("%s is not eligible on %s (%s)", prefer, s.Host, strings.Join(reasons, "; "))
	}
	for _, c := range judged {
		if c.Eligible {
			return c, nil
		}
	}
	var reasons []string
	for _, c := range judged {
		reasons = append(reasons, c.Spec()+" on "+c.Login+": "+c.Reason)
		if len(reasons) == 4 {
			break
		}
	}
	return Candidate{}, conflict("no eligible plan for a %s on %s (%s)", role, s.Host, strings.Join(reasons, "; "))
}

// combinePrefer merges --provider and --model into a single preference string. When bareModel is
// true, prefer is a bare model id without a provider prefix and must be resolved via provider_models.
func combinePrefer(provider, model string) (prefer string, bareModel bool, err error) {
	p := strings.ToLower(strings.TrimSpace(provider))
	m := strings.ToLower(strings.TrimSpace(model))
	if p == "" && m == "" {
		return "", false, nil
	}
	p1, m1, _ := strings.Cut(p, "/")
	var p2, m2 string
	if strings.Contains(m, "/") {
		p2, m2, _ = strings.Cut(m, "/")
	} else {
		m2 = m
	}
	if p1 != "" && p2 != "" && p1 != p2 {
		return "", false, badRequest("conflicting --provider %s and --model %s", provider, model)
	}
	if m1 != "" && m2 != "" && m1 != m2 {
		return "", false, badRequest("conflicting model %s and %s", m1, m2)
	}
	prov := p1
	if prov == "" {
		prov = p2
	}
	mod := m1
	if mod == "" {
		mod = m2
	}
	if prov != "" && mod != "" {
		return prov + "/" + mod, false, nil
	}
	if prov != "" {
		return prov, false, nil
	}
	return mod, true, nil
}

// resolveModelProvider finds the single non-disabled provider on host that offers model.
func resolveModelProvider(ctx context.Context, tx pgx.Tx, host, model string) (string, error) {
	disabled, err := plans.GrimmDisabledProviders(ctx, tx)
	if err != nil {
		return "", err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT pm.provider
		FROM hosts h
		JOIN provider_models pm ON pm.host = h.name
		WHERE h.name = $1 AND lower(pm.id) = $2
		  AND EXISTS (SELECT 1 FROM jsonb_array_elements(h.providers) p
		              WHERE p->>'name' = pm.provider AND p->>'available' = 'true')
		ORDER BY pm.provider`, host, model)
	if err != nil {
		return "", err
	}
	provs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	var enabled, disabledMatch []string
	for _, p := range provs {
		if plans.IsDisabled(disabled, p) {
			disabledMatch = append(disabledMatch, p)
		} else {
			enabled = append(enabled, p)
		}
	}
	switch len(enabled) {
	case 1:
		return enabled[0], nil
	case 0:
		if len(disabledMatch) > 0 {
			return "", badRequest("provider %s is disabled", disabledMatch[0])
		}
		return "", conflict("model %s is not available on %s", model, host)
	default:
		return "", badRequest("model %s is available on multiple providers (%s); specify provider/model", model, strings.Join(enabled, ", "))
	}
}

func directLongWindow(prov, model string) (longWindow string, isFable bool) {
	if prov == FableProvider && strings.HasPrefix(model, "claude-fable-") {
		return "fable/7d", true
	}
	if prov == "antigravity" {
		if strings.Contains(model, "gemini") {
			return "gemini/7d", false
		}
		return "claude-gpt/7d", false
	}
	return "7d", false
}

// directModelCandidate evaluates an explicit provider/model that is not in the account's model
// groups, verifying host provider_models availability, active non-broken host auth (plan_host_auth),
// and quota headroom (matching model_group_candidates and grimm_quota).
func directModelCandidate(ctx context.Context, tx pgx.Tx, s Session, prov, model string) (Candidate, bool, error) {
	var defaultThinking string
	err := tx.QueryRow(ctx, `SELECT coalesce(pm.default_thinking, '')
		FROM hosts h
		JOIN provider_models pm ON pm.host = h.name
		WHERE h.name = $1 AND pm.provider = $2 AND pm.id = $3
		  AND EXISTS (SELECT 1 FROM jsonb_array_elements(h.providers) p
		              WHERE p->>'name' = $2 AND p->>'available' = 'true')
		LIMIT 1`, s.Host, prov, model).Scan(&defaultThinking)
	if errors.Is(err, pgx.ErrNoRows) {
		return Candidate{}, false, nil
	}
	if err != nil {
		return Candidate{}, false, err
	}
	longWindow, isFable := directLongWindow(prov, model)
	thinking := defaultThinking
	if prov == "antigravity" {
		thinking = ""
	}
	c := Candidate{
		Provider:   prov,
		Model:      model,
		Thinking:   thinking,
		LongWindow: longWindow,
	}

	// Check host auth via plan_host_auth (plus unresolved login_incidents).
	type authRow struct {
		account    string
		active     bool
		switchable bool
		status     string
		broken     bool
	}
	rows, err := tx.Query(ctx, `SELECT pha.account,
			pha.active,
			pha.switchable,
			pha.status,
			(pha.status = 'broken'
			 OR EXISTS (SELECT 1 FROM login_incidents li
			            WHERE li.host = $1 AND li.provider = $2
			              AND (li.login = pha.account OR li.login = '')
			              AND li.resolved_at IS NULL)) AS broken
		FROM plan_host_auth pha
		WHERE pha.host = $1 AND pha.provider = $2
		ORDER BY pha.active DESC, pha.switchable DESC, pha.account`, s.Host, prov)
	if err != nil {
		return Candidate{}, true, err
	}
	var auths []authRow
	for rows.Next() {
		var a authRow
		if err := rows.Scan(&a.account, &a.active, &a.switchable, &a.status, &a.broken); err != nil {
			rows.Close()
			return Candidate{}, true, err
		}
		auths = append(auths, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Candidate{}, true, err
	}
	if len(auths) == 0 {
		c.HostAuthStatus = "inactive"
		c.Reason = "Inactive login"
		return c, true, nil
	}
	chosen := auths[0]
	c.Login = chosen.account
	c.HostAuthStatus = chosen.status
	if chosen.broken {
		c.HostAuthStatus = "broken"
		c.Reason = "Login broken"
		return c, true, nil
	}
	if !chosen.active {
		if chosen.switchable {
			c.NeedsSwitch = true
			c.Reason = "Needs login switch"
		} else {
			c.Reason = "Inactive login"
		}
		return c, true, nil
	}

	// Verify quota headroom against usage_current and usage_pace (same rules as model_group_candidates).
	var rem, exp, rawScore, scoreVal *float64
	var resetsAt *time.Time
	var liveWorkers int
	var spreadPenalty float64
	var reason string
	if err := tx.QueryRow(ctx, `SELECT c.remaining_pct::float8,
			up.window_left_pct::float8,
			c.resets_at,
			(headroom.remaining_pct - up.window_left_pct)::float8 AS raw_score,
			live.n,
			(15.0 * live.n)::float8 AS spread_penalty,
			(headroom.remaining_pct - up.window_left_pct - 15.0 * live.n)::float8 AS score,
			CASE
			  WHEN c.remaining_pct IS NULL OR c.stale OR up.window_left_pct IS NULL THEN 'Meter unknown or stale'
			  WHEN $5 AND (shared.remaining_pct IS NULL OR shared.stale OR shared.resets_at IS NULL
			               OR scoped.remaining_pct IS NULL OR scoped.stale OR scoped.resets_at IS NULL) THEN 'Fable or shared weekly meter unknown or stale'
			  WHEN headroom.remaining_pct <= 5 THEN 'Quota reserve'
			  WHEN EXISTS (SELECT 1 FROM usage_current gate
			               WHERE gate.provider = $2 AND gate.account = $3
			                 AND gate.window_id <> $4
			                 AND ((regexp_replace(gate.window_id, '[^/]+$', '') = regexp_replace($4, '[^/]+$', '')
			                       AND (gate.window_seconds < c.window_seconds OR gate.window_seconds IS NULL))
			                      OR ($5 AND gate.window_id = '5h'))
			                 AND (gate.remaining_pct IS NULL OR gate.stale OR gate.resets_at IS NULL OR gate.remaining_pct <= 5)) THEN 'Short-window quota unavailable'
			  ELSE ''
			END AS reason
		FROM (SELECT 1) one
		LEFT JOIN usage_current c ON c.provider = $2 AND c.account = $3 AND c.window_id = $4
		LEFT JOIN usage_pace up ON up.provider = $2 AND up.account = $3 AND up.window_id = $4
		LEFT JOIN usage_current shared ON $5 AND shared.provider = $2 AND shared.account = $3 AND shared.window_id = '7d'
		LEFT JOIN usage_current scoped ON $5 AND scoped.provider = $2 AND scoped.account = $3 AND scoped.window_id = 'fable/7d'
		CROSS JOIN LATERAL (SELECT least(c.remaining_pct, shared.remaining_pct, scoped.remaining_pct) AS remaining_pct) headroom
		CROSS JOIN LATERAL (
			SELECT count(*)::int AS n FROM grimm_workers w
			WHERE w.session_id = $1 AND w.status IN ('starting', 'running', 'idle')
			  AND w.provider = $2 AND w.login = $3 AND w.long_window = $4
		) live`, s.ID, prov, chosen.account, longWindow, isFable).
		Scan(&rem, &exp, &resetsAt, &rawScore, &liveWorkers, &spreadPenalty, &scoreVal, &reason); err != nil {
		return Candidate{}, true, err
	}
	c.RemainingPct = rem
	c.ExpectedPct = exp
	c.ResetsAt = resetsAt
	c.RawScore = rawScore
	c.LiveWorkers = liveWorkers
	c.SpreadPenalty = spreadPenalty
	c.Score = scoreVal
	c.Reason = reason
	c.Eligible = reason == ""
	return c, true, nil
}

// sessionQuotaText renders `ctl quota` / `/quota` for session s, appending an opt-in Fable 5.2 line
// when claude/claude-fable-5-2 is available on the session host and not already in a model group.
func sessionQuotaText(ctx context.Context, tx pgx.Tx, s Session) (string, error) {
	cs, err := quota(ctx, tx, s.ID)
	if err != nil {
		return "", err
	}
	table := QuotaTable(Judge("worker", cs, nil))
	for _, c := range cs {
		if c.Provider == FableProvider && c.Model == FableModel {
			return table, nil
		}
	}
	disabled, err := plans.GrimmDisabledProviders(ctx, tx)
	if err != nil {
		return "", err
	}
	if plans.IsDisabled(disabled, FableProvider) {
		return table, nil
	}
	if s.Sandbox {
		allowed, err := sandboxProviders(ctx, tx, s.Host)
		if err != nil {
			return "", err
		}
		if !slices.Contains(allowed, FableProvider) {
			return table, nil
		}
	}
	fc, avail, err := directModelCandidate(ctx, tx, s, FableProvider, FableModel)
	if err != nil || !avail {
		return table, err
	}
	status := "OPT-IN"
	if !fc.Eligible {
		status = "opt-in unavailable: " + fc.Reason
	}
	var b strings.Builder
	b.WriteString(table)
	b.WriteString("\n\nOpt-in only (not auto-selected; hire with --model <provider/model>):\n")
	fmt.Fprintf(&b, "%-36s %-18s %-12s %6s %6s %5.0f %7s  %s", fc.Spec(), cut(fc.Login, 18), fc.LongWindow,
		pct(fc.RemainingPct), pct(fc.ExpectedPct), fc.SpreadPenalty, signed(fc.Score), status)
	return b.String(), nil
}

func anyEligible(cs []Candidate) bool {
	for _, c := range cs {
		if c.Eligible {
			return true
		}
	}
	return false
}

// pickManager chooses the plan for session s's manager. With no explicit manager override on the
// session it uses the default "manager" role policy (Claude Opus 5.5). With a session-level
// ManagerProvider/ManagerModel override it prefers an eligible grimm_quota entry for that model
// (falling back to the host's reported provider_models catalog when the model is not in a model
// group, so any available non-disabled model can be tried).
func pickManager(ctx context.Context, tx pgx.Tx, s Session) (Candidate, error) {
	prov := strings.ToLower(strings.TrimSpace(s.ManagerProvider))
	model := strings.TrimSpace(s.ManagerModel)
	thinking := strings.TrimSpace(s.ManagerThinking)
	if prov == "" && model == "" {
		c, err := pick(ctx, tx, s, "manager", "")
		if err != nil {
			return Candidate{}, err
		}
		if thinking != "" && c.Provider != "antigravity" {
			c.Thinking = thinking
		}
		return c, nil
	}
	disabled, err := plans.GrimmDisabledProviders(ctx, tx)
	if err != nil {
		return Candidate{}, err
	}
	if plans.IsDisabled(disabled, prov) {
		return Candidate{}, badRequest("provider %s is disabled", prov)
	}
	if s.Sandbox {
		allowed, err := sandboxProviders(ctx, tx, s.Host)
		if err != nil {
			return Candidate{}, err
		}
		if !slices.Contains(allowed, prov) {
			if len(allowed) == 0 {
				return Candidate{}, conflict("no Paseo providers are configured for Docker sandbox on %s (run intelligence sandbox setup-paseo)", s.Host)
			}
			return Candidate{}, conflict("provider %s is not configured for Docker sandbox on %s (configured: %s)", prov, s.Host, strings.Join(allowed, ", "))
		}
	}
	cands, err := quota(ctx, tx, s.ID)
	if err != nil {
		return Candidate{}, err
	}
	var matching []Candidate
	for _, c := range cands {
		if c.Provider == prov && c.Model == model {
			matching = append(matching, c)
		}
	}
	if len(matching) > 0 {
		// Prefer an eligible entry matching the requested thinking level, then any eligible entry for provider/model.
		if thinking != "" {
			for _, c := range matching {
				if c.Eligible && c.Thinking == thinking {
					return c, nil
				}
			}
		}
		for _, c := range matching {
			if c.Eligible {
				if thinking != "" && c.Provider != "antigravity" {
					c.Thinking = thinking
				}
				return c, nil
			}
		}
		var reasons []string
		for _, c := range matching {
			reasons = append(reasons, c.Model+" on "+c.Login+": "+c.Reason)
			if len(reasons) == 4 {
				break
			}
		}
		return Candidate{}, conflict("%s/%s is not eligible on %s (%s)", prov, model, s.Host, strings.Join(reasons, "; "))
	}
	// Not in a model group: allow if the host reports the model in its catalog.
	var available bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM provider_models WHERE host = $1 AND provider = $2 AND id = $3
	)`, s.Host, prov, model).Scan(&available); err != nil {
		return Candidate{}, err
	}
	if !available {
		return Candidate{}, conflict("%s/%s is not available on %s", prov, model, s.Host)
	}
	if prov == "antigravity" {
		thinking = ""
	}
	return Candidate{Provider: prov, Model: model, Thinking: thinking, Eligible: true}, nil
}

// QuotaTable is the candidates as `grimm ctl quota` prints them.
func QuotaTable(cs []Candidate) string {
	if len(cs) == 0 {
		return "No plans: add models to a model group on Plans."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%-36s %-18s %-12s %6s %6s %5s %7s  %s\n", "PROVIDER/MODEL", "LOGIN", "POOL", "REM%", "EXP%", "PEN", "SCORE", "STATUS")
	next := false
	for _, c := range cs {
		status := "ELIGIBLE"
		if !c.Eligible {
			status = "skip: " + c.Reason
		} else if !next {
			status, next = "NEXT HIRE", true
		}
		fmt.Fprintf(&b, "%-36s %-18s %-12s %6s %6s %5.0f %7s  %s\n", c.Spec(), cut(c.Login, 18), c.LongWindow, pct(c.RemainingPct),
			pct(c.ExpectedPct), c.SpreadPenalty, signed(c.Score), status)
	}
	return strings.TrimRight(b.String(), "\n")
}

func pct(p *float64) string {
	if p == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.0f%%", *p)
}

func signed(p *float64) string {
	if p == nil {
		return "n/a"
	}
	return fmt.Sprintf("%+.1f", *p)
}
