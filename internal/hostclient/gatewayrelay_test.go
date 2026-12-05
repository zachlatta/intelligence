package hostclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

const relayTestToken = "igt_" + "relaytesttoken0123456789abcdefghijklmnopqrstuv"

type fakeMinter struct {
	mu    sync.Mutex
	n     int
	err   error
	ttl   time.Duration
	now   func() time.Time
	specs []GatewayTokenSpec
}

func (m *fakeMinter) mint(_ context.Context, spec GatewayTokenSpec) (string, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.specs = append(m.specs, spec)
	if m.err != nil {
		return "", time.Time{}, m.err
	}
	m.n++
	return fmt.Sprintf("igt_minted%d", m.n), m.now().Add(m.ttl), nil
}

func TestGatewayTokenRenewsPastHalfItsLife(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	m := &fakeMinter{ttl: 24 * time.Hour, now: clock}
	budget := 25.0
	tok := &GatewayToken{Spec: GatewayTokenSpec{Providers: []string{"claude"}, BudgetUSD: &budget, CapTokens: 5_000_000},
		Mint: m.mint, Now: clock, Logf: func(string, ...any) {}}
	ctx := context.Background()
	got := func() string {
		t.Helper()
		s, err := tok.Token(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := got(); s != "igt_minted1" {
		t.Fatalf("first: %q", s)
	}
	now = now.Add(11 * time.Hour)
	if s := got(); s != "igt_minted1" {
		t.Fatalf("before half its life: %q, want the same token", s)
	}
	now = now.Add(2 * time.Hour)
	if s := got(); s != "igt_minted2" {
		t.Fatalf("past half its life: %q, want a new token", s)
	}
	if len(m.specs) != 2 || m.specs[0].Providers[0] != "claude" || *m.specs[0].BudgetUSD != 25 || m.specs[0].CapTokens != 5_000_000 {
		t.Fatalf("specs %+v", m.specs)
	}
	// The server is away: the current token serves while it is still good for a while.
	m.mu.Lock()
	m.err = errors.New("server down")
	m.mu.Unlock()
	now = now.Add(13 * time.Hour)
	if s := got(); s != "igt_minted2" {
		t.Fatalf("mint failing, token still good: %q", s)
	}
	// Every request does not wait on another mint while the server is away: the next try is a
	// pause later.
	tries := len(m.specs)
	now = now.Add(gatewayTokenRetry / 2)
	if s := got(); s != "igt_minted2" || len(m.specs) != tries {
		t.Fatalf("within the retry pause: %q, %d mints, want the held token and no new try", s, len(m.specs)-tries)
	}
	now = now.Add(gatewayTokenRetry)
	if s := got(); s != "igt_minted2" || len(m.specs) != tries+1 {
		t.Fatalf("past the retry pause: %q, %d mints, want one new try", s, len(m.specs)-tries)
	}
	now = now.Add(11 * time.Hour)
	if _, err := tok.Token(ctx); err == nil {
		t.Fatal("mint failing and the token about to expire: no error")
	}
}

// fakeConnectGateway is the gateway's CONNECT port: it checks the bearer, answers, and then echoes
// what the tunnel carries.
type fakeConnectGateway struct {
	addr string
	mu   sync.Mutex
	seen []*http.Request
	code int
}

func newFakeConnectGateway(t *testing.T, code int) *fakeConnectGateway {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	g := &fakeConnectGateway{addr: ln.Addr().String(), code: code}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				g.mu.Lock()
				g.seen = append(g.seen, req)
				g.mu.Unlock()
				if g.code != http.StatusOK {
					_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Length: 7\r\nConnection: close\r\n\r\nrefused", g.code, http.StatusText(g.code))
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
				_, _ = io.Copy(c, br)
			}()
		}
	}()
	return g
}

func newRelay(t *testing.T, gw *url.URL, proxy string, token func(context.Context) (string, error)) string {
	t.Helper()
	r := &GatewayRelay{Gateway: gw, Proxy: proxy, Token: token, Logf: func(string, ...any) {}}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func staticToken(context.Context) (string, error) { return relayTestToken, nil }

func TestRelayTunnelsThroughTheGatewayWithTheHostToken(t *testing.T) {
	t.Parallel()
	gw := newFakeConnectGateway(t, http.StatusOK)
	relay := newRelay(t, &url.URL{Scheme: "https", Host: "gw.invalid:8443"}, gw.addr, staticToken)
	c, err := net.Dial("tcp", relay)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	// An agent's own proxy credentials (none are set, but a CLI could send some) never go on.
	_, _ = io.WriteString(c, "CONNECT api.example.com:443 HTTP/1.1\r\nHost: api.example.com:443\r\nProxy-Authorization: Basic Zm9vOmJhcg==\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %d", resp.StatusCode)
	}
	_, _ = io.WriteString(c, "ping\n")
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil || line != "ping\n" {
		t.Fatalf("tunnel: %q %v, want the echo", line, err)
	}
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if len(gw.seen) != 1 {
		t.Fatalf("gateway saw %d CONNECTs", len(gw.seen))
	}
	req := gw.seen[0]
	if req.Method != http.MethodConnect || req.RequestURI != "api.example.com:443" {
		t.Errorf("gateway got %s %s", req.Method, req.RequestURI)
	}
	if got := req.Header.Values("Proxy-Authorization"); len(got) != 1 || got[0] != "Bearer "+relayTestToken {
		t.Errorf("gateway's Proxy-Authorization %q, want only the host token", got)
	}
}

func TestRelayPassesAGatewayRefusalOn(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]int{http.StatusForbidden: http.StatusForbidden, http.StatusProxyAuthRequired: http.StatusBadGateway} {
		gw := newFakeConnectGateway(t, code)
		relay := newRelay(t, &url.URL{Scheme: "https", Host: "gw.invalid:8443"}, gw.addr, staticToken)
		c, err := net.Dial("tcp", relay)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(c, "CONNECT denied.example.com:443 HTTP/1.1\r\nHost: denied.example.com:443\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		_ = c.Close()
		if err != nil {
			t.Fatal(err)
		}
		// a 407 would ask the agent for proxy credentials it does not have: it is the host's token
		// the gateway refused, so the agent sees a bad gateway
		if resp.StatusCode != want {
			t.Errorf("gateway %d: relay answered %d, want %d", code, resp.StatusCode, want)
		}
	}
}

func TestRelayForwardsProviderRoutesWithTheHostTokenAndStreams(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var mu sync.Mutex
	var got *http.Request
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Clone(context.Background())
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "event: message_stop\n\n")
	}))
	defer gw.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	u, _ := url.Parse(gw.URL)
	relay := newRelay(t, u, "127.0.0.1:1", staticToken)
	req, _ := http.NewRequest(http.MethodPost, "http://"+relay+"/anthropic/v1/messages?beta=true", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer intelligence-gateway-relay")
	req.Header.Set("X-Api-Key", "placeholder")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)
	first, err := br.ReadString('\n')
	if err != nil || first != "event: message_start\n" {
		t.Fatalf("first chunk %q %v: want it before the stream ends", first, err)
	}
	close(release)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), "message_stop") {
		t.Fatalf("rest %q", rest)
	}
	mu.Lock()
	defer mu.Unlock()
	if got.URL.Path != "/anthropic/v1/messages" || got.URL.RawQuery != "beta=true" {
		t.Errorf("gateway got %s", got.URL)
	}
	if a := got.Header.Values("Authorization"); len(a) != 1 || a[0] != "Bearer "+relayTestToken {
		t.Errorf("Authorization %q, want only the host token", a)
	}
	if got.Header.Get("X-Api-Key") != "" {
		t.Error("the agent's placeholder x-api-key went on")
	}
	if got.Header.Get("Anthropic-Version") != "2023-06-01" {
		t.Error("the agent's other headers did not go on")
	}
}

func TestRelayRefusesWhatItDoesNotCarry(t *testing.T) {
	t.Parallel()
	relay := newRelay(t, &url.URL{Scheme: "https", Host: "gw.invalid:8443"}, "127.0.0.1:1", staticToken)
	// a plain-HTTP proxy request: the gateway's proxy port only tunnels
	c, err := net.Dial("tcp", relay)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	_ = c.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("plain proxy request: %d, want 405", resp.StatusCode)
	}

	// no token: the provider's error shape, a 503
	relay = newRelay(t, &url.URL{Scheme: "https", Host: "gw.invalid:8443"}, "127.0.0.1:1",
		func(context.Context) (string, error) { return "", errors.New("server down") })
	r, err := http.Post("http://"+relay+"/anthropic/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	var e struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if r.StatusCode != http.StatusServiceUnavailable || json.Unmarshal(body, &e) != nil || e.Error.Type != "intelligence_gateway_unavailable" {
		t.Errorf("no token: %d %s", r.StatusCode, body)
	}
	if strings.Contains(string(body), "server down") {
		t.Errorf("the relay's error leaked its cause to the agent: %s", body)
	}
}

func TestGatewayAgentEnv(t *testing.T) {
	t.Parallel()
	env, err := GatewayAgentEnv("127.0.0.1:13128", "https://server.example.com:8443", []string{"extra.example"})
	if err != nil {
		t.Fatal(err)
	}
	if env["HTTPS_PROXY"] != "http://127.0.0.1:13128" || env["https_proxy"] != "http://127.0.0.1:13128" {
		t.Errorf("proxy %q", env["HTTPS_PROXY"])
	}
	if env["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:13128/anthropic" {
		t.Errorf("ANTHROPIC_BASE_URL %q", env["ANTHROPIC_BASE_URL"])
	}
	if env["ANTHROPIC_AUTH_TOKEN"] != GatewayRelayPlaceholder || strings.HasPrefix(env["ANTHROPIC_AUTH_TOKEN"], "igt_") {
		t.Errorf("ANTHROPIC_AUTH_TOKEN %q, want the placeholder, never a token", env["ANTHROPIC_AUTH_TOKEN"])
	}
	if !strings.Contains(env["NO_PROXY"], "extra.example") || !strings.Contains(env["NO_PROXY"], "server.example.com") {
		t.Errorf("NO_PROXY %q", env["NO_PROXY"])
	}
	// Paseo keeps an agent's env on disk, so CreateAgent checks it: the relay's env passes.
	for _, addr := range []string{"127.0.0.1:13128", "[::1]:13128"} {
		env, err := GatewayAgentEnv(addr, "https://server.example.com:8443", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := paseo.CheckEnv(env); err != nil {
			t.Errorf("relay %s: the gateway agent env fails paseo.CheckEnv: %v", addr, err)
		}
	}
	for _, bad := range []string{"", "0.0.0.0:13128", "192.0.2.1:13128", "localhost", "127.0.0.1"} {
		if _, err := GatewayAgentEnv(bad, "https://s", nil); err == nil {
			t.Errorf("relay %q: no error; want a loopback host:port", bad)
		}
	}
}

// The host mints its gateway token with its key: POST /api/v2/hosts/gateway-tokens, JSON spec,
// 201 with the token. Any other answer is an error that never repeats the server's body, and a
// redirect is not followed (the host key never goes to another origin).
func TestMintHostGatewayToken(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotPath, gotMethod, gotAuth, gotType string
	var gotBody map[string]any
	redirected := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		redirected = true
		mu.Unlock()
	}))
	defer other.Close()
	expires := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	answer := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"credential_id": "c1", "token": relayTestToken, "host": "host-1",
			"providers": []string{"claude"}, "cap_tokens": 5_000_000, "expires_at": expires})
	}
	var handler http.HandlerFunc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler(w, r) }))
	defer srv.Close()
	handler = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotMethod, gotAuth, gotType = r.URL.Path, r.Method, r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		mu.Unlock()
		answer(w)
	}
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("hk_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := &Keys{File: keyFile, Server: srv.URL, Host: "host-1"}
	mint := MintHostGatewayToken(nil, srv.URL+"/", keys)
	budget := 25.5
	tok, exp, err := mint(t.Context(), GatewayTokenSpec{Providers: []string{"claude"}, BudgetUSD: &budget, CapTokens: 5_000_000})
	if err != nil {
		t.Fatal(err)
	}
	if tok != relayTestToken || !exp.Equal(expires) {
		t.Errorf("minted %q %v", tok, exp)
	}
	mu.Lock()
	if gotMethod != http.MethodPost || gotPath != "/api/v2/hosts/gateway-tokens" || gotAuth != "Bearer hk_test" || gotType != "application/json" {
		t.Errorf("request %s %s auth %q type %q", gotMethod, gotPath, gotAuth, gotType)
	}
	if ps, _ := gotBody["providers"].([]any); len(ps) != 1 || ps[0] != "claude" || gotBody["budget_usd"] != 25.5 || gotBody["cap_tokens"] != 5e6 {
		t.Errorf("body %v", gotBody)
	}
	mu.Unlock()

	// no budget or cap: left out, so the server's defaults apply
	if _, _, err := mint(t.Context(), GatewayTokenSpec{Providers: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if _, ok := gotBody["budget_usd"]; ok {
		t.Errorf("budget_usd sent unset: %v", gotBody)
	}
	if _, ok := gotBody["cap_tokens"]; ok {
		t.Errorf("cap_tokens sent unset: %v", gotBody)
	}
	mu.Unlock()

	for name, h := range map[string]http.HandlerFunc{
		"refused": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "refused: "+relayTestToken, http.StatusForbidden)
		},
		"200 not 201": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"token":"`+relayTestToken+`"}`)
		},
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/api/v2/hosts/gateway-tokens", http.StatusTemporaryRedirect)
		},
		"unreadable": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "not json "+relayTestToken)
		},
	} {
		mu.Lock()
		handler = h
		mu.Unlock()
		tok, _, err := mint(t.Context(), GatewayTokenSpec{Providers: []string{"claude"}})
		if err == nil || tok != "" {
			t.Errorf("%s: %q, %v; want an error", name, tok, err)
			continue
		}
		if strings.Contains(err.Error(), relayTestToken) || strings.Contains(err.Error(), "refused:") {
			t.Errorf("%s: the error repeats the server's body: %v", name, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if redirected {
		t.Error("a redirect was followed with the host key")
	}
}
