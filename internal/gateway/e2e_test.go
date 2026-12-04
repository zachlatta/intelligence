package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// TestEndToEnd runs the gateway as deployed, against Postgres: real igt_ tokens checked by the
// T0.3 verifier, the login's access token read from its sealed row, and rows written by the
// recorder, with an httptest upstream standing in for the provider.
func TestEndToEnd(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	now := f.clk.now()
	access := newAccessToken(t)
	login := f.enrollClaude(t, "a@example.com", access, now.Add(8*time.Hour))
	sse := fixture(t, "anthropic/messages-text.sse")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+access {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed_warning")
		_, _ = w.Write(sse)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)

	pool := f.pool(t)
	store := &runcreds.Store{DB: f.d.Owner, Now: f.clk.now}
	verifier := &gatewayauth.Verifier{DB: pool, Now: f.clk.now}
	logins := &Logins{DB: pool, Box: f.box, Now: f.clk.now}
	var logs lockedBuffer
	recorder := &Recorder{Store: &DBStore{DB: pool}, SpoolDir: t.TempDir(), FlushEvery: 20 * time.Millisecond, Logf: logs.logf}
	runUntilCleanup(t, func(c context.Context) { _ = verifier.Run(c) })
	runUntilCleanup(t, func(c context.Context) { _ = logins.Run(c) })
	runUntilCleanup(t, func(c context.Context) { recorder.Run(c) })
	eventually(t, "listening", func() bool { return verifier.Listening() && logins.Listening() })

	gw := httptest.NewServer(&Proxy{Providers: []*Provider{Anthropic(u)}, Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Logins: logins, Recorder: recorder, Logf: logs.logf})
	defer gw.Close()

	mint := func(host string, providers []string, ttl time.Duration) (string, string) {
		t.Helper()
		sec, g, err := store.MintHostGateway(ctx, 1, host, runcreds.GatewaySpec{Providers: providers, TTL: ttl})
		if err != nil {
			t.Fatal(err)
		}
		return sec.Reveal(), g.ID
	}
	good, goodID := mint("host-a", []string{"claude"}, 2*time.Hour)
	expiring, _ := mint("host-a", []string{"claude"}, time.Minute)
	revoked, revokedID := mint("host-a", []string{"claude"}, 2*time.Hour)
	codexOnly, _ := mint("host-a", []string{"codex"}, 2*time.Hour)
	elsewhere, _ := mint("host-b", []string{"claude"}, 2*time.Hour)

	send := func(tok string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", gw.URL+"/anthropic/v1/messages?beta=true", strings.NewReader(`{"stream":true}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b)
	}

	if s, b := send(good); s != 200 || b != string(sse) {
		t.Fatalf("good token: %d, body identical %v", s, b == string(sse))
	}
	if err := store.RevokeGateway(ctx, 1, revokedID); err != nil {
		t.Fatal(err)
	}
	f.clk.add(2 * time.Minute)
	for name, c := range map[string]struct {
		tok    string
		status int
	}{
		"bad": {newGatewayToken(t), 401}, "expired": {expiring, 401}, "revoked": {revoked, 401},
		"another host's": {elsewhere, 401}, "wrong provider": {codexOnly, 403},
	} {
		if s, b := send(c.tok); s != c.status {
			t.Errorf("%s token: %d %s, want %d", name, s, b, c.status)
		}
	}
	// A revocation reaches a cached grant too.
	if s, _ := send(good); s != 200 {
		t.Fatalf("good token again: %d", s)
	}
	if err := store.RevokeGateway(ctx, 1, goodID); err != nil {
		t.Fatal(err)
	}
	// Wait for the NOTIFY to reach the verifier without sending requests, which would be recorded.
	eventually(t, "the revocation", func() bool {
		_, err := verifier.Verify(ctx, good, "host-a")
		return errors.Is(err, gatewayauth.ErrRevoked)
	})
	if s, _ := send(good); s != 401 {
		t.Fatalf("revoked good token: %d, want 401", s)
	}

	m := readManifest(t)
	want := m.Fixtures["anthropic/messages-text.sse"].Expect
	eventually(t, "the recorded rows", func() bool { return countRows(t, f) >= 3 })
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE status = 200 AND login_id = $1 AND credential_id = $2
		AND host = 'host-a' AND provider = 'claude' AND model = $3 AND input_tokens = $4 AND cache_write_tokens = $5
		AND cache_read_tokens = $6 AND output_tokens = $7 AND path = '/v1/messages' AND bytes_down = $8`,
		login.ID, goodID, want.Model, want.Usage.InputTokens, want.Usage.CacheCreationTokens, want.Usage.CacheReadTokens,
		want.Usage.OutputTokens, len(sse)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("%d matching rows for the good token's two turns, want 2", n)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE status = 403 AND error_type = 'intelligence_forbidden'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d rows for the wrong-provider refusal, want 1", n)
	}
	var status string
	if err := f.d.Owner.QueryRow(ctx, `SELECT last_headers->>'anthropic-ratelimit-unified-status' FROM gateway_login_state WHERE login_id = $1`,
		login.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "allowed_warning" {
		t.Errorf("login state status %q", status)
	}

	// No token anywhere the gateway writes.
	var dump string
	if err := f.d.Owner.QueryRow(ctx, `SELECT coalesce((SELECT string_agg(row_to_json(g)::text, ' ') FROM gateway_requests g), '') ||
		coalesce((SELECT string_agg(row_to_json(s)::text, ' ') FROM gateway_login_state s), '')`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{good, expiring, revoked, codexOnly, elsewhere, access} {
		if strings.Contains(dump, secret) || strings.Contains(logs.String(), secret) {
			t.Error("a token reached a row or a log")
		}
	}
}
