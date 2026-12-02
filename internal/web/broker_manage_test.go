package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The Credentials page's writes, signed in: enroll a login from a pasted credential file, refresh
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

// The Credentials page lists every broker login by provider with its health and leases, and each
// host with what it is leased; it shows no token.
func TestCredentialsPage(t *testing.T) {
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
	rec := call(t, h, http.MethodGet, "/credentials", "", nil)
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
