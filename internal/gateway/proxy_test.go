package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// newGatewayToken is an igt_-shaped token made at run time, so no token sits in the source.
func newGatewayToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return runcreds.GatewayPrefix + base64.RawURLEncoding.EncodeToString(b)
}

func newAccessToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "upstream-access-" + hex.EncodeToString(b)
}

// fakeVerifier knows a fixed set of tokens.
type fakeVerifier struct {
	mu     sync.Mutex // grants may be added while requests are served
	grants map[string]gatewayauth.Grant
	errs   map[string]error
}

func (f *fakeVerifier) add(tok string, g gatewayauth.Grant) {
	f.mu.Lock()
	f.grants[tok] = g
	f.mu.Unlock()
}

func (f *fakeVerifier) Verify(_ context.Context, tok, host string) (gatewayauth.Grant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.errs[tok]; ok {
		return gatewayauth.Grant{}, err
	}
	g, ok := f.grants[tok]
	if !ok {
		return gatewayauth.Grant{}, gatewayauth.ErrInvalid
	}
	if host != g.Host {
		return gatewayauth.Grant{}, gatewayauth.ErrWrongHost
	}
	return g, nil
}

type fakeWhoIs struct {
	mu   sync.Mutex
	host string
	err  error
	seen []netip.Addr
}

func (f *fakeWhoIs) WhoIs(_ context.Context, ip netip.Addr) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, ip)
	return f.host, f.err
}

type fakeLogins struct {
	up  Upstream
	err error
}

func (f *fakeLogins) Current(_ context.Context, _ int64, _ string) (Upstream, error) {
	return f.up, f.err
}

type memRecorder struct {
	mu   sync.Mutex
	recs []Record
}

func (m *memRecorder) Record(r Record) {
	m.mu.Lock()
	m.recs = append(m.recs, r)
	m.mu.Unlock()
}

// wait returns the records once there are n: a request is recorded just after its response ends.
func (m *memRecorder) wait(t *testing.T, n int) []Record {
	t.Helper()
	eventually(t, fmt.Sprintf("%d records", n), func() bool { return len(m.all()) >= n })
	return m.all()
}

func (m *memRecorder) all() []Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Record(nil), m.recs...)
}

// lockedBuffer is safe for the log lines of requests served side by side.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) logf(format string, args ...any) {
	l.mu.Lock()
	fmt.Fprintf(&l.b, format+"\n", args...)
	l.mu.Unlock()
}

func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

type harness struct {
	gw       *httptest.Server
	upstream *httptest.Server
	proxy    *Proxy
	rec      *memRecorder
	logs     *lockedBuffer
	verifier *fakeVerifier
	whois    *fakeWhoIs
	token    string // a valid client token for host-a, provider claude
	access   string // the login's upstream access token
}

func newHarness(t *testing.T, upstream http.Handler) *harness {
	t.Helper()
	h := &harness{rec: &memRecorder{}, logs: &lockedBuffer{}, token: newGatewayToken(t), access: newAccessToken(t)}
	h.upstream = httptest.NewServer(upstream)
	t.Cleanup(h.upstream.Close)
	u, _ := url.Parse(h.upstream.URL)
	h.verifier = &fakeVerifier{grants: map[string]gatewayauth.Grant{
		h.token: {CredentialID: "00000000-0000-4000-8000-0000000000c1", AccountID: 1, Host: "host-a", Providers: []string{"claude"}},
	}}
	h.whois = &fakeWhoIs{host: "host-a"}
	h.proxy = &Proxy{
		Providers: []*Provider{Anthropic(u)},
		Verifier:  h.verifier,
		WhoIs:     h.whois,
		Logins:    &fakeLogins{up: Upstream{LoginID: "00000000-0000-4000-8000-0000000000a1", AccessToken: h.access}},
		Recorder:  h.rec,
		Logf:      h.logs.logf,
	}
	h.gw = httptest.NewServer(h.proxy)
	t.Cleanup(h.gw.Close)
	return h
}

func (h *harness) request(t *testing.T, method, path, token string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, h.gw.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

// rawClient never decodes or asks for compression on its own, so tests see the bytes as sent.
var rawClient = &http.Client{Transport: &http.Transport{DisableCompression: true}}

func TestStreamsFirstByteBeforeUpstreamEOF(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	resp, err := rawClient.Do(h.request(t, "POST", "/anthropic/v1/messages", h.token, strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		got <- line
	}()
	select {
	case line := <-got:
		if line != "event: ping\n" {
			t.Fatalf("first line %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no byte reached the client while the upstream was still open: the response is buffered")
	}
	close(release)
}

func TestForwardsTheRequestByteForByteAndSwapsOnlyAuth(t *testing.T) {
	t.Parallel()
	body := make([]byte, 256<<10)
	_, _ = rand.Read(body)
	type seen struct {
		method, path, query string
		header              http.Header
		body                []byte
	}
	got := make(chan seen, 1)
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone(), b}
		w.Header().Set("Set-Cookie", "__cf_bm=abc; Domain=.anthropic.com")
		w.Header().Set("X-Upstream", "kept")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	req := h.request(t, "POST", "/anthropic/v1/messages?beta=true", h.token, bytes.NewReader(body))
	req.Header.Set("X-Api-Key", h.token)
	req.Header.Set("Cookie", "__cf_bm=old")
	req.Header.Set("X-Forwarded-For", "192.0.2.9")
	req.Header.Set("Forwarded", "for=192.0.2.9")
	req.Header.Set("X-Real-Ip", "192.0.2.9")
	req.Header.Set("Tailscale-User-Login", "someone")
	req.Header.Set("Anthropic-Beta", "claude-code-20250219,interleaved-thinking-2025-05-14,extended-cache-ttl-2025-04-11")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("User-Agent", "claude-cli/2.1.332 (external, sdk-cli)")
	req.Header.Set("X-Claude-Code-Session-Id", "00000000-0000-4000-8000-000000000004")
	req.Header.Set("X-App", "cli")
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
		t.Fatalf("status %d body %q", resp.StatusCode, respBody)
	}
	s := <-got
	if s.method != "POST" || s.path != "/v1/messages" || s.query != "beta=true" {
		t.Errorf("upstream got %s %s?%s", s.method, s.path, s.query)
	}
	if !bytes.Equal(s.body, body) {
		t.Errorf("upstream body differs: %d bytes, want %d identical", len(s.body), len(body))
	}
	if a := s.header.Values("Authorization"); len(a) != 1 || a[0] != "Bearer "+h.access {
		t.Errorf("upstream Authorization is not the login's bearer alone (%d values)", len(a))
	}
	for _, k := range []string{"X-Api-Key", "Cookie", "X-Forwarded-For", "Forwarded", "X-Real-Ip", "Tailscale-User-Login", "X-Forwarded-Host", "X-Forwarded-Proto"} {
		if v := s.header.Get(k); v != "" {
			t.Errorf("upstream got %s %q: the gateway must strip it", k, v)
		}
	}
	if b := s.header.Get("Anthropic-Beta"); b != "claude-code-20250219,interleaved-thinking-2025-05-14,extended-cache-ttl-2025-04-11,oauth-2025-04-20" {
		t.Errorf("anthropic-beta %q: want the client's betas plus oauth-2025-04-20", b)
	}
	for k, want := range map[string]string{"Anthropic-Version": "2023-06-01", "User-Agent": "claude-cli/2.1.332 (external, sdk-cli)",
		"X-Claude-Code-Session-Id": "00000000-0000-4000-8000-000000000004", "X-App": "cli"} {
		if v := s.header.Get(k); v != want {
			t.Errorf("upstream %s %q, want %q passed through", k, v, want)
		}
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Error("the provider's Set-Cookie reached the client")
	}
	if resp.Header.Get("X-Upstream") != "kept" || resp.Header.Get("Anthropic-Ratelimit-Unified-Status") != "allowed" {
		t.Errorf("response headers not passed through: %v", resp.Header)
	}

	// A client that already sends the OAuth beta keeps exactly one.
	req = h.request(t, "POST", "/anthropic/v1/messages", h.token, strings.NewReader("{}"))
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20,claude-code-20250219")
	resp, err = rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if b := (<-got).header.Get("Anthropic-Beta"); b != "oauth-2025-04-20,claude-code-20250219" {
		t.Errorf("anthropic-beta %q: want it unchanged", b)
	}
}

func TestUpstreamErrorsPassThroughVerbatim(t *testing.T) {
	t.Parallel()
	const errBody = `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "75")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, errBody)
	}))
	resp, err := rawClient.Do(h.request(t, "POST", "/anthropic/v1/messages", h.token, strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 429 || string(b) != errBody || resp.Header.Get("Retry-After") != "75" {
		t.Fatalf("got %d %q retry-after %q", resp.StatusCode, b, resp.Header.Get("Retry-After"))
	}
	recs := h.rec.wait(t, 1)
	if len(recs) != 1 || recs[0].Status != 429 || recs[0].ErrorType != "" {
		t.Fatalf("records %+v", recs)
	}
}

// gatewayError is the provider-shaped error the gateway answers with.
type gatewayError struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	var hits int
	var mu sync.Mutex
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
	}))
	expired, revoked, otherHost, codexOnly := newGatewayToken(t), newGatewayToken(t), newGatewayToken(t), newGatewayToken(t)
	h.verifier.errs = map[string]error{expired: gatewayauth.ErrExpired, revoked: gatewayauth.ErrRevoked}
	h.verifier.grants[otherHost] = gatewayauth.Grant{AccountID: 1, Host: "host-b", Providers: []string{"claude"}}
	h.verifier.grants[codexOnly] = gatewayauth.Grant{AccountID: 1, Host: "host-a", Providers: []string{"codex"}}
	for _, c := range []struct {
		name, method, path, token, apiKey string
		status                            int
		errType                           string
	}{
		{"no token", "POST", "/anthropic/v1/messages", "", "", 401, "intelligence_unauthorized"},
		{"unknown token", "POST", "/anthropic/v1/messages", newGatewayToken(t), "", 401, "intelligence_unauthorized"},
		{"not a gateway token", "POST", "/anthropic/v1/messages", "sk-something", "", 401, "intelligence_unauthorized"},
		{"expired", "POST", "/anthropic/v1/messages", expired, "", 401, "intelligence_unauthorized"},
		{"revoked", "POST", "/anthropic/v1/messages", revoked, "", 401, "intelligence_unauthorized"},
		{"another host's token", "POST", "/anthropic/v1/messages", otherHost, "", 401, "intelligence_unauthorized"},
		{"wrong provider", "POST", "/anthropic/v1/messages", codexOnly, "", 403, "intelligence_forbidden"},
		{"path not allowed", "POST", "/anthropic/v1/files", h.token, "", 403, "intelligence_forbidden"},
		{"method not allowed", "GET", "/anthropic/v1/messages", h.token, "", 403, "intelligence_forbidden"},
		{"dot segments", "POST", "/anthropic/v1/messages/../files", h.token, "", 403, "intelligence_forbidden"},
		{"encoded slash", "POST", "/anthropic/v1%2Fmessages", h.token, "", 403, "intelligence_forbidden"},
		{"the bare prefix", "POST", "/anthropic", h.token, "", 403, "intelligence_forbidden"},
		{"x-api-key works like a bearer", "POST", "/anthropic/v1/files", "", h.token, 403, "intelligence_forbidden"},
	} {
		req := h.request(t, c.method, "", c.token, strings.NewReader("{}"))
		req.URL.Opaque = c.path // sent exactly as written, dot segments and escapes included
		if c.apiKey != "" {
			req.Header.Set("X-Api-Key", c.apiKey)
		}
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var e gatewayError
		if resp.StatusCode != c.status || json.Unmarshal(b, &e) != nil || e.Type != "error" || e.Error.Type != c.errType || e.Error.Message == "" {
			t.Errorf("%s: %d %s, want %d %s", c.name, resp.StatusCode, b, c.status, c.errType)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: content-type %q", c.name, ct)
		}
	}
	resp, err := rawClient.Do(h.request(t, "POST", "/openai/v1/responses", h.token, nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("unknown provider prefix: %d, want 404", resp.StatusCode)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Errorf("the upstream was called %d times for refused requests", hits)
	}
	// Refusals of a verified token are recorded against its account; the others have none.
	forbidden := 0
	for _, r := range h.rec.wait(t, 7) {
		if r.Status != 403 || r.ErrorType != "intelligence_forbidden" || r.AccountID != 1 || r.Provider != "claude" {
			t.Errorf("record %+v", r)
		}
		forbidden++
	}
	if forbidden != 7 {
		t.Errorf("%d refusal records, want 7 (one per refused verified token)", forbidden)
	}
}

func TestCallerHostComesFromWhoIs(t *testing.T) {
	t.Parallel()
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	send := func(xff string) int {
		req := h.request(t, "POST", "/anthropic/v1/messages", h.token, strings.NewReader("{}"))
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	last := func() netip.Addr {
		h.whois.mu.Lock()
		defer h.whois.mu.Unlock()
		return h.whois.seen[len(h.whois.seen)-1]
	}
	// Not behind tailscale serve: the peer address is the caller, whatever it claims.
	if s := send("192.0.2.5"); s != 200 {
		t.Fatalf("status %d", s)
	}
	if ip := last(); !ip.IsLoopback() {
		t.Errorf("WhoIs(%v): the client's X-Forwarded-For was trusted", ip)
	}
	// Behind tailscale serve on loopback, its own (last) X-Forwarded-For entry is the caller.
	h.proxy.TrustForwardedFromLoopback = true
	if s := send("1.2.3.4, 192.0.2.5"); s != 200 {
		t.Fatalf("status %d", s)
	}
	if ip := last(); ip != netip.MustParseAddr("192.0.2.5") {
		t.Errorf("WhoIs(%v), want the last forwarded address", ip)
	}
	if s := send(""); s != 401 {
		t.Errorf("forwarded trust with no X-Forwarded-For: %d, want 401", s)
	}
	// A WhoIs that fails is the gateway's problem: 503, never a pass.
	h.proxy.TrustForwardedFromLoopback = false
	h.whois.mu.Lock()
	h.whois.err = errors.New("tailscaled down")
	h.whois.mu.Unlock()
	if s := send(""); s != 503 {
		t.Errorf("WhoIs failing: %d, want 503", s)
	}
}

func TestNoLoginAnswersInTheProvidersShape(t *testing.T) {
	t.Parallel()
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { t.Error("upstream called without a login") }))
	h.proxy.Logins = &fakeLogins{err: ErrNoLogin}
	resp, err := rawClient.Do(h.request(t, "POST", "/anthropic/v1/messages", h.token, strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var e gatewayError
	if resp.StatusCode != 503 || json.Unmarshal(b, &e) != nil || e.Error.Type != "intelligence_no_login" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

func TestRecordsUsageFromTheStream(t *testing.T) {
	t.Parallel()
	m := readManifest(t)
	sse := fixture(t, "anthropic/messages-tool-use.sse")
	compressed := gzipped(t, sse)
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.79")
		w.Header().Set("Anthropic-Organization-Id", "org-should-not-be-kept")
		// in pieces, as a stream comes
		for b := compressed; len(b) > 0; {
			n := min(97, len(b))
			_, _ = w.Write(b[:n])
			w.(http.Flusher).Flush()
			b = b[n:]
		}
	}))
	reqBody := `{"model":"claude-opus-5-5","stream":true}`
	req := h.request(t, "POST", "/anthropic/v1/messages?beta=true", h.token, strings.NewReader(reqBody))
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(got, compressed) {
		t.Fatalf("client got %d bytes, want the upstream's %d compressed bytes unchanged", len(got), len(compressed))
	}
	recs := h.rec.wait(t, 1)
	if len(recs) != 1 {
		t.Fatalf("%d records", len(recs))
	}
	r := recs[0]
	want := m.Fixtures["anthropic/messages-tool-use.sse"].Expect
	if r.Model != want.Model || r.InputTokens != want.Usage.InputTokens || r.CacheWriteTokens != want.Usage.CacheCreationTokens ||
		r.CacheReadTokens != want.Usage.CacheReadTokens || r.OutputTokens != want.Usage.OutputTokens || r.ReasoningTokens != 165 {
		t.Errorf("usage %+v, want %+v", r.Usage, want.Usage)
	}
	if r.AccountID != 1 || r.Host != "host-a" || r.Provider != "claude" || r.LoginID != "00000000-0000-4000-8000-0000000000a1" ||
		r.CredentialID != "00000000-0000-4000-8000-0000000000c1" || r.Path != "/v1/messages" || r.Status != 200 || r.ErrorType != "" {
		t.Errorf("record %+v", r)
	}
	if r.BytesUp != int64(len(reqBody)) || r.BytesDown != int64(len(compressed)) {
		t.Errorf("bytes up %d down %d, want %d and %d", r.BytesUp, r.BytesDown, len(reqBody), len(compressed))
	}
	if r.TTFB == nil || r.Duration == nil || *r.TTFB < 0 || *r.Duration < *r.TTFB || r.StartedAt.IsZero() {
		t.Errorf("timings %v %v %v", r.StartedAt, r.TTFB, r.Duration)
	}
	if len(r.Quota) != 1 || r.Quota["anthropic-ratelimit-unified-7d-utilization"] != "0.79" {
		t.Errorf("quota %v", r.Quota)
	}
}

func TestNoTokenInLogsRecordsOrErrors(t *testing.T) {
	t.Parallel()
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages/count_tokens" {
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"boom"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(fixture(t, "anthropic/messages-text.sse"))
	}))
	codexOnly := newGatewayToken(t)
	h.verifier.grants[codexOnly] = gatewayauth.Grant{AccountID: 1, Host: "host-a", Providers: []string{"codex"}}
	var bodies, headers bytes.Buffer
	for _, c := range []struct{ path, token string }{
		{"/anthropic/v1/messages", h.token},
		{"/anthropic/v1/messages/count_tokens", h.token},
		{"/anthropic/v1/files", h.token},
		{"/anthropic/v1/messages", codexOnly},
		{"/anthropic/v1/messages", newGatewayToken(t)},
		{"/anthropic/v1/messages", "Basic " + h.token},
	} {
		resp, err := rawClient.Do(h.request(t, "POST", c.path, c.token, strings.NewReader("{}")))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		bodies.Write(b)
		_ = resp.Header.Write(&headers)
	}
	// An upstream that cannot be reached answers with the gateway's own error.
	h.upstream.Close()
	resp, err := rawClient.Do(h.request(t, "POST", "/anthropic/v1/messages", h.token, strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	bodies.Write(b)
	if resp.StatusCode != 502 || !strings.Contains(string(b), "intelligence_upstream_unreachable") {
		t.Errorf("unreachable upstream: %d %s", resp.StatusCode, b)
	}
	h.rec.wait(t, 5) // the two answered, two refused and the unreachable one
	recs, _ := json.Marshal(h.rec.all())
	plain := fmt.Sprintf("%+v %v", h.rec.all(), h.rec.all())
	for name, s := range map[string]string{"logs": h.logs.String(), "records": string(recs) + plain, "error bodies": bodies.String(), "response headers": headers.String()} {
		for _, secret := range []string{h.token, codexOnly, h.access, h.token[len(runcreds.GatewayPrefix):]} {
			if strings.Contains(s, secret) {
				t.Errorf("%s contain a token", name)
			}
		}
	}
	if h.logs.String() == "" {
		t.Error("nothing was logged: the check above proves nothing")
	}
}

// An upstream that answers before it has read the whole request body still gets the rest of
// it, and its stream reaches the client whole. Go's HTTP/1 server closes a request body once the
// response headers are flushed unless the handler is full duplex: the transport then failed to
// send the rest of the body, closed the upstream connection, and the stream was cut
// ("stream_cut"), as an upstream that ignores the body did in CI, now and then.
func TestUpstreamAnsweringBeforeTheBodyEndsGetsAllOfIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Streaming, as a provider over HTTP/2 is: an HTTP/1 handler that is not full duplex
		// reads the rest of the body before its first flush.
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			t.Errorf("upstream full duplex: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: ping\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		_, _ = io.WriteString(w, "event: message_stop\ndata: "+string(b)+"\n\n")
	}))
	pr, pw := io.Pipe()
	// A dropped request leaves the client's body writer blocked on the pipe: end it in time.
	stop := time.AfterFunc(10*time.Second, func() { _ = pw.CloseWithError(errors.New("timed out")) })
	defer stop.Stop()
	req := h.request(t, "POST", "/anthropic/v1/messages", h.token, pr)
	wrote := make(chan error, 1)
	go func() {
		_, err := io.WriteString(pw, "{")
		wrote <- err
	}()
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	first := make([]byte, len("event: ping\ndata: {}\n\n"))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("the first event: %v", err)
	}
	// The upstream answers before it reads, so the first write may not have begun yet. stop ends a stuck one.
	if err := <-wrote; err != nil {
		t.Fatalf("the start of the body: %v", err)
	}
	_, _ = io.WriteString(pw, "}")
	_ = pw.Close()
	rest, _ := io.ReadAll(resp.Body)
	if string(rest) != "event: message_stop\ndata: {}\n\n" {
		t.Fatalf("after the body ended, the client got %q", rest)
	}
	if recs := h.rec.wait(t, 1); len(recs) != 1 || recs[0].ErrorType != "" || recs[0].BytesUp != 2 {
		t.Fatalf("records %+v", recs)
	}
}

func TestIdleUpstreamIsCut(t *testing.T) {
	t.Parallel()
	stall := make(chan struct{})
	defer close(stall)
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: ping\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-stall
	}))
	h.proxy.IdleTimeout = 150 * time.Millisecond
	resp, err := rawClient.Do(h.request(t, "POST", "/anthropic/v1/messages", h.token, strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []byte, 1)
	go func() { b, _ := io.ReadAll(resp.Body); done <- b }()
	select {
	case b := <-done:
		if string(b) != "event: ping\ndata: {}\n\n" {
			t.Errorf("client got %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled upstream was not cut")
	}
	_ = resp.Body.Close()
	if recs := h.rec.wait(t, 1); len(recs) != 1 || recs[0].ErrorType != "upstream_idle" || recs[0].Status != 200 {
		t.Fatalf("records %+v", recs)
	}
}

func TestDrainFinishesAnInFlightStream(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: ping\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		entered <- struct{}{}
		<-release
		_, _ = io.WriteString(w, "event: message_stop\ndata: {}\n\n")
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, Config{DrainTimeout: time.Minute, Routes: h.proxy}, httpLn, proxyLn) }()
	req, _ := http.NewRequest("POST", "http://"+httpLn.Addr().String()+"/anthropic/v1/messages", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+h.token)
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	cancel() // SIGTERM
	select {
	case err := <-done:
		t.Fatalf("Serve returned (%v) with a stream in flight", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || !strings.HasSuffix(string(b), "event: message_stop\ndata: {}\n\n") {
		t.Fatalf("stream cut by the drain: %q %v", b, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the stream finished")
	}
}
