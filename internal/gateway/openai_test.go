package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// openaiExpect is the manifest's expectation for a Codex SSE fixture: Responses API usage.
type openaiExpect struct {
	Model string `json:"model"`
	Usage struct {
		InputTokens        int64 `json:"input_tokens"`
		InputTokensDetails struct {
			CachedTokens     int64 `json:"cached_tokens"`
			CacheWriteTokens int64 `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputTokens        int64 `json:"output_tokens"`
		OutputTokensDetails struct {
			ReasoningTokens int64 `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
		TotalTokens int64 `json:"total_tokens"`
	} `json:"usage"`
}

func openaiManifest(t *testing.T, name string) openaiExpect {
	t.Helper()
	var m struct {
		Fixtures map[string]struct {
			Expect openaiExpect `json:"expect"`
		} `json:"fixtures"`
	}
	if err := json.Unmarshal(fixture(t, "manifest.json"), &m); err != nil {
		t.Fatal(err)
	}
	e := m.Fixtures[name].Expect
	if e.Model == "" || e.Usage.TotalTokens == 0 {
		t.Fatalf("%s: not in the manifest", name)
	}
	return e
}

// checkOpenAIUsage: the gateway's classes add up to the provider's totals. Input is split into
// uncached, cache read and cache write, as Anthropic reports it, so the cost views price each
// token once.
func checkOpenAIUsage(t *testing.T, what string, u Usage, want openaiExpect) {
	t.Helper()
	w := want.Usage
	if u.Model != want.Model || u.CacheReadTokens != w.InputTokensDetails.CachedTokens ||
		u.CacheWriteTokens != w.InputTokensDetails.CacheWriteTokens || u.OutputTokens != w.OutputTokens ||
		u.ReasoningTokens != w.OutputTokensDetails.ReasoningTokens {
		t.Errorf("%s: usage %+v, want %+v", what, u, w)
	}
	if in := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens; in != w.InputTokens {
		t.Errorf("%s: input classes add to %d, want input_tokens %d", what, in, w.InputTokens)
	}
	if total := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens; total != w.TotalTokens {
		t.Errorf("%s: classes add to %d, want total_tokens %d", what, total, w.TotalTokens)
	}
}

func TestOpenAIUsageMatchesFixtures(t *testing.T) {
	t.Parallel()
	p := OpenAI(nil)
	for _, name := range []string{"openai/responses-text.sse", "openai/responses-tool-call.sse"} {
		want := openaiManifest(t, name)
		body := fixture(t, name)
		for _, enc := range []string{"", "gzip"} {
			in := body
			if enc == "gzip" {
				in = gzipped(t, body)
			}
			for _, chunk := range []int{1, 7, 4096} {
				u, ok := tapAll(p, "text/event-stream", enc, in, chunk)
				if !ok {
					t.Fatalf("%s %q chunk %d: parse did not complete", name, enc, chunk)
				}
				checkOpenAIUsage(t, name, u, want)
			}
		}
	}
}

func TestOpenAIUsageCountsReasoningAndCacheWrites(t *testing.T) {
	t.Parallel()
	sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"model\":\"gpt-6.2-sol\",\"usage\":null}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-6.2-sol\",\"usage\":{" +
		"\"input_tokens\":1000,\"input_tokens_details\":{\"cached_tokens\":600,\"cache_write_tokens\":100}," +
		"\"output_tokens\":250,\"output_tokens_details\":{\"reasoning_tokens\":200},\"total_tokens\":1250}}}\n\n"
	u, ok := tapAll(OpenAI(nil), "text/event-stream", "", []byte(sse), 5)
	want := Usage{Model: "gpt-6.2-sol", InputTokens: 300, CacheReadTokens: 600, CacheWriteTokens: 100, OutputTokens: 250, ReasoningTokens: 200}
	if !ok || u != want {
		t.Fatalf("usage %+v ok %v, want %+v", u, ok, want)
	}
	// A non-streamed response carries the same usage object at the top level.
	body := `{"id":"resp_1","object":"response","model":"gpt-6.2-sol","usage":{"input_tokens":40,"input_tokens_details":{"cached_tokens":30},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":2},"total_tokens":45}}`
	u, ok = tapAll(OpenAI(nil), "application/json", "", []byte(body), 3)
	if want := (Usage{Model: "gpt-6.2-sol", InputTokens: 10, CacheReadTokens: 30, OutputTokens: 5, ReasoningTokens: 2}); !ok || u != want {
		t.Fatalf("json usage %+v ok %v, want %+v", u, ok, want)
	}
}

// exchange is a recorded request and response (headers only) from T0.1.
type exchange struct {
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	RequestHeaders  map[string]string `json:"request_headers"`
	Status          int               `json:"status"`
	ResponseHeaders map[string]string `json:"response_headers"`
	ResponseBody    json.RawMessage   `json:"response_body"`
}

func readExchange(t *testing.T, name string) exchange {
	t.Helper()
	var ex exchange
	if err := json.Unmarshal(fixture(t, name), &ex); err != nil {
		t.Fatal(err)
	}
	return ex
}

func TestOpenAIQuotaHeadersMatchFixture(t *testing.T) {
	t.Parallel()
	const name = "openai/responses-base-url-env-key.exchange.json"
	want := readManifest(t).Fixtures[name].ExpectQuotaHeaders
	if len(want) == 0 {
		t.Fatal("no expected quota headers in the manifest")
	}
	h := http.Header{}
	for k, v := range readExchange(t, name).ResponseHeaders {
		h.Set(k, v)
	}
	got := OpenAI(nil).quota(h)
	// x-codex-turn-state is opaque conversation state, not quota: never kept.
	delete(want, "x-codex-turn-state")
	if _, ok := got["x-codex-turn-state"]; ok {
		t.Error("x-codex-turn-state kept as quota")
	}
	if len(got) != len(want) {
		t.Errorf("quota headers %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestCodexQuotaWindows(t *testing.T) {
	t.Parallel()
	const name = "openai/responses-base-url-env-key.exchange.json"
	q := map[string]string{}
	for k, v := range readExchange(t, name).ResponseHeaders {
		q[k] = v
	}
	ws := quotaWindows("codex", q)
	// The primary window is the week; the secondary one is unset (0 minutes) and left out.
	if len(ws) != 1 {
		t.Fatalf("windows %+v, want one", ws)
	}
	w := ws[0]
	if w.ID != "7d" || w.Seconds != 604800 || w.UsedPct != 14 || w.ResetsAt == nil ||
		!w.ResetsAt.Equal(time.Unix(1796888245, 0).UTC().Round(time.Minute)) {
		t.Errorf("window %+v", w)
	}
	if ws := quotaWindows("codex", map[string]string{"x-codex-primary-used-percent": "nope", "x-codex-primary-window-minutes": "300"}); len(ws) != 0 {
		t.Errorf("unreadable percent: %+v", ws)
	}
	if ws := quotaWindows("codex", map[string]string{"x-codex-secondary-used-percent": "2.5", "x-codex-secondary-window-minutes": "300"}); len(ws) != 1 ||
		ws[0].ID != "5h" || ws[0].UsedPct != 2.5 || ws[0].ResetsAt != nil {
		t.Errorf("secondary 5h without a reset: %+v", ws)
	}
	if ws := quotaWindows("claude", q); len(ws) != 0 {
		t.Errorf("another provider's windows from codex headers: %+v", ws)
	}
}

// On a gateway-routed host no cswap reads Claude's meter any more, so the gateway's quota headers
// must keep the 7d window fresh, as Codex's do.
func TestClaudeQuotaWindows(t *testing.T) {
	t.Parallel()
	q := map[string]string{}
	for k, v := range readExchange(t, "anthropic/messages-oauth.exchange.json").ResponseHeaders {
		q[strings.ToLower(k)] = v
	}
	ws := quotaWindows("claude", q)
	if len(ws) != 1 {
		t.Fatalf("windows %+v, want the 7d one", ws)
	}
	w := ws[0]
	if w.ID != "7d" || w.Seconds != 604800 || w.UsedPct != 79 || w.ResetsAt == nil ||
		!w.ResetsAt.Equal(time.Unix(1796382000, 0).UTC()) {
		t.Errorf("window %+v", w)
	}
	// A fraction becomes the percent hosts' meters report, without float noise (0.29*100 is not 29).
	if ws := quotaWindows("claude", map[string]string{"anthropic-ratelimit-unified-7d-utilization": "0.29"}); len(ws) != 1 ||
		ws[0].UsedPct != 29 || ws[0].ResetsAt != nil {
		t.Errorf("0.29 without a reset: %+v", ws)
	}
	// Hosts' meters keep no 5h window for Claude: one only the gateway wrote would go stale between
	// its responses and hold the login back, so it is left out, as is an unreadable fraction.
	if ws := quotaWindows("claude", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.1",
		"anthropic-ratelimit-unified-5h-reset": "1796382000"}); len(ws) != 0 {
		t.Errorf("5h window: %+v", ws)
	}
	if ws := quotaWindows("claude", map[string]string{"anthropic-ratelimit-unified-7d-utilization": "lots"}); len(ws) != 0 {
		t.Errorf("unreadable fraction: %+v", ws)
	}
	if ws := quotaWindows("codex", q); len(ws) != 0 {
		t.Errorf("another provider's windows from claude headers: %+v", ws)
	}
}

const codexAccountID = "00000000-0000-4000-8000-0000000000e1"

// newOpenAIHarness is a harness whose gateway serves the OpenAI adapter, its token allowing codex,
// and whose login carries a ChatGPT account id.
func newOpenAIHarness(t *testing.T, upstream http.Handler) *harness {
	t.Helper()
	h := newHarness(t, upstream)
	u, _ := url.Parse(h.upstream.URL)
	h.proxy.Providers = []*Provider{Anthropic(u), OpenAI(u)}
	h.verifier.grants[h.token] = gatewayauth.Grant{CredentialID: "00000000-0000-4000-8000-0000000000c1", AccountID: 1, Host: "host-a",
		Providers: []string{"codex"}}
	h.proxy.Logins = &fakeLogins{up: Upstream{LoginID: "00000000-0000-4000-8000-0000000000a1", AccessToken: h.access, AccountID: codexAccountID}}
	return h
}

// codexRequest is a Codex /responses request as the CLI sends it through a custom model_provider
// (T0.1's recorded headers), with token as its env_key bearer.
func codexRequest(t *testing.T, h *harness, token string, body io.Reader) *http.Request {
	t.Helper()
	ex := readExchange(t, "openai/responses-base-url-env-key.exchange.json")
	req := h.request(t, ex.Method, "/openai"+ex.Path, token, body)
	for k, v := range ex.RequestHeaders {
		switch strings.ToLower(k) {
		case "authorization", "content-length":
		default:
			req.Header.Set(k, v)
		}
	}
	return req
}

func TestOpenAISwapsTheBearerAndSetsTheBrokersAccountID(t *testing.T) {
	t.Parallel()
	type seen struct {
		method, path string
		header       http.Header
		body         []byte
	}
	got := make(chan seen, 2)
	h := newOpenAIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.Path, r.Header.Clone(), b}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Set-Cookie", "__cf_bm=abc; Domain=.chatgpt.com")
		w.Header().Set("X-Codex-Turn-State", "opaque-turn-state")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n")
	}))
	body := `{"model":"gpt-6.2-sol","stream":true,"input":[]}`
	req := codexRequest(t, h, h.token, strings.NewReader(body))
	// What the client says about its account, its cookies and its forwarding is never sent on.
	req.Header.Set("Chatgpt-Account-Id", "client-chosen-account")
	req.Header.Set("Cookie", "__cf_bm=old; __oai_x=1")
	req.Header.Set("X-Forwarded-For", "192.0.2.9")
	// The client's identity and session headers pass through, whatever their spelling.
	req.Header.Set("Version", "0.173.0")
	req.Header["session_id"] = []string{"00000000-0000-4000-8000-000000000020"}
	req.Header.Set("X-Codex-Turn-State", "opaque-turn-state-from-client")
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(respBody), "response.completed") {
		t.Fatalf("status %d body %q", resp.StatusCode, respBody)
	}
	s := <-got
	if s.method != "POST" || s.path != "/backend-api/codex/responses" || string(s.body) != body {
		t.Errorf("upstream got %s %s %q", s.method, s.path, s.body)
	}
	if a := s.header.Values("Authorization"); len(a) != 1 || a[0] != "Bearer "+h.access {
		t.Errorf("upstream Authorization is not the login's bearer alone (%d values)", len(a))
	}
	if a := s.header.Values("Chatgpt-Account-Id"); len(a) != 1 || a[0] != codexAccountID {
		t.Errorf("upstream chatgpt-account-id %q, want the broker credential's", a)
	}
	for _, k := range []string{"Cookie", "X-Forwarded-For", "X-Api-Key"} {
		if v := s.header.Get(k); v != "" {
			t.Errorf("upstream got %s %q: the gateway must strip it", k, v)
		}
	}
	for k, want := range map[string]string{
		"Originator": "codex_exec", "Session-Id": "00000000-0000-4000-8000-000000000019", "Thread-Id": "00000000-0000-4000-8000-000000000019",
		"Version": "0.173.0", "X-Codex-Turn-State": "opaque-turn-state-from-client", "X-Codex-Beta-Features": "remote_compaction_v2",
		"X-Openai-Internal-Codex-Responses-Lite": "true", "User-Agent": "codex_exec/0.173.0 (Ubuntu 26.4.0; x86_64) xterm-256color (codex_exec; 0.173.0)",
		"Accept": "text/event-stream", "Content-Type": "application/json",
	} {
		if v := s.header.Get(k); v != want {
			t.Errorf("upstream %s %q, want %q passed through", k, v, want)
		}
	}
	if v := s.header.Values("session_id"); len(v) != 1 || v[0] != "00000000-0000-4000-8000-000000000020" {
		t.Errorf("upstream session_id %q, want it passed through", v)
	}
	// Codex offers zstd, which the gateway cannot read for usage: it asks only for what it reads.
	if ae := s.header.Get("Accept-Encoding"); ae != "gzip" {
		t.Errorf("upstream accept-encoding %q, want gzip (zstd dropped)", ae)
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Error("the provider's Set-Cookie reached the client")
	}
	if resp.Header.Get("X-Codex-Turn-State") != "opaque-turn-state" {
		t.Error("x-codex-turn-state did not reach the client: Codex sends it back on its next request")
	}

	// A login without an account id still never passes on the client's.
	h.proxy.Logins = &fakeLogins{up: Upstream{LoginID: "00000000-0000-4000-8000-0000000000a1", AccessToken: h.access}}
	req = codexRequest(t, h, h.token, strings.NewReader(body))
	req.Header.Set("Chatgpt-Account-Id", "client-chosen-account")
	resp, err = rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if v := (<-got).header.Values("Chatgpt-Account-Id"); len(v) != 0 {
		t.Errorf("upstream chatgpt-account-id %q with no broker account id, want none", v)
	}
}

func TestOpenAIRecordsUsageAndQuotaFromAReplayedFixture(t *testing.T) {
	t.Parallel()
	const name = "openai/responses-tool-call.sse"
	want := openaiManifest(t, name)
	sse := fixture(t, name)
	ex := readExchange(t, "openai/responses-base-url-env-key.exchange.json")
	h := newOpenAIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range ex.ResponseHeaders {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(ex.Status)
		for b := sse; len(b) > 0; {
			n := min(211, len(b))
			_, _ = w.Write(b[:n])
			w.(http.Flusher).Flush()
			b = b[n:]
		}
	}))
	reqBody := `{"model":"gpt-6.2-sol","stream":true}`
	resp, err := rawClient.Do(codexRequest(t, h, h.token, strings.NewReader(reqBody)))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(got, sse) {
		t.Fatalf("client got %d bytes, want the fixture's %d unchanged", len(got), len(sse))
	}
	recs := h.rec.wait(t, 1)
	if len(recs) != 1 {
		t.Fatalf("%d records", len(recs))
	}
	r := recs[0]
	checkOpenAIUsage(t, name, r.Usage, want)
	if r.AccountID != 1 || r.Provider != "codex" || r.LoginID != "00000000-0000-4000-8000-0000000000a1" ||
		r.Path != "/backend-api/codex/responses" || r.Status != 200 || r.ErrorType != "" {
		t.Errorf("record %+v", r)
	}
	if r.BytesUp != int64(len(reqBody)) || r.BytesDown != int64(len(sse)) {
		t.Errorf("bytes up %d down %d", r.BytesUp, r.BytesDown)
	}
	if r.Quota["x-codex-primary-used-percent"] != "14" || r.Quota["x-codex-primary-window-minutes"] != "10080" {
		t.Errorf("quota %v", r.Quota)
	}
	if _, ok := r.Quota["x-codex-turn-state"]; ok {
		t.Error("x-codex-turn-state recorded")
	}
	logs := h.logs.String()
	for _, secret := range []string{h.token, h.access, codexAccountID} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs hold a token or the account id:\n%s", logs)
		}
	}
}

// T0.1 saw Codex SSE requests stay open after response.completed. The response is complete then:
// the gateway ends the stream to the client and records it as finished, not as cut.
func TestOpenAIEndsTheStreamAtResponseCompleted(t *testing.T) {
	t.Parallel()
	sse := fixture(t, "openai/responses-text.sse")
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	h := newOpenAIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(sse)
		w.(http.Flusher).Flush()
		select { // held open, as T0.1 saw
		case <-release:
		case <-r.Context().Done():
		}
	}))
	h.proxy.IdleTimeout = time.Minute
	resp, err := rawClient.Do(codexRequest(t, h, h.token, strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	done := make(chan []byte, 1)
	go func() { b, _ := io.ReadAll(resp.Body); done <- b }()
	select {
	case b := <-done:
		if !bytes.Equal(b, sse) {
			t.Fatalf("client got %d bytes, want the fixture's %d", len(b), len(sse))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stream stayed open after response.completed")
	}
	recs := h.rec.wait(t, 1)
	if r := recs[0]; r.ErrorType != "" || r.Status != 200 || r.OutputTokens != openaiManifest(t, "openai/responses-text.sse").Usage.OutputTokens {
		t.Errorf("record %+v: want a finished request with its usage", r)
	}
}

func TestOpenAIAllowlistAndNoWebSockets(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var hits []string
	h := newOpenAIHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	send := func(method, path string, upgrade bool) (int, []byte) {
		t.Helper()
		req := h.request(t, method, "", h.token, nil)
		req.URL.Opaque = path
		if upgrade {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-Websocket-Version", "13")
			req.Header.Set("Sec-Websocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		}
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, b
	}
	for _, c := range []struct {
		method, path string
		upgrade      bool
		status       int
	}{
		{"POST", "/openai/backend-api/codex/responses", false, 200},
		{"POST", "/openai/backend-api/codex/responses/compact", false, 200},
		{"GET", "/openai/backend-api/codex/models", false, 200},
		// WebSockets stay off until T1.8: the upgrade Codex's built-in provider makes, and any other.
		{"GET", "/openai/backend-api/codex/responses", true, 403},
		{"POST", "/openai/backend-api/codex/responses", true, 403},
		// Account and other ChatGPT endpoints are not forwarded.
		{"GET", "/openai/backend-api/wham/usage", false, 403},
		{"POST", "/openai/backend-api/wham/accounts/check", false, 403},
		{"POST", "/openai/v1/responses", false, 403},
		{"POST", "/openai/backend-api/codex/../wham/usage", false, 403},
	} {
		status, b := send(c.method, c.path, c.upgrade)
		if status != c.status {
			t.Errorf("%s %s upgrade=%v: %d %s, want %d", c.method, c.path, c.upgrade, status, b, c.status)
		}
		if status == 403 {
			// OpenAI's error shape, so Codex shows the reason.
			var e struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(b, &e) != nil || e.Error.Type != "intelligence_forbidden" || e.Error.Message == "" {
				t.Errorf("%s %s: error body %s", c.method, c.path, b)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 3 {
		t.Errorf("upstream saw %v, want only the three allowed requests", hits)
	}
	// A token without codex cannot use the route.
	claudeOnly := newGatewayToken(t)
	h.verifier.grants[claudeOnly] = gatewayauth.Grant{AccountID: 1, Host: "host-a", Providers: []string{"claude"}}
	resp, err := rawClient.Do(codexRequest(t, h, claudeOnly, strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("claude-only token on /openai: %d, want 403", resp.StatusCode)
	}
}

// Only Codex's generation route, answered with success, is read as a stream when its media type
// is text/plain or absent; every other route, status, media type and provider keeps its own.
func TestTapMediaTypeReadsUntypedCodexStreams(t *testing.T) {
	t.Parallel()
	codex, claude := OpenAI(nil), Anthropic(nil)
	const sse = "text/event-stream"
	for _, c := range []struct {
		prov         *Provider
		method, path string
		status       int
		ct, want     string
	}{
		{codex, "POST", "/backend-api/codex/responses", 200, "", sse},
		{codex, "POST", "/backend-api/codex/responses", 200, "text/plain", sse},
		{codex, "POST", "/backend-api/codex/responses", 200, "Text/Plain; charset=utf-8", sse},
		{codex, "POST", "/backend-api/codex/responses", 200, "text/event-stream", "text/event-stream"},
		{codex, "POST", "/backend-api/codex/responses", 200, "application/json", "application/json"},
		{codex, "POST", "/backend-api/codex/responses", 200, "text/html", "text/html"},
		{codex, "POST", "/backend-api/codex/responses", 200, "text/plain; =bad", "text/plain; =bad"},
		{codex, "POST", "/backend-api/codex/responses", 500, "text/plain", "text/plain"},
		{codex, "POST", "/backend-api/codex/responses", 429, "", ""},
		{codex, "POST", "/backend-api/codex/responses", 101, "", ""},
		{codex, "GET", "/backend-api/codex/responses", 200, "", ""},
		{codex, "POST", "/backend-api/codex/responses/compact", 200, "text/plain", "text/plain"},
		{codex, "GET", "/backend-api/codex/models", 200, "", ""},
		{claude, "POST", "/v1/messages", 200, "text/plain", "text/plain"},
		{claude, "POST", "/v1/messages", 200, "", ""},
	} {
		if got := c.prov.tapMediaType(c.method, c.path, c.status, c.ct); got != c.want {
			t.Errorf("%s %s %s %d %q: %q, want %q", c.prov.Name, c.method, c.path, c.status, c.ct, got, c.want)
		}
	}
}
