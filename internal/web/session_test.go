package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestSessionOnCrossSiteNavigation(t *testing.T) {
	t.Parallel()
	server, _ := cmdServer(t)
	h := anon(server)
	c := signInAs(t, h)
	if c.MaxAge < int((accounts.SessionLife-time.Minute).Seconds()) || c.Expires.Before(time.Now().Add(accounts.SessionLife-time.Minute)) {
		t.Fatal("session cookie should persist for 30 days")
	}
	if !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" {
		t.Fatal("session cookie should be HTTPS-only, HttpOnly and scoped to this host")
	}

	crossSite := map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Sec-Fetch-Mode": "navigate",
		"Sec-Fetch-Dest": "document",
	}
	for _, cookies := range [][]*http.Cookie{nil, {{Name: sessionCookie, Value: "unknown"}}} {
		res := call(t, h, http.MethodGet, "/account", "", crossSite, cookies...)
		if res.Code != http.StatusSeeOther || !strings.HasPrefix(res.Header().Get("Location"), "/login?next=") {
			t.Fatalf("without a valid session: %d %s", res.Code, res.Header().Get("Location"))
		}
		if res.Header().Get("Set-Cookie") != "" {
			t.Fatal("the sign-in redirect replaced or cleared the browser's cookie")
		}
	}
	// net/http doesn't apply SameSite rules. Model which of our cookie policies
	// Chrome sends for a cross-site top-level GET.
	var cookies []*http.Cookie
	if c.SameSite == http.SameSiteLaxMode {
		cookies = append(cookies, c)
	}
	res := call(t, h, http.MethodGet, "/account", "", crossSite, cookies...)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "someone") {
		t.Fatalf("opening an external link with an active session: %d %s", res.Code, res.Header().Get("Location"))
	}
}

func TestCrossOriginSessionWritesAreRefused(t *testing.T) {
	t.Parallel()
	server, _ := cmdServer(t)
	h := anon(server)
	c := signInAs(t, h)
	for _, headers := range []map[string]string{
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Site": "same-site"},
		{"Origin": "https://external.example"},
	} {
		// Attach the cookie explicitly, so the server check is exercised even
		// if the browser would withhold the cookie.
		for _, req := range []struct{ method, path, body string }{
			{http.MethodPost, "/api/session", `{"username":"someone","password":"` + testPassword + `"}`},
			{http.MethodPost, "/api/accounts", `{}`},
			{http.MethodPost, "/api/workflow-proposals/ignored/approve", `{}`},
			{http.MethodPut, "/api/account/password", `{}`},
			{http.MethodDelete, "/api/session", ""},
		} {
			res := call(t, h, req.method, req.path, req.body, headers, c)
			if res.Code != http.StatusForbidden || res.Header().Get("Set-Cookie") != "" {
				t.Errorf("%s %s with %v: %d, want 403 without Set-Cookie", req.method, req.path, headers, res.Code)
			}
		}
	}
	if res := call(t, h, http.MethodGet, "/account", "", nil, c); res.Code != http.StatusOK {
		t.Fatalf("session after refused requests: %d", res.Code)
	}
}

func TestSessionCreationRequiresJSON(t *testing.T) {
	t.Parallel()
	server, _ := cmdServer(t)
	h := anon(server)
	for _, req := range []struct{ path, body string }{
		{"/api/session", `{"username":"someone","password":"` + testPassword + `"}`},
		{"/api/accounts", `{"username":"ann","password":"` + testPassword + `"}`},
	} {
		res := call(t, h, http.MethodPost, req.path, req.body, map[string]string{"Content-Type": "text/plain"})
		if res.Code != http.StatusUnsupportedMediaType || res.Header().Get("Set-Cookie") != "" {
			t.Errorf("%s with a form-compatible content type: %d, want 415 without Set-Cookie", req.path, res.Code)
		}
	}
}

func TestExistingSessionCookieUpgradesWithoutExtendingSession(t *testing.T) {
	t.Parallel()
	h, d := cmdServer(t)
	c := h.(*testServer).cookie
	expires := time.Now().Truncate(time.Second).Add(48 * time.Hour)
	if _, err := d.Owner.Exec(t.Context(), "UPDATE credentials SET expires_at = $1, state = state || '{\"path\": \"\"}' WHERE kind = 'session'", expires); err != nil {
		t.Fatal(err)
	}
	res := call(t, anon(h), http.MethodGet, "/account", "", map[string]string{"Sec-Fetch-Site": "none"}, c)
	if res.Code != http.StatusOK {
		t.Fatalf("existing session: %d", res.Code)
	}
	if res.Header().Get("Set-Cookie") == "" {
		t.Fatal("existing cookie was not upgraded")
	}
	upgraded := cookieOf(t, res)
	if upgraded.SameSite != http.SameSiteLaxMode || !upgraded.Expires.Equal(expires) || upgraded.Value != c.Value {
		t.Fatal("upgrade should keep the original token and expiry")
	}
	var storedExpiry time.Time
	if err := d.Owner.QueryRow(t.Context(), "SELECT expires_at FROM credentials WHERE kind = 'session'").Scan(&storedExpiry); err != nil || !storedExpiry.Equal(expires) {
		t.Fatalf("stored expiry after upgrade: %v, %v", storedExpiry, err)
	}
}

func TestSessionCreationMetadataIsReadableViaSQL(t *testing.T) {
	t.Parallel()
	server, _ := cmdServer(t)
	h := anon(server)
	const ua = "Mozilla/5.0 (Linux; Android 16; Mobile) Chrome"
	headers := map[string]string{"User-Agent": ua, "Sec-Fetch-Site": "same-origin"}
	const password = "a new test password"
	const run = "/workflow-runs/00000000-0000-4000-8000-000000000001"
	const proposal = "/workflow-proposals/00000000-0000-4000-8000-000000000002"
	next := run + "?key=private#section"
	landing := call(t, h, http.MethodGet, run+"?key=private", "", nil)
	if got := landing.Header().Get("Location"); landing.Code != http.StatusSeeOther || got != "/login?next="+url.QueryEscape(run+"?key=private") {
		t.Fatalf("return-to redirect: %d %q", landing.Code, got)
	}
	login := call(t, h, http.MethodGet, landing.Header().Get("Location"), "", nil)
	if !strings.Contains(login.Body.String(), `data-next="`+run+`?key=private"`) ||
		!strings.Contains(login.Body.String(), `src="/account.js"`) ||
		!strings.Contains(string(accountJS), `next: next.split(/[?#]/, 1)[0]`) {
		t.Fatal("login form should send the path from the return-to redirect")
	}
	var cookies []*http.Cookie
	for _, req := range []struct {
		method, path, body, source string
		status                     int
	}{
		{http.MethodPost, "/api/accounts", `{"username":"ann","password":"` + testPassword + `","next":"` + proposal + `?view=diff#review"}`, proposal, http.StatusCreated},
		{http.MethodPost, "/api/session", `{"username":"ann","password":"` + testPassword + `","next":"` + next + `"}`, run, http.StatusNoContent},
		{http.MethodPost, "/api/session", `{"username":"ann","password":"` + testPassword + `","next":"/workflows?tab=runs"}`, "/workflows", http.StatusNoContent},
		{http.MethodPost, "/api/session", `{"username":"ann","password":"` + testPassword + `","next":"https://external.example/a?key=private"}`, "/login", http.StatusNoContent},
		{http.MethodPost, "/api/session", `{"username":"ann","password":"` + testPassword + `","next":"//external.example/a"}`, "/login", http.StatusNoContent},
		{http.MethodPost, "/api/session", `{"username":"ann","password":"` + testPassword + `","next":"/%2Fexternal.example/a"}`, "/login", http.StatusNoContent},
		{http.MethodPost, "/api/session", `{"username":"ann","password":"` + testPassword + `","next":"/%5Cexternal.example/a"}`, "/login", http.StatusNoContent},
		{http.MethodPost, "/api/session", `{"username":"ann","password":"` + testPassword + `","next":"/workflow-runs/made-up-secret"}`, "/workflow-runs/{id}", http.StatusNoContent},
		{http.MethodPost, "/api/session", `{"username":"ann","password":"` + testPassword + `","next":"/made-up-secret"}`, "/login", http.StatusNoContent},
		{http.MethodPost, "/api/session", `{"username":"ann","password":"` + testPassword + `"}`, "/login", http.StatusNoContent},
		{http.MethodPut, "/api/account/password", `{"current":"` + testPassword + `","password":"` + password + `"}`, "/account", http.StatusNoContent},
	} {
		res := call(t, h, req.method, req.path+"?ignored=private", req.body, headers, cookies...)
		if res.Code != req.status {
			t.Fatalf("%s %s: %d %s", req.method, req.path, res.Code, res.Body)
		}
		cookies = []*http.Cookie{cookieOf(t, res)}
		res = call(t, h, http.MethodPost, "/api/sql", q("SELECT state->>'user_agent', state->>'path', expires_at - created_at = interval '30 days' AS fixed_life FROM credentials WHERE kind = 'session' ORDER BY created_at DESC LIMIT 1"), sameOriginFetch, cookies...)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"rows":[["`+ua+`","`+req.source+`",true]]`) {
			t.Errorf("session metadata for %s: %d %s", req.path, res.Code, res.Body)
		}
	}
}

// After several failed sign-ins an address waits: even the right password is 429 with Retry-After,
// and recorded, until its time comes. Other addresses sign in as ever.
func TestFailedSignInsMakeTheirAddressWait(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Second)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = func() time.Time { return now } })
	signIn := func(addr, username, password string, want int) http.Header {
		t.Helper()
		// The caller sends an entry of its own, which the proxy's follows.
		rec := call(t, anon(h), http.MethodPost, "/api/session", fmt.Sprintf(`{"username":%q,"password":%q}`, username, password),
			map[string]string{"Sec-Fetch-Site": "same-origin", "X-Forwarded-For": "203.0.113.99, " + addr})
		if rec.Code != want {
			t.Fatalf("sign in as %s from %s: %d %s, want %d", username, addr, rec.Code, rec.Body, want)
		}
		return rec.Header()
	}
	const here, there = "192.0.2.10", "192.0.2.11"
	for _, username := range []string{"someone", "nobody-by-this-name"} {
		for range 5 {
			signIn(here, username, "not the password", http.StatusUnauthorized)
		}
		for _, name := range []string{"someone", "nobody-by-this-name"} {
			got := signIn(here, name, testPassword, http.StatusTooManyRequests)
			if got.Get("Retry-After") != "2" || got.Get("Set-Cookie") != "" {
				t.Errorf("%s: headers %v, want Retry-After 2 and no cookie", name, got)
			}
		}
		signIn(there, "someone", testPassword, http.StatusNoContent)
		now = now.Add(2 * time.Second)
		signIn(here, "someone", testPassword, http.StatusNoContent)
	}

	var known, unknown int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE account_id = $1), count(*) FILTER (WHERE account_id IS NULL) FROM audit
		WHERE action = 'session.sign_in' AND result = 'refused' AND client->>'client_addr' = $2 AND data->>'reason' = 'too_many_attempts'`, h.acct.ID, here).Scan(&known, &unknown); err != nil || known != 2 || unknown != 2 {
		t.Errorf("recorded %d refusals on the account and %d on none (%v), want 2 and 2", known, unknown, err)
	}
	if n := countRows(t, d, `SELECT count(*) FROM audit e WHERE to_jsonb(e)::text LIKE '%nobody-by%'`) +
		countRows(t, d, `SELECT count(*) FROM sign_in_backoffs b WHERE to_jsonb(b)::text LIKE '%nobody-by%'`); n != 0 {
		t.Errorf("a username nobody has is stored in %d rows", n)
	}
	if says := strings.Join(auditSays(t, h, "/audit"), "\n"); !strings.Contains(says, "Someone tried to sign in as someone") || !strings.Contains(says, "too many attempts") {
		t.Errorf("the audit log page does not say who tried to sign in and why it was refused:\n%s", says)
	}
}
