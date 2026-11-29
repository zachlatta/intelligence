package grimm

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/plans"
	"github.com/zachlatta/intelligence/internal/usage"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestGrimmAndPlansPageAgreeOnPlansHeadroomAndStatus verifies that Grimm's quota view, SSE JSON
// stream (plans.SessionQuotaJSON), CLI table (QuotaTable), and the Plans page (fleet.Registry.Plans)
// derive plans, disabled providers, per-host login status, remaining %, expected remaining %, and
// headroom/pace from the same unified SQL views and internal/plans package.
func TestGrimmAndPlansPageAgreeOnPlansHeadroomAndStatus(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	// Add host-2 using claude_cli (no cswap), while host-1 uses cswap.
	r.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-2', $1, 'hash2', now())`, r.acct)
	rep2 := hostclient.Report{Name: "host-2", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true,
		Providers: []hostclient.Provider{
			{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Thinking: []string{"medium"}}}},
		},
		Workspaces: []hostclient.Workspace{{ID: "ws-2", Name: "grimm", Kind: "worktree", Status: "running", Directory: "/w/app-grimm"}}}}
	if err := r.reg.Record(ctx, rep2, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = now() WHERE name = 'host-2'`)

	// Add:
	// - standby Claude login (standby@example.com) in cswap slot 2 on host-1 and claude_cli (no slot) on host-2
	// - Antigravity claude-opus-5-5-medium on claude-gpt/7d with a rolling forward-shifted reset
	// - disabled provider muse (temporarily enabled to insert into a model group, then disabled)
	r.exec(`UPDATE provider_plan_settings SET enabled = true WHERE provider = 'muse'`)
	r.exec(`INSERT INTO usage_accounts(provider,account,label,slot,first_seen,last_seen) VALUES
		('claude','standby@example.com','standby@example.com',2,now(),now()),
		('muse','default','Muse',NULL,now(),now())`)
	r.exec(`UPDATE usage_sources SET slot = 1, auth_source = $1 WHERE host = 'host-1' AND provider = 'claude' AND account = 'zach'`, usage.AuthCswap)
	r.exec(`INSERT INTO usage_sources(host,provider,account,ok,slot,auth_source,received_at) VALUES
		('host-1','claude','standby@example.com',true,2,$1,now()),
		('host-2','claude','standby@example.com',true,NULL,$2,now()),
		('host-2','claude','zach',true,NULL,$2,now()),
		('host-1','muse','default',true,NULL,$3,now())`, usage.AuthCswap, usage.AuthClaudeCLI, usage.AuthMuse)
	r.exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed) VALUES
		('claude','standby@example.com','7d',604800,10,now()+interval '3 days',now(),now()),
		('muse','default','7d',604800,15,now()+interval '3 days',now(),now()),
		('antigravity','zach','claude-gpt/7d',604800,30,now()+interval '4 days',now()-interval '5 minutes',now()-interval '5 minutes'),
		('antigravity','zach','claude-gpt/7d',604800,30,now()+interval '4 days 5 minutes',now(),now())`)
	r.exec(`INSERT INTO usage_active(host,provider,account,since,until) VALUES
		('host-2','claude','zach',now(),now()),
		('host-1','muse','default',now(),now())`)

	rep1 := hostclient.Report{Name: "host-1", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true,
		Providers: []hostclient.Provider{
			{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Thinking: []string{"medium"}}}},
			{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "gpt-6.2-sol", Thinking: []string{"high"}}}},
			{Name: "antigravity", Available: true, Models: []hostclient.Model{
				{ID: "gemini-4-neon-medium"},
				{ID: "claude-opus-5-5-medium"},
			}},
			{Name: "muse", Available: true, Models: []hostclient.Model{{ID: "muse-1"}}},
		},
		Workspaces: []hostclient.Workspace{{ID: "ws-1", Name: "grimm", Kind: "worktree", Status: "running", Directory: "/w/app-grimm"}}}}
	if err := r.reg.Record(ctx, rep1, time.Now()); err != nil {
		t.Fatal(err)
	}

	eligibleUntil := time.Now().UTC().Add(12 * time.Hour)
	wf := workflow.NewEngine(r.d.Owner, time.Now)
	if _, err := wf.SaveModelGroup(ctx, r.acct, "", workflow.ModelGroup{Name: "Extra", Members: []workflow.ModelMember{
		{Provider: "claude", Model: "claude-opus-5-5", Thinking: "medium", Login: "standby@example.com", LongWindow: "7d", Enabled: true},
		{Provider: "antigravity", Model: "claude-opus-5-5-medium", Thinking: "", Login: "zach", LongWindow: "claude-gpt/7d", Enabled: true},
		{Provider: "muse", Model: "muse-1", Thinking: "", Login: "default", LongWindow: "7d", Enabled: true},
		{Provider: "codex", Model: "gpt-6.2-sol", Thinking: "high", Login: "zach", LongWindow: "7d", EligibleUntil: &eligibleUntil, Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE provider_plan_settings SET enabled = false WHERE provider = 'muse'`)

	sess1, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	sess2, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-2", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Compare Plans page (fleet.Registry.Plans) vs Grimm (grimm_quota, SessionQuotaJSON, QuotaTable).
	plansView, err := r.reg.Plans(ctx)
	if err != nil {
		t.Fatal(err)
	}
	type planSnap struct {
		hostStatus map[string]string
		windows    map[string]plans.PlanWindow
	}
	plansByKey := map[[2]string]planSnap{}
	for _, p := range plansView.Plans {
		if p.Provider == "muse" {
			t.Fatalf("Plans page included disabled provider muse")
		}
		snap := planSnap{hostStatus: map[string]string{}, windows: map[string]plans.PlanWindow{}}
		for _, h := range p.Hosts {
			snap.hostStatus[h.Host] = h.Status
		}
		for _, w := range p.Windows {
			snap.windows[w.ID] = w
		}
		plansByKey[[2]string{p.Provider, p.Account}] = snap
	}

	tx, err := r.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	q1, err := quota(ctx, tx, sess1)
	if err != nil {
		t.Fatal(err)
	}
	rawJSON, err := plans.SessionQuotaJSON(ctx, tx, sess1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawJSON) != len(q1) {
		t.Fatalf("SessionQuotaJSON len=%d != quota len=%d", len(rawJSON), len(q1))
	}
	jsonBySpec := map[string]map[string]any{}
	for _, b := range rawJSON {
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		jsonBySpec[m["provider"].(string)+"/"+m["model"].(string)+"@"+m["login"].(string)] = m
	}

	sawAntigravityRolling := false
	for _, c := range q1 {
		if c.Provider == "muse" {
			t.Errorf("grimm_quota on host-1 included disabled provider muse: %+v", c)
		}
		p, ok := plansByKey[[2]string{c.Provider, c.Login}]
		if !ok {
			t.Errorf("grimm_quota has %s/%s which is missing from Plans page", c.Provider, c.Login)
			continue
		}
		w, ok := p.windows[c.LongWindow]
		if !ok {
			t.Errorf("Plans page missing window %s for %s/%s", c.LongWindow, c.Provider, c.Login)
			continue
		}
		// Remaining % must match Plans page exactly.
		if (c.RemainingPct == nil) != (w.RemainingPct == nil) || (w.RemainingPct != nil && math.Abs(*c.RemainingPct-*w.RemainingPct) > 0.01) {
			t.Errorf("remaining_pct mismatch for %s %s %s: grimm=%v plans=%v", c.Provider, c.Login, c.LongWindow, c.RemainingPct, w.RemainingPct)
		}
		// For entries without an eligible_until cap (all except codex/zach which has eligible_until=12h),
		// expected_remaining_pct and raw_score must match Plans page usage_pace (WindowLeftPct and Pace).
		if !(c.Provider == "codex" && c.Login == "zach") {
			if w.WindowLeftPct == nil || c.ExpectedPct == nil || math.Abs(*c.ExpectedPct-*w.WindowLeftPct) > 0.1 {
				t.Errorf("expected_remaining_pct mismatch for %s/%s (%s): grimm=%v plans=%v", c.Provider, c.Model, c.Login, c.ExpectedPct, w.WindowLeftPct)
			}
			if w.Pace == nil || c.RawScore == nil || math.Abs(*c.RawScore-*w.Pace) > 0.1 {
				t.Errorf("headroom/pace mismatch for %s/%s (%s): grimm raw_score=%v plans pace=%v", c.Provider, c.Model, c.Login, c.RawScore, w.Pace)
			}
		}
		// Rolling Antigravity claude-opus-5-5-medium must have expected=0 and pace=raw_score=70 on BOTH surfaces.
		if c.Provider == "antigravity" && c.Model == "claude-opus-5-5-medium" {
			sawAntigravityRolling = true
			if !c.Eligible || c.ExpectedPct == nil || *c.ExpectedPct != 0 || w.WindowLeftPct == nil || *w.WindowLeftPct != 0 {
				t.Errorf("rolling antigravity/claude-opus-5-5-medium: grimm=(eligible:%v exp:%v) plans=(exp:%v), want eligible=true exp=0 on both",
					c.Eligible, c.ExpectedPct, w.WindowLeftPct)
			}
		}
		// Per-host auth status must agree between Plans page, grimm_quota, and SessionQuotaJSON.
		if c.HostAuthStatus != p.hostStatus["host-1"] {
			t.Errorf("host_auth_status mismatch for %s/%s: grimm=%q plans=%q", c.Provider, c.Login, c.HostAuthStatus, p.hostStatus["host-1"])
		}
		jm := jsonBySpec[c.Provider+"/"+c.Model+"@"+c.Login]
		if jm == nil || jm["host_auth_status"] != c.HostAuthStatus || jm["needs_switch"] != c.NeedsSwitch || jm["reason"] != c.Reason {
			t.Errorf("SessionQuotaJSON mismatch for %s/%s@%s: %+v vs %+v", c.Provider, c.Model, c.Login, jm, c)
		}
		// Standby cswap login on host-1 must report Needs login switch.
		if c.Provider == "claude" && c.Login == "standby@example.com" {
			if p.hostStatus["host-1"] != "standby" || !c.NeedsSwitch || c.Reason != "Needs login switch" || c.Eligible {
				t.Errorf("host-1 standby = plans:%q grimm:(eligible:%v needsSwitch:%v reason:%q)", p.hostStatus["host-1"], c.Eligible, c.NeedsSwitch, c.Reason)
			}
		}
	}
	if !sawAntigravityRolling {
		t.Fatalf("missing antigravity/claude-opus-5-5-medium in grimm_quota: %+v", q1)
	}

	// QuotaTable must reflect the same entries and statuses.
	table := QuotaTable(Judge("worker", q1, nil))
	if !strings.Contains(table, "antigravity/claude-opus-5-5-medium") {
		t.Errorf("QuotaTable missing antigravity/claude-opus-5-5-medium:\n%s", table)
	}
	if !strings.Contains(table, "skip: Needs login switch") {
		t.Errorf("QuotaTable missing 'skip: Needs login switch' for cswap standby:\n%s", table)
	}
	if strings.Contains(table, "muse/") {
		t.Errorf("QuotaTable included disabled provider muse:\n%s", table)
	}

	// 2. On host-2 (auth_source = claude_cli, NO cswap slot), standby@example.com must say "Inactive login" (not "Needs login switch").
	q2, err := quota(ctx, tx, sess2)
	if err != nil {
		t.Fatal(err)
	}
	foundHost2Standby := false
	for _, c := range q2 {
		if c.Provider == "claude" && c.Login == "standby@example.com" {
			foundHost2Standby = true
			if c.Reason != "Inactive login" || c.NeedsSwitch {
				t.Errorf("host-2 (claude_cli, no cswap) standby = reason:%q needsSwitch:%v, want 'Inactive login' false", c.Reason, c.NeedsSwitch)
			}
		}
	}
	if !foundHost2Standby {
		t.Errorf("host-2 grimm_quota missing claude standby@example.com: %+v", q2)
	}

	// 3. Antigravity claude-opus-5-5-medium stale (>15m) and unknown-length (window_seconds=NULL) meters:
	// Plans page shows Stale=true / Pace=nil, and Grimm marks "Meter unknown or stale" in both cases.
	if _, err := tx.Exec(ctx, `UPDATE usage_readings SET last_observed = now() - interval '20 minutes'
		WHERE provider = 'antigravity' AND account = 'zach' AND window_id = 'claude-gpt/7d'`); err != nil {
		t.Fatal(err)
	}
	plansStale, err := plans.List(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	qStale, err := quota(ctx, tx, sess1)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plansStale.Plans {
		if p.Provider == "antigravity" && p.Account == "zach" {
			for _, w := range p.Windows {
				if w.ID == "claude-gpt/7d" && !w.Stale {
					t.Errorf("Plans page did not mark stale antigravity claude-gpt/7d as Stale=true: %+v", w)
				}
			}
		}
	}
	for _, c := range qStale {
		if c.Provider == "antigravity" && c.Model == "claude-opus-5-5-medium" {
			if c.Eligible || c.Reason != "Meter unknown or stale" {
				t.Errorf("stale antigravity/claude-opus-5-5-medium = eligible:%v reason:%q, want false 'Meter unknown or stale'", c.Eligible, c.Reason)
			}
		}
	}
	// Unknown window_seconds (NULL, e.g. non-weekly/non-5h Antigravity bucket): Plans has Pace=nil, Grimm says "Meter unknown or stale".
	if _, err := tx.Exec(ctx, `UPDATE usage_readings SET last_observed = now(), window_seconds = NULL
		WHERE provider = 'antigravity' AND account = 'zach' AND window_id = 'claude-gpt/7d'`); err != nil {
		t.Fatal(err)
	}
	plansZeroSec, err := plans.List(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	qZeroSec, err := quota(ctx, tx, sess1)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plansZeroSec.Plans {
		if p.Provider == "antigravity" && p.Account == "zach" {
			for _, w := range p.Windows {
				if w.ID == "claude-gpt/7d" && w.Pace != nil {
					t.Errorf("Plans page had non-nil Pace for window_seconds=NULL: %+v", w)
				}
			}
		}
	}
	for _, c := range qZeroSec {
		if c.Provider == "antigravity" && c.Model == "claude-opus-5-5-medium" {
			if c.Eligible || c.Reason != "Meter unknown or stale" {
				t.Errorf("0-second antigravity/claude-opus-5-5-medium = eligible:%v reason:%q, want false 'Meter unknown or stale'", c.Eligible, c.Reason)
			}
		}
	}

	// 4. Provider-wide incident (login='') on host-1 must only mark the active login (zach) broken,
	// NOT the standby cswap login (standby@example.com), matching plan_host_auth on the Plans page.
	if _, err := tx.Exec(ctx, `INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at)
		VALUES('host-1','claude','','login_expired','transcript',now(),now())`); err != nil {
		t.Fatal(err)
	}
	q1Broken, err := quota(ctx, tx, sess1)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range q1Broken {
		if c.Provider == "claude" && c.Login == "zach" && c.Reason != "Login broken" {
			t.Errorf("active claude zach with login='' incident: reason = %q, want 'Login broken'", c.Reason)
		}
		if c.Provider == "claude" && c.Login == "standby@example.com" && c.Reason == "Login broken" {
			t.Errorf("standby claude login wrongly marked 'Login broken' by login='' incident: %+v", c)
		}
	}

	// 5. expected_remaining_pct on grimm_quota must match model_group_candidates's score formula
	// even when eligible_until caps the horizon earlier than resets_at.
	var rawScore, remPct, expPct float64
	if err := tx.QueryRow(ctx, `SELECT remaining_pct, expected_remaining_pct, raw_score
		FROM grimm_quota WHERE session_id = $1 AND provider = 'codex' AND login = 'zach'`, sess1).Scan(&remPct, &expPct, &rawScore); err != nil {
		t.Fatal(err)
	}
	if math.Abs((remPct-expPct)-rawScore) > 0.5 {
		t.Errorf("grimm_quota expected_remaining_pct disagrees with raw_score: rem=%.2f exp=%.2f raw_score=%.2f (rem-exp=%.2f)",
			remPct, expPct, rawScore, remPct-expPct)
	}
}

// TestGrimmBlocksUnsupportedAndDisabledProviders verifies that Grimm blocks both subscription
// providers disabled in provider_plan_settings (gemini, muse) and non-subscription providers
// (copilot, opencode, pi, omp) across CreateSession, Judge, and pick/pickManager.
func TestGrimmBlocksUnsupportedAndDisabledProviders(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	blocked := []string{"gemini", "muse", "copilot", "opencode", "pi", "omp"}
	for _, prov := range blocked {
		if _, err := r.s.CreateSession(ctx, r.acct, NewSession{
			Host: "host-1", Repo: "/w/app", ManagerProvider: prov, ManagerModel: prov + "-model",
		}); err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Errorf("CreateSession(%s) = %v, want disabled error", prov, err)
		}
	}

	// Judge must also reject copilot, opencode, pi, omp even if passed directly.
	var cands []Candidate
	for _, prov := range []string{"copilot", "opencode", "pi", "omp"} {
		cands = append(cands, Candidate{Provider: prov, Model: prov + "-1", Eligible: true})
	}
	for _, c := range Judge("builder", cands, nil) {
		if c.Eligible || c.Reason != "Provider disabled" {
			t.Errorf("Judge(%s) = eligible:%v reason:%q, want false 'Provider disabled'", c.Provider, c.Eligible, c.Reason)
		}
	}

	// pick(prefer) must refuse every blocked provider.
	sessID, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := r.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	sess, err := activeSession(ctx, tx, r.acct, sessID)
	if err != nil {
		t.Fatal(err)
	}
	for _, prov := range blocked {
		if _, err := pick(ctx, tx, sess, "builder", prov); err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Errorf("pick(prefer=%s) = %v, want disabled error", prov, err)
		}
	}
}
