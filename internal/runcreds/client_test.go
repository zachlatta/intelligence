package runcreds

import (
	"errors"
	"testing"
	"time"
)

// enroll gives account the host, as joining with a host key does.
func (f fixture) enroll(t *testing.T, account int64, host string) {
	t.Helper()
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, 'h-' || $1, now())`,
		host, account); err != nil {
		t.Fatal(err)
	}
}

// A client gateway token is a named, host-scoped igt_ a signed-in user mints for an interactive
// client: long-lived (a year unless asked, up to MaxClientTTL), on one of the account's hosts, for
// model providers only, and with no token cap unless one is asked for.
func TestMintClientGateway(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.enroll(t, 1, "host-a")
	f.enroll(t, 2, "host-b")
	now := f.clk.now().UTC().Truncate(time.Microsecond)

	sec, g, err := f.s.MintClientGateway(ctx, 1, ClientGatewaySpec{Name: " T3 Code laptop ", Host: "host-a",
		Providers: []string{"codex", "claude", "claude"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := HashGatewayToken(sec.Reveal()); !ok {
		t.Fatal("no igt_ token")
	}
	if g.Name != "T3 Code laptop" || g.Host != "host-a" || g.RunCredentialID != "" || len(g.Routes) != 0 ||
		len(g.Providers) != 2 || g.Providers[0] != "claude" || g.Providers[1] != "codex" {
		t.Fatalf("minted %+v", g)
	}
	if want := now.Add(DefaultClientTTL); !g.ExpiresAt.Equal(want) {
		t.Errorf("expires %v, want %v (a year)", g.ExpiresAt, want)
	}
	// No cap unless asked: a long-lived interactive token is never cut off by a default cap.
	if g.CapTokens != 0 || g.CapSource != "" {
		t.Errorf("unasked cap %d %q", g.CapTokens, g.CapSource)
	}
	var (
		name       string
		capTokens  *int64
		hashLen    int
		expires    time.Time
		runCredNil bool
	)
	if err := f.d.Owner.QueryRow(ctx, `SELECT client_name, cap_tokens, octet_length(token_hash), expires_at, run_credential_id IS NULL
		FROM derived_credentials WHERE id = $1`, g.ID).Scan(&name, &capTokens, &hashLen, &expires, &runCredNil); err != nil {
		t.Fatal(err)
	}
	if name != "T3 Code laptop" || capTokens != nil || hashLen != 32 || !expires.Equal(g.ExpiresAt) || !runCredNil {
		t.Errorf("row: name %q cap %v hash %d expires %v host-scoped %v", name, capTokens, hashLen, expires, runCredNil)
	}

	// Asked for: a cap, a budget and a longer life are kept; past MaxClientTTL is MaxClientTTL.
	budget := 25.0
	_, g, err = f.s.MintClientGateway(ctx, 1, ClientGatewaySpec{Name: "capped", Host: "host-a", Providers: []string{"claude"},
		CapTokens: 5_000_000, BudgetUSD: &budget, TTL: 100 * 365 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if g.CapTokens != 5_000_000 || g.CapSource != CapRequested || g.BudgetUSD == nil || *g.BudgetUSD != 25 ||
		!g.ExpiresAt.Equal(now.Add(MaxClientTTL)) {
		t.Errorf("asked-for mint %+v", g)
	}

	// Refused: another account's host, an unknown host, no name, a secret-injection route as a
	// provider, an unknown provider, none at all.
	for _, tc := range []struct {
		name string
		spec ClientGatewaySpec
		want error
	}{
		{"other account's host", ClientGatewaySpec{Name: "x", Host: "host-b", Providers: []string{"claude"}}, ErrNotFound},
		{"unknown host", ClientGatewaySpec{Name: "x", Host: "nope", Providers: []string{"claude"}}, ErrNotFound},
		{"no host", ClientGatewaySpec{Name: "x", Providers: []string{"claude"}}, ErrBadRequest},
		{"no name", ClientGatewaySpec{Name: "  ", Host: "host-a", Providers: []string{"claude"}}, ErrBadRequest},
		{"long name", ClientGatewaySpec{Name: string(make([]byte, 101)), Host: "host-a", Providers: []string{"claude"}}, ErrBadRequest},
		{"route", ClientGatewaySpec{Name: "x", Host: "host-a", Providers: []string{"pdw"}}, ErrBadRequest},
		{"unknown provider", ClientGatewaySpec{Name: "x", Host: "host-a", Providers: []string{"claude-code"}}, ErrBadRequest},
		{"no providers", ClientGatewaySpec{Name: "x", Host: "host-a"}, ErrBadRequest},
		{"negative cap", ClientGatewaySpec{Name: "x", Host: "host-a", Providers: []string{"claude"}, CapTokens: -1}, ErrBadRequest},
		{"negative ttl", ClientGatewaySpec{Name: "x", Host: "host-a", Providers: []string{"claude"}, TTL: -time.Hour}, ErrBadRequest},
	} {
		if _, _, err := f.s.MintClientGateway(ctx, 1, tc.spec); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}

	// Revocable at once, by the account only.
	if err := f.s.RevokeGateway(ctx, 2, g.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("another account revoked it: %v", err)
	}
	if err := f.s.RevokeGateway(ctx, 1, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RevokeGateway(ctx, 1, g.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second revoke: %v", err)
	}
}

// The host-key route's host-scoped token stays capped at 24 hours, however long it asks for.
func TestHostGatewayStaysCappedAtADay(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := f.clk.now().UTC().Truncate(time.Microsecond)
	for _, ttl := range []time.Duration{0, 48 * time.Hour, DefaultClientTTL, MaxClientTTL} {
		_, g, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: []string{"claude"}, TTL: ttl})
		if err != nil {
			t.Fatal(err)
		}
		if want := now.Add(DefaultHostTTL); !g.ExpiresAt.Equal(want) {
			t.Errorf("ttl %v: expires %v, want %v", ttl, g.ExpiresAt, want)
		}
		if g.Name != "" {
			t.Errorf("host token named %q", g.Name)
		}
	}
}

// The account reads its client tokens through the client_gateway_tokens view: name, host,
// providers, cap, last use and expiry, never a hash; other gateway tokens are not in it.
func TestClientGatewayTokensView(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.enroll(t, 1, "host-a")
	_, c, err := f.s.MintClientGateway(ctx, 1, ClientGatewaySpec{Name: "T3 Code", Host: "host-a", Providers: []string{"claude", "codex"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, credential_id, host, provider, status, input_tokens, output_tokens, started_at)
		VALUES (1, $1, 'host-a', 'claude', 200, 10, 5, now() - interval '1 minute')`, c.ID); err != nil {
		t.Fatal(err)
	}
	var (
		n          int
		name, host string
		providers  []string
		lastUsed   *time.Time
		used       int64
		active     bool
	)
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) OVER (), name, host, providers, last_used_at, used_tokens, active
		FROM client_gateway_tokens`).Scan(&n, &name, &host, &providers, &lastUsed, &used, &active); err != nil {
		t.Fatal(err)
	}
	if n != 1 || name != "T3 Code" || host != "host-a" || len(providers) != 2 || lastUsed == nil || used != 15 || !active {
		t.Errorf("view: %d %q %q %v %v %d %v", n, name, host, providers, lastUsed, used, active)
	}
	var cols int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'client_gateway_tokens' AND column_name IN ('token_hash', 'token')`).Scan(&cols); err != nil || cols != 0 {
		t.Errorf("the view exposes a token column (%d, %v)", cols, err)
	}
}

// A host leaving the account (its host_keys row deleted: Remove on the account page, a devbox torn
// down) revokes the account's live gateway tokens for it, client tokens included, so one left on
// the machine stops working. Re-keying the same host (an update) does not; other hosts' tokens and
// other accounts' are untouched.
func TestRemovingAHostRevokesItsGatewayTokens(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.enroll(t, 1, "host-a")
	f.enroll(t, 1, "host-c")
	_, onA, err := f.s.MintClientGateway(ctx, 1, ClientGatewaySpec{Name: "T3 Code", Host: "host-a", Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	_, hostTok, err := f.s.MintHostGateway(ctx, 1, "host-a", GatewaySpec{Providers: []string{"codex"}})
	if err != nil {
		t.Fatal(err)
	}
	_, onC, err := f.s.MintClientGateway(ctx, 1, ClientGatewaySpec{Name: "other host", Host: "host-c", Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	_, theirs, err := f.s.MintHostGateway(ctx, 2, "host-a", GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	revoked := func(id string) (bool, string) {
		t.Helper()
		var r bool
		var res string
		if err := f.d.Owner.QueryRow(ctx, `SELECT revoked_at IS NOT NULL, revoke_result FROM derived_credentials WHERE id = $1`, id).Scan(&r, &res); err != nil {
			t.Fatal(err)
		}
		return r, res
	}

	if _, err := f.d.Owner.Exec(ctx, `UPDATE host_keys SET key_hash = 'rekeyed', last_used_at = now() WHERE host = 'host-a'`); err != nil {
		t.Fatal(err)
	}
	if r, _ := revoked(onA.ID); r {
		t.Fatal("re-keying the host revoked its token")
	}

	if _, err := f.d.Owner.Exec(ctx, `DELETE FROM host_keys WHERE host = 'host-a' AND account_id = 1`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{onA.ID, hostTok.ID} {
		if r, res := revoked(id); !r || res != "ok" {
			t.Errorf("token %s after its host was removed: revoked %v (%q)", id, r, res)
		}
	}
	if r, _ := revoked(onC.ID); r {
		t.Error("another host's token was revoked")
	}
	if r, _ := revoked(theirs.ID); r {
		t.Error("another account's token was revoked")
	}
}
