package gateway

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// TestOwnerProxySecretAllowAndDeny runs the owner's path for a static proxy secret end to end: the
// owner registers a synthetic Vaultwarden item by id (RegisterProxySecret), reviews and grants it
// to one V2 workflow (GrantProxySecret), and the run's agent reaches a fake upstream through the
// real gateway route, broker (its own role, its socket, a VaultEngine on a synthetic bw serve) and
// token verifier. Before the grant, before the run's approval, with another method or outside the
// path, for another workflow's run, and after the exact revocation, nothing reaches the upstream;
// within the rule it does, with the header filled and the value masked in the answer. No value
// reaches a row or a log.
func TestOwnerProxySecretAllowAndDeny(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	const (
		item = "4f1c2b8e-1d2a-4c3b-9e8f-0a1b2c3d4e5f"
		wf   = "00000000-0000-4000-8000-0000000000f1"
		wf2  = "00000000-0000-4000-8000-0000000000f2"
		name = "acme/BILLING_API"
	)
	value := newAccessToken(t)
	engine, err := secretbroker.NewVaultEngine(secretbroker.VaultConfig{URL: fakeBW(t, map[string]string{item: value}).URL,
		Account: "broker@example.com", Password: "unlock-me"})
	if err != nil {
		t.Fatal(err)
	}
	broker := &secretbroker.Broker{DB: dbtest.SecretBroker(t, f.d), Static: engine, Box: f.box, Now: f.clk.now}
	sock := filepath.Join(t.TempDir(), "b.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	bsv := &http.Server{Handler: secretbroker.Handler(broker, "test"), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = bsv.Serve(ln) }()
	t.Cleanup(func() { _ = bsv.Close() })

	for _, id := range []string{wf, wf2} {
		for _, q := range []string{
			`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ($1::uuid, 1, 'billing ' || $1::text, 1, now(), now())`,
			`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
				VALUES ($1, 1, 1, '{"runtime":"v2","secrets":["acme/BILLING_API"],"steps":[]}'::jsonb, now())`,
		} {
			if _, err := f.d.Owner.Exec(ctx, q, id); err != nil {
				t.Fatal(err)
			}
		}
	}

	var (
		mu   sync.Mutex
		seen []string
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = io.WriteString(w, "echo "+r.Header.Get("Authorization")) // a careless API echoing its credential
	}))
	t.Cleanup(up.Close)
	upURL, _ := url.Parse(up.URL)
	upstream := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }

	pool := f.pool(t)
	verifier := &gatewayauth.Verifier{DB: pool, Now: f.clk.now}
	runUntilCleanup(t, func(c context.Context) { _ = verifier.Run(c) })
	var logs lockedBuffer
	var asked []string
	gw := httptest.NewServer(&SecretRoutes{Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Source: BrokerSecrets{Client: secretbroker.NewClient(sock)}, Logf: logs.logf, Now: f.clk.now,
		SecretUpstream: func(h string) *url.URL { mu.Lock(); asked = append(asked, h); mu.Unlock(); return upURL }})
	t.Cleanup(gw.Close)

	store := &runcreds.Store{DB: f.d.Owner, Now: f.clk.now}
	// startRun admits a run of workflow, which asks for the secret as its definition declares, and
	// returns its id and gateway token (with the secrets/<name> route its workflow's runs carry).
	startRun := func(workflow, container string) (string, string) {
		t.Helper()
		var run string
		if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
			VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', '/srv/src/billing') RETURNING id::text`, workflow).Scan(&run); err != nil {
			t.Fatal(err)
		}
		if _, err := broker.Evaluate(ctx, 1, secretbroker.Owner{RunID: run}, []secretbroker.Requested{{Name: name, Delivery: "proxy", Source: "workflow"}}); err != nil {
			t.Fatal(err)
		}
		root, _, err := store.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: run}, ContainerID: container})
		if err != nil {
			t.Fatal(err)
		}
		tok, _, err := store.MintGateway(ctx, root.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: container}, runcreds.GatewaySpec{Routes: []string{"secrets/" + name}})
		if err != nil {
			t.Fatal(err)
		}
		return run, tok.Reveal()
	}
	send := func(tok, method, path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, gw.URL+"/secrets/"+url.PathEscape(name)+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if strings.Contains(string(b), value) {
			t.Fatal("the value reached the run")
		}
		return resp.StatusCode, string(b)
	}

	askedHost := func(h string) bool { mu.Lock(); defer mu.Unlock(); return len(asked) > 0 && asked[0] == h }
	admin := &secretbroker.Admin{DB: f.d.Owner, Now: f.clk.now}
	p, err := admin.RegisterProxySecret(ctx, 1, "ann", secretbroker.ProxySecretSpec{Name: name, VaultItemID: item, Host: "api.billing.example.com",
		PathPrefix: "/v1/invoices", Methods: []string{"GET"}, HeaderName: "Authorization", HeaderScheme: "Bearer"})
	if err != nil {
		t.Fatal(err)
	}
	run, tok := startRun(wf, "c1")
	_, otherTok := startRun(wf2, "c2")

	// Registered, not granted: refused.
	if s, body := send(tok, "GET", "/v1/invoices/42"); s != 403 || !strings.Contains(body, "not granted") {
		t.Fatalf("before the grant: %d %s", s, body)
	}

	// The owner reviews and grants the workflow until a short expiry.
	a, err := admin.ProxySecretWorkflow(ctx, 1, p.CatalogID, wf)
	if err != nil {
		t.Fatal(err)
	}
	until := f.clk.now().Add(2 * time.Hour)
	a, err = admin.GrantProxySecret(ctx, 1, "ann", p.CatalogID, secretbroker.ProxySecretGrant{WorkflowID: wf, ExpiresAt: &until, ReviewDigest: a.ReviewDigest})
	if err != nil {
		t.Fatal(err)
	}
	// Granted, but the run's per-run approval is still pending: refused.
	if s, body := send(tok, "GET", "/v1/invoices/42"); s != 403 || !strings.Contains(body, "approval") {
		t.Fatalf("awaiting approval: %d %s", s, body)
	}
	var approval string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM secret_approvals WHERE run_id = $1`, run).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	if err := admin.DecideApproval(ctx, 1, "ann", approval, true); err != nil {
		t.Fatal(err)
	}

	// Allowed: within the rule's path and method.
	if s, body := send(tok, "GET", "/v1/invoices/42"); s != 200 || strings.Contains(body, value) {
		t.Fatalf("allowed: %d %s", s, body)
	}
	if got := upstream(); len(got) != 1 || got[0] != "GET /v1/invoices/42 Bearer "+value || !askedHost("api.billing.example.com") {
		t.Fatalf("upstream saw %d requests, or not the filled header at the rule's host", len(got))
	}
	// Denied by the rule: another method, outside the path prefix, a sibling prefix.
	for _, tc := range [][2]string{{"POST", "/v1/invoices/42"}, {"DELETE", "/v1/invoices"}, {"GET", "/v1/customers"}, {"GET", "/v1/invoices-admin"}, {"GET", "/"}} {
		if s, _ := send(tok, tc[0], tc[1]); s != 403 {
			t.Errorf("%s %s: %d, want 403", tc[0], tc[1], s)
		}
	}
	// Another workflow's run is not covered by this workflow's grant.
	if s, _ := send(otherTok, "GET", "/v1/invoices/42"); s != 403 {
		t.Fatalf("another workflow's run: %d", s)
	}
	if n := len(upstream()); n != 1 {
		t.Fatalf("%d denied requests reached the upstream", n-1)
	}

	// The exact revocation stops the very next request.
	if _, err := admin.RevokeProxySecretGrant(ctx, 1, "ann", p.CatalogID, a.GrantID); err != nil {
		t.Fatal(err)
	}
	if s, _ := send(tok, "GET", "/v1/invoices/42"); s != 403 {
		t.Fatalf("after revocation: %d", s)
	}
	if n := len(upstream()); n != 1 {
		t.Fatal("a request after revocation reached the upstream")
	}

	var dump string
	if err := f.d.Owner.QueryRow(ctx, `SELECT concat_ws(' ',
			(SELECT string_agg(row_to_json(x)::text, ' ') FROM secret_catalog x),
			(SELECT string_agg(row_to_json(x)::text, ' ') FROM secret_grants x),
			(SELECT string_agg(row_to_json(x)::text, ' ') FROM secret_events x),
			(SELECT string_agg(row_to_json(x)::text, ' ') FROM derived_credentials x),
			(SELECT string_agg(row_to_json(x)::text, ' ') FROM proxy_secret_workflow_access x),
			(SELECT string_agg(row_to_json(x)::text, ' ') FROM proxy_secret_policy x))`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dump, value) || strings.Contains(logs.String(), value) || strings.Contains(dump, tok) || strings.Contains(logs.String(), tok) {
		t.Fatal("a value or token reached a row or a log")
	}
}
