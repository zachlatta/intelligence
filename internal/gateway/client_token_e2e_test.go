package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// A client gateway token (long-lived, for an interactive client such as T3 Code) has no token cap
// unless one is asked for, so the gateway keeps serving it however much it has used: far past the
// default cap a host key's token gets. Revoked, it is refused within seconds.
func TestClientGatewayTokenIsNotCutOffByADefaultCap(t *testing.T) {
	t.Parallel()
	rig := newBudgetRig(t)
	ctx := context.Background()
	o := rig.f.d.Owner
	if _, err := o.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-a', 1, 'h', now())`); err != nil {
		t.Fatal(err)
	}
	sec, g, err := rig.store.MintClientGateway(ctx, 1, runcreds.ClientGatewaySpec{Name: "T3 Code", Host: "host-a",
		Providers: []string{"claude", "codex"}})
	if err != nil {
		t.Fatal(err)
	}
	tok := sec.Reveal()
	if s, _ := rig.send(t, tok); s != http.StatusOK {
		t.Fatalf("first turn: %d", s)
	}
	// Weeks of interactive turns: twice the default cap, recorded against the token.
	if _, err := o.Exec(ctx, `INSERT INTO gateway_requests (account_id, credential_id, host, provider, status, cache_read_tokens, started_at)
		VALUES (1, $1, 'host-a', 'claude', 200, $2, now())`, g.ID, 2*runcreds.DefaultCapTokens); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if s, e := rig.send(t, tok); s != http.StatusOK {
			t.Fatalf("after %d tokens: %d %+v", 2*runcreds.DefaultCapTokens, s, e)
		}
	}
	var events int
	if err := o.QueryRow(ctx, `SELECT count(*) FROM gateway_budget_events WHERE credential_id = $1`, g.ID).Scan(&events); err != nil || events != 0 {
		t.Errorf("budget events %d (%v), want none", events, err)
	}

	if err := rig.store.RevokeGateway(ctx, 1, g.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the revoked token refused", func() bool { s, _ := rig.send(t, tok); return s == http.StatusUnauthorized })
}
