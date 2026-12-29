package secretbroker

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

const demoRepo = "github.com/example/demo"

// repoRun makes f.run a V2 run in github.com/example/demo whose pinned environment asks for names.
func (f fixture) repoRun(t *testing.T, names ...string) {
	t.Helper()
	needs := []map[string]string{}
	for _, n := range names {
		needs = append(needs, map[string]string{"name": n, "why": "the demo's tests call it"})
	}
	def, _ := json.Marshal(map[string]any{"version": 1, "secrets": needs})
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET repo = 'https://github.com/Example/Demo', repo_url = $2 WHERE id = $1`, f.run, demoRepo); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO run_environments (run_id, account_id, found, commit_sha, definition, pinned_at)
		VALUES ($1, 1, true, repeat('a', 40), $2::jsonb, now())
		ON CONFLICT (run_id) DO UPDATE SET definition = EXCLUDED.definition`, f.run, string(def)); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) repoAccess(t *testing.T, catalog string) RepoProxySecretAccess {
	t.Helper()
	a, err := f.admin.ProxySecretRepo(ctx, 1, catalog, demoRepo)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (f fixture) repoGrant(t *testing.T, catalog string, until time.Time, approval string) (RepoProxySecretAccess, error) {
	t.Helper()
	return f.admin.GrantProxySecretRepo(ctx, 1, "zach", catalog, RepoProxySecretGrant{Repo: "github.com/Example/Demo", ExpiresAt: &until,
		Approval: approval, ReviewDigest: f.repoAccess(t, catalog).ReviewDigest})
}

// A repository's request reaches its run only with the owner's grant to that repository: ungranted
// before it, awaiting its per-run approval after it, and ungranted again once it is revoked. The
// grant and its end are both audited.
func TestRepositoryGrantMeetsTheRepositorysRequest(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec())
	if err != nil {
		t.Fatal(err)
	}
	f.repoRun(t, p.Name, "not-registered")
	ask := func() map[string]string {
		t.Helper()
		ds, err := f.b.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{
			{Name: p.Name, Source: "repo", Delivery: "proxy", Why: "the demo's tests call it"},
			{Name: "not-registered", Source: "repo", Delivery: "proxy", Why: "the demo's tests call it"}})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, d := range ds {
			out[d.Name] = d.Status
		}
		return out
	}
	if got := ask(); got[p.Name] != "ungranted" || got["not-registered"] != "unknown" {
		t.Fatalf("before a grant: %v", got)
	}
	if a := f.repoAccess(t, p.CatalogID); a.State != "none" || !a.Declared || a.Why != "the demo's tests call it" || !a.Eligible {
		t.Fatalf("before: %+v", a)
	}
	a, err := f.repoGrant(t, p.CatalogID, f.clk.now().Add(time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	if a.State != "granted" || a.Repo != demoRepo || a.GrantDelivery != "proxy" || a.GrantApproval != "per_run" || a.GrantGrantedBy != "zach" {
		t.Fatalf("granted: %+v", a)
	}
	if got := ask(); got[p.Name] != "awaiting_approval" || got["not-registered"] != "unknown" {
		t.Fatalf("after the grant: %v", got)
	}
	if a, err = f.admin.RevokeProxySecretRepoGrant(ctx, 1, "zach", p.CatalogID, a.GrantID); err != nil || a.State != "none" {
		t.Fatalf("revoked: %+v %v", a, err)
	}
	if got := ask(); got[p.Name] != "ungranted" {
		t.Fatalf("after the revoke: %v", got)
	}
	var grants, revokes int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action = 'proxy_secret.grant'), count(*) FILTER (WHERE action = 'proxy_secret.revoke')
		FROM audit_events WHERE account_id = 1 AND summary ->> 'repo' = $1`, demoRepo).Scan(&grants, &revokes); err != nil || grants != 1 || revokes != 1 {
		t.Fatalf("audited %d grants, %d revokes: %v", grants, revokes, err)
	}
}

// What a repository grant refuses: a stale review, a term past the cap, an entry that is not a safe
// proxy one, a repository the account does not work in, and one already granted more broadly or
// under another of its names.
func TestRepositoryGrantRefusals(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p, err := f.admin.RegisterProxySecret(ctx, 1, "zach", proxySpec())
	if err != nil {
		t.Fatal(err)
	}
	f.repoRun(t, p.Name)
	hour := f.clk.now().Add(time.Hour)
	var bad *InputError
	for name, g := range map[string]RepoProxySecretGrant{
		"no expiry":    {Repo: demoRepo},
		"past":         {Repo: demoRepo, ExpiresAt: new(f.clk.now().Add(-time.Hour))},
		"too long":     {Repo: demoRepo, ExpiresAt: new(f.clk.now().Add(MaxProxySecretGrant + time.Hour))},
		"no approval":  {Repo: demoRepo, ExpiresAt: &hour, Approval: "none"},
		"not a repo":   {Repo: "demo", ExpiresAt: &hour},
		"another site": {Repo: "gitlab.com/example/demo", ExpiresAt: &hour},
	} {
		g.ReviewDigest = f.repoAccess(t, p.CatalogID).ReviewDigest
		if _, err := f.admin.GrantProxySecretRepo(ctx, 1, "zach", p.CatalogID, g); !errors.As(err, &bad) {
			t.Errorf("%s: %v", name, err)
		}
	}
	digest := f.repoAccess(t, p.CatalogID).ReviewDigest
	if _, err := f.admin.GrantProxySecretRepo(ctx, 1, "zach", p.CatalogID, RepoProxySecretGrant{Repo: "github.com/example/unknown", ExpiresAt: &hour, ReviewDigest: digest}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown repository: %v", err)
	}
	if _, err := f.admin.GrantProxySecretRepo(ctx, 2, "user2", p.CatalogID, RepoProxySecretGrant{Repo: demoRepo, ExpiresAt: &hour, ReviewDigest: digest}); !errors.Is(err, ErrNotFound) {
		t.Errorf("another account: %v", err)
	}

	// The file's reason changed after the review, and then the same review confirmed twice.
	f.repoRun(t)
	stale := RepoProxySecretGrant{Repo: demoRepo, ExpiresAt: &hour, ReviewDigest: digest}
	if _, err := f.admin.GrantProxySecretRepo(ctx, 1, "zach", p.CatalogID, stale); !errors.Is(err, ErrStaleReview) {
		t.Fatalf("changed request: %v", err)
	}
	stale.ReviewDigest = f.repoAccess(t, p.CatalogID).ReviewDigest
	first, err := f.admin.GrantProxySecretRepo(ctx, 1, "zach", p.CatalogID, stale)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.GrantProxySecretRepo(ctx, 1, "zach", p.CatalogID, stale); !errors.Is(err, ErrStaleReview) {
		t.Fatalf("the same review twice: %v", err)
	}
	// A renewal replaces the grant and keeps its stricter approval; the old id ends nothing.
	strict, err := f.repoGrant(t, p.CatalogID, hour, "per_use")
	if err != nil || strict.GrantApproval != "per_use" || strict.GrantID == first.GrantID {
		t.Fatalf("renewed: %+v %v", strict, err)
	}
	if again, err := f.repoGrant(t, p.CatalogID, hour, "per_run"); err != nil || again.GrantApproval != "per_use" {
		t.Fatalf("renewal weakened: %+v %v", again, err)
	}
	if _, err := f.admin.RevokeProxySecretRepoGrant(ctx, 1, "zach", p.CatalogID, first.GrantID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale revoke: %v", err)
	}
	if _, err := f.admin.RevokeProxySecretRepoGrant(ctx, 2, "user2", p.CatalogID, f.repoAccess(t, p.CatalogID).GrantID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account's revoke: %v", err)
	}

	// A value delivered into the container is not granted here, nor is an entry of another engine.
	env := f.catalog(t, 1, CatalogEntry{Name: "example/ENV_KEY", VaultItemID: proxyItem, DeliveryDefault: "exec_env", Sensitivity: "high"})
	if _, err := f.repoGrant(t, env, hour, ""); !errors.As(err, &bad) {
		t.Errorf("exec_env entry: %v", err)
	}
	var pdw string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO secret_catalog (account_id, name, engine, delivery_default, sensitivity) VALUES (1, 'example/pdw', 'pdw', 'proxy', 'high') RETURNING id::text`).Scan(&pdw); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.GrantProxySecretRepo(ctx, 1, "zach", pdw, RepoProxySecretGrant{Repo: demoRepo, ExpiresAt: &hour, ReviewDigest: digest}); !errors.As(err, &bad) {
		t.Errorf("pdw entry: %v", err)
	}

	// One with no expiry, or under the repository's short name, is broader: revoked first, by its id.
	if _, err := f.admin.RevokeProxySecretRepoGrant(ctx, 1, "zach", p.CatalogID, f.repoAccess(t, p.CatalogID).GrantID); err != nil {
		t.Fatal(err)
	}
	for _, principal := range []string{demoRepo, "Demo", "https://github.com/Example/Demo"} {
		id := f.grant(t, 1, GrantSpec{Catalog: p.Name, PrincipalKind: "repo", Principal: principal})
		if _, err := f.repoGrant(t, p.CatalogID, hour, ""); !errors.Is(err, ErrBroaderRepoGrant) {
			t.Errorf("beside a grant to %s: %v", principal, err)
		}
		if _, err := f.admin.RevokeProxySecretRepoGrant(ctx, 1, "zach", p.CatalogID, id); err != nil {
			t.Fatal(err)
		}
	}
	// A workflow's grant is not a repository's to end, and an account-wide one's approval carries.
	wf := f.grant(t, 1, GrantSpec{Catalog: p.Name, PrincipalKind: "workflow", Principal: f.wf})
	if _, err := f.admin.RevokeProxySecretRepoGrant(ctx, 1, "zach", p.CatalogID, wf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a workflow's grant: %v", err)
	}
	f.grant(t, 1, GrantSpec{Catalog: p.Name, PrincipalKind: "account_default", Approval: "per_use"})
	if a, err := f.repoGrant(t, p.CatalogID, hour, ""); err != nil || a.GrantApproval != "per_use" || len(a.OtherGrants) != 1 {
		t.Fatalf("beside an account-wide grant: %+v %v", a, err)
	}
}

// fromRepo asks for name as f.run's repository's file does, and says what it comes to.
func (f fixture) fromRepo(t *testing.T, name string) string {
	t.Helper()
	ds, err := f.b.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{{Name: name, Source: "repo", Delivery: "proxy", Why: "the tests use it"}})
	if err != nil || len(ds) != 1 {
		t.Fatalf("%+v %v", ds, err)
	}
	return ds[0].Status
}

func (f fixture) requests(t *testing.T, name string) int {
	t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_requests WHERE run_id = $1 AND name = $2`, f.run, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A repository's file cannot ask for another repository, even one granted to the whole account with
// no approval, nor with a request made before the entry was registered.
func TestARepositoryCannotAskForAnotherRepository(t *testing.T) {
	t.Parallel()
	const private = "github.com/example/private"
	for _, early := range []bool{false, true} {
		f, gh := githubSetup(t)
		want := 0
		if early {
			if got := f.fromRepo(t, private); got != "unknown" {
				t.Fatalf("not registered: %s", got)
			}
			want = 1
		}
		f.catalog(t, 1, CatalogEntry{Name: private, Engine: "github_app", Sensitivity: "low", Approval: "none"})
		f.grant(t, 1, GrantSpec{Catalog: private, PrincipalKind: "account_default"})
		if got := f.fromRepo(t, private); got != "ungranted" || f.requests(t, private) != want {
			t.Fatalf("early %v: %s with %d requests", early, got, f.requests(t, private))
		}
		tok, _ := f.mint(t, 1, f.run, "c1")
		var denied *DeniedError
		if _, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: private}); !errors.As(err, &denied) {
			t.Fatalf("early %v: %v", early, err)
		}
		if early {
			// The stale row does not become the workflow's: that run stays refused.
			if ds := f.request(t, 1, f.run, private); ds[0].Status != "ungranted" {
				t.Fatalf("after a stale request: %+v", ds)
			}
		}
		if mints, _, _ := gh.state(); len(mints) != 0 {
			t.Fatalf("minted %+v", mints)
		}
	}
}

// Nor for PDW: its request is not recorded, so a workflow's read-only one is never kept out by it.
func TestARepositoryCannotAskForPDW(t *testing.T) {
	t.Parallel()
	for _, early := range []bool{false, true} {
		f := setupPDW(t, "read")
		if _, err := f.d.Owner.Exec(ctx, `DELETE FROM secret_requests WHERE run_id = $1`, f.run); err != nil {
			t.Fatal(err)
		}
		f.grant(t, 1, GrantSpec{Catalog: "pdw", PrincipalKind: "account_default"})
		if early { // as recorded before the entry was registered
			if _, err := f.d.Owner.Exec(ctx, `INSERT INTO secret_requests (account_id, run_id, name, delivery, source) VALUES (1, $1, 'pdw', 'proxy', 'repo')`, f.run); err != nil {
				t.Fatal(err)
			}
		}
		if got := f.fromRepo(t, "pdw"); got != "ungranted" {
			t.Fatalf("early %v: %s", early, got)
		}
		_, _, gw := f.gateway(t, 0, "pdw")
		var denied *DeniedError
		if _, err := f.b.PDWToken(ctx, sqlCall(gw)); !errors.As(err, &denied) || f.pdw.mintCount() != 0 {
			t.Fatalf("early %v: %v, %d mints", early, err, f.pdw.mintCount())
		}
		if early {
			continue
		}
		if f.requests(t, "pdw") != 0 {
			t.Fatal("the repository's request was recorded")
		}
		ds, err := f.b.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{{Name: "pdw", Source: "workflow", Access: "read"}})
		if err != nil || ds[0].Status != "granted" || ds[0].Access != "read" {
			t.Fatalf("the workflow's own: %+v %v", ds, err)
		}
	}
}

// The run page must use the same grant as the broker, even when a less specific
// grant would allow the repository's requested delivery.
func TestRunRepositorySecretsGrantPrecedence(t *testing.T) {
	t.Parallel()
	f := setup(t)
	const name = "example/ENV_KEY"
	f.catalog(t, 1, CatalogEntry{Name: name, VaultItemID: "item-api", DeliveryDefault: "exec_env", Sensitivity: "low"})
	f.repoRun(t, name)
	check := func(stage, want string) {
		t.Helper()
		got := f.fromRepo(t, name)
		var state string
		if err := f.d.Owner.QueryRow(ctx, `SELECT state FROM run_repository_secrets WHERE run_id = $1 AND name = $2`, f.run, name).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if got != want || state != want {
			t.Errorf("%s: broker %s, view %s, want %s", stage, got, state, want)
		}
	}
	f.grant(t, 1, GrantSpec{Catalog: name, PrincipalKind: "account_default", Delivery: "proxy"})
	check("account proxy", "granted")
	repo := f.grant(t, 1, GrantSpec{Catalog: name, PrincipalKind: "repo", Principal: demoRepo, Delivery: "tmpfs_file"})
	check("repository overrides account", "ungranted")
	if err := f.admin.RevokeGrant(ctx, 1, "zach", repo); err != nil {
		t.Fatal(err)
	}
	f.grant(t, 1, GrantSpec{Catalog: name, PrincipalKind: "repo", Principal: demoRepo, Delivery: "proxy"})
	wf := f.grant(t, 1, GrantSpec{Catalog: name, PrincipalKind: "workflow", Principal: f.wf, Delivery: "exec_env"})
	check("workflow overrides both proxy grants", "ungranted")
	if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_grants SET expires_at = now() - interval '1 day' WHERE id = $1`, wf); err != nil {
		t.Fatal(err)
	}
	check("expired workflow", "granted")
}

// Two names of the same repository can have different live grants. Neither
// insertion order nor which name pins the delivery may change the result.
func TestRunRepositorySecretsConflictingAliases(t *testing.T) {
	t.Parallel()
	const name = "example/ENV_KEY"
	proxy := GrantSpec{Catalog: name, PrincipalKind: "repo", Principal: demoRepo, Delivery: "proxy", Approval: "per_use"}
	env := GrantSpec{Catalog: name, PrincipalKind: "repo", Principal: "Demo", Delivery: "exec_env"}
	unpinned := GrantSpec{Catalog: name, PrincipalKind: "repo", Principal: "Demo", Approval: "per_run"}
	for _, tc := range []struct {
		name          string
		first, second GrantSpec
		broker, view  string
	}{
		{"proxy first", proxy, env, "ungranted", "ungranted"},
		{"exec_env first", env, proxy, "ungranted", "ungranted"},
		{"stricter first", proxy, unpinned, "per_use", "granted"},
		{"stricter last", unpinned, proxy, "per_use", "granted"},
	} {
		for _, swap := range []bool{false, true} {
			first, second := tc.first, tc.second
			if swap {
				first.Principal, second.Principal = second.Principal, first.Principal
			}
			t.Run(tc.name+"/"+first.Principal, func(t *testing.T) {
				t.Parallel()
				f := setup(t)
				f.catalog(t, 1, CatalogEntry{Name: name, VaultItemID: "item-api", DeliveryDefault: "exec_env", Sensitivity: "low"})
				f.repoRun(t, name)
				f.grant(t, 1, first)
				f.grant(t, 1, second)
				got := f.fromRepo(t, name)
				var state string
				if err := f.d.Owner.QueryRow(ctx, `SELECT state FROM run_repository_secrets WHERE run_id = $1 AND name = $2`, f.run, name).Scan(&state); err != nil {
					t.Fatal(err)
				}
				if got != tc.broker || state != tc.view {
					t.Errorf("broker %s, view %s, want %s and %s", got, state, tc.broker, tc.view)
				}
			})
		}
	}
}

// A grant that puts a static value in the container serves a workflow's request, never a
// repository's; an account-wide proxy grant serves both.
func TestARepositorysRequestIsDeliveredByProxyOnly(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, CatalogEntry{Name: "example/ENV_KEY", VaultItemID: "item-api", DeliveryDefault: "exec_env", Sensitivity: "low"})
	id := f.grant(t, 1, GrantSpec{Catalog: "example/ENV_KEY", PrincipalKind: "account_default", Delivery: "exec_env"})
	if got := f.fromRepo(t, "example/ENV_KEY"); got != "ungranted" {
		t.Fatalf("pinned to the container: %s", got)
	}
	tok, _ := f.mint(t, 1, f.run, "c1")
	var denied *DeniedError
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "example/ENV_KEY"}); !errors.As(err, &denied) {
		t.Fatalf("fetched: %v", err)
	}
	if err := f.admin.RevokeGrant(ctx, 1, "zach", id); err != nil {
		t.Fatal(err)
	}
	f.grant(t, 1, GrantSpec{Catalog: "example/ENV_KEY", PrincipalKind: "account_default", Delivery: "proxy"})
	if got := f.fromRepo(t, "example/ENV_KEY"); got != "granted" {
		t.Fatalf("an account-wide proxy grant: %s", got)
	}
}

// Standing full PDW, which opens to a workflow's run recorded with write, opens nothing to a
// repository: not to its request for pdw, nor to a run whose only request for it was its repository's,
// though that one is recorded with write. The workflow's own request keeps what it is entitled to.
func TestStandingFullPDWIsNotARepositorys(t *testing.T) {
	t.Parallel()
	f := setupStanding(t)
	f.turnOnRead(t)
	f.turnOnFull(t)
	wf := f.workflow(t, "")
	ask := func(run string) Decision {
		t.Helper()
		ds, err := f.b.Evaluate(ctx, 1, Owner{RunID: run}, []Requested{{Name: "pdw", Source: "repo", Delivery: "proxy", Access: "write"}})
		if err != nil || len(ds) != 1 {
			t.Fatalf("evaluate: %+v %v", ds, err)
		}
		return ds[0]
	}
	run, d := f.start(t, wf, "")
	if d.Status != "granted" || !d.StandingFull {
		t.Fatalf("the workflow's own: %+v", d)
	}
	f.expect(t, "the workflow's own", run, "read write")
	if d := ask(run); d.Status != "ungranted" || d.StandingFull || d.Access != "" {
		t.Errorf("its repository's: %+v", d)
	}
	f.expect(t, "after its repository asked", run, "read write")

	alone := f.runAt(t, 1, wf, "container", f.clk.now())
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO secret_requests (account_id, run_id, name, delivery, source, access, admitted_access)
		VALUES (1, $1, 'pdw', 'proxy', 'repo', 'write', 'write')`, alone); err != nil {
		t.Fatal(err)
	}
	if d := ask(alone); d.Status != "ungranted" || d.StandingFull {
		t.Errorf("a run only its repository asked for: %+v", d)
	}
	tok, _, err := f.creds.Mint(ctx, runcredsMint(alone))
	if err != nil {
		t.Fatal(err)
	}
	f.gw[alone] = f.gatewayFor(t, tok.Reveal())
	f.expect(t, "a run only its repository asked for", alone, "")
}
