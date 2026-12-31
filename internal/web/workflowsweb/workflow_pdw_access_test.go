package workflowsweb

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The owner of a V2 workflow grants it read-only PDW until a time they choose from a signed-in
// browser session, sees it in SQL (workflow_pdw_access), renews it after it expires and revokes
// it. First-time setup happens only when asked for; a host key and a cross-site request are
// refused, and a broader grant is never narrowed.
func TestWorkflowPDWAccessRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	acct := h.(*testServer).Fixture.Account
	key := keyOf(t, h, "host-a")
	var wf string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Pilot', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, $2, '{"runtime":"v2","pdw":"read","steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	path := "/api/workflows/" + wf + "/pdw-access"
	until := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	body := func(extra string) string { return `{"expires_at":"` + until + `"` + extra + `}` }
	browser := func(method, body string, want int) map[string]any {
		t.Helper()
		rec := call(t, h, method, path, body, sameOriginFetch)
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	if rec := call(t, anon(h), http.MethodPut, path, body(`,"set_up":true`), map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPut, path, body(`,"set_up":true`), map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: %d", rec.Code)
	}
	if got := sqlQuery(t, h, `SELECT state FROM workflow_pdw_access WHERE workflow_id = '`+wf+`'`); !strings.Contains(got, "setup_needed") {
		t.Fatalf("before setup: %s", got)
	}
	if out := browser(http.MethodPut, body(""), http.StatusConflict); out["setup_needed"] != true {
		t.Fatalf("setup needed: %v", out)
	}
	browser(http.MethodPut, `{"expires_at":"2001-01-01T00:00:00Z","set_up":true}`, http.StatusBadRequest)
	browser(http.MethodPut, body(`,"set_up":true,"value":"x"`), http.StatusBadRequest)
	browser(http.MethodDelete, "", http.StatusNotFound)

	out := browser(http.MethodPut, body(`,"set_up":true`), http.StatusOK)
	if out["state"] != "granted" || out["grant_access"] != "read" || out["effective_approval"] != "per_run" || out["catalog_name"] != "pdw" || out["runs_get_pdw"] != true {
		t.Fatalf("granted: %v", out)
	}
	if got := sqlQuery(t, h, `SELECT state, grant_access, effective_access FROM workflow_pdw_access WHERE workflow_id = '`+wf+`'`); !strings.Contains(got, "granted") || !strings.Contains(got, "read") {
		t.Fatalf("SQL after grant: %s", got)
	}

	// Renewal after expiry.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE secret_grants SET expires_at = now() - interval '1 minute', granted_at = now() - interval '1 hour' WHERE principal = $1 AND revoked_at IS NULL`, wf); err != nil {
		t.Fatal(err)
	}
	if got := sqlQuery(t, h, `SELECT state FROM workflow_pdw_access WHERE workflow_id = '`+wf+`'`); !strings.Contains(got, "expired") {
		t.Fatalf("expired: %s", got)
	}
	if out := browser(http.MethodPut, body(""), http.StatusOK); out["state"] != "granted" {
		t.Fatalf("renewed: %v", out)
	}

	if out := browser(http.MethodDelete, "", http.StatusOK); out["state"] != "none" || out["runs_get_pdw"] != false {
		t.Fatalf("revoked: %v", out)
	}
	var revoked int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM secret_grants WHERE principal = $1 AND revoked_by = $2`, wf, acct.Username).Scan(&revoked); err != nil || revoked != 2 {
		t.Fatalf("revoked rows %d %v", revoked, err)
	}

	// A broader workflow grant (write) is refused, not narrowed.
	if rec := call(t, h, http.MethodPost, "/api/secret-grants", `{"catalog":"pdw","principal_kind":"workflow","principal":"`+wf+`","access":"write"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("write grant: %d %s", rec.Code, rec.Body)
	}
	browser(http.MethodPut, body(""), http.StatusConflict)

	// Another account's workflow is not found.
	if rec := call(t, h, http.MethodPut, "/api/workflows/00000000-0000-4000-8000-000000000001/pdw-access", body(`,"set_up":true`), sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown workflow: %d %s", rec.Code, rec.Body)
	}
}
