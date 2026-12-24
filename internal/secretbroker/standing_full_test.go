package secretbroker

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// fullRig is account 1 with PDW set up on a fake PDW (catalog approval per_run), standing read on,
// and one gateway token per run made with start.
type fullRig struct {
	pdwFixture
	gw map[string]string
}

func setupStanding(t *testing.T) fullRig {
	t.Helper()
	f := fullRig{pdwFixture{fixture: setup(t)}, map[string]string{}}
	f.pdw = newFakePDW(t, f.clk.now)
	f.b.PDW = NewPDWEngine(PDWConfig{URL: f.pdw.srv.URL})
	if err := f.b.PutRoot(ctx, 1, PDWRootName, []byte(fakeIssuerToken)); err != nil {
		t.Fatal(err)
	}
	f.catalog(t, 1, CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "high", Approval: "per_run"})
	return f
}

func (f fullRig) turnOnRead(t *testing.T, move ...string) {
	t.Helper()
	if _, err := f.admin.EnableStandingPDWRead(ctx, 1, "zach", StandingPDWReadChoice{Confirm: true, ReviewToken: f.standing(t, 1).ReviewToken, Transition: move}); err != nil {
		t.Fatal(err)
	}
}

func (f fullRig) turnOnFull(t *testing.T) StandingPDWRead {
	t.Helper()
	s, err := f.admin.EnableStandingFullPDW(ctx, 1, "zach", StandingPDWReadChoice{Access: "full", Confirm: true, ReviewToken: f.standing(t, 1).FullReviewToken})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// workflow is a new V2 workflow of account 1 that names pdw declared ("": none named).
func (f fullRig) workflow(t *testing.T, declared string) string {
	t.Helper()
	wf := f.workflowOf(t, 1)
	f.v2(t, 1, wf, declared, "")
	return wf
}

// start is a run of wf created now and admitted as the server admits it: its request evaluated, then
// the access it was admitted with recorded. It answers the run and what the broker said of it.
func (f fullRig) start(t *testing.T, wf, declared string) (string, Decision) {
	t.Helper()
	run, d := f.startOlder(t, wf, declared)
	access := d.Access
	if d.StandingFull && declared != "read" {
		access = "write"
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_requests SET admitted_access = nullif($2, '') WHERE run_id = $1`, run, access); err != nil {
		t.Fatal(err)
	}
	return run, d
}

// startOlder is start by a server that predates full access: it only evaluates the run's request.
func (f fullRig) startOlder(t *testing.T, wf, declared string) (string, Decision) {
	t.Helper()
	run := f.runAt(t, 1, wf, "container", f.clk.now())
	access := declared
	if access == "" {
		access = "read"
	}
	d := f.decideAs(t, 1, run, access)
	tok, _, err := f.creds.Mint(ctx, runcredsMint(run))
	if err != nil {
		t.Fatal(err)
	}
	f.gw[run] = f.gatewayFor(t, tok.Reveal())
	return run, d
}

// reaches is which of a read, a connected tool that writes and a proposal the /pdw/ route lets run
// through now, as "read", "read write" or "" (nothing).
func (f fullRig) reaches(t *testing.T, run string) string {
	t.Helper()
	call := func(tool string) bool {
		got, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: f.gw[run], Host: "host-a", Method: http.MethodPost, Path: "/api/tools/" + tool})
		var denied *DeniedError
		var pending *PendingError
		if err != nil && !errors.As(err, &denied) && !errors.As(err, &pending) {
			t.Fatalf("%s: %v", tool, err)
		}
		if err == nil && !f.pdw.use(got.Authorization()) {
			t.Fatalf("%s: PDW refuses the run's child", tool)
		}
		return err == nil
	}
	read, connected, proposal := call("sql"), call("example_chat__send_message"), call("propose_mutation")
	switch {
	case connected != proposal || (connected && !read):
		t.Fatalf("read %v, connected tool %v, proposal %v", read, connected, proposal)
	case proposal:
		return "read write"
	case read:
		return "read"
	}
	return ""
}

func (f fullRig) expect(t *testing.T, when, run, want string) {
	t.Helper()
	if got := f.reaches(t, run); got != want {
		t.Errorf("%s: reaches %q, want %q", when, got, want)
	}
}

// Standing full access, through the /pdw/ route: from the owner's decision a new V2 run whose
// workflow names no pdw (one whose own grant was moved to standing access included) or write
// reaches connected tools and proposals; one that names read, one a stricter grant decides for and
// every run created before keep what they had. Turned off, each is read again on its next request,
// and turned on again it covers only runs created from then. Every child stays the run's own.
func TestStandingFullPDWCoversNewRunsUntilTurnedOff(t *testing.T) {
	t.Parallel()
	f := setupStanding(t)
	plain, reader, writer, moved, stricter := f.workflow(t, ""), f.workflow(t, "read"), f.workflow(t, "write"), f.workflow(t, ""), f.workflow(t, "")
	until := f.clk.now().Add(30 * 24 * time.Hour)
	for _, wf := range []string{moved, stricter} {
		if _, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", wf, WorkflowPDWGrant{ExpiresAt: &until, Approval: "per_run"}); err != nil {
			t.Fatal(err)
		}
	}
	i := slices.IndexFunc(f.standing(t, 1).Exceptions, func(e StandingException) bool { return e.Principal == moved })
	f.turnOnRead(t, f.standing(t, 1).Exceptions[i].ID)
	f.clk.add(time.Second)
	early, d := f.start(t, plain, "")
	if d.Access != "read" || d.StandingFull {
		t.Fatalf("with standing read alone: %+v", d)
	}
	f.expect(t, "standing read alone", early, "read")

	f.clk.add(time.Second)
	s := f.turnOnFull(t)
	if s.FullState != "on" || s.FullAccessBy != "zach" || s.FullAccessAt == nil || !slices.Equal(s.ReadWorkflows, []string{"later"}) || f.policyEvents(t, 1, "standing_full_enabled") != 1 {
		t.Fatalf("turned on: %+v", s)
	}
	runs := map[string]string{}
	for _, tc := range []struct {
		name, wf, declared string
		full               bool
		reaches            string
	}{
		{"names no pdw", plain, "", true, "read write"},
		{"names read", reader, "read", true, "read"},
		{"names write", writer, "write", true, "read write"},
		{"grant moved to standing access", moved, "", true, "read write"},
		{"stricter grant of its own", stricter, "", false, ""}, // waits for the owner's approval of the run
	} {
		run, d := f.start(t, tc.wf, tc.declared)
		runs[tc.name] = run
		if d.Access != "read" || d.StandingFull != tc.full {
			t.Errorf("%s: decision %+v", tc.name, d)
		}
		f.expect(t, tc.name, run, tc.reaches)
	}
	f.expect(t, "a run created before", early, "read")
	var approval string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM secret_approvals WHERE run_id = $1`, runs["stricter grant of its own"]).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.DecideApproval(ctx, 1, "zach", approval, true); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "the stricter grant once approved", runs["stricter grant of its own"], "read")
	// The stricter grant gone, standing access decides; the approval the run got was of read-only PDW.
	if err := f.admin.RevokeGrant(ctx, 1, "zach", f.standing(t, 1).Exceptions[0].ID); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "a run approved for read, its grant revoked", runs["stricter grant of its own"], "read")
	if d := f.decideAs(t, 1, runs["stricter grant of its own"], "read"); d.Status != "granted" || d.StandingFull {
		t.Errorf("a run approved for read, admitted again in a new container: %+v, want read", d)
	}

	if s, err := f.admin.RevokeStandingFullPDW(ctx, 1, "zach", s.GrantID); err != nil || s.State != "on" || s.FullState != "off" || s.FullAccessAt != nil || f.policyEvents(t, 1, "standing_full_revoked") != 1 {
		t.Fatalf("turned off: %+v %v", s, err)
	}
	for name, run := range runs {
		f.expect(t, name+", turned off", run, "read")
	}
	f.clk.add(time.Second)
	f.turnOnFull(t)
	f.expect(t, "a run from before it was turned on again", runs["names no pdw"], "read")

	// Every child names its own run, in PDW and in the records.
	for _, m := range f.pdw.mints {
		if !strings.HasPrefix(m.Name, PDWChildPrefix+m.Labels["run_id"]) {
			t.Fatalf("a child not named for its run: %+v", m)
		}
	}
	var orphans int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials d LEFT JOIN run_credentials rc ON rc.id = d.run_credential_id
		WHERE d.kind = 'pdw_token' AND rc.run_id IS NULL`).Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("%d children of no run (%v)", orphans, err)
	}
}

// Another grant that decides for a run decides just as it does without full access, whichever way it
// differs: a repository's or the account's read grant keeps its runs read-only, one that allows
// writes gives them only to a workflow that names write, per_run approval still waits, and a read
// cap kept from a moved grant still holds under a repository's. The workflow's panel says the same,
// and the owner can turn full access off while another grant decides.
func TestStandingFullPDWLeavesOtherGrantsDeciding(t *testing.T) {
	t.Parallel()
	repo := func(access string) GrantSpec {
		return GrantSpec{PrincipalKind: "repo", Principal: "acme", Access: access}
	}
	for _, tc := range []struct {
		name     string
		grant    GrantSpec
		declared string // the workflow's pdw
		low      bool   // the catalog asks for no approval
		move     bool   // the workflow's own read grant was moved to standing access
		reaches  string // with full access on, and off again
		panel    string // the panel's effective_access
	}{
		{name: "repository read", grant: repo("read"), low: true, reaches: "read", panel: "read"},
		{name: "repository read, names write", grant: repo("read"), declared: "write", low: true, reaches: "read", panel: "read"},
		{name: "account read", grant: GrantSpec{PrincipalKind: "account_default", Access: "read"}, low: true, reaches: "read", panel: "read"},
		{name: "account write", grant: GrantSpec{PrincipalKind: "account_default", Access: "write"}, low: true, reaches: "read", panel: "read"},
		{name: "account write, names write", grant: GrantSpec{PrincipalKind: "account_default", Access: "write"}, declared: "write", low: true, reaches: "read write", panel: "write"},
		{name: "repository write, approval per run", grant: repo("write"), reaches: "", panel: "read"},
		{name: "repository write", grant: repo("write"), low: true, reaches: "read", panel: "read"},
		{name: "repository write, names write", grant: repo("write"), declared: "write", low: true, reaches: "read write", panel: "write"},
		{name: "repository write over a moved read grant", grant: repo("write"), low: true, move: true, reaches: "read", panel: "read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setupStanding(t)
			if tc.low {
				if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_catalog SET approval = 'none' WHERE engine = 'pdw'`); err != nil {
					t.Fatal(err)
				}
			}
			wf := f.workflowOf(t, 1)
			f.v2(t, 1, wf, tc.declared, "https://github.com/example/acme")
			var move []string
			if tc.move {
				until := f.clk.now().Add(time.Hour)
				g, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", wf, WorkflowPDWGrant{ExpiresAt: &until})
				if err != nil {
					t.Fatal(err)
				}
				move = []string{g.GrantID}
			}
			f.turnOnRead(t, move...)
			s := f.turnOnFull(t)
			tc.grant.Catalog = "pdw"
			f.grant(t, 1, tc.grant)
			if err := f.b.ReportStatus(ctx); err != nil {
				t.Fatal(err)
			}
			run, d := f.start(t, wf, tc.declared)
			if d.StandingFull {
				t.Errorf("admission: %+v, want the other grant's own access", d)
			}
			f.expect(t, "on", run, tc.reaches)
			if a := f.access(t, 1, wf); a.EffectiveAccess != tc.panel || !a.StandingFull {
				t.Errorf("the panel says %+v, want %s", a, tc.panel)
			}
			if _, err := f.admin.RevokeStandingFullPDW(ctx, 1, "zach", s.GrantID); err != nil {
				t.Fatal(err)
			}
			f.expect(t, "off", run, tc.reaches)
		})
	}
}

// Only the owner's confirmed decision on the review they saw turns full access on, and only over
// standing read in effect; every other is refused and changes nothing. The broker's role cannot set
// it, no other grant can carry it, and revoking standing read takes it with it.
func TestStandingFullPDWRefusals(t *testing.T) {
	t.Parallel()
	f := setupStanding(t)
	enable := func(by string, c StandingPDWReadChoice) error {
		_, err := f.admin.EnableStandingFullPDW(ctx, 1, by, c)
		return err
	}
	var refused *RefusedError
	if err := enable("zach", StandingPDWReadChoice{Confirm: true, ReviewToken: f.standing(t, 1).FullReviewToken}); !errors.As(err, &refused) {
		t.Fatalf("standing read off: %v", err)
	}
	seen := f.standing(t, 1).FullReviewToken
	f.turnOnRead(t)
	s := f.standing(t, 1)
	var bad *InputError
	if err := enable("zach", StandingPDWReadChoice{ReviewToken: s.FullReviewToken}); !errors.As(err, &bad) {
		t.Fatalf("unconfirmed: %v", err)
	}
	if err := enable("", StandingPDWReadChoice{Confirm: true, ReviewToken: s.FullReviewToken}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("no owner: %v", err)
	}
	for name, tok := range map[string]string{"before standing read": seen, "standing read's own review": s.ReviewToken} {
		if err := enable("zach", StandingPDWReadChoice{Confirm: true, ReviewToken: tok}); !errors.Is(err, ErrStale) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := f.admin.RevokeStandingFullPDW(ctx, 1, "zach", s.GrantID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("turning off what is not on: %v", err)
	}
	if _, err := f.b.DB.Exec(ctx, `UPDATE secret_grants SET full_access_at = now(), full_access_by = 'broker'`); err == nil {
		t.Fatal("the broker's role turned full access on")
	}
	other := f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "repo", Principal: "acme", Access: "read"})
	if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_grants SET full_access_at = now(), full_access_by = 'zach' WHERE id = $1`, other); err == nil {
		t.Fatal("a repository grant carries standing full access")
	}
	if s := f.standing(t, 1); s.FullState != "off" || f.policyEvents(t, 1, "standing_full_enabled") != 0 {
		t.Fatalf("a refused decision changed something: %+v", s)
	}

	if s = f.turnOnFull(t); s.FullState != "on" {
		t.Fatalf("on: %+v", s)
	}
	if err := enable("zach", StandingPDWReadChoice{Confirm: true, ReviewToken: s.FullReviewToken}); !errors.Is(err, ErrConflict) {
		t.Fatalf("twice: %v", err)
	}
	if _, err := f.admin.RevokeStandingFullPDW(ctx, 1, "zach", other); !errors.Is(err, ErrStale) {
		t.Fatalf("another grant: %v", err)
	}
	if _, err := f.admin.RevokeStandingPDWRead(ctx, 1, "zach", s.GrantID); err != nil {
		t.Fatal(err)
	}
	f.turnOnRead(t)
	if s := f.standing(t, 1); s.State != "on" || s.FullState != "off" {
		t.Fatalf("standing read turned on again: %+v", s)
	}
}

// Releases that do not know full access fail closed. PDW settings and a workflow's panel say
// nothing of it until a broker that enforces it reports; the saved grant still reads as read, so an
// older broker gives read; and this broker gives read to a run an older server admitted, which
// records no admission, and on a schema without it.
func TestStandingFullPDWMixedReleases(t *testing.T) {
	t.Parallel()
	f := setupStanding(t)
	plain, reader, writer := f.workflow(t, ""), f.workflow(t, "read"), f.workflow(t, "write")
	f.turnOnRead(t)
	f.turnOnFull(t)
	run, _ := f.start(t, plain, "")
	for declared, wf := range map[string]string{"": plain, "write": writer} {
		older, d := f.startOlder(t, wf, declared)
		if d.Access != "read" {
			t.Errorf("an older server is told a workflow that names %q has %q, want read", declared, d.Access)
		}
		f.expect(t, "an older server's run, workflow names "+declared, older, "read")
	}

	panel := func(wf string) string { return f.access(t, 1, wf).EffectiveAccess }
	report := func(caps ...string) {
		t.Helper()
		if _, err := f.d.Owner.Exec(ctx, `INSERT INTO secret_broker_status (account_id, version, capabilities, started_at, seen_at) VALUES (1, 'v', $1, now(), now())
			ON CONFLICT (account_id) DO UPDATE SET capabilities = excluded.capabilities, seen_at = now()`, caps); err != nil {
			t.Fatal(err)
		}
	}
	if s := f.standing(t, 1); s.BrokerEnforcesFull || panel(plain) != "read" {
		t.Fatalf("no broker reported: %+v, panel %s", s, panel(plain))
	}
	report("standing_v2_read")
	if s := f.standing(t, 1); s.BrokerEnforcesFull || !s.BrokerEnforcesStanding || panel(plain) != "read" || !f.access(t, 1, plain).StandingFull {
		t.Fatalf("an older broker: %+v, panel %s", s, panel(plain))
	}
	if err := f.b.ReportStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if s := f.standing(t, 1); !s.BrokerEnforcesFull || panel(plain) != "write" || panel(reader) != "read" {
		t.Fatalf("this broker: %+v, panels %s and %s", s, panel(plain), panel(reader))
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_broker_status SET seen_at = now() - interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	if s := f.standing(t, 1); s.BrokerEnforcesFull || panel(plain) != "read" {
		t.Fatalf("a broker not seen lately: %+v, panel %s", s, panel(plain))
	}

	// What an older broker matches: principal all and access read.
	var access string
	if err := f.d.Owner.QueryRow(ctx, `SELECT access FROM secret_grants WHERE principal_kind = 'v2_workflows' AND principal = 'all' AND revoked_at IS NULL`).Scan(&access); err != nil || access != "read" {
		t.Fatalf("the standing grant reads as %q to an older broker (%v), want read", access, err)
	}
	f.expect(t, "this broker and schema", run, "read write")
	if _, err := f.d.Owner.Exec(ctx, `ALTER TABLE secret_requests DROP COLUMN admitted_access`); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "no admitted_access", run, "read")
	if _, err := f.d.Owner.Exec(ctx, `ALTER TABLE secret_grants DROP COLUMN full_access_at CASCADE`); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "the schema before it", run, "read")
	if d := f.decideAs(t, 1, f.runAt(t, 1, plain, "container", f.clk.now()), "read"); d.Status != "granted" || d.Access != "read" || d.StandingFull {
		t.Fatalf("admission on the schema before it: %+v", d)
	}
}
