package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// TestHubEndToEndAsT3Code runs one gateway origin as T3 Code uses it: the hub's management routes
// (the exact sequence of T3 Code's cliproxyApi.ts: auth-files, then api-call for Claude's and
// Codex's usage and Codex's reset credits, then consume and reset-quota) beside the provider
// routes its Claude (ANTHROPIC_BASE_URL=<gateway>/anthropic, ANTHROPIC_AUTH_TOKEN=<igt_>) and
// Codex (base_url = <gateway>/openai/backend-api/codex, wire_api = "responses") instances send
// their turns to, with a host-scoped igt_ token as a T3 Code host holds. A Codex rate limit cools
// the login; redeeming a reset credit through the hub clears it, and the next turn is served.
func TestHubEndToEndAsT3Code(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	ctx := context.Background()
	anthropicSSE := fixture(t, "anthropic/messages-text.sse")
	codexSSE := fixture(t, "openai/responses-text.sse")
	f.up.set(" /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Anthropic-Beta") == "" || r.URL.RawQuery != "beta=true" {
			t.Errorf("claude turn: beta %q query %q", r.Header.Get("Anthropic-Beta"), r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.25")
		_, _ = w.Write(anthropicSSE)
	})
	limited := true
	reset := f.clk.now().Add(3 * 24 * time.Hour).Unix()
	f.up.set(" /backend-api/codex/responses", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Chatgpt-Account-Id") != codexAccountID || r.Header.Get("Session-Id") != "codex-session" {
			t.Errorf("codex turn: account %q session %q", r.Header.Get("Chatgpt-Account-Id"), r.Header.Get("Session-Id"))
		}
		f.up.mu.Lock()
		lim := limited
		f.up.mu.Unlock()
		if lim {
			w.Header().Set("X-Codex-Primary-Used-Percent", "100")
			w.Header().Set("X-Codex-Primary-Window-Minutes", "10080")
			w.Header().Set("X-Codex-Primary-Reset-At", strconv.FormatInt(reset, 10))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"limit"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(codexSSE)
	})

	// The gateway as Run wires it: one HTTP server, the hub beside the provider routes.
	pool := f.pool(t)
	store := &runcreds.Store{DB: f.d.Owner, Now: f.clk.now}
	verifier := &gatewayauth.Verifier{DB: pool, Now: f.clk.now}
	recorder := &Recorder{Store: &DBStore{DB: pool}, SpoolDir: t.TempDir(), FlushEvery: 20 * time.Millisecond, Logf: f.logs.logf}
	runUntilCleanup(t, func(c context.Context) { _ = verifier.Run(c) })
	runUntilCleanup(t, func(c context.Context) { recorder.Run(c) })
	upURL, _ := url.Parse(f.up.srv.URL)
	proxy := &Proxy{Providers: []*Provider{Anthropic(upURL), OpenAI(upURL)}, Verifier: verifier, WhoIs: &fakeWhoIs{host: "t3-host"},
		Router: f.router, Recorder: recorder, Logf: f.logs.logf, Now: f.clk.now}
	gw := httptest.NewServer(handler(Config{Version: "test", Routes: proxy, Hub: f.hub}))
	defer gw.Close()
	sec, _, err := store.MintHostGateway(ctx, 1, "t3-host", runcreds.GatewaySpec{Providers: []string{"claude", "codex"}, TTL: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	igt := sec.Reveal()

	mgmt := func(method, path string, body any) hubResponse {
		t.Helper()
		return hubSend(t, gw.URL, method, path, "Bearer "+f.key, body)
	}
	// The management key is not a gateway token, nor the gateway token a management key.
	if r := hubSend(t, gw.URL, "GET", "/v0/management/auth-files", "Bearer "+igt, nil); r.status != 401 {
		t.Fatalf("igt_ on the hub: %d", r.status)
	}
	if s, _ := turn(t, gw.URL+"/anthropic/v1/messages?beta=true", f.key, nil); s != 401 {
		t.Fatalf("management key on the provider route: %d", s)
	}

	// 1. auth-files
	r := mgmt("GET", "/v0/management/auth-files", nil)
	var files struct{ Files []authFile }
	r.decode(t, &files)
	if r.status != 200 || len(files.Files) != 2 {
		t.Fatalf("auth-files: %d %s", r.status, r.body)
	}
	accounts := map[string]authFile{}
	for _, a := range files.Files {
		accounts[a.Provider] = a
	}
	claude, codex := accounts["claude"], accounts["codex"]
	if claude.Email != "a@example.com" || codex.IDToken == nil || codex.IDToken.ChatGPTAccountID != codexAccountID {
		t.Fatalf("accounts %+v", files.Files)
	}
	// The optional model list: 404, so each account counts for every model of its driver.
	if r := mgmt("GET", "/v0/management/auth-files/models?name="+url.QueryEscape(claude.ID), nil); r.status != 404 {
		t.Fatalf("auth-files/models: %d", r.status)
	}

	call := func(a authFile, method, rawURL string, data any) apiCallAnswer {
		t.Helper()
		body := map[string]any{"auth_index": a.AuthIndex, "method": method, "url": rawURL, "header": t3Header(a.Provider == "codex")}
		if data != nil {
			b, _ := json.Marshal(data)
			body["data"] = string(b)
		}
		r := mgmt("POST", "/v0/management/api-call", body)
		var ans apiCallAnswer
		r.decode(t, &ans)
		if r.status != 200 || ans.StatusCode != 200 {
			t.Fatalf("api-call %s %s: %d %s", method, rawURL, r.status, r.body)
		}
		return ans
	}
	// 2. usage and credits, as readAccount does
	var claudeUsage struct {
		SevenDay struct{ Utilization float64 } `json:"seven_day"`
	}
	if err := json.Unmarshal([]byte(call(claude, "GET", "https://api.anthropic.com/api/oauth/usage", nil).Body), &claudeUsage); err != nil || claudeUsage.SevenDay.Utilization != 80 {
		t.Fatalf("claude usage %+v: %v", claudeUsage, err)
	}
	var codexUsage struct {
		PlanType  string `json:"plan_type"`
		RateLimit struct {
			Primary struct {
				UsedPercent float64 `json:"used_percent"`
			} `json:"primary_window"`
		} `json:"rate_limit"`
	}
	if err := json.Unmarshal([]byte(call(codex, "GET", "https://chatgpt.com/backend-api/wham/usage", nil).Body), &codexUsage); err != nil ||
		codexUsage.PlanType != "pro" || codexUsage.RateLimit.Primary.UsedPercent != 14 {
		t.Fatalf("codex usage %+v: %v", codexUsage, err)
	}
	var credits struct {
		Credits []struct{ ID, Status string }
	}
	if err := json.Unmarshal([]byte(call(codex, "GET", "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits", nil).Body), &credits); err != nil ||
		len(credits.Credits) != 1 || credits.Credits[0].ID != "credit-1" {
		t.Fatalf("credits %+v: %v", credits, err)
	}

	// 3. a Claude turn, as T3 Code's Claude instance sends it with ANTHROPIC_AUTH_TOKEN
	s, b := turn(t, gw.URL+"/anthropic/v1/messages?beta=true", igt, map[string]string{
		"X-Claude-Code-Session-Id": "claude-session", "Anthropic-Beta": "claude-code-20250219"})
	if s != 200 || b != string(anthropicSSE) {
		t.Fatalf("claude turn: %d, identical %v", s, b == string(anthropicSSE))
	}

	// 4. a Codex turn hits its limit: the login cools, and the next is refused until it resets
	codexTurn := func() (int, string) {
		return turn(t, gw.URL+"/openai/backend-api/codex/responses", igt, map[string]string{"Session-Id": "codex-session", "Originator": "codex_exec"})
	}
	if s, b := codexTurn(); s != 429 {
		t.Fatalf("limited codex turn: %d %s", s, b)
	}
	if s, b := codexTurn(); s != 429 || !strings.Contains(b, errNoLogin) {
		t.Fatalf("codex turn while cooling: %d %s", s, b)
	}

	// 5. consume a reset credit, then reset-quota, as consume() does
	var outcome struct{ Code string }
	ans := call(codex, "POST", "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume",
		map[string]string{"redeem_request_id": "6f1c2a9e-0000-5000-8000-000000000001", "credit_id": "credit-1"})
	if err := json.Unmarshal([]byte(ans.Body), &outcome); err != nil || outcome.Code != "reset" {
		t.Fatalf("consume %+v: %v", ans, err)
	}
	f.up.mu.Lock()
	limited = false
	f.up.mu.Unlock()
	if r := mgmt("POST", "/v0/management/reset-quota", map[string]string{"auth_index": codex.AuthIndex}); r.status != 200 {
		t.Fatalf("reset-quota: %d %s", r.status, r.body)
	}

	// 6. the next Codex turn is served at once
	if s, b := codexTurn(); s != 200 || b != string(codexSSE) {
		t.Fatalf("codex turn after the reset: %d %.200s", s, b)
	}

	// Each turn is recorded on its login, with usage, and each session is bound on the T3 host.
	eventually(t, "the recorded turns", func() bool {
		var n int
		_ = f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE status = 200 AND output_tokens > 0`).Scan(&n)
		return n == 2
	})
	var bound int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_affinity WHERE host = 't3-host'
		AND ((provider = 'claude' AND session_key = 'claude-session' AND login_id = $1) OR (provider = 'codex' AND session_key = 'codex-session' AND login_id = $2))`,
		f.claude.ID, f.codex.ID).Scan(&bound); err != nil || bound != 2 {
		t.Fatalf("bound sessions %d: %v", bound, err)
	}
	for _, tok := range []string{f.claudeAT, f.codexAT, igt, f.key} {
		if strings.Contains(f.logs.String(), tok) {
			t.Fatal("a log line shows a token")
		}
	}
}

// turn POSTs a provider request with tok as its bearer and returns the status and body.
func turn(t *testing.T, rawURL, tok string, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", rawURL, strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}
