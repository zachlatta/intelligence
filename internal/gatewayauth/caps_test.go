package gatewayauth

import (
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// The grant carries the token's cap, as minted.
func TestVerifyGrantCarriesTheCap(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: 4321})
	g, err := f.v.Verify(ctx, gw, "host-a")
	if err != nil {
		t.Fatal(err)
	}
	if g.CapTokens != 4321 {
		t.Fatalf("grant cap %d, want 4321", g.CapTokens)
	}
}

// A hard revoke of a run's gateway access (NOTIFY cut:<id>) drops the token's grant and calls
// OnCut with its id, so the gateway cuts its streams in flight; a soft one does not call it.
func TestCutNotificationCallsOnCut(t *testing.T) {
	t.Parallel()
	f := setup(t)
	var mu sync.Mutex
	var cut []string
	f.v.OnCut = func(id string) {
		mu.Lock()
		defer mu.Unlock()
		cut = append(cut, id)
	}
	f.listen(t)
	_, gw := f.gateway(t, runcreds.Owner{RunID: f.run}, runcreds.GatewaySpec{Providers: []string{"claude"}})
	g, err := f.v.Verify(ctx, gw, "host-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RevokeRunGateway(ctx, 1, f.run, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	if len(cut) != 0 {
		t.Errorf("a soft revoke cut %v", cut)
	}
	mu.Unlock()
	if _, err := f.store.RevokeRunGateway(ctx, 1, f.run, true); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := append([]string(nil), cut...)
		mu.Unlock()
		if len(got) == 1 && got[0] == g.CredentialID {
			break
		}
		if time.Now().After(deadline) || len(got) > 1 {
			t.Fatalf("cut %v, want [%s]", got, g.CredentialID)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
