package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// Every value in these tests is made up: a synthetic bw serve, a throwaway database, a loopback
// upstream.

// TestProxySecretsAreDecidedOnEveryRequest: the gateway keeps no catalog proxy value between
// requests. Each /secrets/ request asks the broker, so a refusal, a broker failure or an ended
// lease stops the next request at once, warm or not; the /git/ route keeps its cache.
func TestProxySecretsAreDecidedOnEveryRequest(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Now().UTC().Truncate(time.Second)}
	h, toks := newSecretHarness(t, nil, [][]string{{"secrets", "git"}}, func(s *SecretRoutes) { s.Now = clk.now })
	tok := toks[0]
	set := func(name string, mut func(*Secret), err error) {
		h.source.mu.Lock()
		defer h.source.mu.Unlock()
		if mut != nil {
			s := h.source.values[name]
			mut(&s)
			h.source.values[name] = s
		}
		h.source.err = err
	}
	// A 60-second lease: well past any early-refresh margin.
	set("secret/billing/ANY", func(s *Secret) { s.expiresAt = clk.now().Add(time.Minute) }, nil)
	get := func() (int, string) {
		resp, body := h.do(t, "GET", "", "/secrets/billing%2FANY/v1", tok, nil)
		return resp.StatusCode, body
	}
	for range 3 {
		if s, body := get(); s != 200 {
			t.Fatalf("granted: %d %s", s, body)
		}
	}
	if n := len(h.source.requests()); n != 3 {
		t.Fatalf("the broker was asked %d times for 3 requests", n)
	}
	upstream := len(h.upstreamSaw())
	for _, tc := range []struct {
		err    error
		status int
	}{
		{&secretbroker.DeniedError{Reason: "billing/ANY is not granted to this run's workflow, repository or account"}, 403},
		{&secretbroker.PendingError{ApprovalID: "00000000-0000-4000-8000-00000000aaaa", Scope: "per_run"}, 403},
		{secretbroker.ErrUnauthorized, 401},
		{errors.New("dial unix: connection refused"), 503},
	} {
		set("", nil, tc.err)
		if s, _ := get(); s != tc.status {
			t.Errorf("%v: %d, want %d", tc.err, s, tc.status)
		}
	}
	if n := len(h.upstreamSaw()); n != upstream {
		t.Fatalf("%d requests reached the upstream without the broker's say", n-upstream)
	}
	// A lease the broker says has ended (at the gateway's own clock) is not used.
	set("secret/billing/ANY", func(s *Secret) { s.expiresAt = clk.now() }, nil)
	if s, _ := get(); s != 503 {
		t.Fatalf("an ended lease: %d", s)
	}
	if n := len(h.upstreamSaw()); n != upstream {
		t.Fatal("an ended lease reached the upstream")
	}
	// GitHub tokens are still cached as before.
	for range 2 {
		if resp, _ := h.do(t, "GET", "", "/git/acme/widgets.git/info/refs?service=git-upload-pack", tok, nil); resp.StatusCode != 200 {
			t.Fatalf("git fetch: %d", resp.StatusCode)
		}
	}
	git := 0
	for _, r := range h.source.requests() {
		if r.Kind == SecretGit {
			git++
		}
	}
	if git != 1 {
		t.Fatalf("the broker was asked %d times for a cached GitHub token", git)
	}
}

// fakeBW is a synthetic bw serve: one account, unlocked, with one login item of a made-up value.
func fakeBW(t *testing.T, items map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		ok := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data}) }
		switch {
		case r.URL.Path == "/status":
			ok(map[string]any{"template": map[string]any{"userEmail": "broker@example.com", "status": "unlocked"}})
		case r.URL.Path == "/sync":
			ok(map[string]any{"object": "message"})
		case strings.HasPrefix(r.URL.Path, "/object/item/"):
			v, found := items[strings.TrimPrefix(r.URL.Path, "/object/item/")]
			if !found {
				w.WriteHeader(404)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "message": "Not found."})
				return
			}
			ok(map[string]any{"collectionIds": []string{}, "login": map[string]any{"password": v}})
		default:
			w.WriteHeader(404)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "message": "Not found."})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// composed is the gateway's /secrets/ route in front of the real secret broker (its restricted
// role, over its Unix socket, a VaultEngine on a synthetic bw serve) and the real gateway-token
// verifier, on one fixture clock, with a loopback upstream that echoes what it was sent.
type composed struct {
	f        dbFixture
	admin    *secretbroker.Admin
	broker   *secretbroker.Broker
	brokerSv *http.Server
	gw       *httptest.Server
	value    string
	upstream atomic.Int64
	store    *runcreds.Store
}

const composedName = "billing/API_KEY"

func newComposed(t *testing.T, e secretbroker.CatalogEntry) *composed {
	t.Helper()
	c := &composed{f: newDBFixture(t), value: newAccessToken(t)}
	ctx := context.Background()
	c.store = &runcreds.Store{DB: c.f.d.Owner, Now: c.f.clk.now}
	c.admin = &secretbroker.Admin{DB: c.f.d.Owner, Now: c.f.clk.now}
	engine, err := secretbroker.NewVaultEngine(secretbroker.VaultConfig{URL: fakeBW(t, map[string]string{"item-1": c.value}).URL,
		Account: "broker@example.com", Password: "unlock-me"})
	if err != nil {
		t.Fatal(err)
	}
	c.broker = &secretbroker.Broker{DB: dbtest.SecretBroker(t, c.f.d), Static: engine, Box: c.f.box, Now: c.f.clk.now}
	sock := filepath.Join(t.TempDir(), "b.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	c.brokerSv = &http.Server{Handler: secretbroker.Handler(c.broker, "test"), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = c.brokerSv.Serve(ln) }()
	t.Cleanup(func() { _ = c.brokerSv.Close() })

	e.Name, e.VaultItemID = composedName, "item-1"
	e.ProxyRule = json.RawMessage(`{"host":"api.example.com","path_prefix":"/v1","methods":["GET"],"header":"Authorization: Bearer {{value}}"}`)
	if _, err := c.admin.CreateCatalog(ctx, 1, "owner", e); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ('00000000-0000-4000-8000-0000000000e1', 1, 'task', 1, now(), now())`,
		`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ('00000000-0000-4000-8000-0000000000e1', 1, 1, '{"steps":[]}'::jsonb, now())`,
	} {
		if _, err := c.f.d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.upstream.Add(1)
		_, _ = io.WriteString(w, "echo "+r.Header.Get("Authorization")) // a careless API echoing its credential
	}))
	t.Cleanup(up.Close)
	upURL, _ := url.Parse(up.URL)
	pool := c.f.pool(t)
	verifier := &gatewayauth.Verifier{DB: pool, Now: c.f.clk.now}
	runUntilCleanup(t, func(ctx context.Context) { _ = verifier.Run(ctx) })
	c.gw = httptest.NewServer(&SecretRoutes{Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Source: BrokerSecrets{Client: secretbroker.NewClient(sock)}, Logf: t.Logf, Now: c.f.clk.now,
		SecretUpstream: func(string) *url.URL { return upURL }})
	t.Cleanup(c.gw.Close)
	return c
}

// run admits a run that asks for the secret, and returns its gateway token.
func (c *composed) run(t *testing.T, container string) (run, tok string) {
	t.Helper()
	ctx := context.Background()
	if err := c.f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
		VALUES (1, '00000000-0000-4000-8000-0000000000e1', 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', '/srv/src/widgets') RETURNING id::text`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if _, err := c.broker.Evaluate(ctx, 1, secretbroker.Owner{RunID: run},
		[]secretbroker.Requested{{Name: composedName, Delivery: "proxy", Source: "workflow"}}); err != nil {
		t.Fatal(err)
	}
	root, _, err := c.store.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: run}, ContainerID: container})
	if err != nil {
		t.Fatal(err)
	}
	gw, _, err := c.store.MintGateway(ctx, root.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: container},
		runcreds.GatewaySpec{Routes: []string{"secrets/" + composedName}})
	if err != nil {
		t.Fatal(err)
	}
	return run, gw.Reveal()
}

func (c *composed) grant(t *testing.T, g secretbroker.GrantSpec) (string, time.Time) {
	t.Helper()
	g.Catalog = composedName
	if g.PrincipalKind == "" {
		g.PrincipalKind = "account_default"
	}
	id, err := c.admin.Grant(context.Background(), 1, "owner", g)
	if err != nil {
		t.Fatal(err)
	}
	var at *time.Time
	if err := c.f.d.Owner.QueryRow(context.Background(), `SELECT expires_at FROM secret_grants WHERE id = $1::uuid`, id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if at == nil {
		return id, time.Time{}
	}
	return id, *at
}

func (c *composed) revoke(t *testing.T, id string) {
	t.Helper()
	if err := c.admin.RevokeGrant(context.Background(), 1, "owner", id); err != nil {
		t.Fatal(err)
	}
}

func (c *composed) setClock(at time.Time) {
	c.f.clk.mu.Lock()
	defer c.f.clk.mu.Unlock()
	c.f.clk.t = at
}

// get sends GET /secrets/<name>/v1/charges as the run's relay would, and checks the value never
// came back.
func (c *composed) get(t *testing.T, tok string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", c.gw.URL+"/secrets/"+url.PathEscape(composedName)+"/v1/charges", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(b), c.value) {
		t.Fatal("the value reached the container")
	}
	return resp.StatusCode, string(b)
}

// liveLeasesPast counts live vault_secret leases ending after at.
func (c *composed) liveLeasesPast(t *testing.T, at time.Time) int {
	t.Helper()
	var n int
	if err := c.f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM derived_credentials
		WHERE kind = 'vault_secret' AND revoked_at IS NULL AND expires_at > $1`, at).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (c *composed) leaseBoundTo(t *testing.T, at time.Time) bool {
	t.Helper()
	var n int
	if err := c.f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM derived_credentials
		WHERE kind = 'vault_secret' AND revoked_at IS NULL AND expires_at = $1`, at).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func expiresIn(c *composed, d time.Duration) *time.Time {
	at := c.f.clk.now().Add(d)
	return &at
}

// TestComposedSoleGrantRevocationStopsTheNextRequest: with a warm gateway and a live lease (60 or
// 20 seconds), the request right after the sole grant's revocation is refused.
func TestComposedSoleGrantRevocationStopsTheNextRequest(t *testing.T) {
	t.Parallel()
	for _, lease := range []int64{60, 20} {
		c := newComposed(t, secretbroker.CatalogEntry{Sensitivity: "low", MaxLeaseSeconds: lease})
		g, _ := c.grant(t, secretbroker.GrantSpec{})
		_, tok := c.run(t, "c1")
		for range 2 {
			if s, body := c.get(t, tok); s != 200 || !strings.Contains(body, "echo Bearer ") {
				t.Fatalf("lease %ds: granted: %d %s", lease, s, body)
			}
		}
		served := c.upstream.Load()
		c.revoke(t, g)
		if s, body := c.get(t, tok); s != 403 {
			t.Fatalf("lease %ds: right after the sole grant's revocation: %d %s", lease, s, body)
		}
		if c.upstream.Load() != served {
			t.Fatalf("lease %ds: the upstream was reached after the revocation", lease)
		}
	}
}

// TestComposedGrantDeadlineIsExact: a 15-second grant, and a fresh 15-second grant replacing a
// longer one, each let a request through until their deadline and not at it; the lease is bound
// to the shorter grant and none outlives it.
func TestComposedGrantDeadlineIsExact(t *testing.T) {
	t.Parallel()
	for _, replace := range []bool{false, true} {
		c := newComposed(t, secretbroker.CatalogEntry{Sensitivity: "low", MaxLeaseSeconds: 60})
		_, tok := c.run(t, "c1")
		if replace {
			long, _ := c.grant(t, secretbroker.GrantSpec{ExpiresAt: expiresIn(c, time.Hour)})
			if s, _ := c.get(t, tok); s != 200 {
				t.Fatalf("under the long grant: %d", s)
			}
			c.f.clk.add(5 * time.Second)
			c.revoke(t, long)
		}
		_, deadline := c.grant(t, secretbroker.GrantSpec{ExpiresAt: expiresIn(c, 15*time.Second)})
		if s, body := c.get(t, tok); s != 200 {
			t.Fatalf("replace %v: under the 15-second grant: %d %s", replace, s, body)
		}
		if !c.leaseBoundTo(t, deadline) || c.liveLeasesPast(t, deadline) != 0 {
			t.Fatalf("replace %v: no lease bound to the shorter grant, or one outliving it", replace)
		}
		c.setClock(deadline.Add(-time.Second))
		if s, _ := c.get(t, tok); s != 200 {
			t.Fatalf("replace %v: a second before the deadline: %d", replace, s)
		}
		c.setClock(deadline)
		if s, body := c.get(t, tok); s != 403 {
			t.Fatalf("replace %v: at the deadline exactly: %d %s", replace, s, body)
		}
	}
}

// TestComposedRunPoliciesAreIndependent: two admitted runs with per_run decisions: one approved,
// one not, each decided on its own, and a broker that stops answering fails every request closed.
func TestComposedRunPoliciesAreIndependent(t *testing.T) {
	t.Parallel()
	c := newComposed(t, secretbroker.CatalogEntry{Sensitivity: "high"}) // per_run
	c.grant(t, secretbroker.GrantSpec{})
	runA, tokA := c.run(t, "c1")
	runB, tokB := c.run(t, "c2")
	approval := func(run string) string {
		var id string
		if err := c.f.d.Owner.QueryRow(context.Background(), `SELECT id::text FROM secret_approvals WHERE run_id = $1::uuid`, run).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	if err := c.admin.DecideApproval(context.Background(), 1, "owner", approval(runA), true); err != nil {
		t.Fatal(err)
	}
	if s, _ := c.get(t, tokA); s != 200 {
		t.Fatalf("approved run: %d", s)
	}
	if s, body := c.get(t, tokB); s != 403 || !strings.Contains(body, errApprovalPending) {
		t.Fatalf("undecided run: %d %s", s, body)
	}
	if err := c.admin.DecideApproval(context.Background(), 1, "owner", approval(runB), false); err != nil {
		t.Fatal(err)
	}
	if s, _ := c.get(t, tokB); s != 403 {
		t.Fatalf("denied run: %d", s)
	}
	if s, _ := c.get(t, tokA); s != 200 {
		t.Fatalf("approved run after the other's denial: %d", s)
	}
	// The broker goes away: refused, though the gateway served this run a moment ago.
	served := c.upstream.Load()
	_ = c.brokerSv.Close()
	if s, _ := c.get(t, tokA); s != 503 {
		t.Fatalf("broker down: %d", s)
	}
	if c.upstream.Load() != served {
		t.Fatal("the upstream was reached with the broker down")
	}
}

// TestProxyLeaseIsCheckedWhenTheBrokerAnswers: the gateway's clock is read again once the broker
// answers. A lease that ended while the broker was answering (a slow answer), at its deadline
// exactly or past it, is refused and nothing goes upstream; one that still has time is used.
// /git/ and /pdw/ are as before.
func TestProxyLeaseIsCheckedWhenTheBrokerAnswers(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Now().UTC().Truncate(time.Second)}
	h, toks := newSecretHarness(t, nil, [][]string{{"secrets", "git", "pdw"}}, func(s *SecretRoutes) { s.Now = clk.now })
	tok := toks[0]
	for _, tc := range []struct {
		name    string
		advance time.Duration // how far the clock moves while the broker answers a 15-second lease
		status  int
	}{
		{"still live", 15*time.Second - time.Nanosecond, 200},
		{"ends at the deadline exactly", 15 * time.Second, 503},
		{"ended past it", 16 * time.Second, 503},
	} {
		expires := clk.now().Add(15 * time.Second)
		h.source.mu.Lock()
		s := h.source.values["secret/billing/ANY"]
		s.expiresAt = expires
		h.source.values["secret/billing/ANY"] = s
		h.source.during = func() { clk.add(tc.advance) }
		h.source.mu.Unlock()
		before := len(h.upstreamSaw())
		resp, body := h.do(t, "GET", "", "/secrets/billing%2FANY/v1", tok, nil)
		if resp.StatusCode != tc.status {
			t.Fatalf("%s: %d %s", tc.name, resp.StatusCode, body)
		}
		if reached := len(h.upstreamSaw()) - before; (tc.status == 200) != (reached == 1) {
			t.Fatalf("%s: %d requests reached the upstream", tc.name, reached)
		}
	}
	// The same slow answers for /git/ and /pdw/ change nothing: their tokens have no gateway-side
	// lease check, as before.
	h.source.mu.Lock()
	for _, k := range []string{"git/acme/widgets", "pdw"} {
		s := h.source.values[k]
		s.expiresAt = clk.now().Add(15 * time.Second)
		h.source.values[k] = s
	}
	h.source.during = func() { clk.add(15 * time.Second) }
	h.source.mu.Unlock()
	if resp, _ := h.do(t, "GET", "", "/git/acme/widgets.git/info/refs?service=git-upload-pack", tok, nil); resp.StatusCode != 200 {
		t.Fatalf("git: %d", resp.StatusCode)
	}
	if resp, _ := h.do(t, "GET", "", "/pdw/api/tools", tok, nil); resp.StatusCode != 200 {
		t.Fatalf("pdw: %d", resp.StatusCode)
	}
}
