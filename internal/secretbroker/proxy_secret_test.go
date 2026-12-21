package secretbroker

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// Every value here is made up: a synthetic item id, a throwaway database.

// synthKey is a made-up string shaped like an API key (24 letters and digits, no separators),
// built at run time so no key-shaped literal sits in the source.
var synthKey = strings.Repeat("Ab3", 8)

const proxyItem = "4f1c2b8e-1d2a-4c3b-9e8f-0a1b2c3d4e5f"

func proxySpec() ProxySecretSpec {
	return ProxySecretSpec{Name: "acme/BILLING_API", VaultItemID: proxyItem, Host: "api.billing.example.com",
		PathPrefix: "/v1/invoices", Methods: []string{"GET"}, HeaderName: "Authorization", HeaderScheme: "Bearer"}
}

// declare makes account 1's workflow wf a V2 workflow whose runs request secrets, with a project
// (nil: an agent picks one per run).
func (f fixture) declare(t *testing.T, wf string, project map[string]any, secrets ...string) {
	t.Helper()
	def := map[string]any{"runtime": "v2", "steps": []any{}, "secrets": secrets}
	if project != nil {
		def["project"] = project
	}
	b, _ := json.Marshal(def)
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_versions SET definition = $2::jsonb WHERE workflow_id = $1`, wf, string(b)); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) proxyAccess(t *testing.T, account int64, catalog, wf string) WorkflowProxySecretAccess {
	t.Helper()
	a, err := f.admin.ProxySecretWorkflow(ctx, account, catalog, wf)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (f fixture) proxyGrant(t *testing.T, catalog, wf string, until time.Time, approval string) (WorkflowProxySecretAccess, error) {
	t.Helper()
	digest := f.proxyAccess(t, 1, catalog, wf).ReviewDigest
	return f.admin.GrantProxySecret(ctx, 1, "zach", catalog, ProxySecretGrant{WorkflowID: wf, ExpiresAt: &until, Approval: approval, ReviewDigest: digest})
}

// An entry registered from the owner page takes safe defaults: proxy only, high sensitivity,
// approved once per run, an hour's lease, the header template built from a name and a fixed scheme
// around the value alone; and the policy view calls it eligible.
func TestRegisterProxySecretSafeDefaults(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec())
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "acme/BILLING_API" || p.DeliveryDefault != "proxy" || p.Sensitivity != "high" || p.Approval != "per_run" ||
		p.MaxLeaseSeconds != 3600 || p.Field != "password" || p.Host != "api.billing.example.com" || p.PathPrefix != "/v1/invoices" ||
		len(p.Methods) != 1 || p.Methods[0] != "GET" || p.HeaderTemplate != "Authorization: Bearer {{value}}" || !p.Eligible || p.IneligibleReason != "" {
		t.Fatalf("registered: %+v", p)
	}
	var engine, kind, notes string
	if err := f.d.Owner.QueryRow(ctx, `SELECT engine, kind, notes FROM secret_catalog WHERE id = $1::uuid`, p.CatalogID).Scan(&engine, &kind, &notes); err != nil ||
		engine != "static" || kind != "static_api_key" || notes != "" {
		t.Fatalf("row: %s %s %q %v", engine, kind, notes, err)
	}
	// A raw value and an arbitrary header both have a template: the scheme list and X-Api-Key.
	s := proxySpec()
	s.Name, s.HeaderName, s.HeaderScheme, s.Sensitivity, s.Methods = "acme/SEARCH_KEY", "x-api-key", "", "spend", []string{"post", "GET", "GET"}
	p, err = f.admin.RegisterProxySecret(ctx, 1, "zach", s)
	if err != nil {
		t.Fatal(err)
	}
	if p.HeaderTemplate != "X-Api-Key: {{value}}" || p.Approval != "per_use" || strings.Join(p.Methods, ",") != "GET,POST" || !p.Eligible {
		t.Fatalf("spend: %+v", p)
	}
	// The same name again is a conflict, and changes nothing.
	if _, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec()); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	// Another account may use the same name: catalogs are per account.
	if _, err := f.admin.RegisterProxySecret(ctx, 2, "user2", proxySpec()); err != nil {
		t.Fatalf("account 2: %v", err)
	}
}

// Registration refuses anything broad or anything that is not metadata, and its refusals never
// repeat what was sent.
func TestRegisterProxySecretRefusals(t *testing.T) {
	t.Parallel()
	f := setup(t)
	const marker = "synthetic-marker-7a7a"
	for _, tc := range []struct {
		name string
		mut  func(*ProxySecretSpec)
	}{
		{"item is not a uuid", func(s *ProxySecretSpec) { s.VaultItemID = "item-" + marker }},
		{"no host", func(s *ProxySecretSpec) { s.Host = "" }},
		{"wildcard host", func(s *ProxySecretSpec) { s.Host = "*.example.com" }},
		{"ip host", func(s *ProxySecretSpec) { s.Host = "192.0.2.10" }},
		{"single label", func(s *ProxySecretSpec) { s.Host = "billing" }},
		{"local host", func(s *ProxySecretSpec) { s.Host = "printer.local" }},
		{"host with a port", func(s *ProxySecretSpec) { s.Host = "api.example.com:8443" }},
		{"host with a marker", func(s *ProxySecretSpec) { s.Host = marker + ".example.com/x" }},
		{"no path", func(s *ProxySecretSpec) { s.PathPrefix = "" }},
		{"root path", func(s *ProxySecretSpec) { s.PathPrefix = "/" }},
		{"dot segment", func(s *ProxySecretSpec) { s.PathPrefix = "/v1/../admin" }},
		{"query in path", func(s *ProxySecretSpec) { s.PathPrefix = "/v1?key=" + marker }},
		{"no methods", func(s *ProxySecretSpec) { s.Methods = nil }},
		{"options", func(s *ProxySecretSpec) { s.Methods = []string{"OPTIONS"} }},
		{"unknown method", func(s *ProxySecretSpec) { s.Methods = []string{marker} }},
		{"host header", func(s *ProxySecretSpec) { s.HeaderName = "Host" }},
		{"cookie header", func(s *ProxySecretSpec) { s.HeaderName = "Cookie" }},
		{"header with a colon", func(s *ProxySecretSpec) { s.HeaderName = "X-Key: " + marker }},
		{"arbitrary scheme", func(s *ProxySecretSpec) { s.HeaderScheme = "Basic " + marker }},
		{"template in the scheme", func(s *ProxySecretSpec) { s.HeaderScheme = "{{value}}" }},
		{"notes field", func(s *ProxySecretSpec) { s.Field = "notes" }},
		{"totp field", func(s *ProxySecretSpec) { s.Field = "TOTP" }},
		{"low sensitivity", func(s *ProxySecretSpec) { s.Sensitivity = "low" }},
		{"no approval", func(s *ProxySecretSpec) { s.Approval = "none" }},
		{"spend per run", func(s *ProxySecretSpec) { s.Sensitivity, s.Approval = "spend", "per_run" }},
		{"long lease", func(s *ProxySecretSpec) { s.MaxLeaseMinutes = 9 * 60 }},
		{"short lease", func(s *ProxySecretSpec) { s.MaxLeaseMinutes = 1 }},
		{"bad name", func(s *ProxySecretSpec) { s.Name = "../" + marker }},
		{"credential in the name", func(s *ProxySecretSpec) { s.Name = "irt_" + strings.Repeat("a", 43) }},
		// A synthetic key-shaped string in any visible metadata field is refused, whatever its prefix.
		{"key in the name", func(s *ProxySecretSpec) { s.Name = "acme/" + synthKey }},
		{"key in the field", func(s *ProxySecretSpec) { s.Field = synthKey }},
		{"key in the host", func(s *ProxySecretSpec) { s.Host = strings.ToLower(synthKey) + ".example.com" }},
		{"key in the path", func(s *ProxySecretSpec) { s.PathPrefix = "/v1/" + synthKey }},
		{"key in the header", func(s *ProxySecretSpec) { s.HeaderName = "X-" + synthKey }},
		{"prefixed key in the field", func(s *ProxySecretSpec) { s.Field = "sk_live_" + synthKey }},
		{"pem in the field", func(s *ProxySecretSpec) { s.Field = "-----BEGIN" }},
	} {
		s := proxySpec()
		tc.mut(&s)
		_, err := f.admin.RegisterProxySecret(ctx, 1, "zach", s)
		var bad *InputError
		if !errors.As(err, &bad) {
			t.Errorf("%s: %v, want an input error", tc.name, err)
			continue
		}
		if strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "irt_") || strings.Contains(strings.ToLower(err.Error()), strings.ToLower(synthKey)) {
			t.Errorf("%s: the refusal repeats the input: %v", tc.name, err)
		}
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_catalog`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("refusals left %d entries: %v", n, err)
	}
}

// The owner grants one V2 workflow an entry until a short, explicit expiry: its runs that declare
// it get it by proxy with the per-run approval, another workflow's runs do not, and the policy and
// coverage are readable as SQL.
func TestGrantProxySecretToOneWorkflow(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec())
	if err != nil {
		t.Fatal(err)
	}
	f.declare(t, f.wf, map[string]any{"mode": "fixed", "directory": "https://github.com/acme/billing"}, p.Name)
	f.declare(t, f.otherWF, nil, p.Name)

	a := f.proxyAccess(t, 1, p.CatalogID, f.wf)
	if !a.V2 || !a.Declared || a.State != "none" || a.CoveredBy != "none" || a.RunsGetSecret || a.ReviewDigest == "" ||
		a.ProjectMode != "fixed" || a.FixedRepo != "https://github.com/acme/billing" || !a.Eligible {
		t.Fatalf("before: %+v", a)
	}
	until := f.clk.now().Add(24 * time.Hour)
	for _, tc := range []struct {
		name string
		g    ProxySecretGrant
	}{
		{"no expiry", ProxySecretGrant{WorkflowID: f.wf, ReviewDigest: a.ReviewDigest}},
		{"past expiry", ProxySecretGrant{WorkflowID: f.wf, ExpiresAt: timePtr(f.clk.now().Add(-time.Minute)), ReviewDigest: a.ReviewDigest}},
		{"long expiry", ProxySecretGrant{WorkflowID: f.wf, ExpiresAt: timePtr(f.clk.now().Add(8 * 24 * time.Hour)), ReviewDigest: a.ReviewDigest}},
		{"no approval", ProxySecretGrant{WorkflowID: f.wf, ExpiresAt: &until, Approval: "none", ReviewDigest: a.ReviewDigest}},
		{"no review", ProxySecretGrant{WorkflowID: f.wf, ExpiresAt: &until}},
	} {
		var bad *InputError
		if _, err := f.admin.GrantProxySecret(ctx, 1, "zach", p.CatalogID, tc.g); !errors.As(err, &bad) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	a, err = f.proxyGrant(t, p.CatalogID, f.wf, until, "")
	if err != nil {
		t.Fatal(err)
	}
	if a.State != "granted" || a.CoveredBy != "workflow" || !a.RunsGetSecret || a.EffectiveApproval != "per_run" || a.EffectiveDelivery != "proxy" ||
		a.GrantDelivery != "proxy" || a.GrantExpiresAt == nil || !a.GrantExpiresAt.Equal(until.Truncate(time.Microsecond)) || a.GrantGrantedBy != "zach" {
		t.Fatalf("granted: %+v", a)
	}
	var kind, principal string
	if err := f.d.Owner.QueryRow(ctx, `SELECT principal_kind, principal FROM secret_grants WHERE id = $1::uuid`, a.GrantID).Scan(&kind, &principal); err != nil ||
		kind != "workflow" || principal != f.wf {
		t.Fatalf("grant row: %s %s %v", kind, principal, err)
	}
	// Its run waits on the per-run approval; the other workflow's run is not granted.
	if ds := f.request(t, 1, f.run, p.Name); ds[0].Status != "awaiting_approval" || ds[0].Delivery != "proxy" {
		t.Fatalf("granted workflow's run: %+v", ds)
	}
	if ds := f.request(t, 1, f.otherRun, p.Name); ds[0].Status != "ungranted" {
		t.Fatalf("another workflow's run: %+v", ds)
	}
	if other := f.proxyAccess(t, 1, p.CatalogID, f.otherWF); other.State != "none" || other.RunsGetSecret {
		t.Fatalf("other workflow: %+v", other)
	}
	if a := f.proxyAccess(t, 1, p.CatalogID, f.wf); a.PendingApprovals != 1 {
		t.Fatalf("pending: %+v", a)
	}
}

// A review is bound to what it showed: a grant after the entry was changed or replaced, after the
// workflow changed, after a broader grant appeared, or a second confirm of the same review, grants
// nothing.
func TestGrantProxySecretRefusesStaleReviews(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec())
	if err != nil {
		t.Fatal(err)
	}
	f.declare(t, f.wf, nil, p.Name)
	until := f.clk.now().Add(6 * time.Hour)
	grantWith := func(catalog, digest string) error {
		_, err := f.admin.GrantProxySecret(ctx, 1, "zach", catalog, ProxySecretGrant{WorkflowID: f.wf, ExpiresAt: &until, ReviewDigest: digest})
		return err
	}
	live := func() int {
		var n int
		if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_grants WHERE revoked_at IS NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// The entry is modified after the review (another item, same name).
	reviewed := f.proxyAccess(t, 1, p.CatalogID, f.wf).ReviewDigest
	e := CatalogEntry{Name: p.Name, VaultItemID: "9e8d7c6b-5a49-4382-a1b0-c9d8e7f6a5b4",
		ProxyRule: json.RawMessage(`{"host":"api.billing.example.com","path_prefix":"/v1/invoices","methods":["GET"],"header":"Authorization: Bearer {{value}}"}`)}
	if err := f.admin.UpdateCatalog(ctx, 1, p.CatalogID, e); err != nil {
		t.Fatal(err)
	}
	if err := grantWith(p.CatalogID, reviewed); !errors.Is(err, ErrStaleReview) {
		t.Fatalf("modified entry: %v", err)
	}

	// The entry is replaced (deleted, and registered again under its name).
	reviewed = f.proxyAccess(t, 1, p.CatalogID, f.wf).ReviewDigest
	if err := f.admin.DeleteCatalog(ctx, 1, p.CatalogID); err != nil {
		t.Fatal(err)
	}
	q, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec())
	if err != nil {
		t.Fatal(err)
	}
	if err := grantWith(p.CatalogID, reviewed); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replaced entry, old id: %v", err)
	}
	if err := grantWith(q.CatalogID, reviewed); !errors.Is(err, ErrStaleReview) {
		t.Fatalf("replaced entry, old review: %v", err)
	}

	// The workflow is changed after the review.
	reviewed = f.proxyAccess(t, 1, q.CatalogID, f.wf).ReviewDigest
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		SELECT workflow_id, 2, account_id, definition, now() FROM workflow_versions WHERE workflow_id = $1;
		`, f.wf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflows SET version = 2 WHERE id = $1`, f.wf); err != nil {
		t.Fatal(err)
	}
	if err := grantWith(q.CatalogID, reviewed); !errors.Is(err, ErrStaleReview) {
		t.Fatalf("changed workflow: %v", err)
	}

	// A broader grant appears after the review.
	reviewed = f.proxyAccess(t, 1, q.CatalogID, f.wf).ReviewDigest
	acct := f.grant(t, 1, GrantSpec{Catalog: q.Name, PrincipalKind: "account_default", Approval: "per_use"})
	if err := grantWith(q.CatalogID, reviewed); !errors.Is(err, ErrStaleReview) {
		t.Fatalf("new broader grant: %v", err)
	}
	if live() != 1 {
		t.Fatalf("stale reviews granted: %d live", live())
	}

	// A fresh review grants, carrying the broader grant's stricter approval; the same review again
	// (a double click, a second tab) is stale.
	reviewed = f.proxyAccess(t, 1, q.CatalogID, f.wf).ReviewDigest
	if err := grantWith(q.CatalogID, reviewed); err != nil {
		t.Fatal(err)
	}
	if err := grantWith(q.CatalogID, reviewed); !errors.Is(err, ErrStaleReview) {
		t.Fatalf("the same review twice: %v", err)
	}
	a := f.proxyAccess(t, 1, q.CatalogID, f.wf)
	if a.GrantApproval != "per_use" || a.EffectiveApproval != "per_use" || len(a.BroaderGrants) != 1 || a.BroaderGrants[0].ID != acct {
		t.Fatalf("carried approval: %+v", a)
	}
	if live() != 2 {
		t.Fatalf("live grants: %d", live())
	}
}

// Renewal replaces the workflow's own grant; a revoke names its exact grant, so a stale revoke
// never ends the replacement, and a revoke never touches a broader grant.
func TestRevokeProxySecretGrantIsExact(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec())
	if err != nil {
		t.Fatal(err)
	}
	f.declare(t, f.wf, map[string]any{"mode": "fixed", "directory": "/srv/src/acme"}, p.Name)
	repo := f.grant(t, 1, GrantSpec{Catalog: p.Name, PrincipalKind: "repo", Principal: "acme", Approval: "per_run"})

	first, err := f.proxyGrant(t, p.CatalogID, f.wf, f.clk.now().Add(time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	if first.CoveredBy != "workflow" || len(first.BroaderGrants) != 1 {
		t.Fatalf("first: %+v", first)
	}
	second, err := f.proxyGrant(t, p.CatalogID, f.wf, f.clk.now().Add(3*time.Hour), "per_use")
	if err != nil {
		t.Fatal(err)
	}
	if second.GrantID == first.GrantID || second.GrantApproval != "per_use" {
		t.Fatalf("renewed: %+v", second)
	}
	// The first grant is the record of the renewal, revoked by the owner.
	var by string
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoked_by FROM secret_grants WHERE id = $1::uuid`, first.GrantID).Scan(&by); err != nil || by != "zach" {
		t.Fatalf("replaced grant: %q %v", by, err)
	}
	// A revoke of the replaced grant (a stale page) ends nothing.
	if _, err := f.admin.RevokeProxySecretGrant(ctx, 1, "zach", p.CatalogID, first.GrantID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale revoke: %v", err)
	}
	if a := f.proxyAccess(t, 1, p.CatalogID, f.wf); a.GrantID != second.GrantID || a.State != "granted" {
		t.Fatalf("after a stale revoke: %+v", a)
	}
	// A broader grant is not this page's to revoke, nor is another entry's grant under this id.
	if _, err := f.admin.RevokeProxySecretGrant(ctx, 1, "zach", p.CatalogID, repo); !errors.Is(err, ErrNotFound) {
		t.Fatalf("broader revoke: %v", err)
	}
	other, err := f.admin.RegisterProxySecret(ctx, 1, "zach", ProxySecretSpec{Name: "acme/OTHER", VaultItemID: proxyItem, Host: "api.other.example.com",
		PathPrefix: "/v2", Methods: []string{"GET"}, HeaderName: "Authorization", HeaderScheme: "Bearer"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.RevokeProxySecretGrant(ctx, 1, "zach", other.CatalogID, second.GrantID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another entry's id: %v", err)
	}
	// Another account cannot revoke it.
	if _, err := f.admin.RevokeProxySecretGrant(ctx, 2, "user2", p.CatalogID, second.GrantID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-account revoke: %v", err)
	}
	a, err := f.admin.RevokeProxySecretGrant(ctx, 1, "zach", p.CatalogID, second.GrantID)
	if err != nil {
		t.Fatal(err)
	}
	// Its runs fall back to the repository's grant, which is untouched.
	if a.State != "none" || a.CoveredBy != "repo" || !a.RunsGetSecret || a.EffectiveApproval != "per_run" {
		t.Fatalf("after revoke: %+v", a)
	}
	var revoked bool
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM secret_grants WHERE id = $1::uuid`, repo).Scan(&revoked); err != nil || revoked {
		t.Fatalf("broader grant revoked: %v %v", revoked, err)
	}
	if _, err := f.admin.RevokeProxySecretGrant(ctx, 1, "zach", p.CatalogID, second.GrantID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke twice: %v", err)
	}
}

// The account boundary, a V1 workflow, an entry this page may not grant, and a workflow grant that
// already allows more are refused, and leave nothing behind.
func TestGrantProxySecretBoundaries(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec())
	if err != nil {
		t.Fatal(err)
	}
	until := f.clk.now().Add(time.Hour)
	// Account 2 cannot read, grant or name account 1's entry; account 1 cannot grant account 2's workflow.
	if _, err := f.admin.ProxySecretWorkflow(ctx, 2, p.CatalogID, f.wf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-account read: %v", err)
	}
	digest := f.proxyAccess(t, 1, p.CatalogID, f.wf).ReviewDigest
	if _, err := f.admin.GrantProxySecret(ctx, 2, "user2", p.CatalogID, ProxySecretGrant{WorkflowID: f.wf, ExpiresAt: &until, ReviewDigest: digest}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-account grant: %v", err)
	}
	var wf2 string
	if err := f.d.Owner.QueryRow(ctx, `SELECT workflow_id::text FROM workflow_runs WHERE id = $1`, f.acct2Run).Scan(&wf2); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.GrantProxySecret(ctx, 1, "zach", p.CatalogID, ProxySecretGrant{WorkflowID: wf2, ExpiresAt: &until, ReviewDigest: digest}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account's workflow: %v", err)
	}
	// A V1 workflow.
	var bad *InputError
	if _, err := f.proxyGrant(t, p.CatalogID, f.wf, until, ""); !errors.As(err, &bad) || !strings.Contains(err.Error(), "V2") {
		t.Fatalf("V1 workflow: %v", err)
	}
	f.declare(t, f.wf, nil)
	// An entry made by hand that puts the value in the container, or needs no approval.
	env := f.catalog(t, 1, CatalogEntry{Name: "acme/ENV_KEY", VaultItemID: proxyItem, DeliveryDefault: "exec_env"})
	lax := f.catalog(t, 1, CatalogEntry{Name: "acme/LAX_KEY", VaultItemID: proxyItem, Sensitivity: "low",
		ProxyRule: json.RawMessage(`{"host":"api.example.com","header":"Authorization: Bearer {{value}}"}`)})
	for _, id := range []string{env, lax} {
		if _, err := f.proxyGrant(t, id, f.wf, until, ""); !errors.As(err, &bad) {
			t.Fatalf("ineligible entry: %v", err)
		}
	}
	// A workflow grant made by hand with no expiry is broader: revoke it first.
	f.grant(t, 1, GrantSpec{Catalog: p.Name, PrincipalKind: "workflow", Principal: f.wf})
	if a := f.proxyAccess(t, 1, p.CatalogID, f.wf); a.State != "broader" {
		t.Fatalf("broader own grant: %+v", a)
	}
	if _, err := f.proxyGrant(t, p.CatalogID, f.wf, until, ""); !errors.Is(err, ErrBroaderProxyGrant) {
		t.Fatalf("narrowing a broader grant: %v", err)
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_grants`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("grants: %d %v", n, err)
	}
	// The policy view says why each ineligible entry cannot be granted here.
	ps, err := f.admin.ProxySecrets(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, p := range ps {
		reasons[p.Name] = p.IneligibleReason
	}
	if !strings.Contains(reasons["acme/ENV_KEY"], "container") || !strings.Contains(reasons["acme/LAX_KEY"], "low") || reasons["acme/BILLING_API"] != "" {
		t.Fatalf("reasons: %v", reasons)
	}
}

// A grant to a workflow whose runs choose their repository reaches every one of its runs, in any
// repository; a fixed project's repository grants reach it, and the view says which decides.
func TestProxySecretReachOfAMultiProjectWorkflow(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec())
	if err != nil {
		t.Fatal(err)
	}
	f.declare(t, f.wf, map[string]any{"mode": "map", "routes": []any{
		map[string]any{"keys": []string{"a"}, "directory": "/srv/src/acme"},
		map[string]any{"keys": []string{"b"}, "directory": "/srv/src/other"},
	}}, p.Name)
	f.grant(t, 1, GrantSpec{Catalog: p.Name, PrincipalKind: "repo", Principal: "other"})
	a := f.proxyAccess(t, 1, p.CatalogID, f.wf)
	if a.ProjectMode != "map" || strings.Join(a.ProjectRepos, ",") != "/srv/src/acme,/srv/src/other" || a.FixedRepo != "" ||
		a.CoveredBy != "repo" || len(a.BroaderGrants) != 1 {
		t.Fatalf("map workflow: %+v", a)
	}
	if _, err := f.proxyGrant(t, p.CatalogID, f.wf, f.clk.now().Add(time.Hour), ""); err != nil {
		t.Fatal(err)
	}
	// Both of the workflow's runs, in different repositories, are granted by the workflow's grant.
	var run2 string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
		VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', '/srv/src/other') RETURNING id::text`, f.wf).Scan(&run2); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{f.run, run2} {
		if ds := f.request(t, 1, run, p.Name); ds[0].Status != "awaiting_approval" {
			t.Fatalf("run %s: %+v", run, ds)
		}
	}
}

func timePtr(t time.Time) *time.Time { return &t }
