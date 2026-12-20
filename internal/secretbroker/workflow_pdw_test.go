package secretbroker

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// v2 makes account's workflow wf a V2 workflow whose runs request PDW with access declared ("" names
// no pdw: read by default; none opts out), with a fixed project at repo ("" for none).
func (f fixture) v2(t *testing.T, account int64, wf, declared, repo string) {
	t.Helper()
	def := map[string]any{"runtime": "v2", "steps": []any{}}
	if declared != "" {
		def["pdw"] = declared
	}
	if repo != "" {
		def["project"] = map[string]any{"mode": "fixed", "directory": repo}
	}
	b, _ := json.Marshal(def)
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_versions SET definition = $3::jsonb WHERE workflow_id = $1 AND account_id = $2`, wf, account, string(b)); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) access(t *testing.T, account int64, wf string) WorkflowPDWAccess {
	t.Helper()
	a, err := f.admin.WorkflowPDW(ctx, account, wf)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// expire moves account's live workflow grant of wf past its expiry, as time passing would.
func (f fixture) expire(t *testing.T, wf string) {
	t.Helper()
	tag, err := f.d.Owner.Exec(ctx, `UPDATE secret_grants SET expires_at = $2::timestamptz - interval '1 minute', granted_at = $2::timestamptz - interval '2 hours'
		WHERE principal_kind = 'workflow' AND principal = $1 AND revoked_at IS NULL`, wf, f.clk.now())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expire: %v %d", err, tag.RowsAffected())
	}
}

func (f fixture) pdwDecision(t *testing.T, run string) Decision {
	t.Helper()
	ds, err := f.b.Evaluate(ctx, 1, Owner{RunID: run}, []Requested{{Name: "pdw", Source: "workflow", Access: "read"}})
	if err != nil || len(ds) != 1 {
		t.Fatalf("evaluate: %+v %v", ds, err)
	}
	return ds[0]
}

// The owner of a V2 workflow grants it read-only PDW until a time they choose, on an account that
// has no PDW catalog entry yet: the first grant sets PDW up (only when asked to), the run's
// requests then come out read with the approval the owner chose, and the grant ends at its expiry.
// Renewing after the expiry grants it again, and the old grant stays as a record.
func TestWorkflowPDWReadGrantSetsUpRenewsAndRevokes(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.v2(t, 1, f.wf, "read", "")
	until := f.clk.now().Add(48 * time.Hour)

	a := f.access(t, 1, f.wf)
	if a.State != "setup_needed" || a.CatalogName != "" || !a.V2 || a.DeclaredAccess != "read" || a.RunsGetPDW {
		t.Fatalf("before setup: %+v", a)
	}
	// No catalog entry yet: a grant without set_up is refused, and nothing is made.
	if _, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until}); !errors.Is(err, ErrSetupNeeded) {
		t.Fatalf("grant without setup: %v", err)
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM secret_catalog) + (SELECT count(*) FROM secret_grants)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused grant left %d rows: %v", n, err)
	}

	a, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until, SetUp: true})
	if err != nil {
		t.Fatal(err)
	}
	if a.State != "granted" || a.CatalogName != "pdw" || a.GrantAccess != "read" || a.GrantExpiresAt == nil ||
		!a.GrantExpiresAt.Equal(until.Truncate(time.Microsecond)) || a.EffectiveAccess != "read" ||
		a.EffectiveApproval != "per_run" || a.CoveredBy != "workflow" || !a.RunsGetPDW || a.GrantGrantedBy != "zach" {
		t.Fatalf("granted: %+v", a)
	}
	var engine, sensitivity string
	var approval *string
	if err := f.d.Owner.QueryRow(ctx, `SELECT engine, sensitivity, approval FROM secret_catalog WHERE account_id = 1`).Scan(&engine, &sensitivity, &approval); err != nil ||
		engine != "pdw" || sensitivity != "high" || approval == nil || *approval != "per_run" {
		t.Fatalf("set up %q %q %v: %v", engine, sensitivity, approval, err)
	}
	if d := f.pdwDecision(t, f.run); d.Status != "awaiting_approval" || d.Access != "read" || d.Approval != "per_run" {
		t.Fatalf("run's decision: %+v", d)
	}
	if a := f.access(t, 1, f.wf); a.PendingApprovals != 1 {
		t.Fatalf("pending approvals: %+v", a)
	}

	// Expired: the broker no longer grants it, and the status says so.
	f.expire(t, f.wf)
	if d := f.pdwDecision(t, f.otherRunOf(t, f.wf)); d.Status != "ungranted" {
		t.Fatalf("after expiry: %+v", d)
	}
	if a := f.access(t, 1, f.wf); a.State != "expired" || a.RunsGetPDW || a.EffectiveAccess != "none" {
		t.Fatalf("expired: %+v", a)
	}

	// Renewal after expiry: a new grant (the expired row stays, closed), with no setup needed.
	later := f.clk.now().Add(7 * 24 * time.Hour)
	a, err = f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &later})
	if err != nil {
		t.Fatal(err)
	}
	if a.State != "granted" || !a.GrantExpiresAt.Equal(later.Truncate(time.Microsecond)) || a.GrantAccess != "read" {
		t.Fatalf("renewed: %+v", a)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_grants WHERE principal = $1 AND revoked_at IS NOT NULL AND revoked_by = 'zach'`, f.wf).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the expired grant was not kept closed: %d %v", n, err)
	}
	if d := f.pdwDecision(t, f.otherRunOf(t, f.wf)); d.Status != "awaiting_approval" || d.Access != "read" {
		t.Fatalf("after renewal: %+v", d)
	}

	// Extending a live read grant replaces it with the new expiry.
	longer := later.Add(24 * time.Hour)
	if a, err = f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &longer}); err != nil || !a.GrantExpiresAt.Equal(longer.Truncate(time.Microsecond)) {
		t.Fatalf("extended: %+v %v", a, err)
	}

	// Revoked: no workflow grant is live, the next run is ungranted, and revoking again is 404.
	if a, err = f.admin.RevokeWorkflowPDW(ctx, 1, "zach", f.wf); err != nil || a.State != "none" || a.RunsGetPDW {
		t.Fatalf("revoked: %+v %v", a, err)
	}
	if d := f.pdwDecision(t, f.otherRunOf(t, f.wf)); d.Status != "ungranted" {
		t.Fatalf("after revoke: %+v", d)
	}
	if _, err := f.admin.RevokeWorkflowPDW(ctx, 1, "zach", f.wf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
}

// otherRunOf is a new container run of account 1's workflow wf, so a decision is not the one an
// earlier request already recorded.
func (f fixture) otherRunOf(t *testing.T, wf string) string {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
		VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', '/srv/src/acme') RETURNING id::text`, wf).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// First-time setup records the approval the owner chose for PDW, and a set-up account's own
// policy is never changed: a stricter catalog approval stays, and the owner's "none" cannot lower it.
func TestWorkflowPDWSetupTakesTheOwnersApprovalAndKeepsTheCatalogs(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.v2(t, 1, f.wf, "read", "")
	until := f.clk.now().Add(time.Hour)
	a, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until, Approval: "none", SetUp: true})
	if err != nil || a.CatalogApproval != "none" || a.EffectiveApproval != "none" {
		t.Fatalf("setup with none: %+v %v", a, err)
	}
	if d := f.pdwDecision(t, f.run); d.Status != "granted" || d.Access != "read" {
		t.Fatalf("decision: %+v", d)
	}

	g := setup(t)
	g.v2(t, 1, g.wf, "read", "")
	g.catalog(t, 1, CatalogEntry{Name: "acme/pdw", Engine: "pdw", Approval: "per_run", Notes: "kept"})
	a, err = g.admin.GrantWorkflowPDWRead(ctx, 1, "zach", g.wf, WorkflowPDWGrant{ExpiresAt: &until, Approval: "none", SetUp: true})
	if err != nil || a.CatalogName != "acme/pdw" || a.CatalogApproval != "per_run" || a.EffectiveApproval != "per_run" {
		t.Fatalf("existing catalog: %+v %v", a, err)
	}
	var notes string
	var n int
	if err := g.d.Owner.QueryRow(ctx, `SELECT notes, (SELECT count(*) FROM secret_catalog) FROM secret_catalog`).Scan(&notes, &n); err != nil || notes != "kept" || n != 1 {
		t.Fatalf("the catalog changed: %q %d %v", notes, n, err)
	}
}

// Broader grants stay as they are: an account-wide grant is never touched, and its stricter
// approval carries into the workflow's grant (which would otherwise take its place for this
// workflow's runs). A live workflow grant that already allows more (write, or no expiry) is
// refused, never narrowed behind the owner's back; a stricter approval on a live read grant
// carries into its renewal.
func TestWorkflowPDWReadGrantPreservesBroaderGrantsAndStricterPolicies(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.v2(t, 1, f.wf, "read", "")
	f.v2(t, 1, f.otherWF, "write", "")
	f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"})
	acctGrant := f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "account_default", Approval: "per_run"})
	until := f.clk.now().Add(time.Hour)

	a := f.access(t, 1, f.wf)
	if a.State != "none" || a.CoveredBy != "account" || !a.RunsGetPDW || a.EffectiveApproval != "per_run" || len(a.BroaderGrants) != 1 {
		t.Fatalf("covered by the account: %+v", a)
	}
	a, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until, Approval: "none"})
	if err != nil || a.GrantApproval != "per_run" || a.EffectiveApproval != "per_run" {
		t.Fatalf("the account's stricter approval did not carry: %+v %v", a, err)
	}
	var revoked *time.Time
	var approval *string
	if err := f.d.Owner.QueryRow(ctx, `SELECT revoked_at, approval FROM secret_grants WHERE id = $1`, acctGrant).Scan(&revoked, &approval); err != nil ||
		revoked != nil || approval == nil || *approval != "per_run" {
		t.Fatalf("the account grant changed: %v %v %v", revoked, approval, err)
	}
	// Revoking the workflow's grant leaves the account's in place.
	if a, err := f.admin.RevokeWorkflowPDW(ctx, 1, "zach", f.wf); err != nil || a.CoveredBy != "account" || !a.RunsGetPDW {
		t.Fatalf("after revoke: %+v %v", a, err)
	}

	// A live write grant to the other workflow is broader: refused, and kept.
	f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: f.otherWF, Access: "write"})
	if _, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.otherWF, WorkflowPDWGrant{ExpiresAt: &until}); !errors.Is(err, ErrBroaderGrant) {
		t.Fatalf("narrowed a write grant: %v", err)
	}
	// So is a read grant with no expiry.
	g := setup(t)
	g.v2(t, 1, g.wf, "read", "")
	g.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"})
	g.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: g.wf, Access: "read"})
	if _, err := g.admin.GrantWorkflowPDWRead(ctx, 1, "zach", g.wf, WorkflowPDWGrant{ExpiresAt: &until}); !errors.Is(err, ErrBroaderGrant) {
		t.Fatalf("shortened a grant with no expiry: %v", err)
	}

	// A stricter approval on a live read grant carries into its renewal.
	h := setup(t)
	h.v2(t, 1, h.wf, "read", "")
	h.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"})
	h.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: h.wf, Access: "read", Approval: "per_run", ExpiresAt: &until})
	later := until.Add(time.Hour)
	if a, err := h.admin.GrantWorkflowPDWRead(ctx, 1, "zach", h.wf, WorkflowPDWGrant{ExpiresAt: &later, Approval: "none"}); err != nil || a.GrantApproval != "per_run" {
		t.Fatalf("renewal lowered the approval: %+v %v", a, err)
	}
}

// Only a V2 workflow of the account, with a future expiry the owner chose, is granted; another
// account's workflow is not found, and its status is not readable either.
func TestWorkflowPDWReadGrantRefusals(t *testing.T) {
	t.Parallel()
	f := setup(t)
	until := f.clk.now().Add(time.Hour)
	past := f.clk.now().Add(-time.Minute)
	far := f.clk.now().Add(400 * 24 * time.Hour)
	var bad *InputError
	if _, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until, SetUp: true}); !errors.As(err, &bad) {
		t.Fatalf("a V1 workflow: %v", err)
	}
	f.v2(t, 1, f.wf, "none", "")
	for _, g := range []WorkflowPDWGrant{
		{SetUp: true},
		{ExpiresAt: &past, SetUp: true},
		{ExpiresAt: &far, SetUp: true},
		{ExpiresAt: &until, Approval: "per_use", SetUp: true},
	} {
		if _, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, g); !errors.As(err, &bad) {
			t.Fatalf("%+v: %v", g, err)
		}
	}
	var acct2WF string
	if err := f.d.Owner.QueryRow(ctx, `SELECT workflow_id::text FROM workflow_runs WHERE id = $1`, f.acct2Run).Scan(&acct2WF); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", acct2WF, WorkflowPDWGrant{ExpiresAt: &until, SetUp: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account's workflow: %v", err)
	}
	if _, err := f.admin.WorkflowPDW(ctx, 1, acct2WF); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account's status: %v", err)
	}
	// A workflow that opts out of PDW may still be granted; its status says its runs do not ask.
	a, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until, SetUp: true})
	if err != nil || a.State != "granted" || a.DeclaredAccess != "" || a.RunsGetPDW {
		t.Fatalf("undeclared: %+v %v", a, err)
	}
}

// v2Run is a new container run of account 1's workflow wf in repository clone (with repo_url
// canonical), as a V2 run of a fixed project is stored.
func (f fixture) v2Run(t *testing.T, wf, clone, canonical string) string {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo, repo_url)
		VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', $2, nullif($3, '')) RETURNING id::text`, wf, clone, canonical).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f fixture) decide(t *testing.T, run, access string) Decision {
	t.Helper()
	ds, err := f.b.Evaluate(ctx, 1, Owner{RunID: run}, []Requested{{Name: "pdw", Source: "workflow", Access: access}})
	if err != nil || len(ds) != 1 {
		t.Fatalf("evaluate: %+v %v", ds, err)
	}
	return ds[0]
}

// A repository grant reaches a workflow with a fixed project exactly when the broker would match it
// to the project's runs: by the clone URL, its last element or the canonical github.com/<owner>/<repo>.
// An unrelated repository's grant is neither listed nor counted on, and its approval never carries.
// The view and the broker agree on each.
func TestWorkflowPDWRepositoryGrantsMatchAsTheBrokerDoes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		principal string
		matches   bool
	}{
		{"https://github.com/Example/App", true},
		{"App", true},
		{"github.com/example/app", true},
		{"github.com/example/docs", false},
		{"docs", false},
		{"app", false}, // the last element is compared as the clone URL has it
	} {
		t.Run(c.principal, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.v2(t, 1, f.wf, "write", "https://github.com/Example/App.git")
			f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"})
			f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: c.principal, Access: "read", Approval: "per_run"})
			a := f.access(t, 1, f.wf)
			if a.FixedRepo != "https://github.com/Example/App" {
				t.Fatalf("fixed repo %q", a.FixedRepo)
			}
			d := f.decide(t, f.v2Run(t, f.wf, "https://github.com/Example/App", "github.com/example/app"), "write")
			if c.matches {
				if len(a.BroaderGrants) != 1 || a.CoveredBy != "repo" || !a.RunsGetPDW || a.EffectiveAccess != "read" || a.EffectiveApproval != "per_run" {
					t.Fatalf("view: %+v", a)
				}
				if d.Status != "awaiting_approval" || d.Access != "read" {
					t.Fatalf("broker: %+v", d)
				}
			} else {
				if len(a.BroaderGrants) != 0 || a.CoveredBy != "none" || a.RunsGetPDW {
					t.Fatalf("view: %+v", a)
				}
				if d.Status != "ungranted" {
					t.Fatalf("broker: %+v", d)
				}
			}
			until := f.clk.now().Add(time.Hour)
			g, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until, Approval: "none"})
			want := "none"
			if c.matches {
				want = "per_run" // the matching repository's stricter approval carries
			}
			if err != nil || g.GrantApproval != want || g.CoveredBy != "workflow" {
				t.Fatalf("grant: %+v %v, want approval %s", g, err, want)
			}
		})
	}
}

// The broker picks the workflow's own grant, then its fixed project's repository's, then the
// account's; the view says the same, and after the workflow's grant is revoked the broader grant
// that still covers its runs is named rather than promising their PDW ends.
func TestWorkflowPDWPrecedenceIsWorkflowThenRepositoryThenAccount(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.v2(t, 1, f.wf, "write", "https://github.com/example/app")
	f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"})
	acct := f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "account_default"}) // write, no approval
	repo := f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "github.com/example/app", Access: "read", Approval: "per_run"})
	run := func() Decision {
		return f.decide(t, f.v2Run(t, f.wf, "https://github.com/example/app", "github.com/example/app"), "write")
	}
	check := func(stage, covered, access, approval, status string) {
		t.Helper()
		a := f.access(t, 1, f.wf)
		d := run()
		if a.CoveredBy != covered || a.EffectiveAccess != access || a.EffectiveApproval != approval || !a.RunsGetPDW {
			t.Fatalf("%s: view %+v", stage, a)
		}
		if d.Access != access || d.Status != status {
			t.Fatalf("%s: broker %+v", stage, d)
		}
	}
	check("repository over account", "repo", "read", "per_run", "awaiting_approval")

	until := f.clk.now().Add(time.Hour)
	if _, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until}); err != nil {
		t.Fatal(err)
	}
	check("workflow over repository", "workflow", "read", "per_run", "awaiting_approval")

	// Revoked: the matching repository grant still covers the project's runs.
	a, err := f.admin.RevokeWorkflowPDW(ctx, 1, "zach", f.wf)
	if err != nil || a.State != "none" || a.CoveredBy != "repo" || !a.RunsGetPDW {
		t.Fatalf("after revoke: %+v %v", a, err)
	}
	check("repository after revoke", "repo", "read", "per_run", "awaiting_approval")

	if err := f.admin.RevokeGrant(ctx, 1, "zach", repo); err != nil {
		t.Fatal(err)
	}
	check("account last", "account", "write", "none", "granted")
	if err := f.admin.RevokeGrant(ctx, 1, "zach", acct); err != nil {
		t.Fatal(err)
	}
	if a := f.access(t, 1, f.wf); a.CoveredBy != "none" || a.RunsGetPDW || a.EffectiveAccess != "none" {
		t.Fatalf("nothing left: %+v", a)
	}
	if d := run(); d.Status != "ungranted" {
		t.Fatalf("nothing left: broker %+v", d)
	}
}

// PDW goes only through the gateway's /pdw/ proxy: the owner's grant inherits the catalog's proxy
// delivery, and a grant that pinned proxy keeps the pin when renewed. Both come out proxy in the
// view and in the broker's decision.
func TestWorkflowPDWDeliveryIsProxyInheritedOrExplicit(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.v2(t, 1, f.wf, "read", "")
	until := f.clk.now().Add(time.Hour)
	a, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until, Approval: "none", SetUp: true})
	if err != nil || a.GrantDelivery != "" || a.CatalogDelivery != "proxy" || a.EffectiveDelivery != "proxy" {
		t.Fatalf("inherited: %+v %v", a, err)
	}
	if d := f.pdwDecision(t, f.run); d.Status != "granted" || d.Delivery != "proxy" {
		t.Fatalf("inherited: broker %+v", d)
	}

	g := setup(t)
	g.v2(t, 1, g.wf, "read", "")
	g.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"})
	g.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: g.wf, Access: "read", Delivery: "proxy", ExpiresAt: &until})
	later := until.Add(time.Hour)
	a, err = g.admin.GrantWorkflowPDWRead(ctx, 1, "zach", g.wf, WorkflowPDWGrant{ExpiresAt: &later})
	if err != nil || a.GrantDelivery != "proxy" || a.EffectiveDelivery != "proxy" {
		t.Fatalf("explicit: %+v %v", a, err)
	}
	if d := g.pdwDecision(t, g.run); d.Status != "granted" || d.Delivery != "proxy" {
		t.Fatalf("explicit: broker %+v", d)
	}
}

// Two names of one fixed repository may each have a grant (atlas and github.com/example/atlas).
// The broker takes whichever it reads first, so where they differ the view promises neither
// term, the stricter one included, and says the coverage is ambiguous, in either insertion order
// and again after the workflow's own grant (which settles it) is revoked. Aliases that agree are
// not ambiguous.
func TestWorkflowPDWRepositoryAliasesThatDisagreeAreAmbiguous(t *testing.T) {
	t.Parallel()
	loose := GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "atlas", Access: "read", Approval: "none"}
	strict := GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "github.com/example/atlas", Access: "read", Approval: "per_run"}
	for name, order := range map[string][]GrantSpec{"loose first": {loose, strict}, "strict first": {strict, loose}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.v2(t, 1, f.wf, "read", "https://github.com/example/atlas")
			f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"})
			for _, g := range order {
				f.grant(t, 1, g)
			}
			ambiguous := func(stage string) {
				t.Helper()
				a := f.access(t, 1, f.wf)
				if !a.CoverageAmbiguous || a.CoveredBy != "repo" || !a.RunsGetPDW || len(a.BroaderGrants) != 2 ||
					a.EffectiveApproval != "" || a.EffectiveAccess != "read" || a.EffectiveDelivery != "proxy" {
					t.Fatalf("%s: view %+v", stage, a)
				}
				// The broker gives one of the two: the view must not have named either.
				d := f.decide(t, f.v2Run(t, f.wf, "https://github.com/example/atlas", "github.com/example/atlas"), "read")
				if d.Access != "read" || d.Delivery != "proxy" || (d.Status != "granted" && d.Status != "awaiting_approval") {
					t.Fatalf("%s: broker %+v", stage, d)
				}
			}
			ambiguous("both aliases")

			// The workflow's own grant decides alone, with the stricter approval carried.
			until := f.clk.now().Add(time.Hour)
			a, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until, Approval: "none"})
			if err != nil || a.CoverageAmbiguous || a.CoveredBy != "workflow" || a.EffectiveApproval != "per_run" {
				t.Fatalf("own grant: %+v %v", a, err)
			}
			if d := f.decide(t, f.v2Run(t, f.wf, "https://github.com/example/atlas", "github.com/example/atlas"), "read"); d.Status != "awaiting_approval" {
				t.Fatalf("own grant: broker %+v", d)
			}
			if _, err := f.admin.RevokeWorkflowPDW(ctx, 1, "zach", f.wf); err != nil {
				t.Fatal(err)
			}
			ambiguous("after revoke")
		})
	}

	// Aliases with the same terms are not ambiguous.
	f := setup(t)
	f.v2(t, 1, f.wf, "read", "https://github.com/example/atlas")
	f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"})
	f.grant(t, 1, strict)
	f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "atlas", Access: "read", Approval: "per_run"})
	if a := f.access(t, 1, f.wf); a.CoverageAmbiguous || a.EffectiveApproval != "per_run" || len(a.BroaderGrants) != 2 {
		t.Fatalf("agreeing aliases: %+v", a)
	}
}

// A V2 workflow's runs ask for read-only PDW by default, so the view says so for one that names no
// pdw (an older definition included), with declared_by_default, and its runs get PDW wherever a
// grant reaches them, read-only even under a grant that allows write. One that opts out (pdw none)
// asks for nothing, whatever reaches it; one that asks for write is no default. A V1 workflow has
// no PDW through the gateway.
func TestWorkflowPDWDefaultsToReadForV2(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if a := f.access(t, 1, f.wf); a.State != "not_v2" || a.DeclaredAccess != "" || a.DeclaredByDefault || a.RunsGetPDW {
		t.Fatalf("a V1 workflow: %+v", a)
	}
	f.v2(t, 1, f.wf, "", "")
	if a := f.access(t, 1, f.wf); a.State != "setup_needed" || a.DeclaredAccess != "read" || !a.DeclaredByDefault || a.RunsGetPDW {
		t.Fatalf("a V2 workflow naming no pdw, before setup: %+v", a)
	}
	f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"})
	f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "account_default"}) // write, no approval
	if a := f.access(t, 1, f.wf); a.DeclaredAccess != "read" || !a.DeclaredByDefault || !a.RunsGetPDW || a.CoveredBy != "account" ||
		a.EffectiveAccess != "read" || a.EffectiveApproval != "none" {
		t.Fatalf("a V2 workflow naming no pdw, under the account's grant: %+v", a)
	}
	f.v2(t, 1, f.wf, "none", "")
	if a := f.access(t, 1, f.wf); a.DeclaredAccess != "" || a.DeclaredByDefault || a.RunsGetPDW || a.EffectiveAccess != "none" || a.CoveredBy != "account" {
		t.Fatalf("a V2 workflow that opts out: %+v", a)
	}
	f.v2(t, 1, f.wf, "write", "")
	if a := f.access(t, 1, f.wf); a.DeclaredAccess != "write" || a.DeclaredByDefault || !a.RunsGetPDW || a.EffectiveAccess != "write" {
		t.Fatalf("a V2 workflow asking for write: %+v", a)
	}
}
