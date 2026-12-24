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
