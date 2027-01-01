package secretbroker

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

func runcredsMint(run string) runcreds.MintRequest {
	return runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: run}, ContainerID: "c1", Generation: 2}
}

// gatewayFor is an igt_ with the pdw route, derived from the run credential tok.
func (f pdwFixture) gatewayFor(t *testing.T, tok string) string {
	t.Helper()
	gw, _, err := f.creds.MintGateway(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"},
		runcreds.GatewaySpec{Providers: []string{"claude"}, Routes: []string{"pdw"}})
	if err != nil {
		t.Fatal(err)
	}
	return gw.Reveal()
}

// runAt is a new run of account's workflow wf with runtime (container: V2, paseo: V1), created at.
func (f fixture) runAt(t *testing.T, account int64, wf, runtime string, at time.Time) string {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
		VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', $4, $4, $3, '/srv/src/acme') RETURNING id::text`, account, wf, runtime, at).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// workflowOf makes a workflow of account's whose first version is V1 (no runtime): f.v2 makes it V2.
func (f fixture) workflowOf(t *testing.T, account int64) string {
	t.Helper()
	var wf string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'later', 1, now(), now()) RETURNING id::text`, account).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, account); err != nil {
		t.Fatal(err)
	}
	return wf
}

func (f fixture) decideAs(t *testing.T, account int64, run, access string) Decision {
	t.Helper()
	ds, err := f.b.Evaluate(ctx, account, Owner{RunID: run}, []Requested{{Name: "pdw", Source: "workflow", Access: access}})
	if err != nil || len(ds) != 1 {
		t.Fatalf("evaluate: %+v %v", ds, err)
	}
	return ds[0]
}

func (f fixture) standing(t *testing.T, account int64) StandingPDWRead {
	t.Helper()
	s, err := f.admin.StandingPDWRead(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f fixture) policyEvents(t *testing.T, account int64, action string) int {
	t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit WHERE account_id = $1 AND action = 'grant.' || $2::text AND data->>'actor' = 'zach'`, account, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// pilot is the pilot's situation on account 1: PDW in the catalog with per_run approval, wf a V2
// workflow with exactly one explicit per_run read-only workflow grant, otherWF a V2 workflow with a
// per_run read-only grant of its own, and f.run, a run of wf that started an hour before now and
// waits for its PDW approval.
func (f fixture) pilot(t *testing.T) (wfGrant, otherGrant string) {
	t.Helper()
	f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "high", Approval: "per_run"})
	f.v2(t, 1, f.wf, "", "")
	f.v2(t, 1, f.otherWF, "", "")
	until := f.clk.now().Add(30 * 24 * time.Hour)
	for _, wf := range []string{f.wf, f.otherWF} {
		if _, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", wf, WorkflowPDWGrant{ExpiresAt: &until, Approval: "per_run"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET created_at = $2 WHERE id = $1`, f.run, f.clk.now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if d := f.decideAs(t, 1, f.run, "read"); d.Status != "awaiting_approval" {
		t.Fatalf("pilot run: %+v", d)
	}
	for _, wf := range []string{f.wf, f.otherWF} {
		if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM secret_grants WHERE principal = $1 AND revoked_at IS NULL`, wf).Scan(map[string]*string{f.wf: &wfGrant, f.otherWF: &otherGrant}[wf]); err != nil {
			t.Fatal(err)
		}
	}
	return wfGrant, otherGrant
}

// The pilot: the owner reviews the account's PDW policy, moves the pilot workflow's per_run read
// grant to standing read in the same decision and confirms. From then on every V2 run that starts
// (the pilot workflow's and any workflow made later) reads PDW with no further approval; the run
// that was already waiting still waits; the other workflow's stricter grant still decides; a V1 run
// gets nothing and a run whose workflow asks for write gets read only. Revoking it restores the
// moved grant as it was. Each change is recorded with who, when and its scope.
func TestStandingPDWReadPilotTransitionAndRevoke(t *testing.T) {
	t.Parallel()
	f := setup(t)
	wfGrant, otherGrant := f.pilot(t)

	s := f.standing(t, 1)
	if s.State != "off" || s.CatalogApproval != "per_run" || s.BlockedReason != "" || s.ReviewToken == "" || len(s.Exceptions) != 2 {
		t.Fatalf("before: %+v", s)
	}
	for _, e := range s.Exceptions {
		if !e.Selectable || e.Access != "read" || e.EffectiveApproval != "per_run" {
			t.Fatalf("exception %+v", e)
		}
	}
	s, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: s.ReviewToken, Transition: []string{wfGrant}})
	if err != nil {
		t.Fatal(err)
	}
	if s.State != "on" || s.GrantedBy != "zach" || s.GrantedAt == nil || len(s.Superseded) != 1 || s.Superseded[0].ID != wfGrant ||
		len(s.Exceptions) != 1 || s.Exceptions[0].ID != otherGrant || s.CatalogApproval != "per_run" {
		t.Fatalf("enabled: %+v", s)
	}
	var catalogApproval string
	if err := f.d.Owner.QueryRow(ctx, `SELECT approval FROM secret_catalog WHERE account_id = 1`).Scan(&catalogApproval); err != nil || catalogApproval != "per_run" {
		t.Fatalf("the catalog's policy changed: %q %v", catalogApproval, err)
	}

	now := f.clk.now()
	if d := f.decideAs(t, 1, f.run, "read"); d.Status != "awaiting_approval" {
		t.Fatalf("a run already waiting got PDW retroactively: %+v", d)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, f.wf, "container", now.Add(-time.Second)), "read"); d.Status != "awaiting_approval" {
		t.Fatalf("a run created before the decision: %+v", d)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, f.wf, "container", now), "read"); d.Status != "granted" || d.Access != "read" || d.Approval != "none" {
		t.Fatalf("the pilot workflow's new run: %+v", d)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, f.otherWF, "container", now), "read"); d.Status != "awaiting_approval" || d.Approval != "per_run" {
		t.Fatalf("the unselected stricter grant no longer decides: %+v", d)
	}
	later := f.workflowOf(t, 1)
	f.v2(t, 1, later, "write", "")
	if d := f.decideAs(t, 1, f.runAt(t, 1, later, "container", now.Add(time.Minute)), "write"); d.Status != "granted" || d.Access != "read" {
		t.Fatalf("a future workflow asking for write: %+v", d)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, later, "paseo", now.Add(time.Minute)), ""); d.Status != "ungranted" {
		t.Fatalf("a V1 run: %+v", d)
	}
	if a := f.access(t, 1, f.wf); a.CoveredBy != "standing" || a.EffectiveApproval != "none" || a.EffectiveAccess != "read" || !a.StandingRead || a.GrantSupersededAt == nil {
		t.Fatalf("the pilot workflow's panel: %+v", a)
	}
	if a := f.access(t, 1, f.otherWF); a.CoveredBy != "workflow" || a.EffectiveApproval != "per_run" {
		t.Fatalf("the other workflow's panel: %+v", a)
	}
	if f.policyEvents(t, 1, "standing_read_enabled") != 1 || f.policyEvents(t, 1, "superseded") != 1 {
		t.Fatal("the decision is not in the audit")
	}

	s, err = f.admin.RevokeStandingPDWRead(ctx, 1, "zach", s.GrantID)
	if err != nil {
		t.Fatal(err)
	}
	if s.State != "off" || len(s.Superseded) != 0 || len(s.Exceptions) != 2 {
		t.Fatalf("revoked: %+v", s)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, f.wf, "container", f.clk.now()), "read"); d.Status != "awaiting_approval" {
		t.Fatalf("the restored grant: %+v", d)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, later, "container", f.clk.now()), "read"); d.Status != "ungranted" {
		t.Fatalf("after revoke: %+v", d)
	}
	if f.policyEvents(t, 1, "standing_read_revoked") != 1 || f.policyEvents(t, 1, "restored") != 1 {
		t.Fatal("the revocation is not in the audit")
	}
	if _, err := f.admin.RevokeStandingPDWRead(ctx, 1, "zach", "00000000-0000-4000-8000-000000000009"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke twice: %v", err)
	}
}

// Every unsafe, ambiguous or stale decision is refused and changes nothing.
func TestStandingPDWReadRefusesUnsafeAmbiguousAndStaleDecisions(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if _, err := f.admin.StandingPDWRead(ctx, 1); !errors.Is(err, ErrSetupNeeded) {
		t.Fatalf("no catalog: %v", err)
	}
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: "x"}); !errors.Is(err, ErrSetupNeeded) {
		t.Fatalf("no catalog: %v", err)
	}
	wfGrant, _ := f.pilot(t)
	tok := f.standing(t, 1).ReviewToken
	var bad *InputError
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{ReviewToken: tok}); !errors.As(err, &bad) {
		t.Fatalf("unconfirmed: %v", err)
	}
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "", StandingPDWReadChoice{Confirm: true, ReviewToken: tok}); err == nil {
		t.Fatal("no owner")
	}
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: "stale"}); !errors.Is(err, ErrStale) {
		t.Fatalf("stale token: %v", err)
	}
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: tok, Transition: []string{"00000000-0000-4000-8000-000000000009"}}); !errors.Is(err, ErrStale) {
		t.Fatalf("unknown grant: %v", err)
	}
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: tok, Transition: []string{"nope"}}); !errors.As(err, &bad) {
		t.Fatalf("bad id: %v", err)
	}

	// A write grant, a repository grant and a V1 workflow's grant cannot be moved.
	write := f.workflowOf(t, 1)
	f.v2(t, 1, write, "write", "")
	writeGrant := f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: write, Access: "write"})
	repoGrant := f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "acme", Access: "read"})
	v1 := f.workflowOf(t, 1)
	v1Grant := f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: v1, Access: "read"})
	// The review token changed with them: the old one is stale.
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: tok}); !errors.Is(err, ErrStale) {
		t.Fatalf("a grant added since the review: %v", err)
	}
	tok = f.standing(t, 1).ReviewToken
	var refused *RefusedError
	for _, id := range []string{writeGrant, repoGrant, v1Grant} {
		if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: tok, Transition: []string{wfGrant, id}}); !errors.As(err, &refused) {
			t.Fatalf("moving %s: %v", id, err)
		}
	}

	// Another account's grant is not this account's to move.
	f.catalog(t, 2, CatalogEntry{Name: "pdw", Engine: "pdw", Approval: "per_run"})
	tok2 := f.standing(t, 2).ReviewToken
	if _, err := f.admin.EnableStandingPDWRead(ctx, 2, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: tok2, Transition: []string{wfGrant}}); !errors.Is(err, ErrStale) {
		t.Fatalf("cross-account: %v", err)
	}

	// An account-wide grant already decides for every run: refused, until it is revoked.
	acct := f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "account_default", Access: "read"})
	s := f.standing(t, 1)
	if s.BlockedReason != "account_grant" {
		t.Fatalf("blocked: %+v", s)
	}
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: s.ReviewToken}); !errors.As(err, &refused) {
		t.Fatalf("with an account grant: %v", err)
	}
	if err := f.admin.RevokeGrant(ctx, 1, "zach", acct); err != nil {
		t.Fatal(err)
	}

	// Nothing changed: no standing grant, nothing superseded, no event.
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM secret_grants WHERE principal_kind = 'v2_workflows' OR superseded_at IS NOT NULL)
		+ (SELECT count(*) FROM audit WHERE object_kind = 'secret_policy')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused decision left %d rows: %v", n, err)
	}

	// Already on: a second decision is a conflict.
	s = f.standing(t, 1)
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: s.ReviewToken}); err != nil {
		t.Fatal(err)
	}
	s = f.standing(t, 1)
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: s.ReviewToken}); !errors.Is(err, ErrConflict) {
		t.Fatalf("twice: %v", err)
	}
	// The generic grant route cannot make one, and account 2 is untouched.
	if _, err := f.admin.Grant(ctx, 1, "zach", GrantSpec{Catalog: "pdw", PrincipalKind: "v2_workflows", Principal: "all"}); !errors.As(err, &bad) {
		t.Fatalf("generic standing grant: %v", err)
	}
	if s := f.standing(t, 2); s.State != "off" {
		t.Fatalf("account 2: %+v", s)
	}
}

// Two owners' tabs decide at the same moment on the same review: exactly one succeeds.
func TestStandingPDWReadConcurrentDecisions(t *testing.T) {
	t.Parallel()
	f := setup(t)
	wfGrant, _ := f.pilot(t)
	tok := f.standing(t, 1).ReviewToken
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: tok, Transition: []string{wfGrant}})
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrStale), errors.Is(err, ErrConflict):
		default:
			t.Fatalf("unexpected: %v", err)
		}
	}
	var live int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_grants WHERE principal_kind = 'v2_workflows' AND revoked_at IS NULL`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if ok != 1 || live != 1 || f.policyEvents(t, 1, "standing_read_enabled") != 1 {
		t.Fatalf("%d succeeded, %d live: %v", ok, live, errs)
	}
}

// Standing read never overrides an explicit denial or an approval already asked of a run, and
// ends at its expiry and with its revocation through the generic grant route too.
func TestStandingPDWReadKeepsDenialsAndEnds(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.pilot(t)
	tok := f.standing(t, 1).ReviewToken
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: tok}); err != nil {
		t.Fatal(err)
	}
	// otherWF's grant still asks per run; the owner denies one run, then revokes the grant: that
	// run stays denied under standing read.
	run := f.runAt(t, 1, f.otherWF, "container", f.clk.now())
	d := f.decideAs(t, 1, run, "read")
	if d.Status != "awaiting_approval" {
		t.Fatalf("other: %+v", d)
	}
	if err := f.admin.DecideApproval(ctx, 1, "zach", d.ApprovalID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.RevokeWorkflowPDW(ctx, 1, "zach", f.otherWF); err != nil {
		t.Fatal(err)
	}
	if d := f.decideAs(t, 1, run, "read"); d.Status != "denied" {
		t.Fatalf("a denial was overridden: %+v", d)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, f.otherWF, "container", f.clk.now()), "read"); d.Status != "granted" || d.Approval != "none" {
		t.Fatalf("a new run after the revoke: %+v", d)
	}

	// Expired: nothing.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_grants SET expires_at = $1 WHERE principal_kind = 'v2_workflows'`, f.clk.now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, f.otherWF, "container", f.clk.now()), "read"); d.Status != "ungranted" {
		t.Fatalf("expired: %+v", d)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_grants SET expires_at = NULL WHERE principal_kind = 'v2_workflows'`); err != nil {
		t.Fatal(err)
	}
	// Revoked through the generic grant route: the moved grants come back too.
	id := f.standing(t, 1).GrantID
	if err := f.admin.RevokeGrant(ctx, 1, "zach", id); err != nil {
		t.Fatal(err)
	}
	if s := f.standing(t, 1); s.State != "off" || f.policyEvents(t, 1, "standing_read_revoked") != 1 {
		t.Fatalf("generic revoke: %+v", s)
	}
}

// Through the real PDW route: a run under standing read gets its own short-lived child, reads,
// and is refused every write; after the revocation its next request is refused.
func TestStandingPDWReadEnforcedOnThePDWRoute(t *testing.T) {
	t.Parallel()
	f := pdwFixture{fixture: setup(t)}
	f.pdw = newFakePDW(t, f.clk.now)
	f.b.PDW = NewPDWEngine(PDWConfig{URL: f.pdw.srv.URL})
	if err := f.b.PutRoot(ctx, 1, PDWRootName, []byte(fakeIssuerToken)); err != nil {
		t.Fatal(err)
	}
	f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "high", Approval: "per_run"})
	wf := f.workflowOf(t, 1)
	f.v2(t, 1, wf, "write", "")
	f.pdw.allowed = []string{"workflow:" + wf}
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: f.standing(t, 1).ReviewToken}); err != nil {
		t.Fatal(err)
	}
	run := f.runAt(t, 1, wf, "container", f.clk.now())
	if d := f.decideAs(t, 1, run, "write"); d.Status != "granted" || d.Access != "read" {
		t.Fatalf("decision: %+v", d)
	}
	tok, _, err := f.creds.Mint(ctx, runcredsMint(run))
	if err != nil {
		t.Fatal(err)
	}
	gw := f.gatewayFor(t, tok.Reveal())
	got, err := f.b.PDWToken(ctx, sqlCall(gw))
	if err != nil || got.Access != "read" || !f.pdw.use(got.Authorization()) {
		t.Fatalf("read: %+v %v", got, err)
	}
	if got.ExpiresAt.After(f.clk.now().Add(8*time.Hour + time.Second)) {
		t.Fatalf("child lives past 8 hours: %v", got.ExpiresAt)
	}
	var denied *DeniedError
	if _, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodPost, Path: "/api/tools/propose_mutation"}); !errors.As(err, &denied) {
		t.Fatalf("a write: %v", err)
	}
	if _, err := f.admin.RevokeStandingPDWRead(ctx, 1, "zach", f.standing(t, 1).GrantID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, sqlCall(gw)); !errors.As(err, &denied) {
		t.Fatalf("after revoke: %v", err)
	}
}

// A read-only workflow grant cannot be moved while a repository grant allows writes (access write,
// or none named, which is write): once moved, that grant could decide for the workflow's runs.
// And a moved read-only grant keeps capping the workflow's later runs at read, even when a write
// repository grant made afterwards decides for them, in whatever repository and under whatever
// later version of the workflow (one that asks for write).
func TestStandingPDWReadNeverUnmasksRepositoryWrites(t *testing.T) {
	t.Parallel()
	for _, access := range []string{"", "write"} {
		t.Run("refused with repo access "+access, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			wfGrant, _ := f.pilot(t)
			f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "elsewhere", Access: access})
			s := f.standing(t, 1)
			if s.RepoWriteGrants != 1 {
				t.Fatalf("repo write grants: %+v", s)
			}
			for _, e := range s.Exceptions {
				if e.PrincipalKind == "workflow" && e.Selectable {
					t.Fatalf("selectable beside a repository write grant: %+v", e)
				}
			}
			var refused *RefusedError
			if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: s.ReviewToken, Transition: []string{wfGrant}}); !errors.As(err, &refused) {
				t.Fatalf("moving: %v", err)
			}
		})
	}
	t.Run("a moved grant keeps its read cap", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		wfGrant, _ := f.pilot(t)
		if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: f.standing(t, 1).ReviewToken, Transition: []string{wfGrant}}); err != nil {
			t.Fatal(err)
		}
		// Later: a write grant of the repository the run works in, and a version asking for write.
		f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "acme"})
		f.v2(t, 1, f.wf, "write", "")
		d := f.decideAs(t, 1, f.runAt(t, 1, f.wf, "container", f.clk.now()), "write")
		if d.Access != "read" {
			t.Fatalf("a moved read grant unmasked write: %+v", d)
		}
		if a := f.access(t, 1, f.wf); a.EffectiveAccess != "read" {
			t.Fatalf("panel: %+v", a)
		}
		// A workflow that never had a read grant gets the repository's write, as before.
		if d := f.decideAs(t, 1, f.runAt(t, 1, f.workflowOf(t, 1), "container", f.clk.now()), "write"); d.Access != "write" {
			t.Fatalf("unrelated workflow: %+v", d)
		}

		// Past the moved grant's own expiry, while it stays moved: the broker and the panel agree
		// it still caps at read.
		earlier := f.runAt(t, 1, f.wf, "container", f.clk.now().Add(-time.Hour)) // before the move
		f.expire(t, f.wf)
		if d := f.decideAs(t, 1, f.runAt(t, 1, f.wf, "container", f.clk.now()), "write"); d.Access != "read" {
			t.Fatalf("the cap ended with the moved grant's expiry: %+v", d)
		}
		if a := f.access(t, 1, f.wf); a.EffectiveAccess != "read" {
			t.Fatalf("panel after expiry: %+v", a)
		}
		// An earlier run is decided as if the feature did not exist: the expired grant no longer
		// covers it, and the repository's grant asks for its per-run approval.
		if d := f.decideAs(t, 1, earlier, "write"); d.Status != "awaiting_approval" || d.Approval != "per_run" {
			t.Fatalf("an earlier run after expiry: %+v", d)
		}
		// Revoked: the moved grant is restored, already expired, so it caps nothing and standing
		// read is gone; what decides is what decided before the move: the repository's grant, for
		// runs in that repository only (the panel says so for a workflow with no fixed project),
		// with its per-run approval.
		if _, err := f.admin.RevokeStandingPDWRead(ctx, 1, "zach", f.standing(t, 1).GrantID); err != nil {
			t.Fatal(err)
		}
		d = f.decideAs(t, 1, f.runAt(t, 1, f.wf, "container", f.clk.now()), "write")
		if d.Status != "awaiting_approval" || d.Approval != "per_run" {
			t.Fatalf("after revoke: %+v", d)
		}
		if a := f.access(t, 1, f.wf); a.CoveredBy != "repo" || a.StandingRead || a.GrantSupersededAt != nil || a.State != "expired" {
			t.Fatalf("panel after revoke: %+v", a)
		}
		if d := f.decideAs(t, 1, f.runAt(t, 1, f.wf, "paseo", f.clk.now()), "write"); d.Status != "awaiting_approval" {
			t.Fatalf("a V1 run after revoke: %+v", d)
		}
	})
}

// The standing grant starts when the decision takes effect, after the lock: a run queued while the
// decision waited for the lock is not covered.
func TestStandingPDWReadStartsAfterTheLock(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.pilot(t)
	tok := f.standing(t, 1).ReviewToken
	held, err := f.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.Exec(ctx, `LOCK TABLE secret_grants IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	before := f.clk.now()
	done := make(chan error, 1)
	go func() {
		_, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: tok})
		done <- err
	}()
	// Wait until the decision is blocked on the lock, then a run is queued and time passes.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE relation = 'secret_grants'::regclass AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the decision never waited for the lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	queued := f.runAt(t, 1, f.otherWF, "container", before.Add(time.Second))
	f.clk.add(time.Minute)
	if err := held.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s := f.standing(t, 1)
	if s.GrantedAt == nil || !s.GrantedAt.Equal(f.clk.now().Truncate(time.Microsecond)) {
		t.Fatalf("granted at %v, want %v (after the lock)", s.GrantedAt, f.clk.now())
	}
	if _, err := f.admin.RevokeWorkflowPDW(ctx, 1, "zach", f.otherWF); err != nil {
		t.Fatal(err)
	}
	if d := f.decideAs(t, 1, queued, "read"); d.Status != "ungranted" {
		t.Fatalf("a run queued during the lock wait is covered: %+v", d)
	}
}

// Revoking names the standing grant the owner reviewed: one turned on since is stale and stays on.
// Every grant change takes the table lock first, so concurrent decisions, revocations and
// workflow grants never deadlock.
func TestStandingPDWReadRevokeIsBoundToTheReviewAndLocksInOrder(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.pilot(t)
	s, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: f.standing(t, 1).ReviewToken})
	if err != nil {
		t.Fatal(err)
	}
	reviewed := s.GrantID
	if _, err := f.admin.RevokeStandingPDWRead(ctx, 1, "zach", reviewed); err != nil {
		t.Fatal(err)
	}
	s, err = f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: f.standing(t, 1).ReviewToken})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.RevokeStandingPDWRead(ctx, 1, "zach", reviewed); !errors.Is(err, ErrStale) {
		t.Fatalf("a stale revoke: %v", err)
	}
	var bad *InputError
	if _, err := f.admin.RevokeStandingPDWRead(ctx, 1, "zach", "nope"); !errors.As(err, &bad) {
		t.Fatalf("no grant id: %v", err)
	}
	if got := f.standing(t, 1); got.State != "on" || got.GrantID != s.GrantID {
		t.Fatalf("a stale revoke changed it: %+v", got)
	}

	// Concurrent: enable/revoke rounds against the workflow panel's grant and revoke and the
	// generic revoke of the standing grant.
	until := f.clk.now().Add(24 * time.Hour)
	for round := 0; round < 6; round++ {
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		run := func(fn func() error) {
			wg.Add(1)
			go func() { defer wg.Done(); errs <- fn() }()
		}
		cur := f.standing(t, 1)
		run(func() error {
			if cur.State == "on" {
				return f.admin.RevokeGrant(ctx, 1, "zach", cur.GrantID)
			}
			_, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: cur.ReviewToken})
			return err
		})
		run(func() error {
			_, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.otherWF, WorkflowPDWGrant{ExpiresAt: &until, Approval: "per_run"})
			return err
		})
		run(func() error {
			if cur.State == "on" {
				_, err := f.admin.RevokeStandingPDWRead(ctx, 1, "zach", cur.GrantID)
				return err
			}
			_, err := f.admin.RevokeWorkflowPDW(ctx, 1, "zach", f.otherWF)
			return err
		})
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil && !errors.Is(err, ErrStale) && !errors.Is(err, ErrConflict) && !errors.Is(err, ErrNotFound) {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
}

// PDW settings tells a saved standing read from one a running broker enforces: only a broker that
// knows it reports the capability, and only while it was seen lately. The issuer's reach counts
// only the current issuer's children, and names the workflows it could not assert.
func TestStandingPDWReadBrokerSupportAndIssuerReach(t *testing.T) {
	t.Parallel()
	f := pdwFixture{fixture: setup(t)}
	f.pdw = newFakePDW(t, f.clk.now)
	f.b.PDW = NewPDWEngine(PDWConfig{URL: f.pdw.srv.URL})
	f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "high", Approval: "per_run"})
	s := f.standing(t, 1)
	if s.IssuerSealed || s.BrokerEnforcesStanding || s.BrokerSeenAt != nil || s.ChildrenSinceIssuer != 0 {
		t.Fatalf("before: %+v", s)
	}
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: s.ReviewToken}); err != nil {
		t.Fatal(err)
	}
	// Saved, but no broker has said it enforces it (an older broker never does).
	if s := f.standing(t, 1); s.State != "on" || s.BrokerEnforcesStanding {
		t.Fatalf("saved only: %+v", s)
	}
	f.b.Version = "v-test"
	if err := f.b.ReportStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if s := f.standing(t, 1); !s.BrokerEnforcesStanding || s.BrokerVersion == nil || *s.BrokerVersion != "v-test" {
		t.Fatalf("reported: %+v", s)
	}
	// A migration that lets the role write more asks for this first.
	var byColumn bool
	if err := f.d.Owner.QueryRow(ctx, `SELECT 'role_by_column' = ANY (capabilities) FROM secret_broker_status`).Scan(&byColumn); err != nil || !byColumn {
		t.Fatalf("the broker does not say that it checks its role by column: %v", err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_broker_status SET seen_at = now() - interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	if s := f.standing(t, 1); s.BrokerEnforcesStanding {
		t.Fatalf("a broker not seen lately: %+v", s)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_broker_status SET seen_at = now(), capabilities = '{}'`); err != nil {
		t.Fatal(err)
	}
	if s := f.standing(t, 1); s.BrokerEnforcesStanding {
		t.Fatalf("a broker without the capability: %+v", s)
	}
	// The issuer asserts no workflow: the child is minted without one, and the page names it.
	if err := f.b.PutRoot(ctx, 1, PDWRootName, []byte(fakeIssuerToken)); err != nil {
		t.Fatal(err)
	}
	f.pdw.allowed = nil
	wf := f.workflowOf(t, 1)
	f.v2(t, 1, wf, "", "")
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflows SET name = 'Unasserted' WHERE id = $1`, wf); err != nil {
		t.Fatal(err)
	}
	run := f.runAt(t, 1, wf, "container", f.clk.now())
	if d := f.decideAs(t, 1, run, "read"); d.Status != "granted" {
		t.Fatalf("decision: %+v", d)
	}
	tok, _, err := f.creds.Mint(ctx, runcredsMint(run))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, sqlCall(f.gatewayFor(t, tok.Reveal()))); err != nil {
		t.Fatal(err)
	}
	s = f.standing(t, 1)
	if !s.IssuerSealed || s.ChildrenSinceIssuer != 1 || s.LastChildMintedAt == nil || len(s.UnassertedWorkflows) != 1 || s.UnassertedWorkflows[0] != "Unasserted" {
		t.Fatalf("issuer reach: %+v", s)
	}
	// A new issuer: the old one's children are not its reach.
	f.clk.add(time.Minute)
	if err := f.b.PutRoot(ctx, 1, PDWRootName, []byte(fakeIssuerToken)); err != nil {
		t.Fatal(err)
	}
	if s := f.standing(t, 1); s.ChildrenSinceIssuer != 0 || s.LastChildMintedAt != nil || len(s.UnassertedWorkflows) != 0 {
		t.Fatalf("a replaced issuer's children counted: %+v", s)
	}
}

// While standing read is on, pdw_standing_read still reports what overrides it: an account-wide
// grant made afterwards (it decides for every run) and a catalog policy changed to per_use.
func TestStandingPDWReadReportsWhatOverridesItWhileOn(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.pilot(t)
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: f.standing(t, 1).ReviewToken}); err != nil {
		t.Fatal(err)
	}
	later := f.workflowOf(t, 1)
	f.v2(t, 1, later, "", "")
	if s := f.standing(t, 1); s.State != "on" || s.BlockedReason != "" || len(s.AccountGrants) != 0 {
		t.Fatalf("in effect: %+v", s)
	}

	acct := f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "account_default"})
	s := f.standing(t, 1)
	if s.State != "on" || s.BlockedReason != "account_grant" || len(s.AccountGrants) != 1 || !strings.Contains(string(s.AccountGrants[0]), acct) ||
		!strings.Contains(string(s.AccountGrants[0]), `"access": "write"`) {
		t.Fatalf("an account grant while on: %+v", s)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, later, "container", f.clk.now()), "read"); d.Status != "awaiting_approval" {
		t.Fatalf("the account grant decides: %+v", d)
	}
	if err := f.admin.RevokeGrant(ctx, 1, "zach", acct); err != nil {
		t.Fatal(err)
	}

	if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_catalog SET approval = 'per_use' WHERE account_id = 1 AND engine = 'pdw'`); err != nil {
		t.Fatal(err)
	}
	if s := f.standing(t, 1); s.State != "on" || s.BlockedReason != "catalog_per_use" || s.CatalogApproval != "per_use" {
		t.Fatalf("a per_use policy while on: %+v", s)
	}
	if d := f.decideAs(t, 1, f.runAt(t, 1, later, "container", f.clk.now()), "read"); d.Status != "per_use" {
		t.Fatalf("per_use decides: %+v", d)
	}
}
