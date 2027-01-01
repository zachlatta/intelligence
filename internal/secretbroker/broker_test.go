package secretbroker

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/secretbox"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	d        dbtest.DB
	clk      *clock
	creds    *runcreds.Store // the server's, as owner
	admin    *Admin          // the server's browser-session routes, as owner
	b        *Broker         // as the broker's role
	vault    *fakeVault
	wf       string // account 1's workflow
	otherWF  string // another of account 1's workflows
	run      string // account 1's container run of wf on host-a, repo /srv/src/acme
	otherRun string // account 1's container run of otherWF on host-a, repo /srv/src/other
	acct2Run string // account 2's container run on host-a
}

func newKey(t *testing.T) *secretbox.Box {
	t.Helper()
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(k))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func setup(t *testing.T) fixture {
	t.Helper()
	d := dbtest.New(t)
	f := fixture{d: d, clk: &clock{t: time.Now().UTC()}, vault: newFakeVault(t)}
	f.creds = &runcreds.Store{DB: d.Owner, Now: f.clk.now}
	f.admin = &Admin{DB: d.Owner, Now: f.clk.now}
	exec := func(q string, dst *string, args ...any) {
		t.Helper()
		var err error
		if dst == nil {
			_, err = d.Owner.Exec(ctx, q, args...)
		} else {
			err = d.Owner.QueryRow(ctx, q, args...).Scan(dst)
		}
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, id := range []int64{1, 2} {
		exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES ($1::bigint, 'user' || $1::text, 'x', 'role_' || $1::text)`, nil, id)
	}
	exec(`SELECT setval(pg_get_serial_sequence('accounts', 'id'), 2)::text`, new(string))
	workflow := func(account int64) string {
		var wf string
		exec(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, &wf, account)
		exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, nil, wf, account)
		return wf
	}
	run := func(account int64, wf, repo string) string {
		var id string
		exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
			VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', $3) RETURNING id::text`, &id, account, wf, repo)
		return id
	}
	f.wf, f.otherWF = workflow(1), workflow(1)
	f.run = run(1, f.wf, "/srv/src/acme")
	f.otherRun = run(1, f.otherWF, "/srv/src/other")
	f.acct2Run = run(2, workflow(2), "/srv/src/acme")
	f.b = &Broker{DB: dbtest.SecretBroker(t, d), Static: f.vault.engine(t), Box: newKey(t), Now: f.clk.now}
	f.vault.item("item-api", "api-value-1", nil)
	f.vault.item("item-stripe", "stripe-value-1", nil)
	f.vault.item("item-apify", "apify-value-1", map[string]string{"TOKEN": "apify-field-value"})
	return f
}

// mint is a run credential for run's container c on host-a, as the host agent would get.
func (f fixture) mint(t *testing.T, account int64, run, container string) (string, runcreds.Credential) {
	t.Helper()
	tok, c, err := f.creds.Mint(ctx, runcreds.MintRequest{AccountID: account, Host: "host-a", Owner: runcreds.Owner{RunID: run}, ContainerID: container})
	if err != nil {
		t.Fatal(err)
	}
	return tok.Reveal(), c
}

func (f fixture) catalog(t *testing.T, account int64, e CatalogEntry) string {
	t.Helper()
	id, err := f.admin.CreateCatalog(ctx, account, "zach", e)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f fixture) grant(t *testing.T, account int64, g GrantSpec) string {
	t.Helper()
	id, err := f.admin.Grant(ctx, account, "zach", g)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f fixture) request(t *testing.T, account int64, run string, names ...string) []Decision {
	t.Helper()
	var reqs []Requested
	for _, n := range names {
		reqs = append(reqs, Requested{Name: n, Source: "workflow", Why: "tests need it"})
	}
	ds, err := f.b.Evaluate(ctx, account, Owner{RunID: run}, reqs)
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

func (f fixture) events(t *testing.T, kind string) int {
	t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit WHERE action = 'secret.' || $1::text`, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var apiKey = CatalogEntry{Name: "acme/API_KEY", VaultItemID: "item-api", DeliveryDefault: "exec_env", Sensitivity: "low"}

func TestFetchDeliversWhatWasRequestedAndGranted(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, apiKey)
	f.grant(t, 1, GrantSpec{Catalog: "acme/API_KEY", PrincipalKind: "account_default"})
	ds := f.request(t, 1, f.run, "acme/API_KEY")
	if len(ds) != 1 || ds[0].Status != "granted" || ds[0].Delivery != "exec_env" || ds[0].Approval != "none" {
		t.Fatalf("decisions %+v", ds)
	}
	tok, c := f.mint(t, 1, f.run, "c1")
	req := FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "acme/API_KEY"}
	l, err := f.b.Fetch(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if l.Value.Reveal() != "api-value-1" || l.Delivery != "exec_env" || l.CredentialID == "" {
		t.Fatalf("lease %+v", l)
	}
	if !l.ExpiresAt.Equal(f.clk.now().Truncate(time.Microsecond).Add(8 * time.Hour)) {
		t.Fatalf("lease ends %v, want 8 hours on", l.ExpiresAt)
	}
	// Once per run: the same lease again.
	l2, err := f.b.Fetch(ctx, req)
	if err != nil || l2.CredentialID != l.CredentialID {
		t.Fatalf("second fetch %v: %s vs %s", err, l2.CredentialID, l.CredentialID)
	}
	if f.events(t, "mint") != 2 || f.events(t, "fetch") != 2 { // the run credential's mint, the lease's
		t.Fatalf("mint %d fetch %d", f.events(t, "mint"), f.events(t, "fetch"))
	}
	var kind, delivery, ref, root string
	if err := f.d.Owner.QueryRow(ctx, `SELECT kind, delivery, upstream_ref, run_credential_id::text FROM derived_credentials WHERE id = $1`,
		l.CredentialID).Scan(&kind, &delivery, &ref, &root); err != nil {
		t.Fatal(err)
	}
	if kind != "vault_secret" || delivery != "exec_env" || root != c.ID {
		t.Fatalf("lease row %s %s %s", kind, delivery, root)
	}
	// No row anywhere holds the value or the token.
	for _, tbl := range []string{"secret_catalog", "secret_grants", "secret_requests", "secret_approvals", "secret_events", "audit", "derived_credentials", "run_credentials"} {
		for _, s := range []string{"api-value-1", tok} {
			var n int
			if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` x WHERE strpos(to_jsonb(x)::text, $1) > 0`, s).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				t.Fatalf("%s holds a value or token", tbl)
			}
		}
	}
	// The value is readable by nobody through SQL; the audit is, by its own account only.
	var n int
	if err := dbtest.Reader(t, f.d, "host-z").QueryRow(ctx, `SELECT count(*) FROM audit WHERE object_id = 'acme/API_KEY'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 { // host-z's reader is a new account: it reads none of account 1's rows
		t.Fatalf("another account read %d of account 1's events", n)
	}
}

func TestFetchRefusesWhatWasNotRequestedOrGranted(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, apiKey)
	f.catalog(t, 1, CatalogEntry{Name: "acme/OTHER", VaultItemID: "item-api", DeliveryDefault: "exec_env", Sensitivity: "low"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/OTHER", PrincipalKind: "account_default"})
	tok, _ := f.mint(t, 1, f.run, "c1")
	fetch := func(name string) error {
		_, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: name})
		return err
	}
	var denied *DeniedError
	// Granted to the account but not requested by the run: requested ∩ granted is empty.
	if err := fetch("acme/OTHER"); !errors.As(err, &denied) || !strings.Contains(err.Error(), "not requested") {
		t.Fatalf("unrequested: %v", err)
	}
	ds := f.request(t, 1, f.run, "acme/API_KEY", "acme/NOPE")
	if ds[0].Status != "ungranted" || ds[1].Status != "unknown" {
		t.Fatalf("decisions %+v", ds)
	}
	if err := fetch("acme/API_KEY"); !errors.As(err, &denied) || !strings.Contains(err.Error(), "not granted") {
		t.Fatalf("ungranted: %v", err)
	}
	if err := fetch("acme/NOPE"); !errors.As(err, &denied) || !strings.Contains(err.Error(), "not in the secret catalog") {
		t.Fatalf("unknown: %v", err)
	}
	if n := f.events(t, "deny"); n != 3 {
		t.Fatalf("deny events %d, want 3", n)
	}
	if f.vault.reads != 0 {
		t.Fatalf("the vault was read %d times for refused fetches", f.vault.reads)
	}
	// A request from the run's own repository file grants nothing either.
	if _, err := f.b.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{{Name: "acme/OTHER", Source: "repo"}}); err != nil {
		t.Fatal(err)
	}
	if err := fetch("acme/OTHER"); !errors.As(err, &denied) || !strings.Contains(err.Error(), "by proxy only") {
		t.Fatalf("a repository's request put a value in the container: %v", err)
	}
	// Its workflow's request does, with the same grant.
	f.request(t, 1, f.otherRun, "acme/OTHER")
	tok, _ = f.mint(t, 1, f.otherRun, "c2")
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c2", Name: "acme/OTHER"}); err != nil {
		t.Fatalf("requested and granted: %v", err)
	}
}

func TestFetchChecksTheRunCredential(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, apiKey)
	f.grant(t, 1, GrantSpec{Catalog: "acme/API_KEY", PrincipalKind: "account_default"})
	f.request(t, 1, f.run, "acme/API_KEY")
	tok, c := f.mint(t, 1, f.run, "c1")
	for _, req := range []FetchRequest{
		{RunToken: tok, Host: "host-b", ContainerID: "c1"},
		{RunToken: tok, Host: "host-a", ContainerID: "c2"},
		{RunToken: "irt_" + strings.Repeat("A", 43), Host: "host-a", ContainerID: "c1"},
		{RunToken: "not-a-token", Host: "host-a", ContainerID: "c1"},
	} {
		req.Name = "acme/API_KEY"
		if _, err := f.b.Fetch(ctx, req); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%s/%s: %v", req.Host, req.ContainerID, err)
		}
	}
	// Idle past its timeout: refused, though only the server's sweep revokes it.
	f.clk.add(runcreds.DefaultIdleTimeout + time.Second)
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "acme/API_KEY"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("idle: %v", err)
	}
	if err := f.creds.RevokeByID(ctx, 1, c.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "acme/API_KEY"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked: %v", err)
	}
}

func TestGrantsMatchTheirPrincipal(t *testing.T) {
	t.Parallel()
	f := setup(t)
	for _, n := range []string{"acme/WF", "acme/REPO", "acme/EXPIRED", "acme/REVOKED"} {
		e := apiKey
		e.Name = n
		f.catalog(t, 1, e)
	}
	f.grant(t, 1, GrantSpec{Catalog: "acme/WF", PrincipalKind: "workflow", Principal: f.wf})
	f.grant(t, 1, GrantSpec{Catalog: "acme/REPO", PrincipalKind: "repo", Principal: "acme"})
	soon := f.clk.now().Add(time.Minute)
	f.grant(t, 1, GrantSpec{Catalog: "acme/EXPIRED", PrincipalKind: "account_default", ExpiresAt: &soon})
	revoked := f.grant(t, 1, GrantSpec{Catalog: "acme/REVOKED", PrincipalKind: "account_default"})
	if err := f.admin.RevokeGrant(ctx, 1, "zach", revoked); err != nil {
		t.Fatal(err)
	}
	f.clk.add(2 * time.Minute)
	names := []string{"acme/WF", "acme/REPO", "acme/EXPIRED", "acme/REVOKED"}
	status := func(run string) string {
		var s []string
		for _, d := range f.request(t, 1, run, names...) {
			s = append(s, d.Status)
		}
		return strings.Join(s, " ")
	}
	if got := status(f.run); got != "granted granted ungranted ungranted" {
		t.Fatalf("the workflow's run in acme: %s", got)
	}
	if got := status(f.otherRun); got != "ungranted ungranted ungranted ungranted" {
		t.Fatalf("another workflow's run in another repository: %s", got)
	}
	// Another account's run with the same repository and names: nothing of account 1's.
	ds, err := f.b.Evaluate(ctx, 2, Owner{RunID: f.acct2Run}, []Requested{{Name: "acme/REPO", Source: "workflow"}})
	if err != nil || ds[0].Status != "unknown" {
		t.Fatalf("account 2: %+v %v", ds, err)
	}
	// And no account evaluates another's run.
	if _, err := f.b.Evaluate(ctx, 2, Owner{RunID: f.run}, []Requested{{Name: "acme/REPO", Source: "workflow"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("account 2 on account 1's run: %v", err)
	}
}

func TestPerRunApproval(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e := apiKey
	e.Sensitivity = "high" // per_run by default
	f.catalog(t, 1, e)
	f.grant(t, 1, GrantSpec{Catalog: "acme/API_KEY", PrincipalKind: "workflow", Principal: f.wf})
	ds := f.request(t, 1, f.run, "acme/API_KEY")
	if ds[0].Status != "awaiting_approval" || ds[0].ApprovalID == "" {
		t.Fatalf("decisions %+v", ds)
	}
	tok, _ := f.mint(t, 1, f.run, "c1")
	req := FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "acme/API_KEY"}
	var pending *PendingError
	if _, err := f.b.Fetch(ctx, req); !errors.As(err, &pending) || pending.ApprovalID != ds[0].ApprovalID || pending.Scope != "per_run" {
		t.Fatalf("before approval: %v", err)
	}
	if err := f.admin.DecideApproval(ctx, 2, "intruder", ds[0].ApprovalID, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account approved: %v", err)
	}
	if err := f.admin.DecideApproval(ctx, 1, "zach", ds[0].ApprovalID, true); err != nil {
		t.Fatal(err)
	}
	if l, err := f.b.Fetch(ctx, req); err != nil || l.Value.Reveal() != "api-value-1" {
		t.Fatalf("after approval: %v", err)
	}
	if ds := f.request(t, 1, f.run, "acme/API_KEY"); ds[0].Status != "granted" {
		t.Fatalf("re-evaluated: %+v", ds)
	}
	// Denied for another run: refused, and not asked again.
	f.grant(t, 1, GrantSpec{Catalog: "acme/API_KEY", PrincipalKind: "workflow", Principal: f.otherWF})
	ds = f.request(t, 1, f.otherRun, "acme/API_KEY")
	if err := f.admin.DecideApproval(ctx, 1, "zach", ds[0].ApprovalID, false); err != nil {
		t.Fatal(err)
	}
	tok2, _ := f.mint(t, 1, f.otherRun, "c9")
	var denied *DeniedError
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok2, Host: "host-a", ContainerID: "c9", Name: "acme/API_KEY"}); !errors.As(err, &denied) {
		t.Fatalf("denied: %v", err)
	}
	if ds := f.request(t, 1, f.otherRun, "acme/API_KEY"); ds[0].Status != "denied" {
		t.Fatalf("re-evaluated: %+v", ds)
	}
}

func TestPerUseApprovalForSpendSecrets(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, CatalogEntry{Name: "acme/APIFY_TOKEN", VaultItemID: "item-apify", Field: "TOKEN", DeliveryDefault: "exec_env", Sensitivity: "spend"})
	// A grant asking for none cannot lower a spend secret's per_use.
	f.grant(t, 1, GrantSpec{Catalog: "acme/APIFY_TOKEN", PrincipalKind: "account_default", Approval: "none"})
	if ds := f.request(t, 1, f.run, "acme/APIFY_TOKEN"); ds[0].Status != "per_use" || ds[0].Approval != "per_use" {
		t.Fatalf("decisions %+v", ds)
	}
	tok, _ := f.mint(t, 1, f.run, "c1")
	req := FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "acme/APIFY_TOKEN", Why: "scrape 3 pages", CostEstimate: "$0.10"}
	var pending *PendingError
	_, err := f.b.Fetch(ctx, req)
	if !errors.As(err, &pending) || pending.Scope != "per_use" {
		t.Fatalf("first use: %v", err)
	}
	first := pending.ApprovalID
	var why, cost string
	if err := f.d.Owner.QueryRow(ctx, `SELECT why, cost_estimate FROM secret_approvals WHERE id = $1`, first).Scan(&why, &cost); err != nil || why != req.Why || cost != req.CostEstimate {
		t.Fatalf("approval asks %q %q %v", why, cost, err)
	}
	if _, err := f.b.Fetch(ctx, req); !errors.As(err, &pending) || pending.ApprovalID != first {
		t.Fatalf("asked twice: %v", err)
	}
	if err := f.admin.DecideApproval(ctx, 1, "zach", first, true); err != nil {
		t.Fatal(err)
	}
	req.ApprovalID = first
	l, err := f.b.Fetch(ctx, req)
	if err != nil || l.Value.Reveal() != "apify-field-value" {
		t.Fatalf("approved use: %v", err)
	}
	var denied *DeniedError
	if _, err := f.b.Fetch(ctx, req); !errors.As(err, &denied) || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("approval used twice: %v", err)
	}
	req.ApprovalID = ""
	if _, err := f.b.Fetch(ctx, req); !errors.As(err, &pending) || pending.ApprovalID == first {
		t.Fatalf("next use: %v", err)
	}
	second := pending.ApprovalID
	if err := f.admin.DecideApproval(ctx, 1, "zach", second, false); err != nil {
		t.Fatal(err)
	}
	req.ApprovalID = second
	if _, err := f.b.Fetch(ctx, req); !errors.As(err, &denied) || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("denied use: %v", err)
	}
	// Each approved use is its own lease.
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials WHERE kind = 'vault_secret'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("leases %d %v", n, err)
	}
}

var stripe = CatalogEntry{Name: "billing/STRIPE_RO_KEY", VaultItemID: "item-stripe", Sensitivity: "low",
	ProxyRule: json.RawMessage(`{"host":"api.stripe.com","methods":["GET"],"header":"Authorization: Bearer {{value}}"}`)}

func TestProxySecretsGoOnlyToTheGateway(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, stripe)
	f.grant(t, 1, GrantSpec{Catalog: stripe.Name, PrincipalKind: "repo", Principal: "/srv/src/acme"})
	// The run asks for it in its env; the catalog's proxy default wins.
	ds, err := f.b.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{{Name: stripe.Name, Source: "repo", Delivery: "exec_env"}})
	if err != nil || ds[0].Status != "granted" || ds[0].Delivery != "proxy" {
		t.Fatalf("decisions %+v %v", ds, err)
	}
	tok, _ := f.mint(t, 1, f.run, "c1")
	var denied *DeniedError
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: stripe.Name}); !errors.As(err, &denied) || !strings.Contains(err.Error(), "proxy only") {
		t.Fatalf("container fetch of a proxy secret: %v", err)
	}
	gw, _, err := f.creds.MintGateway(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"},
		runcreds.GatewaySpec{Providers: []string{"claude"}, Routes: []string{"secrets/" + stripe.Name}})
	if err != nil {
		t.Fatal(err)
	}
	l, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: gw.Reveal(), Host: "host-a", Name: stripe.Name})
	if err != nil {
		t.Fatal(err)
	}
	var rule ProxyRule
	if err := json.Unmarshal(l.ProxyRule, &rule); err != nil || rule.Host != "api.stripe.com" || l.Value.Reveal() != "stripe-value-1" || l.Delivery != "proxy" {
		t.Fatalf("proxy lease %+v %v", rule, err)
	}
	if _, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: gw.Reveal(), Host: "host-b", Name: stripe.Name}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("from another host: %v", err)
	}
	// A gateway token without the route gets nothing.
	other, _, err := f.creds.MintGateway(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, runcreds.GatewaySpec{Providers: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: other.Reveal(), Host: "host-a", Name: stripe.Name}); !errors.As(err, &denied) {
		t.Fatalf("without the route: %v", err)
	}
	// A host-scoped gateway token has no run, so no grants.
	host, _, err := f.creds.MintHostGateway(ctx, 1, "host-a", runcreds.GatewaySpec{Routes: []string{"secrets"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: host.Reveal(), Host: "host-a", Name: stripe.Name}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("host-scoped token: %v", err)
	}
	// An exec_env secret is not the gateway's.
	f.catalog(t, 1, apiKey)
	f.grant(t, 1, GrantSpec{Catalog: apiKey.Name, PrincipalKind: "account_default"})
	f.request(t, 1, f.run, apiKey.Name)
	all, _, err := f.creds.MintGateway(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, runcreds.GatewaySpec{Routes: []string{"secrets"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: all.Reveal(), Host: "host-a", Name: apiKey.Name}); !errors.As(err, &denied) {
		t.Fatalf("exec_env secret to the gateway: %v", err)
	}
}

func TestRevokingTheRunCredentialRevokesItsLeases(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, apiKey)
	f.catalog(t, 1, stripe)
	f.grant(t, 1, GrantSpec{Catalog: apiKey.Name, PrincipalKind: "account_default"})
	f.grant(t, 1, GrantSpec{Catalog: stripe.Name, PrincipalKind: "account_default"})
	f.request(t, 1, f.run, apiKey.Name, stripe.Name)
	tok, c := f.mint(t, 1, f.run, "c1")
	env, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: apiKey.Name})
	if err != nil {
		t.Fatal(err)
	}
	gw, _, err := f.creds.MintGateway(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, runcreds.GatewaySpec{Routes: []string{"secrets"}})
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: gw.Reveal(), Host: "host-a", Name: stripe.Name})
	if err != nil {
		t.Fatal(err)
	}
	// The container exits: the host agent revokes its root, the database cascades, the broker
	// finishes each lease.
	if err := f.creds.Revoke(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, "container_exit"); err != nil {
		t.Fatal(err)
	}
	n, err := f.b.Sweep(ctx)
	if err != nil || n != 2 {
		t.Fatalf("swept %d, %v", n, err)
	}
	result := func(id string) string {
		var r string
		if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE id = $1 AND revoked_at IS NOT NULL`, id).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if result(env.CredentialID) != "exposed" || result(proxy.CredentialID) != "ok" {
		t.Fatalf("results %s %s", result(env.CredentialID), result(proxy.CredentialID))
	}
	// one for each lease, and one for the root its host revoked
	if f.events(t, "revoke") != 3 || f.events(t, "expose") != 1 {
		t.Fatalf("revoke %d expose %d", f.events(t, "revoke"), f.events(t, "expose"))
	}
	var detail, name string
	if err := f.d.Owner.QueryRow(ctx, `SELECT data->>'detail', object_id FROM audit WHERE action = 'secret.expose'`).Scan(&detail, &name); err != nil || name != apiKey.Name {
		t.Fatalf("expose event %q %q %v", detail, name, err)
	}
	if n, err := f.b.Sweep(ctx); err != nil || n != 0 {
		t.Fatalf("swept again: %d %v", n, err)
	}
	_ = c
}

func TestLeasesEndAtTheirExpiry(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e := apiKey
	e.MaxLeaseSeconds = 600
	f.catalog(t, 1, e)
	f.grant(t, 1, GrantSpec{Catalog: e.Name, PrincipalKind: "account_default"})
	f.request(t, 1, f.run, e.Name)
	tok, _ := f.mint(t, 1, f.run, "c1")
	req := FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: e.Name}
	l, err := f.b.Fetch(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	f.clk.add(11 * time.Minute)
	// The root is still live (the host agent heartbeats it); its lease is not.
	if _, err := f.creds.Heartbeat(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}); err != nil {
		t.Fatal(err)
	}
	if n, err := f.b.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("swept %d %v", n, err)
	}
	var detail string
	if err := f.d.Owner.QueryRow(ctx, `SELECT data->>'detail' FROM audit WHERE action = 'secret.revoke'`).Scan(&detail); err != nil || detail != "lease expired" {
		t.Fatalf("revoke detail %q %v", detail, err)
	}
	l2, err := f.b.Fetch(ctx, req)
	if err != nil || l2.CredentialID == l.CredentialID {
		t.Fatalf("a new lease after expiry: %v", err)
	}
}

func TestRunWatchesRevocations(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, apiKey)
	f.grant(t, 1, GrantSpec{Catalog: apiKey.Name, PrincipalKind: "account_default"})
	f.request(t, 1, f.run, apiKey.Name)
	tok, c := f.mint(t, 1, f.run, "c1")
	l, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: apiKey.Name})
	if err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); f.b.Run(run, time.Hour, t.Logf) }()
	t.Cleanup(func() { stop(); <-done })
	time.Sleep(100 * time.Millisecond) // listening
	if err := f.creds.RevokeByID(ctx, 1, c.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var r string
		if err := f.d.Owner.QueryRow(ctx, `SELECT revoke_result FROM derived_credentials WHERE id = $1`, l.CredentialID).Scan(&r); err != nil {
			t.Fatal(err)
		}
		if r == "exposed" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not finished on NOTIFY: %q", r)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRootsAreSealedWithTheBrokersKey(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if err := f.b.PutRoot(ctx, 1, "github_app_key", []byte("root-material")); err != nil {
		t.Fatal(err)
	}
	v, err := f.b.Root(ctx, 1, "github_app_key")
	if err != nil || v.Reveal() != "root-material" {
		t.Fatalf("root %v", err)
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_broker_roots WHERE position(convert_to('root-material', 'UTF8') IN sealed) > 0`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("plaintext stored: %d %v", n, err)
	}
	// Copied to another name, or opened with another key (the server's), it does not open.
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO secret_broker_roots (account_id, name, sealed) SELECT 1, 'pdw_issuer', sealed FROM secret_broker_roots WHERE name = 'github_app_key'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Root(ctx, 1, "pdw_issuer"); err == nil {
		t.Fatal("a copied ciphertext opened")
	}
	other := &Broker{DB: f.b.DB, Box: newKey(t)}
	if _, err := other.Root(ctx, 1, "github_app_key"); err == nil {
		t.Fatal("another key opened it")
	}
	if _, err := f.b.Root(ctx, 2, "github_app_key"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account's root: %v", err)
	}
}

func TestAdminRefusesValuesAndBadEntries(t *testing.T) {
	t.Parallel()
	f := setup(t)
	token := "irt_" + strings.Repeat("B", 43)
	var bad *InputError
	for _, e := range []CatalogEntry{
		{Name: "acme/X", VaultItemID: "item", DeliveryDefault: "exec_env", Notes: "the key is " + token},
		{Name: "acme/X", VaultItemID: token, DeliveryDefault: "exec_env"},
		{Name: "acme/X", VaultItemID: "item"}, // proxy without a rule
		{Name: "acme/X", VaultItemID: "item", ProxyRule: json.RawMessage(`{"host":"api.example.com","header":"Authorization: Bearer abc"}`)},
		{Name: "acme/X", VaultItemID: "item", ProxyRule: json.RawMessage(`{"host":"https://api.example.com","header":"X: {{value}}"}`)},
		{Name: "acme/X", VaultItemID: "item", ProxyRule: json.RawMessage(`{"host":"api.example.com","header":"X: {{value}}","value":"v"}`)},
		{Name: "acme/X", VaultItemID: "item", DeliveryDefault: "exec_env", Sensitivity: "huge"},
		{Name: "acme/X", VaultItemID: "item", DeliveryDefault: "exec_env", MaxLeaseSeconds: 25 * 3600},
		{Name: "../X", VaultItemID: "item", DeliveryDefault: "exec_env"},
		{Name: "acme/X", DeliveryDefault: "exec_env"},
	} {
		if _, err := f.admin.CreateCatalog(ctx, 1, "zach", e); !errors.As(err, &bad) {
			t.Errorf("%+v: %v", e, err)
		}
	}
	f.catalog(t, 1, apiKey)
	if _, err := f.admin.CreateCatalog(ctx, 1, "zach", apiKey); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	f.grant(t, 1, GrantSpec{Catalog: apiKey.Name, PrincipalKind: "repo", Principal: "acme"})
	if _, err := f.admin.Grant(ctx, 1, "zach", GrantSpec{Catalog: apiKey.Name, PrincipalKind: "repo", Principal: "acme"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate grant: %v", err)
	}
	if _, err := f.admin.Grant(ctx, 2, "intruder", GrantSpec{Catalog: apiKey.Name, PrincipalKind: "account_default"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("grant of another account's entry: %v", err)
	}
	for _, g := range []GrantSpec{
		{Catalog: apiKey.Name, PrincipalKind: "workflow", Principal: "not-a-uuid"},
		{Catalog: apiKey.Name, PrincipalKind: "account_default", Principal: "x"},
		{Catalog: apiKey.Name, PrincipalKind: "team_role", Principal: "x"},
		{Catalog: apiKey.Name, PrincipalKind: "repo", Principal: token},
	} {
		if _, err := f.admin.Grant(ctx, 1, "zach", g); !errors.As(err, &bad) {
			t.Errorf("%+v: %v", g, err)
		}
	}
}
