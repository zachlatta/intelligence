package grimm

import (
	"math"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/usage"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestGrimmAndPlansPageAgreeOnPlansHeadroomAndStatus verifies that Grimm's quota view/balancer
// and the Plans page (fleet.Registry.Plans) derive plans, disabled providers, per-host login
// status (active, standby/switchable, broken, non-cswap claude_cli), remaining %, and expected
// remaining % from the same unified source of truth.
func TestGrimmAndPlansPageAgreeOnPlansHeadroomAndStatus(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	// Add a second host (host-2) that uses claude_cli (no cswap), while host-1 uses cswap.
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

	// Also add a disabled provider (muse) and a second Claude login (standby@example.com) in cswap slot 2 on host-1,
	// plus a claude_cli source (no slot) for standby@example.com on host-2.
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
		('muse','default','7d',604800,15,now()+interval '3 days',now(),now())`)
	r.exec(`INSERT INTO usage_active(host,provider,account,since,until) VALUES
		('host-2','claude','zach',now(),now()),
		('host-1','muse','default',now(),now())`)

	// Add muse to host-1's catalog so we can include it in a model group, then disable muse in provider_plan_settings.
	rep1 := hostclient.Report{Name: "host-1", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true,
		Providers: []hostclient.Provider{
			{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Thinking: []string{"medium"}}}},
			{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "gpt-6.2-sol", Thinking: []string{"high"}}}},
			{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "gemini-4-neon-medium"}}},
			{Name: "muse", Available: true, Models: []hostclient.Model{{ID: "muse-1"}}},
		},
		Workspaces: []hostclient.Workspace{{ID: "ws-1", Name: "grimm", Kind: "worktree", Status: "running", Directory: "/w/app-grimm"}}}}
	if err := r.reg.Record(ctx, rep1, time.Now()); err != nil {
		t.Fatal(err)
	}

	// Put standby@example.com, muse, and a codex member with eligible_until earlier than resets_at into a model group.
	eligibleUntil := time.Now().UTC().Add(12 * time.Hour)
	wf := workflow.NewEngine(r.d.Owner, time.Now)
	if _, err := wf.SaveModelGroup(ctx, r.acct, "", workflow.ModelGroup{Name: "Extra", Members: []workflow.ModelMember{
		{Provider: "claude", Model: "claude-opus-5-5", Thinking: "medium", Login: "standby@example.com", LongWindow: "7d", Enabled: true},
		{Provider: "muse", Model: "muse-1", Thinking: "", Login: "default", LongWindow: "7d", Enabled: true},
		{Provider: "codex", Model: "gpt-6.2-sol", Thinking: "high", Login: "zach", LongWindow: "7d", EligibleUntil: &eligibleUntil, Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	// Now disable muse in provider_plan_settings (the single source of truth).
	r.exec(`UPDATE provider_plan_settings SET enabled = false WHERE provider = 'muse'`)

	sess1, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	sess2, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-2", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Disabled providers in provider_plan_settings must be omitted from BOTH Plans page and grimm_quota.
	plansView, err := r.reg.Plans(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plansByKey := map[[2]string]struct {
		hostStatus map[string]string
		remPct     map[string]*float64
	}{}
	for _, p := range plansView.Plans {
		if p.Provider == "muse" {
			t.Fatalf("Plans page included disabled provider muse")
		}
		entry := plansByKey[[2]string{p.Provider, p.Account}]
		entry.hostStatus = map[string]string{}
		entry.remPct = map[string]*float64{}
		for _, h := range p.Hosts {
			entry.hostStatus[h.Host] = h.Status
		}
		for _, w := range p.Windows {
			entry.remPct[w.ID] = w.RemainingPct
		}
		plansByKey[[2]string{p.Provider, p.Account}] = entry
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
	for _, c := range q1 {
		if c.Provider == "muse" {
			t.Errorf("grimm_quota on host-1 included disabled provider muse: %+v", c)
		}
		p, ok := plansByKey[[2]string{c.Provider, c.Login}]
		if !ok {
			t.Errorf("grimm_quota has %s/%s which is missing from Plans page", c.Provider, c.Login)
			continue
		}
		// Remaining % must match Plans page exactly.
		wantRem := p.remPct[c.LongWindow]
		if (c.RemainingPct == nil) != (wantRem == nil) || (wantRem != nil && math.Abs(*c.RemainingPct-*wantRem) > 0.01) {
			t.Errorf("remaining_pct mismatch for %s %s %s: grimm=%v plans=%v", c.Provider, c.Login, c.LongWindow, c.RemainingPct, wantRem)
		}
		// Per-host auth status must agree: active login on host-1 is eligible, standby cswap login needs switch.
		if c.Provider == "claude" && c.Login == "standby@example.com" {
			if p.hostStatus["host-1"] != "standby" {
				t.Errorf("Plans page host-1 status for standby = %q, want standby", p.hostStatus["host-1"])
			}
			if c.Reason != "Needs login switch" || c.Eligible {
				t.Errorf("grimm_quota host-1 standby = eligible:%v reason:%q, want false 'Needs login switch'", c.Eligible, c.Reason)
			}
		}
	}

	// 2. On host-2 (auth_source = claude_cli, NO cswap slot), standby@example.com must NOT say "Needs login switch"
	// even though usage_accounts.slot = 2 from host-1; it must say "Inactive login".
	q2, err := quota(ctx, tx, sess2)
	if err != nil {
		t.Fatal(err)
	}
	foundHost2Standby := false
	for _, c := range q2 {
		if c.Provider == "claude" && c.Login == "standby@example.com" {
			foundHost2Standby = true
			if c.Reason != "Inactive login" {
				t.Errorf("host-2 (claude_cli, no cswap) standby reason = %q, want 'Inactive login'", c.Reason)
			}
		}
	}
	if !foundHost2Standby {
		t.Errorf("host-2 grimm_quota missing claude standby@example.com: %+v", q2)
	}

	// 3. Provider-wide incident (login='') on host-1 must only mark the active login (zach) broken,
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

	// 4. expected_remaining_pct on grimm_quota must match model_group_candidates's score formula
	// (including eligible_until earlier than resets_at).
	var rawScore, remPct, expPct float64
	if err := tx.QueryRow(ctx, `SELECT remaining_pct, expected_remaining_pct, raw_score
		FROM grimm_quota WHERE session_id = $1 AND provider = 'codex' AND login = 'zach'`, sess1).Scan(&remPct, &expPct, &rawScore); err != nil {
		t.Fatal(err)
	}
	// Because Frontier has no eligible_until and Extra has eligible_until=12h (higher score),
	// DISTINCT ON picks the higher-scoring entry (Extra, eligible_until=12h), where raw_score = remaining_pct - expected_remaining_pct.
	if math.Abs((remPct-expPct)-rawScore) > 0.5 {
		t.Errorf("grimm_quota expected_remaining_pct disagrees with raw_score: rem=%.2f exp=%.2f raw_score=%.2f (rem-exp=%.2f)",
			remPct, expPct, rawScore, remPct-expPct)
	}
}
