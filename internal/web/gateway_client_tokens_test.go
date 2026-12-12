package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A signed-in browser session mints a client gateway token at POST /api/gateway-tokens: named,
// bound to one of the account's hosts, for model providers only, a year long unless asked, with no
// token cap unless asked. The token is in that 201 answer only (no-store) and never stored or
// readable again; the account reads the rest from client_gateway_tokens and revokes it at
// POST /api/gateway-tokens/{id}/revoke. A host key cannot mint one, and its own route stays at 24
// hours however long it asks for.
func TestClientGatewayTokenRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	keyA := keyOf(t, h, "host-a")
	other := extraAccountFor(t, h, "other")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-z', $1, 'hz', now())`, other.ID); err != nil {
		t.Fatal(err)
	}
	const body = `{"name":"T3 Code","host":"host-a","providers":["claude","codex"]}`

	start := time.Now()
	rec := call(t, h, http.MethodPost, "/api/gateway-tokens", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("mint: %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control %q", rec.Header().Get("Cache-Control"))
	}
	var g gatewayTokenJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(g.Token, "igt_") || g.Name != "T3 Code" || g.Host != "host-a" || len(g.Providers) != 2 ||
		g.CapTokens != 0 || g.CapSource != "" || len(g.Routes) != 0 {
		t.Fatalf("minted %+v", g)
	}
	if left := time.Until(g.ExpiresAt); left < 364*24*time.Hour || g.ExpiresAt.After(start.Add(366*24*time.Hour)) {
		t.Errorf("expires in %v, want a year", left)
	}
	var stored int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM derived_credentials WHERE id = $1 AND client_name = 'T3 Code' AND cap_tokens IS NULL`,
		g.CredentialID).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("stored %d (%v)", stored, err)
	}
	if strings.Contains(sqlQuery(t, h, `SELECT * FROM client_gateway_tokens`), g.Token) {
		t.Fatal("the token is readable after minting")
	}
	if !strings.Contains(sqlQuery(t, h, `SELECT name, host FROM client_gateway_tokens WHERE active`), "T3 Code") {
		t.Fatal("the account cannot read its client token")
	}

	// Asked for: a cap and a life in days.
	rec = call(t, h, http.MethodPost, "/api/gateway-tokens", `{"name":"capped","host":"host-a","providers":["claude"],"ttl_days":30,"cap_tokens":5000000}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("capped mint: %d %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil {
		t.Fatal(err)
	}
	if g.CapTokens != 5_000_000 || g.CapSource != "requested" || time.Until(g.ExpiresAt) > 31*24*time.Hour {
		t.Errorf("capped mint %+v", g)
	}

	// Refused.
	for _, tc := range []struct {
		name, body string
		hdr        map[string]string
		h          http.Handler
		want       int
	}{
		{"host key", body, map[string]string{"Authorization": "Bearer " + keyA}, anon(h), http.StatusUnauthorized},
		{"cross-site", body, map[string]string{"Sec-Fetch-Site": "cross-site"}, h, http.StatusForbidden},
		{"another account's host", `{"name":"x","host":"host-z","providers":["claude"]}`, nil, h, http.StatusNotFound},
		{"secret routes", `{"name":"x","host":"host-a","providers":["claude"],"routes":["pdw"]}`, nil, h, http.StatusBadRequest},
		{"a route as a provider", `{"name":"x","host":"host-a","providers":["pdw"]}`, nil, h, http.StatusBadRequest},
		{"no name", `{"host":"host-a","providers":["claude"]}`, nil, h, http.StatusBadRequest},
		{"negative days", `{"name":"x","host":"host-a","providers":["claude"],"ttl_days":-1}`, nil, h, http.StatusBadRequest},
	} {
		if rec := call(t, tc.h, http.MethodPost, "/api/gateway-tokens", tc.body, tc.hdr); rec.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body, tc.want)
		}
	}

	// Revoked from the browser like any gateway token.
	if rec := call(t, h, http.MethodPost, "/api/gateway-tokens/"+g.CredentialID+"/revoke", `{}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(sqlQuery(t, h, `SELECT name FROM client_gateway_tokens WHERE active`), "capped") {
		t.Error("the revoked token is still active")
	}

	// The host key's route stays capped at 24 hours.
	rec = call(t, anon(h), http.MethodPost, "/api/v2/hosts/gateway-tokens", `{"providers":["claude","codex"],"ttl_seconds":31536000}`,
		map[string]string{"Authorization": "Bearer " + keyA})
	if rec.Code != http.StatusCreated {
		t.Fatalf("host mint: %d %s", rec.Code, rec.Body)
	}
	g = gatewayTokenJSON{}
	if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil {
		t.Fatal(err)
	}
	if time.Until(g.ExpiresAt) > 24*time.Hour+time.Minute || g.Name != "" {
		t.Errorf("host-key token %+v, want at most 24 hours", g)
	}
}

// sqlQuery is the signed-in account's /api/sql answer to query.
func sqlQuery(t *testing.T, h http.Handler, query string) string {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/sql", q(query), sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", query, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

// The account page lists the account's live client gateway tokens (never a token) beside a create
// form whose host list is the account's hosts, and its script creates, shows once and revokes.
func TestAccountPageListsClientGatewayTokens(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	keyOf(t, h, "host-a")
	rec := call(t, h, http.MethodPost, "/api/gateway-tokens", `{"name":"T3 Code laptop","host":"host-a","providers":["claude","codex"]}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("mint: %d %s", rec.Code, rec.Body)
	}
	var g gatewayTokenJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil {
		t.Fatal(err)
	}
	page := get(t, h, "/account", nil).Body.String()
	for _, want := range []string{`id="gateway-tokens"`, `<option value="host-a">host-a</option>`, "T3 Code laptop", "claude, codex",
		`data-token-id="` + g.CredentialID + `"`, "gateway-token-revoke"} {
		if !strings.Contains(page, want) {
			t.Errorf("account page lacks %s", want)
		}
	}
	if strings.Contains(page, g.Token) {
		t.Fatal("the account page shows a token")
	}
	runBunTest(t, "ts/gatewaytokens.test.ts", "")
}

// Removing a host from the account page (DELETE /api/hosts/{host}) ends its client gateway tokens.
func TestRemovingAHostEndsItsClientGatewayTokens(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	keyOf(t, h, "host-a")
	rec := call(t, h, http.MethodPost, "/api/gateway-tokens", `{"name":"T3 Code","host":"host-a","providers":["claude"]}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("mint: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, "/api/hosts/host-a", "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("remove host: %d %s", rec.Code, rec.Body)
	}
	if out := sqlQuery(t, h, `SELECT count(*) FILTER (WHERE active) || '/' || count(*) AS live FROM client_gateway_tokens`); !strings.Contains(out, `"0/1"`) {
		t.Fatalf("after removing the host: %s, want 0 of 1 live", out)
	}
}

// An orchestrator asking for a client gateway token links the account page prefilled:
// /account?host=<host>&providers=<csv>&name=<name> preselects that host (only one of the account's
// live hosts), checks those providers (only known ones) and fills in the name. Anything else is
// ignored, leaving the form as it is with no query.
func TestAccountPagePrefillsClientGatewayTokenForm(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	keyOf(t, h, "host-a")
	keyOf(t, h, "host-b")
	sendReport(t, h, hostReport("host-c", "/w/app"))
	setArchived(t, h, "host-c", true)

	page := get(t, h, "/account?host=host-b&providers=codex,antigravity&name=T3+Code+on+host-b", nil).Body.String()
	for _, want := range []string{
		`<option value="host-a">host-a</option>`,
		`<option value="host-b" selected>host-b</option>`,
		`<input type="checkbox" name="providers" value="claude"> Claude`,
		`<input type="checkbox" name="providers" value="codex" checked> Codex`,
		`<input type="checkbox" name="providers" value="antigravity" checked> Antigravity`,
		`id="gateway-token-name" name="name" maxlength="100" placeholder="T3 Code on my laptop" autocomplete="off" required value="T3 Code on host-b"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("prefilled account page lacks %s", want)
		}
	}

	// An unknown host, an archived host, unknown providers and an overlong name are ignored.
	for _, query := range []string{
		"?host=nope&providers=gemini,muse&name=" + strings.Repeat("x", 101),
		"?host=host-c",
		"?host=host-b%0A&providers=",
	} {
		page := get(t, h, "/account"+query, nil).Body.String()
		if strings.Contains(page, " selected>") {
			t.Errorf("%s: a host is preselected", query)
		}
		for _, want := range []string{
			`<input type="checkbox" name="providers" value="claude" checked> Claude`,
			`<input type="checkbox" name="providers" value="codex" checked> Codex`,
			`<input type="checkbox" name="providers" value="antigravity"> Antigravity`,
			`autocomplete="off" required>`,
		} {
			if !strings.Contains(page, want) {
				t.Errorf("%s: account page lacks the default %s", query, want)
			}
		}
		if strings.Contains(page, "host-c</option>") {
			t.Errorf("%s: the archived host is offered", query)
		}
	}
}
