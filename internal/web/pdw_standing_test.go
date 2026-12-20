package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The owner turns standing read-only PDW for V2 workflows on from PDW settings in a signed-in,
// same-origin browser session, on the review they saw, moving the pilot workflow's per_run grant in
// the same decision; reads it through /api/sql (pdw_standing_read, workflow_pdw_access and the
// audit) and revokes it. A host key, a cross-site request, another account's session, an
// unconfirmed or stale decision are all refused and change nothing.
func TestPDWStandingReadRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	acct := ts.fixture.acct
	key := keyOf(t, h, "host-a")
	var wf string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Pilot', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, $2, '{"runtime":"v2","steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	const path = "/api/pdw/standing-read"
	decode := func(b []byte) map[string]any {
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return out
	}

	// No PDW set up yet: nothing to turn on.
	if rec := call(t, h, http.MethodPost, path, `{"confirm":true,"review_token":"x"}`, sameOriginFetch); rec.Code != http.StatusConflict || decode(rec.Body.Bytes())["setup_needed"] != true {
		t.Fatalf("no catalog: %d %s", rec.Code, rec.Body)
	}
	// The pilot: per_run catalog, one per_run read-only grant of the V2 workflow.
	until := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	if rec := call(t, h, http.MethodPut, "/api/workflows/"+wf+"/pdw-access", `{"expires_at":"`+until+`","approval":"per_run","set_up":true}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("pilot grant: %d %s", rec.Code, rec.Body)
	}
	var grant, token string
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text FROM secret_grants WHERE principal = $1 AND revoked_at IS NULL`, wf).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	if got := sqlQuery(t, h, `SELECT state, review_token, exceptions FROM pdw_standing_read`); !strings.Contains(got, `"off"`) || !strings.Contains(got, grant) {
		t.Fatalf("SQL before: %s", got)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT review_token FROM pdw_standing_read WHERE account_id = $1`, acct.ID).Scan(&token); err != nil {
		t.Fatal(err)
	}
	body := `{"confirm":true,"review_token":"` + token + `","transition_grant_ids":["` + grant + `"]}`

	if rec := call(t, anon(h), http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, path, body, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, path, body, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodDelete, path, `{"grant_id":"00000000-0000-4000-8000-000000000009"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site revoke: %d", rec.Code)
	}
	// Another account: its own (unset) PDW, never this one's grant.
	other := extraAccountFor(t, h, "other")
	otherCookie := sessionFor(t, ts.store, other)
	if rec := call(t, anon(h), http.MethodPost, path, body, sameOriginFetch, otherCookie); rec.Code != http.StatusConflict {
		t.Fatalf("other account: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodDelete, path, `{"grant_id":"00000000-0000-4000-8000-000000000009"}`, sameOriginFetch, otherCookie); rec.Code != http.StatusNotFound {
		t.Fatalf("other account revoke: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, path, `{"review_token":"`+token+`"}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, path, `{"confirm":true,"review_token":"`+token+`","value":"x"}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, path, `{"confirm":true,"review_token":"stale-review"}`, sameOriginFetch); rec.Code != http.StatusConflict || decode(rec.Body.Bytes())["stale"] != true {
		t.Fatalf("stale: %d %s", rec.Code, rec.Body)
	}
	var n int
	if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM secret_grants WHERE principal_kind = 'v2_workflows' OR superseded_at IS NOT NULL) + (SELECT count(*) FROM secret_policy_events)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused decision changed %d rows: %v", n, err)
	}

	rec := call(t, h, http.MethodPost, path, body, sameOriginFetch)
	out := decode(rec.Body.Bytes())
	if rec.Code != http.StatusOK || out["state"] != "on" || out["granted_by"] != acct.Username {
		t.Fatalf("enable: %d %s", rec.Code, rec.Body)
	}
	if got := sqlQuery(t, h, `SELECT covered_by, effective_approval, standing_read FROM workflow_pdw_access WHERE workflow_id = '`+wf+`'`); !strings.Contains(got, "standing") || !strings.Contains(got, "none") {
		t.Fatalf("the workflow's panel: %s", got)
	}
	if got := sqlQuery(t, h, `SELECT action, actor, scope FROM secret_policy_events ORDER BY id`); !strings.Contains(got, "standing_read_enabled") || !strings.Contains(got, "grant_superseded") || !strings.Contains(got, acct.Username) {
		t.Fatalf("audit: %s", got)
	}
	// Again on the same review: it changed, so it is stale.
	if rec := call(t, h, http.MethodPost, path, body, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("twice: %d %s", rec.Code, rec.Body)
	}

	standing, _ := out["grant_id"].(string)
	if rec := call(t, h, http.MethodDelete, path, `{"grant_id":"00000000-0000-4000-8000-000000000009"}`, sameOriginFetch); rec.Code != http.StatusConflict || decode(rec.Body.Bytes())["stale"] != true {
		t.Fatalf("revoke of another grant: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, path, "", sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("revoke naming no grant: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, path, `{"grant_id":"`+standing+`"}`, sameOriginFetch); rec.Code != http.StatusOK || decode(rec.Body.Bytes())["state"] != "off" {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, path, `{"grant_id":"`+standing+`"}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("revoke twice: %d %s", rec.Code, rec.Body)
	}
	if got := sqlQuery(t, h, `SELECT covered_by, effective_approval FROM workflow_pdw_access WHERE workflow_id = '`+wf+`'`); !strings.Contains(got, "workflow") || !strings.Contains(got, "per_run") {
		t.Fatalf("restored: %s", got)
	}
}

// PDW settings is a signed-in page that links back from the workflow PDW panel.
func TestPDWSettingsPage(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rec := call(t, h, http.MethodGet, "/settings/pdw", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="pdw-standing"`) || !strings.Contains(rec.Body.String(), "/pdw_settings.js") {
		t.Fatalf("page: %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodGet, "/settings/pdw", "", nil); rec.Code == http.StatusOK {
		t.Fatal("signed out sees PDW settings")
	}
	if rec := call(t, h, http.MethodGet, "/account", "", nil); !strings.Contains(rec.Body.String(), `href="/settings/pdw"`) {
		t.Fatalf("the Account page does not link PDW settings: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodGet, "/pdw_settings.js", "", nil); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("script: %d", rec.Code)
	}
}
