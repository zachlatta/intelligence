package fleet

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/usage"
)

func TestRecordPreservesProvidersWhenDisconnectedOrZeroProvidersAt(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	now := time.Now().UTC().Truncate(time.Second)

	// 1. Connected report with providers and non-zero ProvidersAt.
	rep := hostclient.Report{
		Name:        "host-1",
		CollectedAt: now,
		Paseo: hostclient.PaseoStatus{
			Connected:   true,
			ProvidersAt: now,
			Providers: []hostclient.Provider{
				{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Thinking: []string{"high"}}}},
			},
		},
	}
	if err := r.Record(ctx, rep, now); err != nil {
		t.Fatal(err)
	}

	// Set up an account, model group, and fresh usage so model_group_candidates is eligible.
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO accounts(username, password_hash, role_name) VALUES('zach', '-', 'zach_role')`, nil},
		{`INSERT INTO host_keys(host, account_id, key_hash, created_at) SELECT 'host-1', id, 'k', now() FROM accounts`, nil},
		{`INSERT INTO model_groups(account_id, name, token) SELECT id, 'Frontier', 'frontier_model' FROM accounts`, nil},
		{`INSERT INTO usage_accounts(provider, account, label, first_seen, last_seen) VALUES('claude', 'acct@example.com', 'acct@example.com', $1, $1)`, []any{now}},
		{`INSERT INTO model_group_members(account_id, group_id, position, provider, model, thinking, login, long_window)
			SELECT account_id, id, 0, 'claude', 'claude-opus-5-5', 'high', 'acct@example.com', '7d' FROM model_groups`, nil},
		{`INSERT INTO usage_sources(host, provider, account, ok, auth_source, observed_at, received_at) VALUES('host-1', 'claude', 'acct@example.com', true, 'claude_cli', $1, $1)`, []any{now}},
		{`INSERT INTO usage_active(host, provider, account, since, until) VALUES('host-1', 'claude', 'acct@example.com', $1, $1)`, []any{now}},
		{`INSERT INTO usage_readings(provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
			VALUES('claude', 'acct@example.com', '7d', $1, 20, $2, $3, $3)`, []any{usage.Week, now.Add(4 * 24 * time.Hour), now}},
	} {
		if _, err := d.Owner.Exec(ctx, stmt.q, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	var eligible bool
	var reason string
	if err := d.Owner.QueryRow(ctx, `SELECT eligible, reason FROM model_group_candidates WHERE host='host-1'`).Scan(&eligible, &reason); err != nil {
		t.Fatal(err)
	}
	if !eligible || reason != "" {
		t.Fatalf("connected: eligible=%v reason=%q, want true ''", eligible, reason)
	}

	// 2. Disconnected report (like Snapshot() while Paseo is reconnecting): empty Providers, zero ProvidersAt.
	disconn := hostclient.Report{
		Name:        "host-1",
		CollectedAt: now.Add(5 * time.Second),
		Paseo: hostclient.PaseoStatus{
			Connected: false,
			Error:     "connecting to the Paseo daemon",
		},
	}
	if err := r.Record(ctx, disconn, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}

	// hosts.providers must be preserved, not wiped to [].
	var provCount int
	if err := d.Owner.QueryRow(ctx, `SELECT jsonb_array_length(providers) FROM hosts WHERE name='host-1'`).Scan(&provCount); err != nil {
		t.Fatal(err)
	}
	if provCount != 1 {
		t.Fatalf("after disconnect: jsonb_array_length(providers) = %d, want 1 (preserved)", provCount)
	}

	// model_group_candidates should report "Host not connected to Paseo", NOT "Provider unavailable".
	if err := d.Owner.QueryRow(ctx, `SELECT eligible, reason FROM model_group_candidates WHERE host='host-1'`).Scan(&eligible, &reason); err != nil {
		t.Fatal(err)
	}
	if eligible || reason != "Host not connected to Paseo" {
		t.Fatalf("while disconnected: eligible=%v reason=%q, want false 'Host not connected to Paseo'", eligible, reason)
	}

	// 3. Connected report before DaemonStatus returns (ProvidersAt is zero, Providers is nil): still preserve previous providers!
	reconnNoStatus := hostclient.Report{
		Name:        "host-1",
		CollectedAt: now.Add(10 * time.Second),
		Paseo: hostclient.PaseoStatus{
			Connected: true,
		},
	}
	if err := r.Record(ctx, reconnNoStatus, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT jsonb_array_length(providers) FROM hosts WHERE name='host-1'`).Scan(&provCount); err != nil {
		t.Fatal(err)
	}
	if provCount != 1 {
		t.Fatalf("after reconnect with zero ProvidersAt: jsonb_array_length(providers) = %d, want 1 (preserved)", provCount)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT eligible, reason FROM model_group_candidates WHERE host='host-1'`).Scan(&eligible, &reason); err != nil {
		t.Fatal(err)
	}
	if !eligible || reason != "" {
		t.Fatalf("after reconnect with preserved providers: eligible=%v reason=%q, want true ''", eligible, reason)
	}
}
