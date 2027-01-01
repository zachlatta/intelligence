package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The V2 run-credential routes: a host mints a root for its container run with its host key,
// heartbeats it, derives a gateway token from it and revokes it; another host, another container
// or a V1 run is refused; and no token is stored or echoed anywhere but the minting response.
func TestRunCredentialRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	acct := h.(*testServer).fixture.acct
	keyA := keyOf(t, h, "host-a")
	keyB := keyOf(t, h, "host-b")
	var wf, run, v1 string
	for _, q := range []struct {
		sql  string
		dst  *string
		args []any
	}{
		{`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, &wf, []any{acct.ID}},
		{`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now()) RETURNING workflow_id::text`, new(string), nil},
		{`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
			VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, &run, nil},
		{`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
			VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now()) RETURNING id::text`, &v1, nil},
	} {
		args := q.args
		if args == nil {
			args = []any{acct.ID, wf}
			if strings.Contains(q.sql, "workflow_versions") {
				args = []any{wf, acct.ID}
			}
		}
		if err := d.Owner.QueryRow(t.Context(), q.sql, args...).Scan(q.dst); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	bearer := func(k string, root ...string) map[string]string {
		m := map[string]string{"Authorization": "Bearer " + k}
		if len(root) > 0 {
			m[runTokenHeader] = root[0]
		}
		return m
	}
	var bodies strings.Builder
	post := func(path, body string, hdr map[string]string, want int) []byte {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, path, body, hdr)
		if rec.Code != want {
			t.Fatalf("POST %s: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		if want != http.StatusCreated {
			bodies.Write(rec.Body.Bytes())
		} else if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("POST %s: a token response is cacheable", path)
		}
		return rec.Body.Bytes()
	}

	// Refusals before a credential exists.
	publishTestImage(t, d, testImageDigest)
	img := `,"image_digest":"` + testImageDigest + `"`
	mint := `{"container_id":"c1","generation":0` + img + `}`
	post("/api/v2/runs/"+run+"/credentials", mint, nil, http.StatusUnauthorized)
	post("/api/v2/runs/"+run+"/credentials", mint, bearer(keyB), http.StatusForbidden)
	post("/api/v2/runs/"+v1+"/credentials", mint, bearer(keyA), http.StatusConflict)
	post("/api/v2/runs/not-a-run/credentials", mint, bearer(keyA), http.StatusNotFound)
	post("/api/v2/runs/"+run+"/credentials", `{"container_id":""`+img+`}`, bearer(keyA), http.StatusBadRequest)

	var c credentialJSON
	_ = json.Unmarshal(post("/api/v2/runs/"+run+"/credentials", mint, bearer(keyA), http.StatusCreated), &c)
	if !strings.HasPrefix(c.Token, "irt_") || c.CredentialID == "" || c.IdleTimeoutSeconds != 1800 {
		t.Fatalf("minted %+v", c.CredentialID)
	}
	root := c.Token
	// The same container at the same generation renews; another container is a stale generation.
	post("/api/v2/runs/"+run+"/credentials", `{"container_id":"c2","generation":0`+img+`}`, bearer(keyA), http.StatusConflict)
	_ = json.Unmarshal(post("/api/v2/runs/"+run+"/credentials", mint, bearer(keyA), http.StatusCreated), &c)
	post("/api/v2/run-credentials/heartbeat", `{"container_id":"c1"}`, bearer(keyA, root), http.StatusUnauthorized)
	root = c.Token

	post("/api/v2/run-credentials/heartbeat", `{"container_id":"c1"}`, bearer(keyA, root), http.StatusOK)
	post("/api/v2/run-credentials/heartbeat", `{"container_id":"c2"}`, bearer(keyA, root), http.StatusForbidden)
	post("/api/v2/run-credentials/heartbeat", `{"container_id":"c1"}`, bearer(keyB, root), http.StatusForbidden)
	tampered := root[:len(root)-1] + "x"
	if strings.HasSuffix(root, "x") {
		tampered = root[:len(root)-1] + "y"
	}
	post("/api/v2/run-credentials/heartbeat", `{"container_id":"c1"}`, bearer(keyA, tampered), http.StatusUnauthorized)

	var g gatewayTokenJSON
	_ = json.Unmarshal(post("/api/v2/run-credentials/gateway-tokens", `{"container_id":"c1","providers":["claude"],"routes":["pdw"],"budget_usd":2.5}`,
		bearer(keyA, root), http.StatusCreated), &g)
	if !strings.HasPrefix(g.Token, "igt_") || g.Host != "host-a" || g.BudgetUSD == nil || *g.BudgetUSD != 2.5 {
		t.Fatalf("gateway token %+v", g.CredentialID)
	}
	post("/api/v2/run-credentials/gateway-tokens", `{"container_id":"c1","providers":["`+root+`"]}`, bearer(keyA, root), http.StatusBadRequest)

	var hg gatewayTokenJSON
	_ = json.Unmarshal(post("/api/v2/hosts/gateway-tokens", `{"providers":["claude"],"budget_usd":10}`, bearer(keyB), http.StatusCreated), &hg)
	if !strings.HasPrefix(hg.Token, "igt_") || hg.Host != "host-b" {
		t.Fatalf("host gateway token for %q", hg.Host)
	}

	post("/api/v2/run-credentials/revoke", `{"container_id":"c1","reason":"idle"}`, bearer(keyA, root), http.StatusBadRequest)
	post("/api/v2/run-credentials/revoke", `{"container_id":"c1","reason":"container_exit"}`, bearer(keyA, root), http.StatusOK)
	post("/api/v2/run-credentials/heartbeat", `{"container_id":"c1"}`, bearer(keyA, root), http.StatusUnauthorized)
	post("/api/v2/runs/"+run+"/credentials", mint, bearer(keyA), http.StatusConflict)
	var revoked bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT revoked_at IS NOT NULL FROM derived_credentials WHERE id = $1`, g.CredentialID).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("gateway token not revoked with its root (%v)", err)
	}

	// No token is in any error body, nor anywhere in the database.
	tokens := []string{root, c.Token, g.Token, hg.Token}
	for _, tok := range tokens {
		if strings.Contains(bodies.String(), tok) || strings.Contains(bodies.String(), tok[4:]) {
			t.Fatal("an error response echoed a token")
		}
	}
	rows, err := d.Owner.Query(t.Context(), `SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	if len(tables) < 50 {
		t.Fatalf("only %d tables", len(tables))
	}
	for _, tbl := range tables {
		for _, tok := range tokens {
			var n int
			if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM "`+tbl+`" x WHERE strpos(to_jsonb(x)::text, $1) > 0`, tok[4:]).Scan(&n); err != nil {
				t.Fatalf("%s: %v", tbl, err)
			}
			if n != 0 {
				t.Fatalf("table %s holds a token", tbl)
			}
		}
	}
}

// While merging is switched off, the route that gives a landing its push token answers 409 and mints none. A token that
// only reads, and a landing after the switch is on again, get theirs.
func TestThePushTokenRouteRefusesWhileMergingIsStopped(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	acct := h.(*testServer).fixture.acct
	key := keyOf(t, h, "host-a")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const run = "00000000-0000-4000-8000-0000000000f1"
	exec(`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ('00000000-0000-4000-8000-0000000000e1', $1, 'task', 1, now(), now())`, acct.ID)
	exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ('00000000-0000-4000-8000-0000000000e1', 1, $1, '{"steps":[]}', now())`, acct.ID)
	exec(`INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES ($2, $1, '00000000-0000-4000-8000-0000000000e1', 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container')`, acct.ID, run)
	exec(`INSERT INTO containers (kind, current, run_id, account_id, host, container_id, status) VALUES ('run', true, $2, $1, 'host-a', 'c1', 'ready')`, acct.ID, run)
	exec(`INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, status) VALUES ($1, $2, 'github.com/acme/widgets', 0, repeat('a', 40), 'landing')`, acct.ID, run)

	publishTestImage(t, d, testImageDigest)
	hdr := map[string]string{"Authorization": "Bearer " + key}
	rec := call(t, anon(h), http.MethodPost, "/api/v2/runs/"+run+"/credentials", `{"container_id":"c1","generation":0,"image_digest":"`+testImageDigest+`"}`, hdr)
	var root credentialJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("the run's credential: %d %v", rec.Code, err)
	}
	hdr[runTokenHeader] = root.Token
	minted := func() (n int) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM derived_credentials`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ask := func(when, routes string, want int) {
		t.Helper()
		before := minted()
		rec := call(t, anon(h), http.MethodPost, "/api/v2/run-credentials/gateway-tokens", `{"container_id":"c1","routes":[`+routes+`]}`, hdr)
		if rec.Code != want {
			t.Fatalf("%s: %d, want %d", when, rec.Code, want)
		}
		if want == http.StatusConflict {
			if body := rec.Body.String(); !strings.Contains(body, "merging is switched off") || strings.Contains(body, "igt_") {
				t.Fatalf("%s: the refusal does not say why, or has a token", when)
			}
			if minted() != before {
				t.Fatalf("%s: a token was minted", when)
			}
		}
	}
	flip := func(on string) {
		t.Helper()
		if rec := call(t, h, http.MethodPost, "/api/merges/switch", `{"on":`+on+`,"why":"a bad deploy"}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("the switch: %d %s", rec.Code, rec.Body)
		}
	}
	const push = `"git","land"`
	ask("merging is on", push, http.StatusCreated)
	flip("false")
	ask("merging is stopped", push, http.StatusConflict)
	ask("merging is stopped, a token to read", `"git"`, http.StatusCreated)
	flip("true")
	ask("merging is on again", push, http.StatusCreated)
}
