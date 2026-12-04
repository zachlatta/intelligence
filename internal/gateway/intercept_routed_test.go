package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// The CONNECT interception's proxy is the provider routes' own, less what only the provider routes
// use: the same Router (affinity, failover, the run cap and token buckets), budgets, verifier and
// recorder, so an intercepted request is routed like any other.
func TestInterceptedProxySharesTheProviderProxysRouting(t *testing.T) {
	t.Parallel()
	p := &Proxy{
		Providers: []*Provider{Anthropic(nil)},
		Verifier:  &fakeVerifier{grants: map[string]gatewayauth.Grant{}},
		WhoIs:     &fakeWhoIs{host: "host-a"},
		Logins:    &fakeLogins{},
		Router:    &Router{},
		Recorder:  &memRecorder{},
		Budgets:   &Budgets{},
		Logf:      t.Logf,
	}
	in := interceptedProxy(p)
	if in == p {
		t.Fatal("the intercepted proxy is the provider proxy itself: its flights and transport must be its own")
	}
	if in.Router != p.Router || in.Router == nil {
		t.Error("the intercepted proxy does not route through the Router")
	}
	if in.Verifier != p.Verifier || in.Logins != p.Logins || in.Recorder != p.Recorder || in.Budgets != p.Budgets {
		t.Errorf("the intercepted proxy does not share the verifier, logins, recorder and budgets: %+v", in)
	}
	if in.Providers != nil || in.WhoIs != nil || in.WebSockets {
		t.Error("the intercepted proxy took the provider routes' providers, WhoIs or WebSockets")
	}
}

// enrollAntigravity seals an agy (Google) login whose access token is access, ending at exp.
func (f dbFixture) enrollAntigravity(t *testing.T, login, access string, exp time.Time) subbroker.Login {
	t.Helper()
	broker := *f.broker
	broker.Endpoints.GoogleTokenURL, broker.Endpoints.GoogleClientID, broker.Endpoints.GoogleClientSecret = "http://127.0.0.1:1/never", "c", "s"
	file := `{"token":{"access_token":"` + access + `","token_type":"Bearer","refresh_token":"refresh-x","expiry":"` +
		exp.UTC().Format(time.RFC3339) + `"},"id_token_email":"` + login + `"}`
	l, err := broker.Enroll(context.Background(), 1, "enrolling-host", subbroker.Antigravity, login, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// With a Router, an intercepted request is bound to a login in gateway_affinity, and a rate limit
// before the first byte cools that login and fails over to the other, unseen by agy.
func TestInterceptedRequestsAreRoutedAndFailOver(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	exp := time.Now().Add(2 * time.Hour)
	accessA, accessB := newAccessToken(t), newAccessToken(t)
	a := f.enrollAntigravity(t, "a@example.com", accessA, exp)
	b := f.enrollAntigravity(t, "b@example.com", accessB, exp)
	router := &Router{DB: f.pool(t), Box: f.box, Logf: t.Logf}
	ih := newInterceptHarness(t, nil, func(i *Intercept) { i.Proxy.Router = router })
	// A host-scoped token (the V1 canary's): its affinity is the host's.
	ih.verifier.add(ih.token, gatewayauth.Grant{CredentialID: "00000000-0000-4000-8000-0000000000c2", AccountID: 1, Host: "host-a",
		Providers: []string{"antigravity"}, ExpiresAt: ih.expires})

	c := ih.agyClient(t, ih.ca.pool)
	resp, body := do(t, c, "POST", "https://aicode.googleapis.com/v1alpha:fetchConfig", ih.token, strings.NewReader(`{"a":1}`))
	if resp.StatusCode != 200 || string(body) != `{"from":"aicode.googleapis.com"}` {
		t.Fatalf("first fetchConfig: %d %q", resp.StatusCode, body)
	}
	bound := func() string {
		t.Helper()
		var id string
		if err := f.d.Owner.QueryRow(context.Background(), `SELECT login_id::text FROM gateway_affinity
			WHERE provider = 'antigravity' AND host = 'host-a' AND run_id IS NULL`).Scan(&id); err != nil {
			t.Fatalf("no antigravity binding for the host: %v", err)
		}
		return id
	}
	first := bound()
	if first != a.ID && first != b.ID {
		t.Fatalf("bound to %s", first)
	}
	firstAccess, otherAccess, other := accessA, accessB, b.ID
	if first == b.ID {
		firstAccess, otherAccess, other = accessB, accessA, a.ID
	}

	// The bound login is rate-limited: the request fails over to the other, and the session moves.
	limited := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+firstAccess {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"from":"`+r.Host+`"}`)
	})
	ih.answer.Store(&limited)
	resp, body = do(t, c, "POST", "https://aicode.googleapis.com/v1alpha:fetchConfig", ih.token, strings.NewReader(`{"a":2}`))
	if resp.StatusCode != 200 || string(body) != `{"from":"aicode.googleapis.com"}` {
		t.Fatalf("after the rate limit: %d %q, want the other login's answer", resp.StatusCode, body)
	}
	if got := bound(); got != other {
		t.Fatalf("the session stayed on %s after its rate limit", got)
	}
	var cooling bool
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT cooling_until > now() FROM gateway_login_state WHERE login_id = $1`,
		first).Scan(&cooling); err != nil || !cooling {
		t.Fatalf("the rate-limited login is not cooling (%v)", err)
	}
	seen := ih.up.requests()
	if len(seen) != 3 {
		t.Fatalf("upstream saw %d requests, want 3 (one, then the 429 and its failover)", len(seen))
	}
	if got := seen[2].header.Get("Authorization"); got != "Bearer "+otherAccess {
		t.Fatalf("the failover went upstream with %d bytes of bearer, not the other login's", len(got))
	}
	recs := ih.rec.wait(t, 2)
	if recs[1].FailoverFrom == nil || recs[1].FailoverFrom.LoginID != first || recs[1].LoginID != other ||
		recs[1].FailoverFrom.Status != http.StatusTooManyRequests {
		t.Fatalf("the failover record: %+v", recs[1])
	}
}
