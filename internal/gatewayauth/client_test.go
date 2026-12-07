package gatewayauth

import (
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// A client gateway token (long-lived, for T3 Code) verifies like any host-scoped token: only from
// its own host, with no cap unless one was asked for, past the day a host key's token would end,
// and refused within a second or two of being revoked.
func TestClientGatewayToken(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-a', 1, 'h', now())`); err != nil {
		t.Fatal(err)
	}
	f.listen(t)
	sec, minted, err := f.store.MintClientGateway(ctx, 1, runcreds.ClientGatewaySpec{Name: "T3 Code", Host: "host-a",
		Providers: []string{"claude", "codex"}})
	if err != nil {
		t.Fatal(err)
	}
	tok := sec.Reveal()

	g, err := f.v.Verify(ctx, tok, "host-a")
	if err != nil {
		t.Fatal(err)
	}
	if g.CredentialID != minted.ID || g.RunID != "" || g.CapTokens != 0 || !g.AllowsProvider("claude") || !g.AllowsProvider("codex") ||
		g.AllowsPDW() || g.AllowsGit(false) || g.AllowsSecret("any") {
		t.Fatalf("grant %+v", g)
	}
	if _, err := f.v.Verify(ctx, tok, "host-b"); !errors.Is(err, ErrWrongHost) {
		t.Fatalf("another host: %v", err)
	}

	// Still good a month on (a host key's token ends after a day); ended at its expiry.
	f.clk.add(30 * 24 * time.Hour)
	f.v.flush()
	if _, err := f.v.Verify(ctx, tok, "host-a"); err != nil {
		t.Fatalf("a month on: %v", err)
	}

	// Revoked by the signed-in user: refused within two seconds, by NOTIFY.
	start := time.Now()
	if err := f.store.RevokeGateway(ctx, 1, minted.ID); err != nil {
		t.Fatal(err)
	}
	for {
		_, err := f.v.Verify(ctx, tok, "host-a")
		if errors.Is(err, ErrRevoked) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatal("still verified 2 s after revocation")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A second token runs out at its expiry like any other.
	sec, _, err = f.store.MintClientGateway(ctx, 1, runcreds.ClientGatewaySpec{Name: "short", Host: "host-a",
		Providers: []string{"claude"}, TTL: 48 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	f.clk.add(49 * time.Hour)
	f.v.flush()
	if _, err := f.v.Verify(ctx, sec.Reveal(), "host-a"); !errors.Is(err, ErrExpired) {
		t.Fatalf("past its expiry: %v", err)
	}
}

// Removing the host from the account (its host_keys row deleted) makes the gateway refuse its
// client token at once, through the same NOTIFY a revocation sends.
func TestClientGatewayTokenEndsWithItsHost(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-a', 1, 'h', now())`); err != nil {
		t.Fatal(err)
	}
	f.listen(t)
	sec, _, err := f.store.MintClientGateway(ctx, 1, runcreds.ClientGatewaySpec{Name: "T3 Code", Host: "host-a", Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	tok := sec.Reveal()
	before := f.v.lookups.Load()
	for range 2 {
		if _, err := f.v.Verify(ctx, tok, "host-a"); err != nil {
			t.Fatal(err)
		}
	}
	if f.v.lookups.Load() != before+1 {
		t.Fatal("the grant was not cached")
	}
	start := time.Now()
	if _, err := f.d.Owner.Exec(ctx, `DELETE FROM host_keys WHERE host = 'host-a'`); err != nil {
		t.Fatal(err)
	}
	for {
		_, err := f.v.Verify(ctx, tok, "host-a")
		if errors.Is(err, ErrRevoked) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatal("still verified 2 s after its host was removed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
