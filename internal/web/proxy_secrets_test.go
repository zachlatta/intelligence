package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Every value here is made up: a synthetic item id, a throwaway database.

const proxyTestItem = "4f1c2b8e-1d2a-4c3b-9e8f-0a1b2c3d4e5f"

// proxyTestKey is a made-up key-shaped string (24 letters and digits), built at run time so no
// key-shaped literal sits in the source.
var proxyTestKey = strings.Repeat("Ab3", 8)

const proxyTestSpec = `{"name":"acme/BILLING_API","vault_item_id":"` + proxyTestItem + `","host":"api.billing.example.com",` +
	`"path_prefix":"/v1/invoices","methods":["GET"],"header_name":"Authorization","header_scheme":"Bearer"}`

// The owner registers a static proxy secret, reviews and grants it to one V2 workflow until a
// short expiry, and revokes that exact grant, all from a signed-in browser session. A host key,
// a cross-site request, another account and a stale or repeated review are refused, and no refusal
// repeats what was sent.
func TestProxySecretOwnerRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	acct := h.(*testServer).fixture.acct
	key := keyOf(t, h, "host-a")
	var wf, v1 string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Billing sync', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Old V1', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&v1); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES
		($1, 1, $3, '{"runtime":"v2","secrets":["acme/BILLING_API"],"steps":[]}'::jsonb, now()),
		($2, 1, $3, '{"steps":[]}'::jsonb, now())`, wf, v1, acct.ID); err != nil {
		t.Fatal(err)
	}
	browser := func(method, path, body string, want int) map[string]any {
		t.Helper()
		rec := call(t, h, method, path, body, sameOriginFetch)
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		if strings.Contains(rec.Body.String(), "synthetic-marker") || strings.Contains(rec.Body.String(), proxyTestKey) || strings.Contains(rec.Body.String(), "sk_live") {
			t.Fatalf("%s %s: the answer repeats the input: %s", method, path, rec.Body)
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	// Only a signed-in browser session registers.
	if rec := call(t, anon(h), http.MethodPost, "/api/proxy-secrets", proxyTestSpec, map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/proxy-secrets", proxyTestSpec, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/proxy-secrets", proxyTestSpec, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: %d", rec.Code)
	}
	// No value, notes, free header or broad rule.
	for _, body := range []string{
		strings.Replace(proxyTestSpec, `"name"`, `"value":"synthetic-marker-1","name"`, 1),
		strings.Replace(proxyTestSpec, `"name"`, `"notes":"synthetic-marker-2","name"`, 1),
		strings.Replace(proxyTestSpec, `"name"`, `"header":"Authorization: synthetic-marker-3 {{value}}","name"`, 1),
		strings.Replace(proxyTestSpec, `"/v1/invoices"`, `"/"`, 1),
		strings.Replace(proxyTestSpec, `"api.billing.example.com"`, `"synthetic-marker-4.internal"`, 1),
		strings.Replace(proxyTestSpec, `"Bearer"`, `"synthetic-marker-5"`, 1),
		// A synthetic key pasted into a visible metadata field.
		strings.Replace(proxyTestSpec, `"/v1/invoices"`, `"/v1/`+proxyTestKey+`"`, 1),
		strings.Replace(proxyTestSpec, `"name":"acme/BILLING_API"`, `"name":"acme/`+proxyTestKey+`"`, 1),
		strings.Replace(proxyTestSpec, `"host":`, `"field":"sk_live_synthetic","host":`, 1),
	} {
		browser(http.MethodPost, "/api/proxy-secrets", body, http.StatusBadRequest)
	}
	p := browser(http.MethodPost, "/api/proxy-secrets", proxyTestSpec, http.StatusCreated)
	id, _ := p["catalog_id"].(string)
	if id == "" || p["eligible"] != true || p["approval"] != "per_run" || p["header_template"] != "Authorization: Bearer {{value}}" || p["delivery_default"] != "proxy" {
		t.Fatalf("registered: %v", p)
	}
	browser(http.MethodPost, "/api/proxy-secrets", proxyTestSpec, http.StatusConflict)
	if got := sqlQuery(t, h, `SELECT name, host, path_prefix, eligible FROM proxy_secret_policy`); !strings.Contains(got, "api.billing.example.com") || !strings.Contains(got, "/v1/invoices") {
		t.Fatalf("policy as SQL: %s", got)
	}

	// Review, then grant.
	digest := func() string {
		t.Helper()
		got := sqlQuery(t, h, `SELECT review_digest FROM proxy_secret_workflow_access WHERE catalog_id = '`+id+`' AND workflow_id = '`+wf+`'`)
		var out struct{ Rows [][]any }
		if err := json.Unmarshal([]byte(got), &out); err != nil || len(out.Rows) != 1 {
			t.Fatalf("digest: %s %v", got, err)
		}
		s, _ := out.Rows[0][0].(string)
		return s
	}
	until := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	grantBody := func(workflow, digest string) string {
		return `{"workflow_id":"` + workflow + `","expires_at":"` + until + `","review_digest":"` + digest + `"}`
	}
	grants := "/api/proxy-secrets/" + id + "/grants"
	reviewed := digest()
	if rec := call(t, anon(h), http.MethodPost, grants, grantBody(wf, reviewed), map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key grant: %d", rec.Code)
	}
	browser(http.MethodPost, grants, `{"workflow_id":"`+wf+`","expires_at":"2001-01-01T00:00:00Z","review_digest":"`+reviewed+`"}`, http.StatusBadRequest)
	browser(http.MethodPost, grants, `{"workflow_id":"`+wf+`","expires_at":"`+time.Now().Add(30*24*time.Hour).UTC().Format(time.RFC3339)+`","review_digest":"`+reviewed+`"}`, http.StatusBadRequest)
	browser(http.MethodPost, grants, `{"workflow_id":"`+wf+`","expires_at":"`+until+`","review_digest":"`+reviewed+`","principal_kind":"account_default"}`, http.StatusBadRequest)
	browser(http.MethodPost, grants, grantBody(v1, reviewed), http.StatusConflict) // the V1 row's digest differs
	out := browser(http.MethodPost, grants, grantBody(wf, reviewed), http.StatusOK)
	grantID, _ := out["grant_id"].(string)
	if out["state"] != "granted" || out["covered_by"] != "workflow" || out["runs_get_secret"] != true || out["effective_delivery"] != "proxy" || grantID == "" {
		t.Fatalf("granted: %v", out)
	}
	// The same review twice (a double click) is stale; a fresh one renews.
	if out := browser(http.MethodPost, grants, grantBody(wf, reviewed), http.StatusConflict); !strings.Contains(out["error"].(string), "review") {
		t.Fatalf("stale: %v", out)
	}
	renewed := browser(http.MethodPost, grants, grantBody(wf, digest()), http.StatusOK)
	newID, _ := renewed["grant_id"].(string)
	if newID == grantID || renewed["state"] != "granted" {
		t.Fatalf("renewed: %v", renewed)
	}

	// Another account sees nothing of it and can change nothing.
	signUp := call(t, anon(h), http.MethodPost, "/api/accounts", `{"username":"other","password":"correct-horse-battery"}`, sameOriginFetch)
	if signUp.Code != http.StatusCreated {
		t.Fatalf("signup: %d %s", signUp.Code, signUp.Body)
	}
	c := signUp.Result().Cookies()[0]
	other := map[string]string{"Origin": "http://example.com", "Cookie": c.Name + "=" + c.Value}
	if rec := call(t, anon(h), http.MethodPost, grants, grantBody(wf, digest()), other); rec.Code != http.StatusNotFound {
		t.Fatalf("other account's grant: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodDelete, grants+"/"+newID, "", other); rec.Code != http.StatusNotFound {
		t.Fatalf("other account's revoke: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/sql", `{"query":"SELECT count(*) FROM proxy_secret_policy"}`, other); !strings.Contains(rec.Body.String(), "[[0]]") {
		t.Fatalf("other account reads: %s", rec.Body)
	}

	// Revocation names the exact grant: the replaced one is gone already, so a stale page ends nothing.
	browser(http.MethodDelete, grants+"/"+grantID, "", http.StatusNotFound)
	if rec := call(t, anon(h), http.MethodDelete, grants+"/"+newID, "", map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key revoke: %d", rec.Code)
	}
	if out := browser(http.MethodDelete, grants+"/"+newID, "", http.StatusOK); out["state"] != "none" || out["runs_get_secret"] != false {
		t.Fatalf("revoked: %v", out)
	}
	browser(http.MethodDelete, grants+"/"+newID, "", http.StatusNotFound)

	// The existing routes API clients use are unchanged.
	if rec := call(t, h, http.MethodPost, "/api/secret-grants", `{"catalog":"acme/BILLING_API","principal_kind":"repo","principal":"acme"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("existing grant route: %d %s", rec.Code, rec.Body)
	}
}

// The owner page loads for a signed-in owner, says what is missing, and asks a signed-out visitor
// to sign in.
func TestProxySecretsPage(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rec := call(t, h, http.MethodGet, "/proxy-secrets", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("page: %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Proxy secrets", `id="proxy-secrets"`, `data-broker="missing"`, "/proxy_secrets.js", "not proof"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// Without its script nothing on the page can be submitted: no form, no named field.
	reg := body[strings.Index(body, `id="ps-register"`):strings.Index(body, `id="ps-register-review"`)]
	if strings.Contains(body, "<form") || strings.Contains(reg, " name=") || strings.Contains(reg, `type="submit"`) ||
		strings.Count(reg, `autocomplete="off"`) < strings.Count(reg, "data-field=") {
		t.Fatalf("the register panel could be submitted natively:\n%s", reg)
	}
	// The page promises neither a running broker nor prompt enforcement it cannot see.
	if !strings.Contains(body, "older gateway") || !strings.Contains(body, "cannot see which releases") {
		t.Error("page does not say enforcement depends on the releases deployed")
	}
	if rec := call(t, anon(h), http.MethodGet, "/proxy-secrets", "", nil); rec.Code != http.StatusSeeOther && rec.Code != http.StatusFound {
		t.Fatalf("signed out: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodGet, "/proxy_secrets.js", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/api/proxy-secrets") {
		t.Fatalf("script: %d", rec.Code)
	}
}
