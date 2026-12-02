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
	if _, err := FinishEnroll(t.Context(), nil, box, e, 7, start.Ticket, "the-code#"+state, now.Add(time.Hour)); err == nil {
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
	fake := newFakeAuthServer(t, map[string]any{"access_token": "a", "refresh_token": "r", "expires_in": 60,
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
