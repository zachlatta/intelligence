package grimm

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func (r *rig) reportWithFable(includeFable bool) {
	r.t.Helper()
	claudeModels := []hostclient.Model{{ID: "claude-opus-5-5", Thinking: []string{"medium"}}}
	if includeFable {
		claudeModels = append(claudeModels, hostclient.Model{ID: "claude-fable-5-2"})
	}
	rep := hostclient.Report{Name: "host-1", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true,
		Providers: []hostclient.Provider{
			{Name: "claude", Available: true, Models: claudeModels},
			{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "gpt-6.2-sol", Thinking: []string{"high"}}}},
			{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "gemini-4-neon-medium"}}},
		},
		Workspaces: []hostclient.Workspace{{ID: "ws-1", Name: "grimm", Kind: "worktree", Status: "running", Directory: "/w/app-grimm"}},
		Projects:   r.projects,
		Agents:     r.agents}}
	if err := r.reg.Record(r.t.Context(), rep, time.Now()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) addFableMeters(fableUsed, shared7dUsed, short5hUsed int) {
	r.t.Helper()
	r.exec(`DELETE FROM usage_readings WHERE provider = 'claude' AND account = 'zach' AND window_id IN ('fable/7d', '7d', '5h')`)
	r.exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed) VALUES
		('claude','zach','fable/7d',604800,$1,now()+interval '1 day',now(),now()),
		('claude','zach','7d',604800,$2,now()+interval '1 day',now(),now()),
		('claude','zach','5h',18000,$3,now()+interval '2 hours',now(),now())`,
		fableUsed, shared7dUsed, short5hUsed)
}

func TestCLIHireModelFlagAndDocs(t *testing.T) {
	t.Parallel()
	c, err := ParseCLI([]string{"ctl", "hire", "--role", "analyst", "--model", "claude/claude-fable-5-2", "Audit", "metrics"}, strings.NewReader(""))
	if err != nil {
		t.Fatalf("ParseCLI --model provider/model: %v", err)
	}
	if c.Verb != "hire" || c.Role != "analyst" || c.Model != "claude/claude-fable-5-2" || c.Text != "Audit metrics" {
		t.Fatalf("got %+v", c)
	}

	c2, err := ParseCLI([]string{"ctl", "hire", "--role", "researcher", "--provider", "claude", "--model", "claude-fable-5-2", "-"}, strings.NewReader("Read docs\n"))
	if err != nil {
		t.Fatalf("ParseCLI --provider + --model: %v", err)
	}
	if c2.Provider != "claude" || c2.Model != "claude-fable-5-2" || c2.Text != "Read docs" {
		t.Fatalf("got %+v", c2)
	}

	if !strings.Contains(CLIUsage, "--model") {
		t.Errorf("CLIUsage does not document --model:\n%s", CLIUsage)
	}
	prompt := managerPrompt(Session{Repo: "/w/app", Branch: "grimm/1", Host: "host-1", MaxWorkers: DefaultMaxWorkers}, nil, nil)
	if !strings.Contains(prompt, "--model") {
		t.Errorf("managerPrompt does not document --model")
	}
}

func TestDefaultAutoHireNeverPicksFable52(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()

	// Host reports claude-fable-5-2 with 100% remaining headroom, but it is not in any model group.
	r.reportWithFable(true)
	r.addFableMeters(0, 20, 10)

	for _, tc := range []struct {
		role, provider string
	}{
		{"analyst", ""},
		{"researcher", ""},
		{"prototyper", ""},
		{"worker", ""},
		{"analyst", "claude"},
	} {
		out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
			Verb:     "hire",
			Role:     tc.role,
			Provider: tc.provider,
			Text:     "Check something",
		})
		if err != nil {
			t.Fatalf("auto-hire role=%s provider=%q failed: %v", tc.role, tc.provider, err)
		}
		if strings.Contains(out, "claude-fable-5-2") {
			t.Fatalf("auto-hire role=%s provider=%q unexpectedly picked Fable 5.2: %s", tc.role, tc.provider, out)
		}
		_ = r.take(hostclient.CreateAgentKind)
	}
	_ = id
}

func TestExplicitFable52HireSucceedsAndRespectsRolePolicy(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()

	r.reportWithFable(true)
	r.addFableMeters(10, 20, 15)

	// 1. Explicit --model claude/claude-fable-5-2 on analyst.
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:  "hire",
		Role:  "analyst",
		Name:  "fable-analyst",
		Model: "claude/claude-fable-5-2",
		Text:  "Analyze the architecture",
	})
	if err != nil {
		t.Fatalf("explicit --model claude/claude-fable-5-2 failed: %v", err)
	}
	if !strings.Contains(out, "claude/claude-fable-5-2") || !strings.Contains(out, "fable/7d") {
		t.Fatalf("unexpected hired line: %s", out)
	}
	cmd := r.take(hostclient.CreateAgentKind)
	if cmd.Args["provider"] != "claude" || cmd.Args["model"] != "claude-fable-5-2" {
		t.Fatalf("create_agent args = %+v, want claude/claude-fable-5-2", cmd.Args)
	}
	// the hire runs on the login the balancer picked: on a broker host, that login's own credentials
	var login string
	if err := r.d.Owner.QueryRow(ctx, `SELECT login FROM grimm_workers WHERE name = 'fable-analyst'`).Scan(&login); err != nil || login == "" || cmd.Args["login"] != login {
		t.Fatalf("create_agent login %v, hired on %q (%v)", cmd.Args["login"], login, err)
	}

	// 2. Explicit --provider claude/claude-fable-5-2 on researcher.
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:     "hire",
		Role:     "researcher",
		Name:     "fable-researcher",
		Provider: "claude/claude-fable-5-2",
		Text:     "Research options",
	})
	if err != nil {
		t.Fatalf("explicit --provider claude/claude-fable-5-2 failed: %v", err)
	}
	if !strings.Contains(out, "claude/claude-fable-5-2") {
		t.Fatalf("unexpected hired line: %s", out)
	}
	_ = r.take(hostclient.CreateAgentKind)

	// 3. Explicit bare --model claude-fable-5-2 on prototyper.
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:  "hire",
		Role:  "prototyper",
		Name:  "fable-proto",
		Model: "claude-fable-5-2",
		Text:  "Build a prototype",
	})
	if err != nil {
		t.Fatalf("bare --model claude-fable-5-2 failed: %v", err)
	}
	if !strings.Contains(out, "claude/claude-fable-5-2") {
		t.Fatalf("unexpected hired line: %s", out)
	}
	_ = r.take(hostclient.CreateAgentKind)

	// 4. Explicit --provider claude --model claude-fable-5-2 on worker.
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:     "hire",
		Role:     "worker",
		Name:     "fable-worker",
		Provider: "claude",
		Model:    "claude-fable-5-2",
		Text:     "Do work",
	})
	if err != nil {
		t.Fatalf("--provider claude --model claude-fable-5-2 failed: %v", err)
	}
	if !strings.Contains(out, "claude/claude-fable-5-2") {
		t.Fatalf("unexpected hired line: %s", out)
	}
	_ = r.take(hostclient.CreateAgentKind)

	// 5. /spawn --model claude/claude-fable-5-2 works too.
	if _, err := r.s.Post(ctx, r.acct, id, "/spawn --role analyst --model claude/claude-fable-5-2 check spawn"); err != nil {
		t.Fatalf("/spawn --model failed: %v", err)
	}
	cmd = r.take(hostclient.CreateAgentKind)
	if cmd.Args["provider"] != "claude" || cmd.Args["model"] != "claude-fable-5-2" {
		t.Fatalf("/spawn create_agent args = %+v, want claude/claude-fable-5-2", cmd.Args)
	}

	// 6. reviewer and checker still enforce Opus 5.5 policy.
	for _, pinnedRole := range []string{"reviewer", "checker"} {
		_, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
			Verb:  "hire",
			Role:  pinnedRole,
			Model: "claude/claude-fable-5-2",
			Text:  "Review changes",
		})
		if err == nil || !strings.Contains(err.Error(), "claude-opus-5-5 only") {
			t.Fatalf("role=%s with Fable 5.2: got err=%v, want Opus 5.5 policy refusal", pinnedRole, err)
		}
	}

	// 7. Conflicting --provider and --model is refused.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:     "hire",
		Role:     "analyst",
		Provider: "codex",
		Model:    "claude/claude-fable-5-2",
		Text:     "Conflicting flags",
	}); err == nil {
		t.Fatal("expected error for conflicting --provider codex and --model claude/claude-fable-5-2")
	}
}

func TestExplicitFable52HireFailsCleanlyOnHeadroomAuthOrUnavailable(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	_ = r.ready()

	hireFable := func() error {
		_, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
			Verb:  "hire",
			Role:  "analyst",
			Model: "claude/claude-fable-5-2",
			Text:  "Test",
		})
		return err
	}

	// 1. Model not in host's provider_models.
	r.reportWithFable(false)
	r.addFableMeters(10, 20, 10)
	if err := hireFable(); err == nil || !strings.Contains(err.Error(), "not available on host-1") {
		t.Fatalf("unavailable model: got %v, want 'not available on host-1'", err)
	}

	// Enable model on host for remaining checks.
	r.reportWithFable(true)

	// 2. Exhausted fable/7d headroom (<= 5% remaining).
	r.addFableMeters(96, 20, 10)
	if err := hireFable(); err == nil || !strings.Contains(err.Error(), "Quota reserve") {
		t.Fatalf("exhausted fable/7d: got %v, want Quota reserve", err)
	}

	// 3. Exhausted shared 7d headroom (<= 5% remaining).
	r.addFableMeters(10, 96, 10)
	if err := hireFable(); err == nil || !strings.Contains(err.Error(), "Quota reserve") {
		t.Fatalf("exhausted 7d: got %v, want Quota reserve", err)
	}

	// 4. Exhausted 5h short window (<= 5% remaining).
	r.addFableMeters(10, 20, 96)
	if err := hireFable(); err == nil || !strings.Contains(err.Error(), "Short-window quota unavailable") {
		t.Fatalf("exhausted 5h: got %v, want Short-window quota unavailable", err)
	}

	// 5. Stale fable/7d meter (> 15m old).
	r.addFableMeters(10, 20, 10)
	r.exec(`UPDATE usage_readings SET last_observed = now() - interval '20 minutes' WHERE provider = 'claude' AND account = 'zach' AND window_id = 'fable/7d'`)
	if err := hireFable(); err == nil || !strings.Contains(err.Error(), "unknown or stale") {
		t.Fatalf("stale fable/7d: got %v, want unknown or stale", err)
	}

	// 6. Inactive Claude login on host-1.
	r.addFableMeters(10, 20, 10)
	r.exec(`DELETE FROM usage_active WHERE host = 'host-1' AND provider = 'claude'`)
	if err := hireFable(); err == nil || !strings.Contains(err.Error(), "Inactive login") {
		t.Fatalf("inactive login: got %v, want Inactive login", err)
	}

	// 7. Restore active login, add unresolved login incident -> Login broken.
	r.exec(`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1','claude','zach',now(),now())`)
	r.exec(`INSERT INTO login_incidents(host,provider,login,reason,message,source,opened_at,last_seen_at) VALUES('host-1','claude','zach','login_expired','token expired','meter',now(),now())`)
	if err := hireFable(); err == nil || !strings.Contains(err.Error(), "Login broken") {
		t.Fatalf("broken login: got %v, want Login broken", err)
	}

	// 8. Disabled claude provider -> refused.
	r.exec(`UPDATE login_incidents SET resolved_at = now(), resolved_by = 'manual' WHERE host = 'host-1'`)
	r.exec(`INSERT INTO provider_plan_settings (provider, enabled) VALUES ('claude', false) ON CONFLICT (provider) DO UPDATE SET enabled = false`)
	if err := hireFable(); err == nil || !strings.Contains(err.Error(), "provider claude is disabled") {
		t.Fatalf("disabled provider: got %v, want provider claude is disabled", err)
	}
}

func TestQuotaSurfacesFable52OptInWhenAvailable(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	_ = r.ready()

	// 1. Not available on host: no opt-in line.
	r.reportWithFable(false)
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "quota"})
	if err != nil {
		t.Fatalf("quota without fable: %v", err)
	}
	if strings.Contains(out, "claude-fable-5-2") || strings.Contains(out, "Opt-in") {
		t.Fatalf("quota unexpectedly showed Fable when not on host:\n%s", out)
	}

	// 2. Available on host with healthy headroom: shown as OPT-IN, never NEXT HIRE.
	r.reportWithFable(true)
	r.addFableMeters(10, 20, 15)
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "quota"})
	if err != nil {
		t.Fatalf("quota with fable: %v", err)
	}
	if !strings.Contains(out, "Opt-in only") || !strings.Contains(out, "claude/claude-fable-5-2") || !strings.Contains(out, "fable/7d") || !strings.Contains(out, "OPT-IN") {
		t.Fatalf("quota missing Fable 5.2 opt-in line:\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "claude-fable-5-2") && strings.Contains(line, "NEXT HIRE") {
			t.Fatalf("Fable 5.2 must not be marked NEXT HIRE:\n%s", out)
		}
	}

	// 3. Available on host with exhausted fable/7d: shown as opt-in unavailable.
	r.addFableMeters(96, 20, 15)
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "quota"})
	if err != nil {
		t.Fatalf("quota with exhausted fable: %v", err)
	}
	if !strings.Contains(out, "claude/claude-fable-5-2") || !strings.Contains(out, "opt-in unavailable: Quota reserve") {
		t.Fatalf("quota did not report exhausted Fable 5.2 opt-in status:\n%s", out)
	}
}

func TestOptInQuotaViewDisconnectedHostAndDisjointPolicy(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()

	// Report claude-fable-5-2 and an extra non-group codex model (gpt-6.2-mini) on host-1.
	rep := hostclient.Report{Name: "host-1", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true,
		Providers: []hostclient.Provider{
			{Name: "claude", Available: true, Models: []hostclient.Model{
				{ID: "claude-opus-5-5", Thinking: []string{"medium"}},
				{ID: "claude-fable-5-2"},
			}},
			{Name: "codex", Available: true, Models: []hostclient.Model{
				{ID: "gpt-6.2-sol", Thinking: []string{"high"}},
				{ID: "gpt-6.2-mini", Thinking: []string{"medium"}, DefaultThinking: "medium"},
			}},
			{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "gemini-4-neon-medium"}}},
		},
		Workspaces: []hostclient.Workspace{{ID: "ws-1", Name: "grimm", Kind: "worktree", Status: "running", Directory: "/w/app-grimm"}},
		Agents:     r.agents}}
	if err := r.reg.Record(ctx, rep, time.Now()); err != nil {
		t.Fatal(err)
	}
	r.addFableMeters(10, 20, 15)

	// 1. Read-only SQL view grimm_opt_in_quota exposes claude/claude-fable-5-2 with fable/7d.
	var longWin, reason string
	var eligible bool
	if err := r.d.Owner.QueryRow(ctx, `SELECT long_window, eligible, reason
		FROM grimm_opt_in_quota
		WHERE session_id = $1 AND provider = 'claude' AND model = 'claude-fable-5-2'`, id).
		Scan(&longWin, &eligible, &reason); err != nil {
		t.Fatalf("query grimm_opt_in_quota: %v", err)
	}
	if longWin != "fable/7d" || !eligible || reason != "" {
		t.Fatalf("grimm_opt_in_quota fable = (%q, %v, %q), want (fable/7d, true, '')", longWin, eligible, reason)
	}

	// 2. DisjointFrom/avoid (F2): hire a live builder on codex, then hiring a verifier on a
	// non-group codex opt-in model must be refused by verifier's policy.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:     "hire",
		Role:     "builder",
		Name:     "codex-builder",
		Provider: "codex",
		Text:     "Build the feature",
	}); err != nil {
		t.Fatalf("hire codex builder: %v", err)
	}
	_ = r.take(hostclient.CreateAgentKind)

	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:  "hire",
		Role:  "verifier",
		Name:  "codex-verifier",
		Model: "codex/gpt-6.2-mini",
		Text:  "Verify the feature",
	}); err == nil || !strings.Contains(err.Error(), "never share the builder's vendor") {
		t.Fatalf("verifier on opt-in codex model with live codex builder: got %v, want disjoint vendor refusal", err)
	}

	// 3. Disconnected host (F1): hosts.providers is preserved while h.connected = false and
	// paseo_error <> '' -> explicit Fable 5.2 hire and ctl quota must report Host not connected to Paseo.
	r.exec(`UPDATE hosts SET connected = false, paseo_error = 'connection refused' WHERE name = 'host-1'`)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb:  "hire",
		Role:  "analyst",
		Model: "claude/claude-fable-5-2",
		Text:  "Analyze while disconnected",
	}); err == nil || !strings.Contains(err.Error(), "Host not connected to Paseo") {
		t.Fatalf("disconnected host opt-in hire: got %v, want Host not connected to Paseo", err)
	}
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "quota"})
	if err != nil {
		t.Fatalf("quota on disconnected host: %v", err)
	}
	if !strings.Contains(out, "opt-in unavailable: Host not connected to Paseo") {
		t.Fatalf("quota on disconnected host did not report Host not connected to Paseo:\n%s", out)
	}
}
