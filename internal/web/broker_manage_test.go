package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// The Plans page's writes, signed in: enroll a login from a pasted credential file, refresh
// it now, turn it off and on, lease to a long-lived host on its own, end one lease, remove the
// login. No answer ever carries a token; a host's key can do none of it.
func TestBrokerManageRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	host := keyOf(t, h, "linux-1")
	reader := func(q string, args ...any) string {
		t.Helper()
		var s string
		if err := d.Owner.QueryRow(t.Context(), q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}

	body, _ := json.Marshal(map[string]string{"provider": "claude", "login": "Someone@Example.com", "file": claudeCredFile("pasted-refresh-0")})
	if rec := call(t, anon(h), http.MethodPost, "/api/broker/enroll/file", string(body), map[string]string{"Authorization": "Bearer " + host}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a host enrolled from the page route: %d", rec.Code)
	}
	rec := call(t, h, http.MethodPost, "/api/broker/enroll/file", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "pasted-refresh-0") || strings.Contains(rec.Body.String(), "web-access-0") {
		t.Fatalf("enroll from a file: %d %s", rec.Code, rec.Body)
	}
	var l struct{ ID, Login string }
	_ = json.Unmarshal(rec.Body.Bytes(), &l)
	if l.Login != "someone@example.com" || l.ID == "" {
		t.Fatalf("enrolled %+v", l)
	}
	if got := reader(`SELECT enrolled_from FROM broker_provider_logins WHERE id = $1`, l.ID); got != "web" {
		t.Fatalf("enrolled from %q", got)
	}

	// lease to a long-lived host on its own: Claude and Codex by default
	rec = call(t, h, http.MethodPost, "/api/broker/hosts", `{"host":"linux-1"}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"providers":["claude","codex"]`) {
		t.Fatalf("lease host: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/broker/hosts", `{"host":"not-mine"}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("someone else's host: %d", rec.Code)
	}
	lease := reader(`SELECT id::text FROM devbox_credential_leases WHERE host = 'linux-1' AND revoked_at IS NULL`)

	rec = call(t, h, http.MethodPost, "/api/broker/logins/"+l.ID+"/enabled", `{"enabled":false}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body)
	}
	if got := reader(`SELECT revoke_reason FROM devbox_credential_leases WHERE id = $1`, lease); got != "disabled" {
		t.Fatalf("lease after disable: %q", got)
	}
	if rec := call(t, h, http.MethodPost, "/api/broker/logins/"+l.ID+"/enabled", `{"enabled":true}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("enable: %d %s", rec.Code, rec.Body)
	}
	// the run loop (or the host's next sync) leases it again; end that lease by hand
	if rec := call(t, h, http.MethodPost, "/api/broker/hosts", `{"host":"linux-1","providers":["claude"],"leaseHours":12}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("lease host again: %d %s", rec.Code, rec.Body)
	}
	lease = reader(`SELECT id::text FROM devbox_credential_leases WHERE host = 'linux-1' AND revoked_at IS NULL`)
	if rec := call(t, h, http.MethodPost, "/api/broker/leases/"+lease+"/revoke", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("revoke one: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/broker/leases/"+lease+"/revoke", `{}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("revoke one twice: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodDelete, "/api/broker/hosts/linux-1", ``, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("stop leasing: %d %s", rec.Code, rec.Body)
	}

	// a forced refresh whose provider is unreachable fails, saying so, and records it
	rec = call(t, h, http.MethodPost, "/api/broker/logins/"+l.ID+"/refresh", `{}`, sameOriginFetch)
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "pasted-refresh-0") {
		t.Fatalf("refresh with no provider: %d %s", rec.Code, rec.Body)
	}

	// browser sign-in: the provider's page and an opaque ticket, no token
	rec = call(t, h, http.MethodPost, "/api/broker/enroll/start", `{"provider":"claude","login":"someone@example.com"}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "claude.ai/oauth/authorize") || !strings.Contains(rec.Body.String(), `"ticket"`) {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/broker/enroll/start", `{"provider":"antigravity"}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("antigravity in the browser: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/broker/enroll/finish", `{"ticket":"bogus","code":"x#y"}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("bogus ticket: %d", rec.Code)
	}

	if rec := call(t, h, http.MethodDelete, "/api/broker/logins/"+l.ID, ``, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, "/api/broker/logins/"+l.ID, ``, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("remove twice: %d", rec.Code)
	}
}

// The Plans page lists every broker login by provider with its health and leases, and each
// host with what it is leased; it shows no token.
func TestPlansCredentials(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	keyOf(t, h, "linux-1")
	for _, f := range []struct{ provider, login, file string }{
		{"claude", "first@example.com", claudeCredFile("page-refresh-a")},
		{"claude", "second@example.com", claudeCredFile("page-refresh-b")},
	} {
		body, _ := json.Marshal(map[string]string{"provider": f.provider, "login": f.login, "file": f.file})
		if rec := call(t, h, http.MethodPost, "/api/broker/enroll/file", string(body), sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("enroll: %d %s", rec.Code, rec.Body)
		}
	}
	if rec := call(t, h, http.MethodPost, "/api/broker/hosts", `{"host":"linux-1"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("lease host: %d %s", rec.Code, rec.Body)
	}
	_ = d
	rec := call(t, h, http.MethodGet, "/usage", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("page: %d %s", rec.Code, rec.Body)
	}
	page := rec.Body.String()
	for _, want := range []string{"Credentials", "first@example.com", "second@example.com", "linux-1", "Claude", "Codex", "Antigravity",
		"intelligence broker enroll", "/credentials.js"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, secret := range []string{"page-refresh-a", "page-refresh-b", "web-access-0"} {
		if strings.Contains(page, secret) {
			t.Fatalf("page shows a token")
		}
	}
	if rec := call(t, h, http.MethodGet, "/credentials.js", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("script: %d", rec.Code)
	}
}

// A server without agy's Google OAuth client refuses an Antigravity upload (it would fail at its
// first refresh) and its Plans page says what to set; with the client, it takes it.
func TestAntigravityUploadNeedsTheGoogleClient(t *testing.T) {
	t.Parallel()
	agy := `{"token":{"access_token":"up-agy","refresh_token":"up-agy-refresh","expiry":"` + time.Now().Add(50*time.Minute).Format(time.RFC3339) + `"}}`
	body, _ := json.Marshal(map[string]string{"provider": "antigravity", "login": "ada@example.com", "file": agy})

	h, _ := dbServerWithSecrets(t, testSecretBox(t))
	rec := call(t, h, http.MethodPost, "/api/broker/enroll/file", string(body), sameOriginFetch)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "BROKER_ANTIGRAVITY_CLIENT_ID") || strings.Contains(rec.Body.String(), "up-agy") {
		t.Fatalf("upload without the client: %d %s", rec.Code, rec.Body)
	}
	page := call(t, h, http.MethodGet, "/usage", "", nil).Body.String()
	if !strings.Contains(page, "cannot refresh Antigravity logins") {
		t.Errorf("page does not say the server cannot refresh Antigravity")
	}

	d := dbtest.New(t)
	h = newServer(t, d, d.Owner, "test", func(c *Config) {
		c.SecretBox = testSecretBox(t)
		c.BrokerEndpoints.GoogleClientID, c.BrokerEndpoints.GoogleClientSecret = "gid", "gsecret"
	})
	if rec := call(t, h, http.MethodPost, "/api/broker/enroll/file", string(body), sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("upload with the client: %d %s", rec.Code, rec.Body)
	}
	if page := call(t, h, http.MethodGet, "/usage", "", nil).Body.String(); strings.Contains(page, "cannot refresh Antigravity logins") {
		t.Errorf("page says the server cannot refresh Antigravity, with the client set")
	}
}

// TestCredentialsPageBrowser serves the Plans page with throwaway logins (two Claude, two
// Codex, one Antigravity, one of them failing to refresh), a long-lived host leased to on its own
// and a devbox, then runs CREDENTIALS_SCRIPT (a browser driver) against it, for the What's New
// demo: CREDENTIALS_SCRIPT=driver.py CREDENTIALS_OUT=dir go test -run TestCredentialsPageBrowser
// ./internal/web. The script gets the URL, the cookie's name and value, and the output directory.
func TestCredentialsPageBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("CREDENTIALS_SCRIPT")
	if script == "" {
		t.Skip("CREDENTIALS_SCRIPT not set")
	}
	d := dbtest.New(t)
	var h http.Handler = newServer(t, d, d.Owner, "test", func(c *Config) {
		c.SecretBox = testSecretBox(t)
		c.BrokerEndpoints.GoogleClientID, c.BrokerEndpoints.GoogleClientSecret = "demo-gid", "demo-gsecret"
	})
	keyOf(t, h, "workstation")
	keyOf(t, h, "devbox-20261202-a1b2c3")
	keyOf(t, h, "laptop")
	ctx := t.Context()
	jwt := func(claims map[string]any) string {
		b, _ := json.Marshal(claims)
		enc := base64.RawURLEncoding.EncodeToString
		return enc([]byte(`{"alg":"none"}`)) + "." + enc(b) + ".sig"
	}
	codex := func(email, account, refresh string) string {
		return `{"auth_mode":"chatgpt","tokens":{"id_token":"` + jwt(map[string]any{"email": email,
			"https://api.openai.com/auth": map[string]any{"chatgpt_plan_type": "pro"}}) + `","access_token":"` +
			jwt(map[string]any{"exp": time.Now().Add(9 * 24 * time.Hour).Unix()}) + `","refresh_token":"` + refresh + `","account_id":"` + account + `"}}`
	}
	agy := `{"token":{"access_token":"demo-agy","refresh_token":"demo-agy-refresh","expiry":"` + time.Now().Add(50*time.Minute).Format(time.RFC3339) + `"}}`
	for _, f := range []struct{ provider, login, file string }{
		{"claude", "ada@example.com", claudeCredFile("demo-claude-a")},
		{"claude", "grace@example.com", claudeCredFile("demo-claude-b")},
		{"codex", "ada@example.com", codex("ada@example.com", "acct-a", "demo-codex-a")},
		{"codex", "linus@example.com", codex("linus@example.com", "acct-b", "demo-codex-b")},
		{"antigravity", "ada@example.com", agy},
	} {
		body, _ := json.Marshal(map[string]string{"provider": f.provider, "login": f.login, "file": f.file})
		if rec := call(t, h, http.MethodPost, "/api/broker/enroll/file", string(body), sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("enroll: %d %s", rec.Code, rec.Body)
		}
	}
	for _, q := range []string{
		`UPDATE broker_provider_logins SET last_refreshed_at = now() - interval '2 hours', plan = 'max' WHERE provider = 'claude'`,
		`UPDATE broker_provider_logins SET last_refreshed_at = now() - interval '1 day' WHERE provider = 'codex'`,
		`UPDATE broker_provider_logins SET status = 'refresh_failing', refresh_failures = 2, last_error = 'codex token endpoint: 503 Service Unavailable'
			WHERE provider = 'codex' AND login = 'linus@example.com'`,
		`UPDATE broker_provider_logins SET login_expires_at = now() + interval '3 days' WHERE provider = 'claude' AND login = 'grace@example.com'`,
		`INSERT INTO hosts (name, last_seen, stream_id, connected) VALUES ('workstation', now(), gen_random_uuid(), true),
			('devbox-20261202-a1b2c3', now(), gen_random_uuid(), true), ('laptop', now(), NULL, false)
			ON CONFLICT (name) DO UPDATE SET last_seen = now(), stream_id = EXCLUDED.stream_id, connected = EXCLUDED.connected`,
		`UPDATE hosts SET ephemeral = true WHERE name = 'devbox-20261202-a1b2c3'`,
	} {
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if rec := call(t, h, http.MethodPost, "/api/broker/hosts", `{"host":"workstation"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("lease host: %d %s", rec.Code, rec.Body)
	}
	var acct int64
	_ = d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'workstation'`).Scan(&acct)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO broker_lease_hosts (account_id, host, kind, providers, created_at, updated_at)
		VALUES ($1, 'devbox-20261202-a1b2c3', 'devbox', ARRAY['claude','codex','antigravity'], now(), now())`, acct); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"workstation", "devbox-20261202-a1b2c3"} {
		if rec := call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", `{}`, map[string]string{"Authorization": "Bearer " + keyOf(t, h, host)}); rec.Code != http.StatusOK {
			t.Fatalf("sync %s: %d %s", host, rec.Code, rec.Body)
		}
	}
	srv := serve(t, h)
	out := os.Getenv("CREDENTIALS_OUT")
	if out == "" {
		out = t.TempDir()
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	ts := h.(*testServer)
	cmd := exec.CommandContext(cctx, "python3", script, srv.URL, ts.cookie.Name, ts.cookie.Value, out)
	got, err := cmd.CombinedOutput()
	fmt.Println(string(got))
	if err != nil {
		t.Fatal(err)
	}
}

func TestPlansEnrollmentErrors(t *testing.T) {
	t.Parallel()
	// Empty endpoints make a valid exchange fail locally without a provider.
	now := time.Now()
	h := &app{cfg: Config{Now: func() time.Time { return now }}, broker: &subbroker.Broker{Box: testSecretBox(t)}}
	off := &app{cfg: h.cfg, broker: &subbroker.Broker{}}
	v := viewer{}
	start := call(t, h.startBrokerEnroll(v), "POST", "/api/broker/enroll/start", `{"provider":"claude","login":"user@example.com"}`, sameOriginFetch)
	var grant struct{ Ticket, AuthorizeURL string }
	if start.Code != 200 || json.Unmarshal(start.Body.Bytes(), &grant) != nil {
		t.Fatal("start failed")
	}
	u, err := url.Parse(grant.AuthorizeURL)
	if err != nil {
		t.Fatal("invalid authorization URL")
	}
	finish := func(state string) string {
		b, _ := json.Marshal(map[string]string{"ticket": grant.Ticket, "code": "private-input#" + state})
		return string(b)
	}
	file := func(provider, contents string) string {
		b, _ := json.Marshal(map[string]string{"login": "user@example.com", "provider": provider, "file": contents})
		return string(b)
	}
	for _, tc := range []struct {
		handler    http.Handler
		path, body string
		status     int
		want       string
	}{
		{h.enrollBrokerFile(v), "file", file("codex", "{}"), 400, "an API-key login is not a subscription"},
		{h.enrollBrokerFile(v), "file", file("private-input", "private-input"), 400, "claude, codex or antigravity"},
		{h.enrollBrokerFile(v), "file", file("claude", "private-input"), 400, "credential file is not JSON"},
		{h.enrollBrokerFile(v), "file", file("antigravity", `{"id_token_email":"other@example.com","access_token":"private-input","refresh_token":"dummy"}`), 400, "other@example.com, not user@example.com"},
		{h.enrollBrokerFile(v), "file", file("antigravity", `{"id_token_email":"private-input","access_token":"private-input","refresh_token":"dummy"}`), 400, "different account"},
		{h.finishBrokerEnroll(v), "finish", finish("wrong"), 400, "code is from another sign-in"},
		{h.finishBrokerEnroll(v), "finish", finish(u.Query().Get("state")), 500, "unreachable"},
		{off.finishBrokerEnroll(v), "finish", finish("wrong"), 503, "subscription broker needs"},
		{off.enrollBrokerFile(v), "file", file("codex", "{}"), 503, "subscription broker needs"},
	} {
		r := call(t, tc.handler, "POST", "/api/broker/enroll/"+tc.path, tc.body, sameOriginFetch)
		var body struct{ Message string }
		if r.Code != tc.status || r.Header().Get("X-Enrollment-Error") != "1" || json.Unmarshal(r.Body.Bytes(), &body) != nil || !strings.Contains(body.Message, tc.want) || strings.Contains(r.Body.String(), "private-input") {
			t.Errorf("%s: want safe %d with %q, got %d", tc.path, tc.status, tc.want, r.Code)
		}
	}
	now = now.Add(16 * time.Minute)
	r := call(t, h.finishBrokerEnroll(v), "POST", "/api/broker/enroll/finish", finish("wrong"), sameOriginFetch)
	if r.Code != 400 || r.Header().Get("X-Enrollment-Error") != "1" || !strings.Contains(r.Body.String(), "15 minutes") {
		t.Error("missing ticket expiry explanation")
	}
	for _, handler := range []http.Handler{h.finishBrokerEnroll(v), h.enrollBrokerFile(v)} {
		r := call(t, handler, "POST", "/", "{", sameOriginFetch)
		if r.Code != 400 || r.Header().Get("X-Enrollment-Error") != "" {
			t.Error("a decoder error was marked safe to display")
		}
	}
}
