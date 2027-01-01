package secretbroker

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// githubSetup is setup with the github_app engine on a fake GitHub where the App is installed on
// acme, and account 1's run f.run working on github.com/acme/app.
func githubSetup(t *testing.T) (fixture, *fakeGitHub) {
	t.Helper()
	f := setup(t)
	gh := newFakeGitHub(t, f.clk.now)
	f.b.GitHub = gh.app(t)
	if err := f.b.PutRoot(ctx, 1, GitHubAppKeyRoot, gh.keyPEM()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET repo_url = 'github.com/Acme/App' WHERE id = $1`, f.run); err != nil {
		t.Fatal(err)
	}
	return f, gh
}

func (f fixture) gateway(t *testing.T, tok, container string, routes ...string) string {
	t.Helper()
	gw, _, err := f.creds.MintGateway(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: container}, runcreds.GatewaySpec{Routes: routes})
	if err != nil {
		t.Fatal(err)
	}
	return gw.Reveal()
}

func (f fixture) landLease(t *testing.T, account int64, repo, run string, ttl time.Duration) string {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO repo_land_leases (account_id, repo, run_id, acquired_at, expires_at)
		VALUES ($1, $2, $3, $4, $5) RETURNING id::text`, account, repo, run, f.clk.now(), f.clk.now().Add(ttl)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f fixture) noRowHolds(t *testing.T, secret string) {
	t.Helper()
	for _, tbl := range []string{"secret_github_tokens", "audit", "derived_credentials", "secret_catalog", "secret_broker_roots"} {
		var n int
		if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` x WHERE strpos(to_jsonb(x)::text, $1) > 0`, secret).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%s holds the token", tbl)
		}
	}
}

func TestGitHubReadTokenForTheRunsRepository(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	tok, c := f.mint(t, 1, f.run, "c1")
	req := GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/app.git"}
	got, err := f.b.GitHubCredential(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	mints, _, _ := gh.state()
	if len(mints) != 1 {
		t.Fatalf("mints %+v", mints)
	}
	m := mints[0]
	want := map[string]string{"contents": "read", "metadata": "read"}
	if m.Installation != 42 || len(m.Repositories) != 1 || m.Repositories[0] != "app" || !maps.Equal(m.Permissions, want) {
		t.Fatalf("minted %+v", m)
	}
	if got.Token.Reveal() != m.Token || got.Repo != "github.com/acme/app" || got.Profile != "read" || got.Delivery != "credential_helper" ||
		got.CredentialID == "" || !got.ExpiresAt.After(f.clk.now().Add(59*time.Minute)) {
		t.Fatalf("token %+v", got)
	}
	var kind, delivery, ref, root, profile string
	var perms map[string]string
	var sealed []byte
	if err := f.d.Owner.QueryRow(ctx, `SELECT d.kind, d.delivery, d.upstream_ref, d.run_credential_id::text, t.profile, t.permissions, t.sealed
		FROM derived_credentials d JOIN secret_github_tokens t ON t.derived_credential_id = d.id WHERE d.id = $1`, got.CredentialID).
		Scan(&kind, &delivery, &ref, &root, &profile, &perms, &sealed); err != nil {
		t.Fatal(err)
	}
	if kind != "github_installation" || delivery != "credential_helper" || ref != "github.com/acme/app" || root != c.ID ||
		profile != "read" || !maps.Equal(perms, want) || len(sealed) == 0 {
		t.Fatalf("rows %s %s %s %s %s %v", kind, delivery, ref, root, profile, perms)
	}
	f.noRowHolds(t, m.Token)
	// While it has more than ten minutes left, the run gets the same token (the host agent
	// heartbeats the root meanwhile).
	beat := func(d time.Duration) {
		t.Helper()
		for ; d > 0; d -= 10 * time.Minute {
			f.clk.add(min(d, 10*time.Minute))
			if _, err := f.creds.Heartbeat(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	beat(49 * time.Minute)
	again, err := f.b.GitHubCredential(ctx, req)
	if err != nil || again.Token.Reveal() != m.Token || again.CredentialID != got.CredentialID {
		t.Fatalf("again: %v %+v", err, again)
	}
	if mints, _, _ := gh.state(); len(mints) != 1 {
		t.Fatalf("minted again: %d", len(mints))
	}
	// Then a new one.
	beat(2 * time.Minute)
	fresh, err := f.b.GitHubCredential(ctx, req)
	if err != nil || fresh.Token.Reveal() == m.Token || fresh.CredentialID == got.CredentialID {
		t.Fatalf("fresh: %v %+v", err, fresh)
	}
	if f.events(t, "mint") != 3 || f.events(t, "fetch") != 3 { // the run credential's, two tokens'; three fetches
		t.Fatalf("mint %d fetch %d", f.events(t, "mint"), f.events(t, "fetch"))
	}
}

func TestGitHubRefusesWhatTheRunMayNotHave(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	tok, _ := f.mint(t, 1, f.run, "c1")
	req := func(repo string) GitHubCredentialRequest {
		return GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: repo}
	}
	var denied *DeniedError
	_, err := f.b.GitHubCredential(ctx, req("github.com/acme/secret-sauce"))
	if !errors.As(err, &denied) || !strings.Contains(err.Error(), "github.com/acme/secret-sauce is not granted to this run") {
		t.Fatalf("another repository: %v", err)
	}
	for _, bad := range []string{"", "acme/app", "gitlab.com/acme/app", "github.com/acme", "github.com/acme/app/extra", "github.com/../app", "github.com/acme/..", "github.com/ac me/app"} {
		if _, err := f.b.GitHubCredential(ctx, req(bad)); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if _, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c2", Repo: "github.com/acme/app"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("another container: %v", err)
	}
	// A run on a repository where the App is not installed is told so.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET repo_url = 'github.com/elsewhere/app' WHERE id = $1`, f.run); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.GitHubCredential(ctx, req("github.com/elsewhere/app")); !errors.As(err, &denied) || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("not installed: %v", err)
	}
	// Account 2's run on the same repository has no App key sealed.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET repo_url = 'github.com/acme/app' WHERE id = $1`, f.acct2Run); err != nil {
		t.Fatal(err)
	}
	tok2, _ := f.mint(t, 2, f.acct2Run, "c9")
	if _, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok2, Host: "host-a", ContainerID: "c9", Repo: "github.com/acme/app"}); !errors.Is(err, ErrEngine) {
		t.Fatalf("no key: %v", err)
	}
	// No engine at all.
	f.b.GitHub = nil
	if _, err := f.b.GitHubCredential(ctx, req("github.com/acme/app")); !errors.Is(err, ErrEngine) {
		t.Fatalf("no engine: %v", err)
	}
	if mints, _, _ := gh.state(); len(mints) != 0 {
		t.Fatalf("minted %+v", mints)
	}
	if f.events(t, "deny") < 2 {
		t.Fatalf("deny events %d", f.events(t, "deny"))
	}
}

func TestGitHubCatalogGrantsAnotherRepository(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	lib := CatalogEntry{Name: "github.com/Acme/Lib", Engine: "github_app", Sensitivity: "high"}
	f.catalog(t, 1, lib)
	f.grant(t, 1, GrantSpec{Catalog: "github.com/acme/lib", PrincipalKind: "workflow", Principal: f.wf})
	tok, _ := f.mint(t, 1, f.run, "c1")
	req := GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/lib"}
	var denied *DeniedError
	if _, err := f.b.GitHubCredential(ctx, req); !errors.As(err, &denied) || !strings.Contains(err.Error(), "not requested") {
		t.Fatalf("granted, not requested: %v", err)
	}
	ds := f.request(t, 1, f.run, "github.com/acme/lib")
	if ds[0].Status != "awaiting_approval" {
		t.Fatalf("decisions %+v", ds)
	}
	var pending *PendingError
	if _, err := f.b.GitHubCredential(ctx, req); !errors.As(err, &pending) || pending.ApprovalID != ds[0].ApprovalID {
		t.Fatalf("before approval: %v", err)
	}
	if err := f.admin.DecideApproval(ctx, 1, "zach", ds[0].ApprovalID, true); err != nil {
		t.Fatal(err)
	}
	got, err := f.b.GitHubCredential(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	mints, _, _ := gh.state()
	if len(mints) != 1 || mints[0].Repositories[0] != "lib" || got.Repo != "github.com/acme/lib" {
		t.Fatalf("minted %+v, got %+v", mints, got)
	}
	// It is not a vault secret: the secret routes refuse it.
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "github.com/acme/lib"}); !errors.As(err, &denied) ||
		!strings.Contains(err.Error(), "git-credential") {
		t.Fatalf("fetched as a secret: %v", err)
	}
	// Another workflow's run was not granted it.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET repo_url = 'github.com/acme/other' WHERE id = $1`, f.otherRun); err != nil {
		t.Fatal(err)
	}
	f.request(t, 1, f.otherRun, "github.com/acme/lib")
	tokOther, _ := f.mint(t, 1, f.otherRun, "c2")
	if _, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tokOther, Host: "host-a", ContainerID: "c2", Repo: "github.com/acme/lib"}); !errors.As(err, &denied) {
		t.Fatalf("other workflow: %v", err)
	}
}

func TestGitHubLandTokenOnlyUnderTheLeaseAndOnlyToTheGateway(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	tok, _ := f.mint(t, 1, f.run, "c1")
	var denied *DeniedError
	land := func(gw string) (GitHubToken, error) {
		return f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"})
	}
	// Without the land route.
	readOnly := f.gateway(t, tok, "c1", "git")
	if _, err := land(readOnly); !errors.As(err, &denied) || !strings.Contains(err.Error(), "land") {
		t.Fatalf("without the land route: %v", err)
	}
	// The gateway's read token (clone and fetch through /git/) needs only the git route.
	read, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: readOnly, Host: "host-a", Repo: "github.com/acme/app", Profile: "read"})
	if err != nil || read.Delivery != "proxy" || read.Profile != "read" {
		t.Fatalf("gateway read: %v %+v", err, read)
	}
	if _, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: f.gateway(t, tok, "c1", "secrets"), Host: "host-a", Repo: "github.com/acme/app", Profile: "read"}); !errors.As(err, &denied) {
		t.Fatalf("without the git route: %v", err)
	}
	gw := f.gateway(t, tok, "c1", "git", "land")
	if _, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-b", Repo: "github.com/acme/app", Profile: "land"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("from another host: %v", err)
	}
	// Without the land lease.
	if _, err := land(gw); !errors.As(err, &denied) || !strings.Contains(err.Error(), "land lease") {
		t.Fatalf("without the lease: %v", err)
	}
	// Another run's lease is not this run's.
	other := f.landLease(t, 1, "github.com/acme/app", f.otherRun, 10*time.Minute)
	if _, err := land(gw); !errors.As(err, &denied) {
		t.Fatalf("another run's lease: %v", err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_land_leases SET released_at = $2 WHERE id = $1`, other, f.clk.now()); err != nil {
		t.Fatal(err)
	}
	lease := f.landLease(t, 1, "github.com/acme/app", f.run, 10*time.Minute)
	w, err := land(gw)
	if err != nil {
		t.Fatal(err)
	}
	mints, _, _ := gh.state()
	last := mints[len(mints)-1]
	if !maps.Equal(last.Permissions, map[string]string{"contents": "write", "metadata": "read"}) || last.Token != w.Token.Reveal() ||
		w.Profile != "land" || w.Delivery != "proxy" {
		t.Fatalf("land mint %+v, token %+v", last, w)
	}
	var leaseID string
	if err := f.d.Owner.QueryRow(ctx, `SELECT land_lease_id::text FROM secret_github_tokens WHERE derived_credential_id = $1`, w.CredentialID).Scan(&leaseID); err != nil || leaseID != lease {
		t.Fatalf("lease %q %v", leaseID, err)
	}
	// The container's route has no write profile at all: it gets a read token.
	r, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/app"})
	if err != nil || r.Profile != "read" || r.Token.Reveal() == w.Token.Reveal() {
		t.Fatalf("container token %v %+v", err, r)
	}
	// The lease ends: the broker deletes the write token upstream.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_land_leases SET released_at = $2 WHERE id = $1`, lease, f.clk.now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if !gh.revoked(w.Token.Reveal()) || gh.revoked(r.Token.Reveal()) || gh.revoked(read.Token.Reveal()) {
		t.Fatalf("revoked: land %v read %v gateway read %v", gh.revoked(w.Token.Reveal()), gh.revoked(r.Token.Reveal()), gh.revoked(read.Token.Reveal()))
	}
	if _, err := land(gw); !errors.As(err, &denied) {
		t.Fatalf("after the lease: %v", err)
	}
	// A lease past its expiry is over too.
	f.landLease(t, 1, "github.com/acme/app", f.run, 5*time.Minute)
	w2, err := land(gw)
	if err != nil {
		t.Fatal(err)
	}
	f.clk.add(6 * time.Minute)
	if _, err := land(gw); !errors.As(err, &denied) {
		t.Fatalf("expired lease: %v", err)
	}
	if _, err := f.b.Sweep(ctx); err != nil || !gh.revoked(w2.Token.Reveal()) {
		t.Fatalf("expired lease's token: %v", err)
	}
}

func TestGitHubTokensAreDeletedOnCascadeRevoke(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	tok, _ := f.mint(t, 1, f.run, "c1")
	got, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	gh.mu.Lock()
	gh.failNext = 1
	gh.mu.Unlock()
	if err := f.creds.Revoke(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, "container_exit"); err != nil {
		t.Fatal(err)
	}
	state := func() (string, bool) {
		var result string
		var sealed bool
		if err := f.d.Owner.QueryRow(ctx, `SELECT d.revoke_result, t.sealed IS NOT NULL FROM derived_credentials d
			JOIN secret_github_tokens t ON t.derived_credential_id = d.id WHERE d.id = $1`, got.CredentialID).Scan(&result, &sealed); err != nil {
			t.Fatal(err)
		}
		return result, sealed
	}
	// GitHub fails: the result says so, and the sealed token stays to try again.
	if _, err := f.b.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if result, sealed := state(); !strings.HasPrefix(result, "failed:") || !sealed || gh.revoked(got.Token.Reveal()) {
		t.Fatalf("after a failure: %q sealed %v", result, sealed)
	}
	if _, err := f.b.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if result, sealed := state(); result != "ok" || sealed || !gh.revoked(got.Token.Reveal()) {
		t.Fatalf("after the retry: %q sealed %v", result, sealed)
	}
	if n, err := f.b.Sweep(ctx); err != nil || n != 0 {
		t.Fatalf("swept again %d %v", n, err)
	}
	var revokes int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit WHERE action = 'secret.revoke' AND data->>'derived_credential_id' = $1`, got.CredentialID).Scan(&revokes); err != nil || revokes != 2 {
		t.Fatalf("revoke events %d %v", revokes, err)
	}
}

func TestGitHubTokensPastTheirExpiryAreNotCalledIn(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	tok, _ := f.mint(t, 1, f.run, "c1")
	got, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	f.clk.add(61 * time.Minute)
	if _, err := f.b.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var result string
	var sealed bool
	if err := f.d.Owner.QueryRow(ctx, `SELECT d.revoke_result, t.sealed IS NOT NULL FROM derived_credentials d
		JOIN secret_github_tokens t ON t.derived_credential_id = d.id WHERE d.id = $1`, got.CredentialID).Scan(&result, &sealed); err != nil {
		t.Fatal(err)
	}
	if _, deletes, _ := gh.state(); result != "already_expired" || sealed || deletes != 0 {
		t.Fatalf("%q sealed %v deletes %d", result, sealed, deletes)
	}
}

func TestGitHubRefusesATokenWithMoreThanItAskedFor(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	tok, _ := f.mint(t, 1, f.run, "c1")
	for _, extra := range []map[string]string{{"workflows": "write"}, {"contents": "write"}, {"administration": "read"}, {"actions": "write"}, {"issues": "read"}} {
		gh.mu.Lock()
		gh.extra = extra
		gh.mu.Unlock()
		if _, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/app"}); err == nil {
			t.Fatalf("accepted a token with %v", extra)
		}
		mints, deletes, _ := gh.state()
		if !gh.revoked(mints[len(mints)-1].Token) || deletes != len(mints) {
			t.Fatalf("%v: the token was not deleted upstream", extra)
		}
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_github_tokens`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("recorded %d %v", n, err)
	}
}

func TestGitHubProfilesNeverAskForCIOrSettings(t *testing.T) {
	t.Parallel()
	for name, perms := range githubProfiles {
		for _, never := range []string{"workflows", "administration", "secrets"} {
			if _, ok := perms[never]; ok {
				t.Fatalf("%s asks for %s", name, never)
			}
		}
		if perms["actions"] == "write" {
			t.Fatalf("%s asks for actions:write", name)
		}
	}
	if !maps.Equal(githubProfiles["read"], map[string]string{"contents": "read", "metadata": "read"}) ||
		!maps.Equal(githubProfiles["land"], map[string]string{"contents": "write", "metadata": "read"}) {
		t.Fatalf("profiles %v", githubProfiles)
	}
}

func TestGitHubTokensTableRefusesCIAndSettingsPermissions(t *testing.T) {
	t.Parallel()
	f, _ := githubSetup(t)
	tok, _ := f.mint(t, 1, f.run, "c1")
	got, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	for _, perms := range []string{`{"workflows":"write"}`, `{"administration":"read"}`, `{"secrets":"read"}`, `{"actions":"write"}`} {
		if _, err := f.d.Owner.Exec(ctx, `UPDATE secret_github_tokens SET permissions = $2::jsonb WHERE derived_credential_id = $1`, got.CredentialID, perms); err == nil {
			t.Fatalf("stored %s", perms)
		}
	}
	// The broker's role can clear a sealed token, not put one back.
	if _, err := f.b.DB.Exec(ctx, `UPDATE secret_github_tokens SET sealed = '\x00'::bytea WHERE derived_credential_id = $1`, got.CredentialID); err == nil {
		t.Fatal("the broker's role resealed a token")
	}
}

func TestGitHubAppJWT(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	gh := newFakeGitHub(t, func() time.Time { return now })
	a := gh.app(t)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(gh.key)
	if err != nil {
		t.Fatal(err)
	}
	for _, pemKey := range [][]byte{gh.keyPEM(), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})} {
		key, err := parseGitHubAppKey(pemKey)
		if err != nil {
			t.Fatal(err)
		}
		jwt, err := a.jwt(key, now)
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(jwt, ".")
		var claims map[string]any
		if err := json.Unmarshal(mustB64(t, parts[1]), &claims); err != nil {
			t.Fatal(err)
		}
		if claims["iss"] != "123456" || claims["iat"].(float64) != float64(now.Add(-time.Minute).Unix()) ||
			claims["exp"].(float64) != float64(now.Add(9*time.Minute).Unix()) {
			t.Fatalf("claims %v", claims)
		}
	}
	other, _ := rsa.GenerateKey(rand.Reader, 1024)
	for _, bad := range [][]byte{nil, []byte("not a key"), pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("junk")})} {
		if _, err := parseGitHubAppKey(bad); err == nil {
			t.Fatalf("parsed %q", bad)
		}
	}
	if _, err := parseGitHubAppKey(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(other)})); err == nil {
		t.Fatal("parsed a 1024-bit key")
	}
	for _, c := range []GitHubConfig{{AppID: ""}, {AppID: "12x"}, {AppID: "1", APIURL: "ftp://example.com"}} {
		if _, err := NewGitHubApp(c); err == nil {
			t.Fatalf("config %+v", c)
		}
	}
}

func TestAdminGitHubAppEntries(t *testing.T) {
	t.Parallel()
	f := setup(t)
	id := f.catalog(t, 1, CatalogEntry{Name: " github.com/Acme/Lib ", Engine: "github_app", Sensitivity: "low"})
	var name, engine, item, approval string
	if err := f.d.Owner.QueryRow(ctx, `SELECT name, engine, vault_item_id, coalesce(approval, '') FROM secret_catalog WHERE id = $1`, id).
		Scan(&name, &engine, &item, &approval); err != nil {
		t.Fatal(err)
	}
	if name != "github.com/acme/lib" || engine != "github_app" || item != "" {
		t.Fatalf("%s %s %q", name, engine, item)
	}
	for _, e := range []CatalogEntry{
		{Name: "acme/lib", Engine: "github_app"},
		{Name: "github.com/acme/lib.git", Engine: "github_app"},
		{Name: "gitlab.com/acme/lib", Engine: "github_app"},
		{Name: "github.com/acme/other", Engine: "github_app", VaultItemID: "item-api"},
		{Name: "github.com/acme/other", Engine: "github_app", ProxyRule: json.RawMessage(`{"host":"api.github.com","header":"Authorization: Bearer {{value}}"}`)},
		{Name: "github.com/acme/other", Engine: "github_app", Sensitivity: "spend"},
		{Name: "github.com/acme/other", Engine: "github_app", Approval: "per_use"},
		{Name: "acme/X", Engine: "vault", VaultItemID: "item-api"},
	} {
		var in *InputError
		if _, err := f.admin.CreateCatalog(ctx, 1, "zach", e); !errors.As(err, &in) {
			t.Fatalf("%+v: %v", e, err)
		}
	}
	// Its approval can be raised to per_run.
	if err := f.admin.UpdateCatalog(ctx, 1, id, CatalogEntry{Name: "github.com/acme/lib", Engine: "github_app", Approval: "per_run"}); err != nil {
		t.Fatal(err)
	}
}
