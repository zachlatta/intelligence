package plans_test

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/plans"
	"github.com/zachlatta/intelligence/internal/usage"
)

func TestListAndDisabledProviders(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()

	disabled, err := plans.DisabledProviders(ctx, d.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if !plans.IsDisabled(disabled, "muse") || !plans.IsDisabled(disabled, "gemini") {
		t.Fatalf("default disabled providers = %v, want muse and gemini", disabled)
	}
	if plans.IsDisabled(disabled, "claude") || plans.IsDisabled(disabled, "codex") || plans.IsDisabled(disabled, "antigravity") {
		t.Fatalf("unexpected disabled provider in %v", disabled)
	}
	if err := plans.CheckProvider(disabled, "gemini"); err == nil {
		t.Fatal("CheckProvider(gemini) = nil, want error")
	}
	if err := plans.CheckProvider(disabled, "claude"); err != nil {
		t.Fatalf("CheckProvider(claude) = %v, want nil", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	for _, q := range []string{
		`INSERT INTO accounts (username, password_hash, role_name) VALUES ('zach', 'x', 'zach_role')`,
		`INSERT INTO hosts (name, last_seen) VALUES ('host-1', now()), ('host-2', now())`,
		`INSERT INTO usage_accounts (provider, account, label, slot, first_seen, last_seen) VALUES
			('claude', 'active@example.com', 'active@example.com', 1, now(), now()),
			('claude', 'standby@example.com', 'standby@example.com', 2, now(), now()),
			('muse', 'default', 'Muse', NULL, now(), now())`,
		`INSERT INTO usage_sources (host, provider, account, ok, slot, auth_source, note, observed_at, received_at) VALUES
			('host-1', 'claude', 'active@example.com', true, 1, 'cswap', 'ok note', now(), now()),
			('host-1', 'claude', 'standby@example.com', true, 2, 'cswap', '', now(), now()),
			('host-2', 'claude', 'standby@example.com', true, NULL, 'claude_cli', '', now(), now()),
			('host-1', 'muse', 'default', true, NULL, 'muse_cli', '', now(), now())`,
		`INSERT INTO usage_active (host, provider, account, since, until) VALUES
			('host-1', 'claude', 'active@example.com', now(), now()),
			('host-2', 'claude', 'standby@example.com', now(), now())`,
	} {
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
		VALUES ('claude', 'active@example.com', '7d', $1, 25, $2, $3, $3)`, usage.Week, now.Add(3*24*time.Hour), now); err != nil {
		t.Fatal(err)
	}

	v, err := plans.List(ctx, d.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Plans) != 2 {
		t.Fatalf("got %d plans (want 2, muse hidden): %+v", len(v.Plans), v.Plans)
	}
	active, standby := v.Plans[0], v.Plans[1]
	if active.Account != "active@example.com" || len(active.ActiveOn) != 1 || active.ActiveOn[0] != "host-1" || active.Note != "ok note" {
		t.Errorf("active plan = %+v", active)
	}
	if len(active.Windows) != 1 || active.Windows[0].RemainingPct == nil || *active.Windows[0].RemainingPct != 75 {
		t.Errorf("active windows = %+v", active.Windows)
	}
	if standby.Account != "standby@example.com" || len(standby.ActiveOn) != 1 || standby.ActiveOn[0] != "host-2" {
		t.Errorf("standby plan = %+v", standby)
	}
	if len(standby.Hosts) != 2 {
		t.Fatalf("standby hosts = %+v", standby.Hosts)
	}
	// host-2 is active (claude_cli, not switchable), host-1 is standby (cswap, switchable).
	if standby.Hosts[0].Host != "host-2" || !standby.Hosts[0].Active || standby.Hosts[0].Switchable {
		t.Errorf("standby host-2 = %+v, want active=true switchable=false", standby.Hosts[0])
	}
	if standby.Hosts[1].Host != "host-1" || standby.Hosts[1].Active || !standby.Hosts[1].Switchable {
		t.Errorf("standby host-1 = %+v, want active=false switchable=true", standby.Hosts[1])
	}
}

// A spawn on a host holding broker leases runs on the leased login with the most headroom; a host
// with none (its own login) gets "".
func TestBrokerLogin(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	for _, q := range []string{
		`INSERT INTO hosts (name, last_seen) VALUES ('host-1', now()), ('host-2', now())`,
		`INSERT INTO usage_accounts (provider, account, label, first_seen, last_seen) VALUES
			('claude', 'tight@example.com', '', now(), now()), ('claude', 'roomy@example.com', '', now(), now()),
			('claude', 'stale@example.com', '', now(), now()), ('claude', 'own@example.com', '', now(), now())`,
		`INSERT INTO usage_sources (host, provider, account, ok, auth_source, observed_at, received_at) VALUES
			('host-1', 'claude', 'tight@example.com', true, 'broker', now(), now()),
			('host-1', 'claude', 'roomy@example.com', true, 'broker', now(), now()),
			('host-1', 'claude', 'stale@example.com', true, 'broker', now(), now() - interval '1 hour'),
			('host-2', 'claude', 'own@example.com', true, 'cswap', now(), now())`,
		`INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed) VALUES
			('claude', 'tight@example.com', '7d', 604800, 90, now() + interval '3 days', now(), now()),
			('claude', 'roomy@example.com', '7d', 604800, 10, now() + interval '3 days', now(), now())`,
	} {
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := plans.BrokerLogin(ctx, d.Owner, "host-1", "claude"); err != nil || got != "roomy@example.com" {
		t.Fatalf("host-1: %q %v", got, err)
	}
	if got, err := plans.BrokerLogin(ctx, d.Owner, "host-2", "claude"); err != nil || got != "" {
		t.Fatalf("host-2: %q %v", got, err)
	}
	if got, err := plans.BrokerLogin(ctx, d.Owner, "host-1", "codex"); err != nil || got != "" {
		t.Fatalf("codex: %q %v", got, err)
	}
	// A host whose provider is routed through Intelligence's gateway (usage_sources.gateway) must
	// not be pinned to a local broker lease directory even while it still holds leases for
	// metering: binding INTELLIGENCE_CREDENTIALS_DIR bypasses the gateway.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO usage_sources (host, provider, account, ok, gateway, observed_at, received_at)
		VALUES ('host-1', 'claude', '', true, true, now(), now())`); err != nil {
		t.Fatal(err)
	}
	if got, err := plans.BrokerLogin(ctx, d.Owner, "host-1", "claude"); err != nil || got != "" {
		t.Fatalf("gateway-routed host-1: %q %v, want empty so the gateway routes it", got, err)
	}
}
