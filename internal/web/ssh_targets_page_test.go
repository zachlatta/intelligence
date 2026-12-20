package web

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// synthHostKey is a fresh synthetic OpenSSH public host key line and its SHA256 fingerprint.
func synthHostKey(t *testing.T) (line, fingerprint string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk))), ssh.FingerprintSHA256(pk)
}

// synthPrivateKey is a fresh synthetic OpenSSH private key, PEM.
func synthPrivateKey(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

func jsonString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sshTarget is the synthetic target name with hostKey pinned (with a comment), as a page sends it.
func sshTarget(name, hostKey string) secretbroker.SSHTarget {
	return secretbroker.SSHTarget{Name: name, Address: name + ".example.com", Port: 2222, Login: "ops",
		Principal: "intelligence-target-" + name, HostKeys: []string{hostKey + " root@" + name}, MaxSessionSeconds: 1800}
}

// reviewDigest is the digest of target's review, as POST /api/ssh-targets/review answers it.
func reviewDigest(t *testing.T, target secretbroker.SSHTarget) string {
	t.Helper()
	r, err := secretbroker.ReviewSSHTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	return r.Digest()
}

// sshTargetBodyOf is a registration request for target: the owner's confirmation, the reviewed
// digest and fingerprints.
func sshTargetBodyOf(t *testing.T, target secretbroker.SSHTarget, verified bool, digest string, fingerprints ...string) string {
	t.Helper()
	return jsonString(t, map[string]any{
		"name": target.Name, "address": target.Address, "port": target.Port, "login": target.Login, "principal": target.Principal,
		"host_keys": target.HostKeys, "max_session_seconds": target.MaxSessionSeconds,
		"host_keys_verified": verified, "review_digest": digest, "fingerprints": fingerprints,
	})
}

// sshTargetBody is a confirmed registration request for a synthetic target, as reviewed.
func sshTargetBody(t *testing.T, name, hostKey string, fingerprint string) string {
	t.Helper()
	target := sshTarget(name, hostKey)
	return sshTargetBodyOf(t, target, true, reviewDigest(t, target), fingerprint)
}

func sshCount(t *testing.T, d dbtest.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := d.Owner.QueryRow(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// sshTestRun is a live V2 container run of the fixture's account.
func sshTestRun(t *testing.T, d dbtest.DB, account int64) string {
	t.Helper()
	var wf, run string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'ops', 1, now(), now()) RETURNING id::text`, account).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, account); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, account, wf).Scan(&run); err != nil {
		t.Fatal(err)
	}
	return run
}

// The review route shows exactly what registering would store, fingerprints included, and stores
// nothing; only the signed-in owner's same-origin browser reaches it. A private key or token is
// refused without being repeated.
func TestSSHTargetReviewRoute(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	key := keyOf(t, h, "host-a")
	hostKey, fp := synthHostKey(t)
	body := jsonString(t, map[string]any{"name": "web-1", "address": "198.51.100.10", "login": "ops", "host_keys": []string{hostKey + " root@web-1"}})

	rec := call(t, h, http.MethodPost, "/api/ssh-targets/review", body, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("review: %d %s", rec.Code, rec.Body)
	}
	var r struct {
		Name, Address, Login, Principal string
		Port                            int
		MaxSessionSeconds               int64 `json:"max_session_seconds"`
		Digest                          string
		HostKeys                        []struct{ Type, Fingerprint string } `json:"host_keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	if r.Name != "web-1" || r.Port != 22 || r.Principal != "ops" || r.MaxSessionSeconds != 3600 ||
		len(r.HostKeys) != 1 || r.HostKeys[0].Type != "ssh-ed25519" || r.HostKeys[0].Fingerprint != fp ||
		r.Digest != reviewDigest(t, secretbroker.SSHTarget{Name: "web-1", Address: "198.51.100.10", Login: "ops", HostKeys: []string{hostKey}}) {
		t.Fatalf("review = %+v", r)
	}
	if strings.Contains(rec.Body.String(), "root@web-1") {
		t.Fatalf("review shows the key comment, which is not stored: %s", rec.Body)
	}
	if n := sshCount(t, d, `SELECT count(*) FROM ssh_targets`); n != 0 {
		t.Fatalf("a review stored %d targets", n)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/ssh-targets/review", body, map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key review: %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/ssh-targets/review", body, sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Fatalf("signed out review: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/ssh-targets/review", body, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site review: %d", rec.Code)
	}
	priv := synthPrivateKey(t)
	for name, bad := range map[string]string{
		"private key as host key": jsonString(t, map[string]any{"name": "web-1", "address": "198.51.100.10", "login": "ops", "host_keys": []string{priv}}),
		"private key field":       jsonString(t, map[string]any{"name": "web-1", "address": "198.51.100.10", "login": "ops", "host_keys": []string{hostKey}, "private_key": priv}),
		"passphrase field":        jsonString(t, map[string]any{"name": "web-1", "address": "198.51.100.10", "login": "ops", "host_keys": []string{hostKey}, "passphrase": "synthetic-passphrase"}),
		"token principal":         jsonString(t, map[string]any{"name": "web-1", "address": "198.51.100.10", "login": "ops", "principal": "ghp_" + strings.Repeat("Z9y8", 9), "host_keys": []string{hostKey}}),
		"invalid public key":      jsonString(t, map[string]any{"name": "web-1", "address": "198.51.100.10", "login": "ops", "host_keys": []string{"ssh-ed25519 AAAAnotbase64!!"}}),
	} {
		rec := call(t, h, http.MethodPost, "/api/ssh-targets/review", bad, sameOriginFetch)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		for _, leak := range []string{"PRIVATE KEY-----\n", strings.Split(priv, "\n")[1], "synthetic-passphrase", "Z9y8Z9y8", "AAAAnotbase64"} {
			if strings.Contains(rec.Body.String(), leak) {
				t.Fatalf("%s: the refusal repeats the input: %s", name, rec.Body)
			}
		}
	}
	if n := sshCount(t, d, `SELECT count(*) FROM ssh_targets`); n != 0 {
		t.Fatalf("refusals stored %d targets", n)
	}
}

// Registering needs the owner's confirmation that they checked the host keys themselves, and the
// fingerprints they reviewed: a draft changed since its review is refused as stale (409), not
// registered with keys no one checked.
func TestSSHTargetRegistrationNeedsAConfirmedReview(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	hostKey, fp := synthHostKey(t)
	_, otherFP := synthHostKey(t)
	target := sshTarget("web-1", hostKey)
	digest := reviewDigest(t, target)
	moved := target
	moved.Address = "198.51.100.10"
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"not confirmed":        {sshTargetBodyOf(t, target, false, digest, fp), http.StatusBadRequest},
		"no fingerprints":      {sshTargetBodyOf(t, target, true, digest), http.StatusBadRequest},
		"no review digest":     {sshTargetBodyOf(t, target, true, "", fp), http.StatusBadRequest},
		"stale fingerprints":   {sshTargetBodyOf(t, target, true, digest, otherFP), http.StatusConflict},
		"one fingerprint more": {sshTargetBodyOf(t, target, true, digest, fp, otherFP), http.StatusConflict},
		// The same keys at another address, login, port, principal or longest session is not what was reviewed.
		"address since review": {sshTargetBodyOf(t, moved, true, digest, fp), http.StatusConflict},
		"login since review": {func() string {
			x := target
			x.Login = "root"
			return sshTargetBodyOf(t, x, true, digest, fp)
		}(), http.StatusConflict},
		"port since review": {func() string {
			x := target
			x.Port = 22
			return sshTargetBodyOf(t, x, true, digest, fp)
		}(), http.StatusConflict},
		"principal since review": {func() string {
			x := target
			x.Principal = "ops"
			return sshTargetBodyOf(t, x, true, digest, fp)
		}(), http.StatusConflict},
		"session since review": {func() string {
			x := target
			x.MaxSessionSeconds = 8 * 3600
			return sshTargetBodyOf(t, x, true, digest, fp)
		}(), http.StatusConflict},
	} {
		if rec := call(t, h, http.MethodPost, "/api/ssh-targets", c.body, sameOriginFetch); rec.Code != c.want {
			t.Fatalf("%s: %d %s, want %d", name, rec.Code, rec.Body, c.want)
		}
	}
	if n := sshCount(t, d, `SELECT count(*) FROM ssh_targets`); n != 0 {
		t.Fatalf("unconfirmed registrations stored %d targets", n)
	}
	if rec := call(t, h, http.MethodPost, "/api/ssh-targets", sshTargetBodyOf(t, target, true, digest, fp), sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("confirmed: %d %s", rec.Code, rec.Body)
	}
	var keys []string
	if err := d.Owner.QueryRow(t.Context(), `SELECT host_keys FROM ssh_targets WHERE name = 'web-1'`).Scan(&keys); err != nil || len(keys) != 1 || keys[0] != hostKey {
		t.Fatalf("stored keys %v %v, want the reviewed key without its comment", keys, err)
	}
}

// The SSH targets page: linked from the account page, only for the signed-in owner, listing only
// the account's own targets with their pinned keys' fingerprints, what removing each would end,
// and whether the broker's SSH user CA is configured (from its presence alone: never its sealed
// bytes). Removing a target revokes its grants; a stale page removing it again, or another
// account, gets 404; the name can be registered again as a new target.
func TestSSHTargetsPage(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	acct := ts.fixture.acct
	key := keyOf(t, h, "host-a")

	if page := call(t, h, http.MethodGet, "/account", "", nil); page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `href="/ssh-targets"`) {
		t.Fatalf("account page does not link SSH targets: %d", page.Code)
	}
	if rec := call(t, anon(h), http.MethodGet, "/ssh-targets", "", nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Fatalf("signed out: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if rec := call(t, anon(h), http.MethodGet, "/ssh-targets", "", map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusSeeOther {
		t.Fatalf("host key: %d", rec.Code)
	}

	page := call(t, h, http.MethodGet, "/ssh-targets", "", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("page: %d %s", page.Code, page.Body)
	}
	body := page.Body.String()
	for _, want := range []string{`id="ca-missing"`, "No SSH targets yet", "grants no access", "intelligence ssh", "not tested"} {
		if !strings.Contains(body, want) {
			t.Errorf("empty page lacks %q", want)
		}
	}
	// Nothing on the page can submit a draft natively (before or without its script): no form,
	// no named field, no submit button.
	reg := body[strings.Index(body, `id="register"`):]
	reg = reg[:strings.Index(reg, "</section>")]
	for _, bad := range []string{"<form", " name=", `type="submit"`, "<button>", "formaction"} {
		if strings.Contains(reg, bad) {
			t.Errorf("the register section holds %q", bad)
		}
	}
	if strings.Contains(body, "<form") {
		t.Error("the page holds a form")
	}
	if page.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", page.Header().Get("Cache-Control"))
	}

	// The CA, sealed: the page says it is configured and shows nothing of it.
	sealedMarker := "SYNTHETIC-SEALED-CA-BYTES"
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO secret_broker_roots (account_id, name, sealed) VALUES ($1, 'ssh_user_ca', $2)`, acct.ID, []byte(sealedMarker)); err != nil {
		t.Fatal(err)
	}
	hostKey, fp := synthHostKey(t)
	var created struct{ ID string }
	rec := call(t, h, http.MethodPost, "/api/ssh-targets", sshTargetBody(t, "web-1", hostKey, fp), sameOriginFetch)
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/ssh-targets", sshTargetBody(t, "web-1", hostKey, fp), sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate: %d %s", rec.Code, rec.Body)
	}
	run := sshTestRun(t, d, acct.ID)
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	var grant struct{ ID string }
	if rec := call(t, h, http.MethodPost, "/api/ssh-grants", `{"run_id":"`+run+`","target":"web-1","command":"uptime","reason":"check","expires_at":"`+exp+`"}`, sameOriginFetch); rec.Code != http.StatusCreated ||
		json.Unmarshal(rec.Body.Bytes(), &grant) != nil {
		t.Fatalf("grant: %d %s", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO ssh_sessions (account_id, grant_id, run_id, target_id, command_match, command_bytes, expires_at)
		VALUES ($1, $2, $3, $4, 'pinned', 6, now() + interval '10 minutes')`, acct.ID, grant.ID, run, created.ID); err != nil {
		t.Fatal(err)
	}

	// Another account sees none of it and cannot remove it.
	other := sessionFor(t, ts.store, extraAccountFor(t, h, "other"))
	otherPage := call(t, h, http.MethodGet, "/ssh-targets", "", nil, other)
	if otherPage.Code != http.StatusOK || strings.Contains(otherPage.Body.String(), created.ID) || strings.Contains(otherPage.Body.String(), strings.ReplaceAll(fp, "+", "&#43;")) ||
		!strings.Contains(otherPage.Body.String(), `id="ca-missing"`) {
		t.Fatalf("other account's page shows this account's target or CA: %d", otherPage.Code)
	}
	if rec := call(t, h, http.MethodDelete, "/api/ssh-targets/"+created.ID, "", sameOriginFetch, other); rec.Code != http.StatusNotFound {
		t.Fatalf("other account removes it: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/ssh-targets", sshTargetBody(t, "web-1", hostKey, fp), sameOriginFetch, other); rec.Code != http.StatusCreated {
		t.Fatalf("another account's own web-1: %d %s", rec.Code, rec.Body)
	}

	page = call(t, h, http.MethodGet, "/ssh-targets", "", nil)
	body = page.Body.String()
	fpHTML := strings.ReplaceAll(fp, "+", "&#43;") // as html/template writes it
	for _, want := range []string{`id="ca-configured"`, created.ID, "web-1.example.com", "2222", "intelligence-target-web-1", fpHTML, "ssh-ed25519",
		`data-live-grants="1"`, `data-open-sessions="1"`, "30m"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, leak := range []string{sealedMarker, "root@web-1", "uptime", strings.Fields(hostKey)[1]} {
		if strings.Contains(body, leak) {
			t.Errorf("page shows %q", leak)
		}
	}

	if rec := call(t, h, http.MethodDelete, "/api/ssh-targets/"+created.ID, "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body)
	}
	var state, reason string
	if err := d.Owner.QueryRow(t.Context(), `SELECT state, revoke_reason FROM ssh_grant_status WHERE id = $1`, grant.ID).Scan(&state, &reason); err != nil ||
		state != "revoked" || reason != "target_disabled" {
		t.Fatalf("grant after removal %q %q %v", state, reason, err)
	}
	if rec := call(t, h, http.MethodDelete, "/api/ssh-targets/"+created.ID, "", sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("stale removal: %d", rec.Code)
	}
	page = call(t, h, http.MethodGet, "/ssh-targets", "", nil)
	if !strings.Contains(page.Body.String(), `id="removed-targets"`) || !strings.Contains(page.Body.String(), created.ID) {
		t.Fatal("the removed target is not listed as removed")
	}

	var again struct{ ID string }
	rec = call(t, h, http.MethodPost, "/api/ssh-targets", sshTargetBody(t, "web-1", hostKey, fp), sameOriginFetch)
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &again) != nil || again.ID == created.ID {
		t.Fatalf("register again: %d %s", rec.Code, rec.Body)
	}
	if n := sshCount(t, d, `SELECT count(*) FROM ssh_grants WHERE target_id = $1`, again.ID); n != 0 {
		t.Fatalf("the new target inherited %d grants", n)
	}
}
