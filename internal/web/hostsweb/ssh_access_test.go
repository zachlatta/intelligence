package hostsweb

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// SSH targets and grants change only from a signed-in browser session's same-origin JSON request:
// a host key (any agent, the run's own included) cannot add a target, grant itself access or keep
// a revoked grant. Everything reads through /api/sql.
func TestSSHAccessRoutesNeedABrowserSession(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	acct := h.(*testServer).Fixture.Account
	key := keyOf(t, h, "host-a")
	browser := func(method, path, body string, want int) []byte {
		t.Helper()
		rec := call(t, h, method, path, body, sameOriginFetch)
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		return rec.Body.Bytes()
	}
	host := func(method, path, body string) {
		t.Helper()
		rec := call(t, anon(h), method, path, body, map[string]string{"Authorization": "Bearer " + key})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("host key %s %s: %d %s", method, path, rec.Code, rec.Body)
		}
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, _ := ssh.NewPublicKey(pub)
	hostKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	target := `{"name":"web-1","address":"web-1.example.com","login":"ops","principal":"intelligence-target-web-1","host_keys":["` + hostKey + ` web-1"],"max_session_seconds":1800,"host_keys_verified":true,"fingerprints":["` + ssh.FingerprintSHA256(sshPub) + `"],"review_digest":"` +
		reviewDigest(t, secretbroker.SSHTarget{Name: "web-1", Address: "web-1.example.com", Login: "ops", Principal: "intelligence-target-web-1", HostKeys: []string{hostKey}, MaxSessionSeconds: 1800}) + `"}`
	host(http.MethodPost, "/api/ssh-targets", target)
	if rec := call(t, h, http.MethodPost, "/api/ssh-targets", target, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: %d", rec.Code)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(browser(http.MethodPost, "/api/ssh-targets", target, http.StatusCreated), &created)
	if created.ID == "" {
		t.Fatal("no id")
	}
	browser(http.MethodPost, "/api/ssh-targets", target, http.StatusConflict)
	browser(http.MethodPost, "/api/ssh-targets", `{"name":"db","address":"db.example.com","login":"ops","host_keys":["not a key"]}`, http.StatusBadRequest)
	// A private key is never taken.
	browser(http.MethodPost, "/api/ssh-targets", `{"name":"db","address":"db.example.com","login":"ops","host_keys":["`+hostKey+`"],"private_key":"x"}`, http.StatusBadRequest)

	var wf, run string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'ops', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, acct.ID, wf).Scan(&run); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	grant := `{"run_id":"` + run + `","target":"web-1","command":"systemctl restart web","reason":"restart after deploy","expires_at":"` + exp + `"}`
	host(http.MethodPost, "/api/ssh-grants", grant)
	var g struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(browser(http.MethodPost, "/api/ssh-grants", grant, http.StatusCreated), &g)
	browser(http.MethodPost, "/api/ssh-grants", strings.Replace(grant, "web-1", "db-9", 1), http.StatusNotFound)
	browser(http.MethodPost, "/api/ssh-grants", strings.Replace(grant, exp, time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339), 1), http.StatusBadRequest)
	var state, by, command string
	if err := d.Owner.QueryRow(t.Context(), `SELECT state, granted_by, command FROM ssh_grant_status WHERE id = $1`, g.ID).Scan(&state, &by, &command); err != nil ||
		state != "live" || by != acct.Username || command != "systemctl restart web" {
		t.Fatalf("grant %q %q %q %v", state, by, command, err)
	}
	host(http.MethodPost, "/api/ssh-grants/"+g.ID+"/revoke", "{}")
	browser(http.MethodPost, "/api/ssh-grants/"+g.ID+"/revoke", "{}", http.StatusNoContent)
	browser(http.MethodPost, "/api/ssh-grants/"+g.ID+"/revoke", "{}", http.StatusNotFound)
	if err := d.Owner.QueryRow(t.Context(), `SELECT state, revoked_by FROM ssh_grant_status WHERE id = $1`, g.ID).Scan(&state, &by); err != nil || state != "revoked" || by != acct.Username {
		t.Fatalf("revoked grant %q %q %v", state, by, err)
	}
	host(http.MethodDelete, "/api/ssh-targets/"+created.ID, "")
	browser(http.MethodDelete, "/api/ssh-targets/"+created.ID, "", http.StatusNoContent)
	browser(http.MethodDelete, "/api/ssh-targets/"+created.ID, "", http.StatusNotFound)
}
