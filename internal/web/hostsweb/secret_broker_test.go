package hostsweb

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The secret broker's policy routes: the catalog, grants and approval decisions change only from
// a signed-in browser session's same-origin JSON request. A host key (any agent on a host) and a
// cross-site request are refused, and the catalog refuses anything that looks like a credential.
func TestSecretBrokerPolicyRoutesNeedABrowserSession(t *testing.T) {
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

	entry := `{"name":"acme/APIFY_TOKEN","vault_item_id":"item-1","field":"TOKEN","delivery_default":"exec_env","sensitivity":"spend","notes":"Apify scraping"}`
	host(http.MethodPost, "/api/secret-catalog", entry)
	if rec := call(t, h, http.MethodPost, "/api/secret-catalog", entry, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: %d", rec.Code)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(browser(http.MethodPost, "/api/secret-catalog", entry, http.StatusCreated), &created)
	if created.ID == "" {
		t.Fatal("no id")
	}
	browser(http.MethodPost, "/api/secret-catalog", entry, http.StatusConflict)
	browser(http.MethodPost, "/api/secret-catalog", `{"name":"acme/X","vault_item_id":"item","delivery_default":"exec_env","notes":"irt_`+strings.Repeat("C", 43)+`"}`, http.StatusBadRequest)
	browser(http.MethodPost, "/api/secret-catalog", `{"name":"acme/X","vault_item_id":"item","value":"v"}`, http.StatusBadRequest)
	browser(http.MethodPut, "/api/secret-catalog/"+created.ID, strings.Replace(entry, "Apify scraping", "Apify", 1), http.StatusNoContent)
	host(http.MethodPut, "/api/secret-catalog/"+created.ID, entry)

	grant := `{"catalog":"acme/APIFY_TOKEN","principal_kind":"repo","principal":"acme"}`
	host(http.MethodPost, "/api/secret-grants", grant)
	var g struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(browser(http.MethodPost, "/api/secret-grants", grant, http.StatusCreated), &g)
	browser(http.MethodPost, "/api/secret-grants", grant, http.StatusConflict)
	browser(http.MethodPost, "/api/secret-grants", `{"catalog":"acme/NOPE","principal_kind":"account_default"}`, http.StatusNotFound)
	var by string
	if err := d.Owner.QueryRow(t.Context(), `SELECT granted_by FROM secret_grants WHERE id = $1`, g.ID).Scan(&by); err != nil || by != acct.Username {
		t.Fatalf("granted_by %q %v", by, err)
	}
	host(http.MethodDelete, "/api/secret-grants/"+g.ID, "")
	browser(http.MethodDelete, "/api/secret-grants/"+g.ID, "", http.StatusNoContent)
	browser(http.MethodDelete, "/api/secret-grants/"+g.ID, "", http.StatusNotFound)

	// PDW in the catalog: the pdw engine mints per-run tokens, so no vault item; a grant may pin
	// read access.
	browser(http.MethodPost, "/api/secret-catalog", `{"name":"pdw","engine":"pdw","sensitivity":"low"}`, http.StatusCreated)
	browser(http.MethodPost, "/api/secret-catalog", `{"name":"pdw-2","engine":"pdw"}`, http.StatusConflict)
	browser(http.MethodPost, "/api/secret-catalog", `{"name":"pdw-3","engine":"pdw","vault_item_id":"item-1"}`, http.StatusBadRequest)
	browser(http.MethodPost, "/api/secret-grants", `{"catalog":"pdw","principal_kind":"account_default","access":"read"}`, http.StatusCreated)
	browser(http.MethodPost, "/api/secret-grants", `{"catalog":"pdw","principal_kind":"repo","principal":"acme","access":"admin"}`, http.StatusBadRequest)
	var engine, access string
	if err := d.Owner.QueryRow(t.Context(), `SELECT c.engine, g.access FROM secret_grants g JOIN secret_catalog c ON c.id = g.catalog_id WHERE c.name = 'pdw'`).Scan(&engine, &access); err != nil ||
		engine != "pdw" || access != "read" {
		t.Fatalf("pdw entry %q, grant access %q: %v", engine, access, err)
	}

	// An approval the broker asked for: only a browser session decides it.
	var wf, run, approval string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, acct.ID, wf).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO secret_approvals (account_id, catalog_id, run_id, scope, why, cost_estimate)
		VALUES ($1, $2, $3, 'per_use', 'scrape', '$0.10') RETURNING id::text`, acct.ID, created.ID, run).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	host(http.MethodPost, "/api/secret-approvals/"+approval+"/approve", "{}")
	browser(http.MethodPost, "/api/secret-approvals/"+approval+"/approve", "{}", http.StatusNoContent)
	browser(http.MethodPost, "/api/secret-approvals/"+approval+"/deny", "{}", http.StatusNotFound)
	var status string
	if err := d.Owner.QueryRow(t.Context(), `SELECT status || ':' || decided_by FROM secret_approvals WHERE id = $1`, approval).Scan(&status); err != nil || status != "approved:"+acct.Username {
		t.Fatalf("approval %q %v", status, err)
	}

	// A run that ended with its approval still pending: neither button decides it (409, nothing
	// written), the account reads it as run_ended and not actionable, and another account neither
	// sees nor decides it.
	var ended string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO secret_approvals (account_id, catalog_id, run_id, scope, why)
		VALUES ($1, $2, $3, 'per_use', 'one more page') RETURNING id::text`, acct.ID, created.ID, run).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'failed' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	ts := h.(*testServer)
	asOther := sessionFor(t, ts.Store, extraAccountFor(t, h, "other"))
	for _, verb := range []string{"approve", "deny"} {
		if rec := call(t, h, http.MethodPost, "/api/secret-approvals/"+ended+"/"+verb, "{}", sameOriginFetch, asOther); rec.Code != http.StatusNotFound {
			t.Fatalf("another account's %s: %d %s", verb, rec.Code, rec.Body)
		}
		if body := browser(http.MethodPost, "/api/secret-approvals/"+ended+"/"+verb, "{}", http.StatusConflict); !strings.Contains(string(body), "run has ended") {
			t.Fatalf("%s an ended run's approval: %s", verb, body)
		}
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT status || ':' || decided_by || ':' || (decided_at IS NULL)::text FROM secret_approvals WHERE id = $1`, ended).Scan(&status); err != nil || status != "pending::true" {
		t.Fatalf("an ended run's approval was rewritten: %q %v", status, err)
	}
	if got := sqlQuery(t, h, `SELECT effective_status, actionable FROM secret_approval_status WHERE id = '`+ended+`'`); !strings.Contains(got, `"run_ended"`) || !strings.Contains(got, "false") {
		t.Fatalf("read back: %s", got)
	}
	if rec := call(t, h, http.MethodPost, "/api/sql", q(`SELECT count(*) FROM secret_approval_status`), sameOriginFetch, asOther); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rows":[[0]]`) {
		t.Fatalf("another account reads approvals: %d %s", rec.Code, rec.Body)
	}

	host(http.MethodDelete, "/api/secret-catalog/"+created.ID, "")
	browser(http.MethodDelete, "/api/secret-catalog/"+created.ID, "", http.StatusNoContent)
	browser(http.MethodDelete, "/api/secret-catalog/not-an-id", "", http.StatusNotFound)
}
