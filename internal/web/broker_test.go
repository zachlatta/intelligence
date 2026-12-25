package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func claudeCredFile(refresh string) string {
	exp := strconv.FormatInt(time.Now().Add(8*time.Hour).UnixMilli(), 10)
	return `{"claudeAiOauth":{"accessToken":"web-access-0","refreshToken":"` + refresh + `","expiresAt":` + exp + `,"subscriptionType":"max"}}`
}

// The broker's routes: an enrolled host enrolls a broker login with its key; the signed-in account
// leases its logins to one of its hosts and revokes them; the host syncs its access-token-only
// files with its key.
func TestBrokerRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	enroller := keyOf(t, h, "enrolling-host")
	devbox := keyOf(t, h, "devbox-1")
	bearer := func(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }

	body, _ := json.Marshal(map[string]string{"provider": "claude", "login": "First@Example.com", "file": claudeCredFile("web-refresh-0")})
	rec := call(t, anon(h), http.MethodPost, "/api/broker/logins", string(body), bearer(enroller))
	if rec.Code != http.StatusCreated {
		t.Fatalf("enroll: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "web-refresh-0") || strings.Contains(rec.Body.String(), "web-access-0") {
		t.Fatalf("enroll echoed a token: %s", rec.Body)
	}
	var l struct {
		Login, Status string
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &l)
	if l.Login != "first@example.com" || l.Status != "active" {
		t.Fatalf("enrolled %+v", l)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/broker/logins", string(body), nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("enroll without a key: %d", rec.Code)
	}
	bad, _ := json.Marshal(map[string]string{"provider": "muse", "login": "x@example.com", "file": "{}"})
	if rec := call(t, anon(h), http.MethodPost, "/api/broker/logins", string(bad), bearer(enroller)); rec.Code != http.StatusBadRequest {
		t.Fatalf("enroll a disabled provider: %d %s", rec.Code, rec.Body)
	}

	// a host cannot lease itself credentials: only the signed-in account can
	if rec := call(t, anon(h), http.MethodPost, "/api/broker/leases", `{"host":"devbox-1"}`, bearer(devbox)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host-issued lease: %d", rec.Code)
	}
	rec = call(t, h, http.MethodPost, "/api/broker/leases", `{"host":"devbox-1","hours":8}`, sameOriginFetch)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "web-access-0") {
		t.Fatalf("issue: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/broker/leases", `{"host":"not-mine"}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("lease to a host not in the account: %d", rec.Code)
	}

	sync := func(key string) []struct {
		Provider, Login string
		Active          bool
		File            []byte
	} {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", `{}`, bearer(key))
		if rec.Code != http.StatusOK {
			t.Fatalf("sync: %d %s", rec.Code, rec.Body)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("sync is cacheable")
		}
		var out struct {
			Leases []struct {
				Provider, Login string
				Active          bool
				File            []byte
			}
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Leases == nil {
			t.Fatalf("sync body %s: %v", rec.Body, err)
		}
		return out.Leases
	}
	got := sync(devbox)
	if len(got) != 1 || got[0].Login != "first@example.com" || !got[0].Active ||
		!strings.Contains(string(got[0].File), "web-access-0") || strings.Contains(string(got[0].File), "web-refresh-0") {
		t.Fatalf("devbox leases %+v", got)
	}
	// another host of the account holds no lease
	if got := sync(enroller); len(got) != 0 {
		t.Fatalf("enrolling host leases %+v", got)
	}
	rec = call(t, h, http.MethodPost, "/api/broker/leases/revoke", `{"host":"devbox-1","reason":"teardown"}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revoked":1`) {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	if got := sync(devbox); len(got) != 0 {
		t.Fatalf("after revoke %+v", got)
	}
	// SQL reads it all, and none of the tokens
	var reason string
	if err := dbtest.Reader(t, d, "devbox-1").QueryRow(t.Context(), `SELECT revoke_reason FROM devbox_credential_leases`).Scan(&reason); err != nil || reason != "teardown" {
		t.Fatalf("lease row: %q %v", reason, err)
	}
}

func TestBrokerRoutesNeedTheSecretsKey(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithSecrets(t, nil)
	key := keyOf(t, h, "host-1")
	body, _ := json.Marshal(map[string]string{"provider": "claude", "login": "first@example.com", "file": claudeCredFile("r")})
	if rec := call(t, anon(h), http.MethodPost, "/api/broker/logins", string(body), map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("enroll without INTELLIGENCE_SECRETS_KEY: %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", `{}`, map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("sync without INTELLIGENCE_SECRETS_KEY: %d", rec.Code)
	}
}

// Broker logins are enrolled on permanent hosts: a burst devbox may not, nor a host the server cannot
// check, and what is enrolled stays as it was.
func TestBrokerEnrollmentIsForPermanentHosts(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	keys := map[string]string{}
	for _, host := range []string{"permanent-1", "devbox-1", "never-reported"} {
		keys[host] = keyOf(t, h, host)
	}
	needsExec(t, d, `INSERT INTO hosts (name, last_seen, ephemeral) VALUES ('permanent-1', now(), false), ('devbox-1', now(), true)
		ON CONFLICT (name) DO UPDATE SET ephemeral = EXCLUDED.ephemeral`)
	enroll := func(host, refresh string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"provider": "claude", "login": "first@example.com", "file": claudeCredFile(refresh)})
		rec := call(t, anon(h), http.MethodPost, "/api/broker/logins", string(body), map[string]string{"Authorization": "Bearer " + keys[host]})
		return rec.Code, rec.Body.String()
	}
	row := func() string {
		t.Helper()
		return needsValue[string](t, d, `SELECT coalesce(string_agg(encode(sealed, 'hex') || enrolled_from || enrolled_at || updated_at, ' '), '') FROM broker_provider_logins`)
	}
	if code, body := enroll("devbox-1", "web-refresh-0"); code != http.StatusForbidden || row() != "" {
		t.Fatalf("enroll on a devbox: %d %s", code, body)
	}
	if code, body := enroll("permanent-1", "web-refresh-1"); code != http.StatusCreated {
		t.Fatalf("enroll on a permanent host: %d %s", code, body)
	}
	before := row()
	if code, body := enroll("devbox-1", "web-refresh-2"); code != http.StatusForbidden || !strings.Contains(body, "permanent host") {
		t.Errorf("enroll again on a devbox: %d %s", code, body)
	}
	if row() != before {
		t.Error("a refused enrollment changed the login")
	}
	if code, body := enroll("never-reported", "web-refresh-3"); code != http.StatusCreated {
		t.Errorf("enroll on a host that has not reported: %d %s", code, body)
	}
	before = row()
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // the database does not answer
	body, _ := json.Marshal(map[string]string{"provider": "claude", "login": "first@example.com", "file": claudeCredFile("web-refresh-4")})
	rec := httptest.NewRecorder()
	ts := h.(*testServer)
	ts.srv.enrollBrokerLogin(ts.acct, "permanent-1")(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/broker/logins", strings.NewReader(string(body))))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "could not check this host") {
		t.Errorf("enroll when the host cannot be checked: %d %s", rec.Code, rec.Body)
	}
	if row() != before {
		t.Error("an enrollment that could not be checked changed the login")
	}
}
