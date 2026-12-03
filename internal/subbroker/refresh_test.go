package subbroker

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeOAuth is one provider's token endpoint. Like Claude's and OpenAI's, it rotates refresh tokens
// and refuses a refresh token it has already rotated (refresh_token_reused); like Google's, it can
// keep the refresh token instead (rotate = false).
type fakeOAuth struct {
	t      *testing.T
	mu     sync.Mutex
	rotate bool
	form   bool // the request is form-encoded (Google), not JSON
	ttl    time.Duration
	live   string          // the refresh token it accepts
	used   map[string]bool // refresh tokens it rotated away
	calls  int
	reqs   []map[string]string
	hdrs   []http.Header
	fail   int // answer 503 this many times first
	extra  map[string]any
	srv    *httptest.Server
}

func newFakeOAuth(t *testing.T, live string, rotate, form bool, ttl time.Duration) *fakeOAuth {
	f := &fakeOAuth{t: t, live: live, rotate: rotate, form: form, ttl: ttl, used: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOAuth) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	req := map[string]string{}
	body, _ := io.ReadAll(r.Body)
	if f.form {
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
			f.t.Errorf("content type %q", ct)
		}
		v, _ := url.ParseQuery(string(body))
		for k := range v {
			req[k] = v.Get(k)
		}
	} else if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("body %q: %v", body, err)
	}
	f.reqs = append(f.reqs, req)
	f.hdrs = append(f.hdrs, r.Header.Clone())
	if f.fail > 0 {
		f.fail--
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	rt := req["refresh_token"]
	if req["grant_type"] != "refresh_token" || rt != f.live {
		w.WriteHeader(http.StatusBadRequest)
		code := "invalid_grant"
		if f.used[rt] {
			code = "refresh_token_reused"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
		return
	}
	out := map[string]any{"access_token": "access-" + itoa(f.calls), "token_type": "Bearer", "expires_in": int(f.ttl.Seconds())}
	if f.rotate {
		f.used[f.live] = true
		f.live = "refresh-" + itoa(f.calls)
		out["refresh_token"] = f.live
	}
	for k, v := range f.extra {
		out[k] = v
	}
	_ = json.NewEncoder(w).Encode(out)
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestRefreshClaudeRotates(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	f := newFakeOAuth(t, "claude-refresh-0", true, false, 8*time.Hour)
	e := Endpoints{ClaudeTokenURL: f.srv.URL, ClaudeClientID: "claude-client"}
	c := Credential{AccessToken: "a0", RefreshToken: "claude-refresh-0", ExpiresAt: now.Add(time.Hour), Scopes: []string{"user:inference", "user:profile"}}
	got, err := e.Refresh(t.Context(), f.srv.Client(), Claude, c, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "access-1" || got.RefreshToken != "refresh-1" || !got.ExpiresAt.Equal(now.Add(8*time.Hour)) || !got.LastRefresh.Equal(now) {
		t.Fatalf("refreshed %+v", got)
	}
	// as the CLI does: its client and the login's own scopes, space-separated
	if f.reqs[0]["client_id"] != "claude-client" || f.reqs[0]["scope"] != "user:inference user:profile" {
		t.Fatalf("request %v", f.reqs[0])
	}
	// the rotated-away token is refused: a second refresher with the old token would kill the login
	if _, err := e.Refresh(t.Context(), f.srv.Client(), Claude, c, now); !errors.Is(err, ErrReenroll) {
		t.Fatalf("reused refresh token: %v", err)
	}
}

func TestRefreshCodexReadsExpiryFromToken(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	f := newFakeOAuth(t, "codex-refresh-0", true, false, 0)
	exp := now.Add(10 * 24 * time.Hour)
	f.extra = map[string]any{"access_token": fakeJWT(t, map[string]any{"exp": exp.Unix()}), "id_token": "id-new"}
	e := Endpoints{CodexTokenURL: f.srv.URL, CodexClientID: "codex-client"}
	got, err := e.Refresh(t.Context(), f.srv.Client(), Codex, Credential{RefreshToken: "codex-refresh-0", AccountID: "acct-1"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ExpiresAt.Equal(exp) || got.IDToken != "id-new" || got.RefreshToken != "refresh-1" || got.AccountID != "acct-1" {
		t.Fatalf("refreshed %+v", got)
	}
	if f.reqs[0]["client_id"] != "codex-client" || f.reqs[0]["scope"] == "" {
		t.Fatalf("request %v", f.reqs[0])
	}
}

func TestRefreshGoogleKeepsRefreshToken(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	f := newFakeOAuth(t, "agy-refresh-0", false, true, time.Hour)
	e := Endpoints{GoogleTokenURL: f.srv.URL, GoogleClientID: "gid", GoogleClientSecret: "gsecret"}
	got, err := e.Refresh(t.Context(), f.srv.Client(), Antigravity, Credential{RefreshToken: "agy-refresh-0"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.RefreshToken != "agy-refresh-0" || got.AccessToken != "access-1" || !got.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("refreshed %+v", got)
	}
	if f.reqs[0]["client_id"] != "gid" || f.reqs[0]["client_secret"] != "gsecret" {
		t.Fatalf("request %v", f.reqs[0])
	}
	if _, err := (Endpoints{GoogleTokenURL: f.srv.URL}).Refresh(t.Context(), f.srv.Client(), Antigravity, Credential{RefreshToken: "agy-refresh-0"}, now); err == nil ||
		!strings.Contains(err.Error(), "BROKER_ANTIGRAVITY_CLIENT_ID") {
		t.Fatalf("no client: %v", err)
	}
}

// A login enrolled with no scopes in its file still asks for the CLI's.
func TestRefreshClaudeDefaultScopes(t *testing.T) {
	t.Parallel()
	f := newFakeOAuth(t, "r0", true, false, 8*time.Hour)
	if _, err := (Endpoints{ClaudeTokenURL: f.srv.URL}).Refresh(t.Context(), f.srv.Client(), Claude, Credential{RefreshToken: "r0"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if f.reqs[0]["scope"] != strings.Join(claudeDefaultScopes, " ") {
		t.Fatalf("scope %q", f.reqs[0]["scope"])
	}
}

func TestRefreshTransientErrorIsNotReenroll(t *testing.T) {
	t.Parallel()
	now := time.Now()
	f := newFakeOAuth(t, "r0", true, false, time.Hour)
	f.fail = 1
	e := Endpoints{ClaudeTokenURL: f.srv.URL}
	_, err := e.Refresh(t.Context(), f.srv.Client(), Claude, Credential{RefreshToken: "r0"}, now)
	if err == nil || errors.Is(err, ErrReenroll) {
		t.Fatalf("503: %v", err)
	}
	if strings.Contains(err.Error(), "r0") {
		t.Fatalf("error names the refresh token: %v", err)
	}
}

// The default endpoints are the providers' own; the clients refreshing them never follow a
// redirect, so a token is sent nowhere else.
func TestDefaultEndpoints(t *testing.T) {
	t.Parallel()
	e := DefaultEndpoints(func(string) string { return "" })
	// Claude Code 2.1.332 refreshes at platform.claude.com
	if e.ClaudeTokenURL != "https://platform.claude.com/v1/oauth/token" {
		t.Errorf("claude endpoint %q", e.ClaudeTokenURL)
	}
	for _, u := range []string{e.ClaudeTokenURL, e.CodexTokenURL, e.GoogleTokenURL} {
		if !strings.HasPrefix(u, "https://") {
			t.Errorf("endpoint %q", u)
		}
	}
	if e.ClaudeClientID == "" || e.CodexClientID == "" {
		t.Fatalf("client ids %+v", e)
	}
	e = DefaultEndpoints(func(k string) string {
		return map[string]string{"BROKER_ANTIGRAVITY_CLIENT_ID": "id", "BROKER_ANTIGRAVITY_CLIENT_SECRET": "s"}[k]
	})
	if e.GoogleClientID != "id" || e.GoogleClientSecret != "s" {
		t.Fatalf("google client %+v", e)
	}
}

// Each refresh says it is the provider's own CLI, never Go's default client: a token endpoint that
// sees "Go-http-client" refresh a CLI's grant is a fingerprint mismatch.
func TestRefreshSendsCLIUserAgent(t *testing.T) {
	t.Parallel()
	now := time.Now()
	cases := []struct {
		provider, rt string
		form, rotate bool
		wantUA       string
		wantHeader   map[string]string
	}{
		{Claude, "c0", false, true, "claude-cli/", nil},
		{Codex, "x0", false, true, "codex_cli_rs/", map[string]string{"Originator": "codex_cli_rs"}},
		{Antigravity, "g0", true, false, "antigravity-cli/", nil},
	}
	for _, c := range cases {
		f := newFakeOAuth(t, c.rt, c.rotate, c.form, time.Hour)
		e := Endpoints{ClaudeTokenURL: f.srv.URL, CodexTokenURL: f.srv.URL, GoogleTokenURL: f.srv.URL, GoogleClientID: "id", GoogleClientSecret: "s"}
		if _, err := e.Refresh(t.Context(), f.srv.Client(), c.provider, Credential{RefreshToken: c.rt}, now); err != nil {
			t.Fatalf("%s: %v", c.provider, err)
		}
		ua := f.hdrs[0].Get("User-Agent")
		if !strings.HasPrefix(ua, c.wantUA) || strings.Contains(ua, "Go-http-client") {
			t.Errorf("%s user agent %q, want %s...", c.provider, ua, c.wantUA)
		}
		for k, v := range c.wantHeader {
			if got := f.hdrs[0].Get(k); got != v {
				t.Errorf("%s header %s = %q, want %q", c.provider, k, got, v)
			}
		}
	}
	// the versions follow the installed CLIs: overridable without a release
	e := DefaultEndpoints(func(k string) string {
		return map[string]string{"BROKER_CLAUDE_USER_AGENT": "claude-cli/9.9.9 (external, cli)"}[k]
	})
	if e.ClaudeUserAgent != "claude-cli/9.9.9 (external, cli)" || !strings.HasPrefix(e.CodexUserAgent, "codex_cli_rs/") {
		t.Fatalf("user agents %q %q", e.ClaudeUserAgent, e.CodexUserAgent)
	}
}
