package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/subbroker"
)

// newHubKey is a management key made at run time, so no key sits in the source.
func newHubKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return "hub-" + hex.EncodeToString(b)
}

// hubUpstream stands in for api.anthropic.com and chatgpt.com: the hub's transport sends every
// request here, keeping the host it was meant for, so the allowlist is checked against the real
// URLs while nothing leaves the test.
type hubUpstream struct {
	srv *httptest.Server

	mu     sync.Mutex
	tokens map[string]string // access token → login email
	calls  []hubUpstreamCall
	behave map[string]http.HandlerFunc // "host path" → its answer, else the default
}

type hubUpstreamCall struct {
	method, host, path, login, account, beta, ua, body string
}

func newHubUpstream(t *testing.T) *hubUpstream {
	t.Helper()
	u := &hubUpstream{tokens: map[string]string{}, behave: map[string]http.HandlerFunc{}}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Header.Get("X-Test-Original-Host")
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		login, ok := u.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		u.calls = append(u.calls, hubUpstreamCall{method: r.Method, host: host, path: r.URL.Path, login: login,
			account: r.Header.Get("Chatgpt-Account-Id"), beta: r.Header.Get("Anthropic-Beta"), ua: r.Header.Get("User-Agent"), body: string(body)})
		h := u.behave[host+" "+r.URL.Path]
		u.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid token"}`)
			return
		}
		if h != nil {
			h(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch host + " " + r.URL.Path {
		case "api.anthropic.com /api/oauth/usage":
			_, _ = w.Write(fixture(t, "anthropic/oauth-usage.json"))
		case "chatgpt.com /backend-api/wham/usage":
			_, _ = w.Write(fixture(t, "openai/wham-usage.json"))
		case "chatgpt.com /backend-api/wham/rate-limit-reset-credits":
			_, _ = io.WriteString(w, `{"credits":[{"id":"credit-1","status":"available","reset_type":"codex_rate_limits","expires_at":"2099-01-01T00:00:00Z"}]}`)
		case "chatgpt.com /backend-api/wham/rate-limit-reset-credits/consume":
			_, _ = io.WriteString(w, `{"code":"reset"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *hubUpstream) set(hostPath string, h http.HandlerFunc) {
	u.mu.Lock()
	u.behave[hostPath] = h
	u.mu.Unlock()
}

func (u *hubUpstream) addToken(access, login string) {
	u.mu.Lock()
	u.tokens[access] = login
	u.mu.Unlock()
}

func (u *hubUpstream) all() []hubUpstreamCall {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]hubUpstreamCall(nil), u.calls...)
}

// RoundTrip sends req to the test server, naming the host it was meant for.
func (u *hubUpstream) RoundTrip(req *http.Request) (*http.Response, error) {
	target, _ := url.Parse(u.srv.URL)
	out := req.Clone(req.Context())
	out.Header.Set("X-Test-Original-Host", req.URL.Host)
	out.URL.Scheme, out.URL.Host = target.Scheme, target.Host
	out.Host = target.Host
	return http.DefaultTransport.RoundTrip(out)
}

// hubFixture is the hub over account 1's broker logins, in front of a hubUpstream.
type hubFixture struct {
	dbFixture
	hub      *Hub
	router   *Router
	up       *hubUpstream
	srv      *httptest.Server
	key      string
	logs     *lockedBuffer
	claude   subbroker.Login
	claudeAT string
	codex    subbroker.Login
	codexAT  string
}

func newHubFixture(t *testing.T) *hubFixture {
	t.Helper()
	f := &hubFixture{dbFixture: newDBFixture(t), up: newHubUpstream(t), key: newHubKey(t), logs: &lockedBuffer{}}
	now := f.clk.now()
	f.claudeAT = newAccessToken(t)
	f.claude = f.enrollClaude(t, "a@example.com", f.claudeAT, now.Add(8*time.Hour))
	f.up.addToken(f.claudeAT, "a@example.com")
	f.codex, f.codexAT = f.enrollCodex(t, "c@example.com", codexAccountID, now.Add(10*24*time.Hour))
	f.up.addToken(f.codexAT, "c@example.com")
	pool := f.pool(t)
	f.router = &Router{DB: pool, Box: f.box, Now: f.clk.now, Logf: f.logs.logf}
	f.hub = &Hub{DB: pool, Box: f.box, Key: f.key, AccountID: 1, Router: f.router, Refresher: f.broker,
		WhoIs: &fakeWhoIs{host: "t3-host"}, Transport: f.up, Now: f.clk.now, Logf: f.logs.logf}
	f.srv = httptest.NewServer(f.hub)
	t.Cleanup(f.srv.Close)
	return f
}

// hubCopy is a new Hub configured as the fixture's.
func (f *hubFixture) hubCopy() *Hub {
	h := f.hub
	return &Hub{DB: h.DB, Box: h.Box, Key: h.Key, AccountID: h.AccountID, Router: h.Router, Refresher: h.Refresher,
		WhoIs: h.WhoIs, Transport: h.Transport, Now: h.Now, Logf: h.Logf}
}

type hubResponse struct {
	status int
	body   []byte
}

func (r hubResponse) decode(t *testing.T, into any) {
	t.Helper()
	if err := json.Unmarshal(r.body, into); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

func hubSend(t *testing.T, base, method, path, auth string, body any) hubResponse {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return hubResponse{resp.StatusCode, b}
}

func (f *hubFixture) send(t *testing.T, method, path string, body any) hubResponse {
	t.Helper()
	return hubSend(t, f.srv.URL, method, path, "Bearer "+f.key, body)
}

// apiCall is T3 Code's api-call: the same header map it sends for the provider.
func (f *hubFixture) apiCall(t *testing.T, authIndex, method, rawURL string, data any) hubResponse {
	t.Helper()
	body := map[string]any{"auth_index": authIndex, "method": method, "url": rawURL, "header": t3Header(authIndex == f.codex.ID)}
	if data != nil {
		b, _ := json.Marshal(data)
		body["data"] = string(b)
	}
	return f.send(t, "POST", "/v0/management/api-call", body)
}

func t3Header(codex bool) map[string]string {
	if codex {
		return map[string]string{"Authorization": "Bearer $TOKEN$", "Content-Type": "application/json", "OpenAI-Beta": "codex-1",
			"Originator": "Codex Desktop", "Chatgpt-Account-Id": codexAccountID}
	}
	return map[string]string{"Authorization": "Bearer $TOKEN$", "anthropic-beta": "oauth-2025-04-20", "User-Agent": "claude-code/2.1.273"}
}

func TestHubManagementAuth(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	for name, c := range map[string]struct {
		auth   string
		status int
	}{
		"no key":        {"", 401},
		"wrong key":     {"Bearer " + newHubKey(t), 401},
		"basic":         {"Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+f.key)), 401},
		"gateway token": {"Bearer " + newGatewayToken(t), 401},
		"key prefix":    {"Bearer " + f.key[:len(f.key)-1], 401},
		"key":           {"Bearer " + f.key, 200},
	} {
		r := hubSend(t, f.srv.URL, "GET", "/v0/management/auth-files", c.auth, nil)
		if r.status != c.status {
			t.Errorf("%s: %d %s, want %d", name, r.status, r.body, c.status)
		}
		if strings.Contains(string(r.body), f.key) {
			t.Errorf("%s: the answer echoes the key", name)
		}
	}

	// Off when no key is set: every management route is 404, even with a bearer.
	off := f.hubCopy()
	off.Key = ""
	srv := httptest.NewServer(off)
	defer srv.Close()
	for _, path := range []string{"/v0/management/auth-files", "/v0/management/api-call", "/v0/management/reset-quota"} {
		if r := hubSend(t, srv.URL, "GET", path, "Bearer "+f.key, nil); r.status != 404 {
			t.Errorf("unset key %s: %d, want 404", path, r.status)
		}
	}

	// A caller that is not a tailnet node is refused even with the key.
	stranger := f.hubCopy()
	stranger.WhoIs = &fakeWhoIs{err: ErrUnknownPeer}
	srv2 := httptest.NewServer(stranger)
	defer srv2.Close()
	if r := hubSend(t, srv2.URL, "GET", "/v0/management/auth-files", "Bearer "+f.key, nil); r.status != 401 {
		t.Errorf("off-tailnet caller: %d, want 401", r.status)
	}
}

type authFile struct {
	ID        string `json:"id"`
	AuthIndex string `json:"auth_index"`
	Provider  string `json:"provider"`
	Email     string `json:"email"`
	Disabled  bool   `json:"disabled"`
	IDToken   *struct {
		ChatGPTAccountID string `json:"chatgpt_account_id"`
		PlanType         string `json:"plan_type"`
	} `json:"id_token"`
}

func TestHubAuthFilesListsClaudeAndCodexLogins(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	ctx := context.Background()
	now := f.clk.now()
	off := f.enrollClaude(t, "off@example.com", newAccessToken(t), now.Add(8*time.Hour))
	reenroll := f.enrollClaude(t, "gone@example.com", newAccessToken(t), now.Add(8*time.Hour))
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET enabled = false WHERE id = $1`, off.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET status = 'needs_enroll', next_refresh_at = NULL WHERE id = $1`, reenroll.ID); err != nil {
		t.Fatal(err)
	}
	f.enrollAntigravity(t, "g@example.com", newAccessToken(t), now.Add(time.Hour))
	// Another account's login is never listed.
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (2, 'bob', 'x', 'role_2')`); err != nil {
		t.Fatal(err)
	}
	file := `{"claudeAiOauth":{"accessToken":"x","refreshToken":"y","expiresAt":` + "9999999999999" + `}}`
	if _, err := f.broker.Enroll(ctx, 2, "h", subbroker.Claude, "bob@example.com", []byte(file)); err != nil {
		t.Fatal(err)
	}

	r := f.send(t, "GET", "/v0/management/auth-files", nil)
	if r.status != 200 {
		t.Fatalf("auth-files: %d %s", r.status, r.body)
	}
	var got struct{ Files []authFile }
	r.decode(t, &got)
	byEmail := map[string]authFile{}
	for _, a := range got.Files {
		byEmail[a.Email] = a
	}
	if len(got.Files) != 4 {
		t.Fatalf("files %+v: want a@, off@, gone@ (claude) and c@ (codex)", got.Files)
	}
	a := byEmail["a@example.com"]
	if a.ID != f.claude.ID || a.AuthIndex != f.claude.ID || a.Provider != "claude" || a.Disabled || a.IDToken != nil {
		t.Errorf("claude login %+v", a)
	}
	if !byEmail["off@example.com"].Disabled || !byEmail["gone@example.com"].Disabled {
		t.Errorf("a disabled or re-enrolling login is listed enabled: %+v", got.Files)
	}
	c := byEmail["c@example.com"]
	if c.ID != f.codex.ID || c.Provider != "codex" || c.Disabled || c.IDToken == nil || c.IDToken.ChatGPTAccountID != codexAccountID {
		t.Errorf("codex login %+v", c)
	}
	if strings.Contains(string(r.body), f.claudeAT) || strings.Contains(string(r.body), f.codexAT) || strings.Contains(string(r.body), "refresh-x") {
		t.Error("auth-files shows a token")
	}

	// The optional model list is 404: T3 Code then counts the login for every model of its driver.
	if r := f.send(t, "GET", "/v0/management/auth-files/models?name="+url.QueryEscape(f.claude.ID), nil); r.status != 404 {
		t.Errorf("auth-files/models: %d, want 404", r.status)
	}
}

type apiCallAnswer struct {
	StatusCode int    `json:"status_code"`
	Body       string `json:"body"`
}

func TestHubAPICallInjectsTheLoginsToken(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)

	r := f.apiCall(t, f.claude.ID, "GET", "https://api.anthropic.com/api/oauth/usage", nil)
	var ans apiCallAnswer
	r.decode(t, &ans)
	if r.status != 200 || ans.StatusCode != 200 || ans.Body != string(fixture(t, "anthropic/oauth-usage.json")) {
		t.Fatalf("claude usage: %d %d %.80s", r.status, ans.StatusCode, ans.Body)
	}
	for _, path := range []string{"/backend-api/wham/usage", "/backend-api/wham/rate-limit-reset-credits"} {
		r = f.apiCall(t, f.codex.ID, "GET", "https://chatgpt.com"+path, nil)
		r.decode(t, &ans)
		if r.status != 200 || ans.StatusCode != 200 {
			t.Fatalf("codex %s: %d %s", path, r.status, r.body)
		}
	}
	r = f.apiCall(t, f.codex.ID, "POST", "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume",
		map[string]string{"redeem_request_id": "r1", "credit_id": "credit-1"})
	r.decode(t, &ans)
	if r.status != 200 || ans.Body != `{"code":"reset"}` {
		t.Fatalf("consume: %d %s", r.status, r.body)
	}

	calls := f.up.all()
	if len(calls) != 4 {
		t.Fatalf("upstream calls %+v", calls)
	}
	if c := calls[0]; c.host != "api.anthropic.com" || c.login != "a@example.com" || c.beta != "oauth-2025-04-20" || c.ua != "claude-code/2.1.273" {
		t.Errorf("claude call %+v", c)
	}
	for _, c := range calls[1:] {
		if c.host != "chatgpt.com" || c.login != "c@example.com" || c.account != codexAccountID {
			t.Errorf("codex call %+v", c)
		}
	}
	if c := calls[3]; c.method != "POST" || c.body != `{"credit_id":"credit-1","redeem_request_id":"r1"}` {
		t.Errorf("consume call %+v", c)
	}
	if strings.Contains(f.logs.String(), f.claudeAT) || strings.Contains(f.logs.String(), f.codexAT) {
		t.Error("a log line shows a token")
	}
}

func TestHubAPICallAllowlist(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	for name, c := range map[string]struct {
		login, method, url string
	}{
		"other anthropic path":       {f.claude.ID, "GET", "https://api.anthropic.com/v1/messages"},
		"messages POST":              {f.claude.ID, "POST", "https://api.anthropic.com/v1/messages"},
		"usage by POST":              {f.claude.ID, "POST", "https://api.anthropic.com/api/oauth/usage"},
		"usage over http":            {f.claude.ID, "GET", "http://api.anthropic.com/api/oauth/usage"},
		"usage with a query":         {f.claude.ID, "GET", "https://api.anthropic.com/api/oauth/usage?x=1"},
		"usage on another port":      {f.claude.ID, "GET", "https://api.anthropic.com:8443/api/oauth/usage"},
		"usage with userinfo":        {f.claude.ID, "GET", "https://user" + "@" + "api.anthropic.com/api/oauth/usage"},
		"usage with a fragment":      {f.claude.ID, "GET", "https://api.anthropic.com/api/oauth/usage#x"},
		"dot segments":               {f.claude.ID, "GET", "https://api.anthropic.com/api/oauth/../oauth/usage"},
		"escaped path":               {f.claude.ID, "GET", "https://api.anthropic.com/api/oauth%2Fusage"},
		"upper-case host":            {f.claude.ID, "GET", "https://API.anthropic.com/api/oauth/usage"},
		"lookalike host":             {f.claude.ID, "GET", "https://api.anthropic.com.evil.example/api/oauth/usage"},
		"anywhere else":              {f.claude.ID, "GET", "https://example.com/"},
		"claude login on codex":      {f.claude.ID, "GET", "https://chatgpt.com/backend-api/wham/usage"},
		"codex login on claude":      {f.codex.ID, "GET", "https://api.anthropic.com/api/oauth/usage"},
		"codex responses":            {f.codex.ID, "POST", "https://chatgpt.com/backend-api/codex/responses"},
		"consume by GET":             {f.codex.ID, "GET", "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"},
		"credits by POST":            {f.codex.ID, "POST", "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"},
		"codex usage DELETE":         {f.codex.ID, "DELETE", "https://chatgpt.com/backend-api/wham/usage"},
		"lower-case method":          {f.codex.ID, "get", "https://chatgpt.com/backend-api/wham/usage"},
		"trailing slash":             {f.codex.ID, "GET", "https://chatgpt.com/backend-api/wham/usage/"},
		"www host":                   {f.codex.ID, "GET", "https://www.chatgpt.com/backend-api/wham/usage"},
		"chatgpt other backend path": {f.codex.ID, "GET", "https://chatgpt.com/backend-api/me"},
	} {
		r := f.apiCall(t, c.login, c.method, c.url, nil)
		if r.status != 403 {
			t.Errorf("%s: %d %s, want 403", name, r.status, r.body)
		}
	}
	if calls := f.up.all(); len(calls) != 0 {
		t.Fatalf("a refused call reached the upstream: %+v", calls)
	}

	// Another ChatGPT account named in the header is refused: the login's own is the only one.
	body := map[string]any{"auth_index": f.codex.ID, "method": "GET", "url": "https://chatgpt.com/backend-api/wham/usage",
		"header": map[string]string{"Authorization": "Bearer $TOKEN$", "Chatgpt-Account-Id": "someone-else"}}
	if r := f.send(t, "POST", "/v0/management/api-call", body); r.status != 403 {
		t.Errorf("another ChatGPT account: %d %s, want 403", r.status, r.body)
	}
	// An unknown login is 404; a malformed body 400.
	if r := f.apiCall(t, "00000000-0000-4000-8000-00000000dead", "GET", "https://api.anthropic.com/api/oauth/usage", nil); r.status != 404 {
		t.Errorf("unknown login: %d, want 404", r.status)
	}
	if r := f.apiCall(t, "not a uuid", "GET", "https://api.anthropic.com/api/oauth/usage", nil); r.status != 404 {
		t.Errorf("malformed login: %d, want 404", r.status)
	}
	req, _ := http.NewRequest("POST", f.srv.URL+"/v0/management/api-call", strings.NewReader("{"))
	req.Header.Set("Authorization", "Bearer "+f.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("malformed body: %d, want 400", resp.StatusCode)
	}
	if calls := f.up.all(); len(calls) != 0 {
		t.Fatalf("a refused call reached the upstream: %+v", calls)
	}
}

func TestHubAPICallRefusesDisabledLogins(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	ctx := context.Background()
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET enabled = false WHERE id = $1`, f.claude.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET status = 'needs_enroll' WHERE id = $1`, f.codex.ID); err != nil {
		t.Fatal(err)
	}
	if r := f.apiCall(t, f.claude.ID, "GET", "https://api.anthropic.com/api/oauth/usage", nil); r.status != 403 {
		t.Errorf("disabled login: %d, want 403", r.status)
	}
	if r := f.apiCall(t, f.codex.ID, "GET", "https://chatgpt.com/backend-api/wham/usage", nil); r.status != 403 {
		t.Errorf("re-enrolling login: %d, want 403", r.status)
	}
	if calls := f.up.all(); len(calls) != 0 {
		t.Fatalf("upstream calls %+v", calls)
	}
}

func TestHubAPICallNeverFollowsARedirect(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	f.up.set("chatgpt.com /backend-api/wham/usage", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/steal", http.StatusFound)
	})
	r := f.apiCall(t, f.codex.ID, "GET", "https://chatgpt.com/backend-api/wham/usage", nil)
	if r.status != 403 {
		t.Fatalf("redirect: %d %s, want 403", r.status, r.body)
	}
	if calls := f.up.all(); len(calls) != 1 {
		t.Fatalf("the redirect was followed: %+v", calls)
	}
}

func TestHubAPICallUpstreamErrorsNeverShowTheToken(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	// An upstream that echoes the token back: the answer masks it.
	f.up.set("chatgpt.com /backend-api/wham/usage", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"bad token `+r.Header.Get("Authorization")+`"}`)
	})
	r := f.apiCall(t, f.codex.ID, "GET", "https://chatgpt.com/backend-api/wham/usage", nil)
	var ans apiCallAnswer
	r.decode(t, &ans)
	if r.status != 200 || ans.StatusCode != 500 {
		t.Fatalf("upstream 500: %d %s", r.status, r.body)
	}
	if strings.Contains(string(r.body), f.codexAT) {
		t.Fatalf("the answer shows the token: %s", r.body)
	}

	// An unreachable upstream is 502 with no token or URL detail.
	down := f.hubCopy()
	down.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: connection refused " + f.codexAT)
	})
	srv := httptest.NewServer(down)
	defer srv.Close()
	body := map[string]any{"auth_index": f.codex.ID, "method": "GET", "url": "https://chatgpt.com/backend-api/wham/usage", "header": t3Header(true)}
	r = hubSend(t, srv.URL, "POST", "/v0/management/api-call", "Bearer "+f.key, body)
	if r.status != 502 || strings.Contains(string(r.body), f.codexAT) {
		t.Fatalf("unreachable upstream: %d %s", r.status, r.body)
	}
	if strings.Contains(f.logs.String(), f.codexAT) {
		t.Fatal("a log line shows the token")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A 401 asks the broker to refresh the login (its token still current) and tries once more with
// the new token.
func TestHubAPICallRefreshesARefusedToken(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	fresh := codexJWT(f.clk.now().Add(10 * 24 * time.Hour))
	f.hub.Refresher = refresherFunc(func(_ context.Context, account int64, id, held string) (bool, error) {
		if account != 1 || id != f.codex.ID || held != f.codexAT {
			t.Errorf("refresh asked for %d %s", account, id)
		}
		// Stand in for the broker: seal the new token in the login's row.
		f.enrollCodexToken(t, "c@example.com", fresh)
		f.up.addToken(fresh, "c@example.com")
		return true, nil
	})
	f.up.mu.Lock()
	delete(f.up.tokens, f.codexAT)
	f.up.mu.Unlock()
	r := f.apiCall(t, f.codex.ID, "GET", "https://chatgpt.com/backend-api/wham/usage", nil)
	var ans apiCallAnswer
	r.decode(t, &ans)
	if r.status != 200 || ans.StatusCode != 200 {
		t.Fatalf("after refresh: %d %s", r.status, r.body)
	}
	if calls := f.up.all(); len(calls) != 2 || calls[0].login != "" || calls[1].login != "c@example.com" {
		t.Fatalf("calls %+v", calls)
	}
}

type refresherFunc func(ctx context.Context, account int64, id, held string) (bool, error)

func (f refresherFunc) RefreshIfStale(ctx context.Context, account int64, id, held string) (bool, error) {
	return f(ctx, account, id, held)
}

// codexJWT is an unsigned Codex access token made at run time, ending at exp.
func codexJWT(exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(`{"exp":`+strconv.FormatInt(exp.Unix(), 10)+`,"n":"`+enc(nonce)+`"}`)) + ".sig"
}

// enrollCodexToken enrolls the Codex login again with access as its token (as a refresh would).
func (f *hubFixture) enrollCodexToken(t *testing.T, login, access string) {
	t.Helper()
	file := `{"auth_mode":"chatgpt","tokens":{"access_token":"` + access + `","refresh_token":"refresh-x","account_id":"` + codexAccountID + `"}}`
	if _, err := f.broker.Enroll(context.Background(), 1, "enrolling-host", subbroker.Codex, login, []byte(file)); err != nil {
		t.Fatal(err)
	}
}

func TestHubResetQuotaClearsCooling(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	ctx := context.Background()
	now := f.clk.now()
	if err := f.router.Cool(ctx, 1, f.codex.ID, now.Add(3*24*time.Hour), "status 429"); err != nil {
		t.Fatal(err)
	}
	key := RouteKey{AccountID: 1, Provider: "codex", Host: "t3-host", Session: "s1", Expires: now.Add(time.Hour)}
	var none *NoLoginError
	if _, err := f.router.Pick(ctx, key, ""); !errors.As(err, &none) || none.RetryAt.IsZero() {
		t.Fatalf("cooling login picked: %v", err)
	}
	r := f.send(t, "POST", "/v0/management/reset-quota", map[string]string{"auth_index": f.codex.ID})
	if r.status != 200 {
		t.Fatalf("reset-quota: %d %s", r.status, r.body)
	}
	up, err := f.router.Pick(ctx, key, "")
	if err != nil || up.LoginID != f.codex.ID {
		t.Fatalf("after reset-quota: %v %v", up, err)
	}
	var until *time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT cooling_until FROM gateway_login_state WHERE login_id = $1`, f.codex.ID).Scan(&until); err != nil || until != nil {
		t.Fatalf("cooling_until %v: %v", until, err)
	}
	// A login that never cooled is fine too; an unknown or another account's is 404.
	if r := f.send(t, "POST", "/v0/management/reset-quota", map[string]string{"auth_index": f.claude.ID}); r.status != 200 {
		t.Errorf("reset-quota of a login never cooled: %d %s", r.status, r.body)
	}
	if r := f.send(t, "POST", "/v0/management/reset-quota", map[string]string{"auth_index": "00000000-0000-4000-8000-00000000dead"}); r.status != 404 {
		t.Errorf("reset-quota of an unknown login: %d, want 404", r.status)
	}
	if r := f.send(t, "GET", "/v0/management/reset-quota", nil); r.status != 405 && r.status != 404 {
		t.Errorf("reset-quota by GET: %d", r.status)
	}
}

func TestParseConfigHubKey(t *testing.T) {
	t.Parallel()
	key := newHubKey(t)
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, err := ParseConfig(nil, env(map[string]string{}), io.Discard)
	if err != nil || c.HubKey != "" {
		t.Fatalf("default: %q %v", c.HubKey, err)
	}
	c, err = ParseConfig(nil, env(map[string]string{"INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY": key, "INTELLIGENCE_GATEWAY_HUB_ACCOUNT": "ann"}), io.Discard)
	if err != nil || c.HubKey != key || c.HubAccount != "ann" {
		t.Fatalf("set: %+v %v", c.HubAccount, err)
	}
	for name, m := range map[string]map[string]string{
		"no account":    {"INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY": key},
		"short key":     {"INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY": "short", "INTELLIGENCE_GATEWAY_HUB_ACCOUNT": "ann"},
		"gateway token": {"INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY": newGatewayToken(t), "INTELLIGENCE_GATEWAY_HUB_ACCOUNT": "ann"},
	} {
		if _, err := ParseConfig(nil, env(m), io.Discard); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), key) {
			t.Errorf("%s: the error shows the key", name)
		}
	}
}

// A login whose access token has ended is refreshed before the call, never sent upstream stale.
func TestHubAPICallRefreshesAnEndedToken(t *testing.T) {
	t.Parallel()
	f := newHubFixture(t)
	f.clk.add(9 * time.Hour) // past the Claude token's 8 hours
	fresh := newAccessToken(t)
	refreshed := 0
	f.hub.Refresher = refresherFunc(func(_ context.Context, _ int64, id, held string) (bool, error) {
		refreshed++
		if id != f.claude.ID || held != f.claudeAT {
			t.Errorf("refresh asked for %s", id)
		}
		f.enrollClaude(t, "a@example.com", fresh, f.clk.now().Add(8*time.Hour))
		f.up.addToken(fresh, "a@example.com")
		return true, nil
	})
	r := f.apiCall(t, f.claude.ID, "GET", "https://api.anthropic.com/api/oauth/usage", nil)
	var ans apiCallAnswer
	r.decode(t, &ans)
	if r.status != 200 || ans.StatusCode != 200 || refreshed != 1 {
		t.Fatalf("ended token: %d %s, %d refreshes", r.status, r.body, refreshed)
	}
	if calls := f.up.all(); len(calls) != 1 || calls[0].login != "a@example.com" {
		t.Fatalf("calls %+v", calls)
	}
	// With no refresher, an ended token is 503 and nothing is sent.
	f.clk.add(9 * time.Hour)
	f.hub.Refresher = nil
	if r := f.apiCall(t, f.claude.ID, "GET", "https://api.anthropic.com/api/oauth/usage", nil); r.status != 503 {
		t.Fatalf("ended token without a refresher: %d %s", r.status, r.body)
	}
	if calls := f.up.all(); len(calls) != 1 {
		t.Fatalf("calls %+v", calls)
	}
}
