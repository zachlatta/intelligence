package subbroker

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// fakeAuthServer is a provider's token endpoint for the authorization-code grant: it checks the
// PKCE verifier against the challenge the authorize URL carried.
type fakeAuthServer struct {
	t         *testing.T
	challenge string
	answer    map[string]any
	got       map[string]string
	srv       *httptest.Server
}

func newFakeAuthServer(t *testing.T, answer map[string]any) *fakeAuthServer {
	f := &fakeAuthServer{t: t, answer: answer}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.got = map[string]string{}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			_ = json.Unmarshal(body, &f.got)
		} else {
			v, _ := url.ParseQuery(string(body))
			for k := range v {
				f.got[k] = v.Get(k)
			}
		}
		sum := sha256.Sum256([]byte(f.got["code_verifier"]))
		if f.got["grant_type"] != "authorization_code" || f.got["code"] != "the-code" ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(f.answer)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAuthServer) read(t *testing.T, authorize string) (state string) {
	t.Helper()
	u, err := url.Parse(authorize)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("state") == "" || q.Get("client_id") == "" {
		t.Fatalf("authorize url %s", authorize)
	}
	f.challenge = q.Get("code_challenge")
	return q.Get("state")
}

// A Claude login enrolls from the browser: the authorize URL opens Claude's own sign-in, which
// ends on a page showing "code#state"; pasted back, the server exchanges it with the PKCE
// verifier it sealed into the opaque ticket and keeps the grant. The ticket opens only for the
// account that started it, and never holds a token.
func TestBrowserEnrollClaude(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
	fake := newFakeAuthServer(t, map[string]any{"access_token": "sk-ant-oat01-new", "refresh_token": "sk-ant-ort01-new", "expires_in": 28800,
		"scope": "user:inference user:profile", "account": map[string]any{"email_address": "Someone@Example.com"}})
	e := Endpoints{ClaudeTokenURL: fake.srv.URL, ClaudeClientID: "claude-client"}
	box := newBox(t)
	start, err := StartEnroll(box, e, 7, Claude, "someone@example.com", now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(start.AuthorizeURL, "https://claude.ai/oauth/authorize?") || start.Paste == "" {
		t.Fatalf("start %+v", start)
	}
	state := fake.read(t, start.AuthorizeURL)
	if strings.Contains(start.Ticket, "verifier") {
		t.Fatal("ticket is readable")
	}
	if _, err := FinishEnroll(t.Context(), nil, box, e, 8, start.Ticket, "the-code#"+state, now); err == nil {
		t.Fatal("another account finished the sign-in")
	}
	if _, err := FinishEnroll(t.Context(), nil, box, e, 7, start.Ticket, "the-code#wrong-state", now); err == nil {
		t.Fatal("a code for another sign-in was taken")
	}
	if _, err := FinishEnroll(t.Context(), nil, box, e, 7, start.Ticket, "the-code#"+state, now.Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "15 minutes") {
		t.Fatal("a stale ticket was taken")
	}
	got, err := FinishEnroll(t.Context(), nil, box, e, 7, start.Ticket, " the-code#"+state+"\n", now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Provider != Claude || got.Login != "someone@example.com" {
		t.Fatalf("finished %+v", got)
	}
	c, err := ParseFile(Claude, got.File)
	if err != nil || c.RefreshToken != "sk-ant-ort01-new" || !c.ExpiresAt.Equal(now.Add(8*time.Hour)) {
		t.Fatalf("file %+v %v", c, err)
	}
	if fake.got["redirect_uri"] == "" || fake.got["client_id"] != "claude-client" || fake.got["state"] != state {
		t.Fatalf("exchange %v", fake.got)
	}
}

// A sign-in as another account than the one named is refused: the broker would lease the wrong
// plan under the right name.
func TestBrowserEnrollRefusesAnotherAccount(t *testing.T) {
	t.Parallel()
	now := time.Now()
	fake := newFakeAuthServer(t, map[string]any{"access_token": "dummy-access", "refresh_token": "dummy-refresh", "expires_in": 60,
		"account": map[string]any{"email_address": "other@example.com"}})
	e := Endpoints{ClaudeTokenURL: fake.srv.URL, ClaudeClientID: "c"}
	box := newBox(t)
	start, _ := StartEnroll(box, e, 1, Claude, "someone@example.com", now)
	state := fake.read(t, start.AuthorizeURL)
	if _, err := FinishEnroll(t.Context(), nil, box, e, 1, start.Ticket, "the-code#"+state, now); err == nil ||
		!strings.Contains(err.Error(), "other@example.com") {
		t.Fatalf("wrong account: %v", err)
	}
}

// Codex signs in with its own client and a localhost redirect the browser cannot load: the whole
// address it shows is pasted back.
func TestBrowserEnrollCodex(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	id := fakeJWT(t, map[string]any{"email": "someone@example.com",
		"https://api.openai.com/auth": map[string]any{"chatgpt_plan_type": "pro", "chatgpt_account_id": "acct-9"}})
	access := fakeJWT(t, map[string]any{"exp": now.Add(10 * 24 * time.Hour).Unix()})
	fake := newFakeAuthServer(t, map[string]any{"access_token": access, "refresh_token": "codex-r", "id_token": id})
	e := Endpoints{CodexTokenURL: fake.srv.URL, CodexClientID: "codex-client"}
	box := newBox(t)
	start, err := StartEnroll(box, e, 3, Codex, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(start.AuthorizeURL, "https://auth.openai.com/oauth/authorize?") {
		t.Fatalf("authorize %s", start.AuthorizeURL)
	}
	state := fake.read(t, start.AuthorizeURL)
	got, err := FinishEnroll(t.Context(), nil, box, e, 3, start.Ticket, "http://localhost:1455/auth/callback?code=the-code&scope=x&state="+state, now)
	if err != nil {
		t.Fatal(err)
	}
	// no login named: the sign-in's own email
	if got.Login != "someone@example.com" {
		t.Fatalf("login %q", got.Login)
	}
	c, err := ParseFile(Codex, got.File)
	if err != nil || c.AccountID != "acct-9" || c.RefreshToken != "codex-r" || c.SubscriptionType != "pro" {
		t.Fatalf("file %+v %v", c, err)
	}
}

// Antigravity signs in only with agy itself (its Google client is not public): the browser flow
// says so.
func TestBrowserEnrollAntigravityIsCLIOnly(t *testing.T) {
	t.Parallel()
	if _, err := StartEnroll(newBox(t), Endpoints{}, 1, Antigravity, "a@example.com", time.Now()); !errors.As(err, new(*InvalidError)) {
		t.Fatalf("antigravity: %v", err)
	}
	if _, err := StartEnroll(nil, Endpoints{}, 1, Claude, "a@example.com", time.Now()); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("no key: %v", err)
	}
}

// A browser-enrolled Claude login's file is what Claude Code itself writes after sign-in: the
// CLI's scopes, the plan and rate-limit tier from the profile (api/oauth/profile), and the sign-in's
// end from refresh_token_expires_in, so leases carry a plan and the Plans page shows one.
func TestBrowserEnrollClaudeReadsTheProfile(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
	fake := newFakeAuthServer(t, map[string]any{"access_token": "sk-ant-oat01-p", "refresh_token": "sk-ant-ort01-p", "expires_in": 28800,
		"refresh_token_expires_in": 29 * 24 * 3600, "scope": strings.Join(claudeEnrollScopes, " "),
		"account": map[string]any{"email_address": "someone@example.com"}})
	var gotAuth, gotBeta string
	profile := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotBeta = r.Header.Get("Authorization"), r.Header.Get("anthropic-beta")
		_, _ = w.Write([]byte(`{"account":{"uuid":"u","email":"someone@example.com"},
			"organization":{"uuid":"o","organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x"}}`))
	}))
	t.Cleanup(profile.Close)
	e := Endpoints{ClaudeTokenURL: fake.srv.URL, ClaudeClientID: "c", ClaudeProfileURL: profile.URL}
	box := newBox(t)
	start, _ := StartEnroll(box, e, 1, Claude, "someone@example.com", now)
	u, _ := url.Parse(start.AuthorizeURL)
	if got := u.Query().Get("scope"); got != "user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload" {
		t.Fatalf("scopes %q", got)
	}
	state := fake.read(t, start.AuthorizeURL)
	res, err := FinishEnroll(t.Context(), nil, box, e, 1, start.Ticket, "the-code#"+state, now)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer sk-ant-oat01-p" || gotBeta != "oauth-2025-04-20" {
		t.Fatalf("profile request %q %q", gotAuth, gotBeta)
	}
	c, err := ParseFile(Claude, res.File)
	if err != nil {
		t.Fatal(err)
	}
	if c.SubscriptionType != "max" || c.RateLimitTier != "default_claude_max_20x" || !c.LoginExpiresAt.Equal(now.Add(29*24*time.Hour)) {
		t.Fatalf("file %+v", c)
	}
	// and its lease carries them
	lease, _ := LeaseFile(Claude, c)
	if !strings.Contains(string(lease), `"subscriptionType": "max"`) || !strings.Contains(string(lease), "default_claude_max_20x") {
		t.Fatalf("lease %s", lease)
	}
	if DefaultEndpoints(func(string) string { return "" }).ClaudeProfileURL != "https://api.anthropic.com/api/oauth/profile" {
		t.Fatal("default profile endpoint")
	}
}

func TestBrowserEnrollErrorsDoNotEchoInput(t *testing.T) {
	t.Parallel()
	box := newBox(t)
	now := time.Now()
	for _, tc := range []struct {
		response string
		status   int
		want     string
	}{
		{`{"error":"invalid_grant"}`, 400, "invalid_grant"},
		{`{"error":"privateinput"}`, 400, "refused the code"},
		{`{"error":"invalid_privateinput"}`, 400, "refused the code"},
		{`{"error":"privatedata","refresh_token":"privatedata"}`, 400, "refused the code"},
		{`{"account":{"email_address":"privateinput@example.com"},"access_token":"dummy","refresh_token":"dummy"}`, 200, "different account"},
		{`{"account":{"email_address":"privateinput"},"access_token":"dummy","refresh_token":"dummy"}`, 200, "different account"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.response)
		}))
		t.Cleanup(srv.Close)
		e := Endpoints{ClaudeTokenURL: srv.URL, ClaudeClientID: "test"}
		start, err := StartEnroll(box, e, 1, Claude, "user@example.com", now)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(start.AuthorizeURL)
		if err != nil {
			t.Fatal("bad authorization URL")
		}
		_, err = FinishEnroll(t.Context(), nil, box, e, 1, start.Ticket, "privateinput#"+u.Query().Get("state"), now)
		if err == nil || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want safe response with %q", tc.want)
		}
	}
}
