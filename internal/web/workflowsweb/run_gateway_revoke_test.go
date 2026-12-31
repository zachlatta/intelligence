package workflowsweb

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// POST /api/workflow-runs/{id}/gateway/revoke is the run page's gateway kill switch: a signed-in
// browser session only (a host key cannot reach it), scoped to the account's runs, soft by
// default and hard with ?hard=1.
func TestRunGatewayRevokeRoute(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	acct := h.(*testServer).Fixture.Account
	keyA := keyOf(t, h, "host-a")
	other := extraAccountFor(t, h, "other")
	newRun := func(account int64) string {
		t.Helper()
		var wf, run string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
			VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, account).Scan(&wf); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
			VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, account); err != nil {
			t.Fatal(err)
		}
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
			VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, account, wf).Scan(&run); err != nil {
			t.Fatal(err)
		}
		return run
	}
	run := newRun(acct.ID)
	theirs := newRun(other.ID)
	store := &runcreds.Store{DB: d.Owner}
	root, _, err := store.Mint(t.Context(), runcreds.MintRequest{AccountID: acct.ID, Host: "host-a", Owner: runcreds.Owner{RunID: run}, ContainerID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	b := runcreds.Binding{Host: "host-a", ContainerID: "c1"}
	_, g, err := store.MintGateway(t.Context(), root.Reveal(), b, runcreds.GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}

	path := "/api/workflow-runs/" + run + "/gateway/revoke"
	// A host key is not a browser session.
	if rec := call(t, anon(h), http.MethodPost, path, `{}`, map[string]string{"Authorization": "Bearer " + keyA}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key: %d %s", rec.Code, rec.Body)
	}
	// Nor is a cross-site request.
	if rec := call(t, h, http.MethodPost, path, `{}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+theirs+"/gateway/revoke", `{}`, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("another account's run: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/nope/gateway/revoke", `{}`, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("no such run: %d %s", rec.Code, rec.Body)
	}

	type result struct {
		Revoked int  `json:"revoked"`
		Hard    bool `json:"hard"`
	}
	revoke := func(query string) result {
		t.Helper()
		rec := call(t, h, http.MethodPost, path+query, `{}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("revoke%s: %d %s", query, rec.Code, rec.Body)
		}
		var r result
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := revoke(""); r.Revoked != 1 || r.Hard {
		t.Fatalf("soft revoke = %+v", r)
	}
	var revoked bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT revoked_at IS NOT NULL FROM derived_credentials WHERE id = $1`, g.ID).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("gateway token not revoked (%v)", err)
	}
	if r := revoke("?hard=1"); r.Revoked != 0 || !r.Hard {
		t.Fatalf("hard revoke = %+v", r)
	}
	if rec := call(t, h, http.MethodPost, path+"?hard=maybe", `{}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("hard=maybe: %d %s", rec.Code, rec.Body)
	}
	// The run mints no new gateway token after it.
	if _, _, err := store.MintGateway(t.Context(), root.Reveal(), b, runcreds.GatewaySpec{Providers: []string{"claude"}}); err == nil {
		t.Fatal("a gateway token was minted after the run's gateway was revoked")
	}
	// What the run page reads: the revocation through SQL.
	var hard bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT gateway_revoked_hard FROM run_gateway_budgets WHERE run_id = $1`, run).Scan(&hard); err != nil || !hard {
		t.Fatalf("run_gateway_budgets: hard %v (%v)", hard, err)
	}
}
