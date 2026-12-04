package web

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// One gateway token is revoked over HTTP two ways: its own host, with its host key, at
// POST /api/v2/hosts/gateway-tokens/{id}/revoke (another host's token is not found), and a signed-in
// browser session at POST /api/gateway-tokens/{id}/revoke (any of the account's, never a host
// key's). Either way the gateway refuses it from then on, and a second revoke is 404.
func TestGatewayTokenRevokeRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	keyA := keyOf(t, h, "host-a")
	keyB := keyOf(t, h, "host-b")
	other := extraAccountFor(t, h, "other")
	bearer := func(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }
	mint := func(key string) string {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/v2/hosts/gateway-tokens", `{"providers":["claude"]}`, bearer(key))
		if rec.Code != http.StatusCreated {
			t.Fatalf("mint: %d %s", rec.Code, rec.Body)
		}
		var g gatewayTokenJSON
		if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil {
			t.Fatal(err)
		}
		return g.CredentialID
	}
	revoked := func(id string) bool {
		t.Helper()
		var r bool
		if err := d.Owner.QueryRow(t.Context(), `SELECT revoked_at IS NOT NULL FROM derived_credentials WHERE id = $1`, id).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	expect := func(h http.Handler, path string, hdr map[string]string, want int) {
		t.Helper()
		if rec := call(t, h, http.MethodPost, path, `{}`, hdr); rec.Code != want {
			t.Fatalf("POST %s: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
	}

	// The host route: the token's own host only.
	b := mint(keyB)
	hostPath := "/api/v2/hosts/gateway-tokens/" + b + "/revoke"
	expect(anon(h), hostPath, nil, http.StatusUnauthorized)
	expect(anon(h), hostPath, bearer(keyA), http.StatusNotFound)
	expect(anon(h), "/api/v2/hosts/gateway-tokens/nope/revoke", bearer(keyB), http.StatusNotFound)
	if revoked(b) {
		t.Fatal("refused revokes revoked the token")
	}
	rec := call(t, anon(h), http.MethodPost, hostPath, `{}`, bearer(keyB))
	if rec.Code != http.StatusOK {
		t.Fatalf("host revoke: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		CredentialID string `json:"credential_id"`
		Revoked      bool   `json:"revoked"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.CredentialID != b || !out.Revoked {
		t.Fatalf("host revoke said %s (%v)", rec.Body, err)
	}
	if !revoked(b) {
		t.Fatal("the host's token is still live")
	}
	expect(anon(h), hostPath, bearer(keyB), http.StatusNotFound)

	// The browser route: any of the account's tokens, never with a host key, never cross-site.
	a := mint(keyA)
	path := "/api/gateway-tokens/" + a + "/revoke"
	expect(anon(h), path, bearer(keyA), http.StatusUnauthorized)
	expect(h, path, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden)
	_, theirs, err := (&runcreds.Store{DB: d.Owner}).MintHostGateway(t.Context(), other.ID, "host-a", runcreds.GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	expect(h, "/api/gateway-tokens/"+theirs.ID+"/revoke", nil, http.StatusNotFound)
	if revoked(theirs.ID) || revoked(a) {
		t.Fatal("a refused revoke revoked a token")
	}
	expect(h, path, nil, http.StatusOK)
	if !revoked(a) {
		t.Fatal("the browser revoke left the token live")
	}
	expect(h, path, nil, http.StatusNotFound)
}
