package secretbroker

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

func seedConfirmedLandQueue(t *testing.T, f fixture, account int64, repo string) {
	t.Helper()
	now := f.clk.now()
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO repo_queue_settings
		(account_id, repo, mode, file_mode, stopped, updated_at, land_confirmed_at, land_confirmed_write, land_binding, land_policy, land_seal, land_rules)
		VALUES ($1, $2, 'land', 'land', false, $3, $3, $3, 'binding-1', 'policy-1', '\x01'::bytea, '{"branch":"main"}'::jsonb)
		ON CONFLICT (account_id, repo) DO UPDATE SET
			mode = excluded.mode, file_mode = excluded.file_mode, stopped = excluded.stopped,
			updated_at = excluded.updated_at, land_confirmed_at = excluded.land_confirmed_at,
			land_confirmed_write = excluded.land_confirmed_write, land_binding = excluded.land_binding,
			land_policy = excluded.land_policy, land_seal = excluded.land_seal, land_rules = excluded.land_rules`,
		account, repo, now); err != nil {
		t.Fatal(err)
	}
}

func seedContainerTrain(t *testing.T, f fixture, account int64, repo, host, state, runtime string) string {
	t.Helper()
	var endedAt any
	var phase any
	if state == "releasing" {
		phase = "pushing"
	} else {
		endedAt = f.clk.now()
	}
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO repo_merge_trains
		(account_id, repo, mode, state, position, host, runtime, container_id, release_phase, created_at, ended_at)
		VALUES ($1, $2, 'land', $3, 1, $4, $5, 'it-1-g0', $6, $7, $8) RETURNING id::text`,
		account, repo, state, host, runtime, phase, f.clk.now(), endedAt).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f fixture) mintTrain(t *testing.T, account int64, trainID, host, container string) (string, runcreds.Credential) {
	t.Helper()
	tok, c, err := f.creds.Mint(ctx, runcreds.MintRequest{AccountID: account, Host: host, Owner: runcreds.Owner{TrainID: trainID}, ContainerID: container})
	if err != nil {
		t.Fatal(err)
	}
	return tok.Reveal(), c
}

func (f fixture) trainLandLease(t *testing.T, account int64, repo, trainID string, ttl time.Duration) string {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO repo_land_leases (account_id, repo, train_id, acquired_at, expires_at)
		VALUES ($1, $2, $3, $4, $5) RETURNING id::text`, account, repo, trainID, f.clk.now(), f.clk.now().Add(ttl)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTrainGitHubReadAndLandTokensAndRevocation(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	seedConfirmedLandQueue(t, f, 1, "github.com/acme/app")
	trainID := seedContainerTrain(t, f, 1, "github.com/acme/app", "host-a", "releasing", "container")
	rootTok, _ := f.mintTrain(t, 1, trainID, "host-a", "it-1-g0")
	gwRead := f.gateway(t, rootTok, "it-1-g0", "git")
	gwLand := f.gateway(t, rootTok, "it-1-g0", "git", "land")

	// Read credential via agent.sock (GitHubCredential) and via gateway (GitHubProxy read).
	cred, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: rootTok, Host: "host-a", ContainerID: "it-1-g0", Repo: "github.com/acme/app"})
	if err != nil || cred.Profile != "read" || cred.Token.Reveal() == "" {
		t.Fatalf("train GitHubCredential: %+v %v", cred, err)
	}
	readProxy, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gwRead, Host: "host-a", Repo: "github.com/acme/app", Profile: "read"})
	if err != nil || readProxy.Profile != "read" || readProxy.Token.Reveal() == "" {
		t.Fatalf("train GitHubProxy read: %+v %v", readProxy, err)
	}

	// Land proxy refused without land route or without live train lease.
	var denied *DeniedError
	if _, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gwRead, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"}); !errors.As(err, &denied) {
		t.Fatalf("land without route: %v", err)
	}
	if _, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gwLand, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"}); !errors.As(err, &denied) || !strings.Contains(err.Error(), "land lease") {
		t.Fatalf("land without lease: %v", err)
	}

	// A run's land lease does NOT authorize a train's land token.
	runLeaseID := f.landLease(t, 1, "github.com/acme/app", f.run, 10*time.Minute)
	if _, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gwLand, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"}); !errors.As(err, &denied) {
		t.Fatalf("land under run lease: %v", err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_land_leases SET released_at = $1 WHERE id = $2`, f.clk.now(), runLeaseID); err != nil {
		t.Fatal(err)
	}

	// With a live train lease, mints single-repo contents:write, metadata:read (never workflows) and records land_lease_id.
	leaseID := f.trainLandLease(t, 1, "github.com/acme/app", trainID, 10*time.Minute)
	landTok, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gwLand, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"})
	if err != nil || landTok.Profile != "land" || landTok.Delivery != "proxy" || landTok.Token.Reveal() == "" {
		t.Fatalf("train GitHubProxy land: %+v %v", landTok, err)
	}
	mints, _, _ := gh.state()
	lastMint := mints[len(mints)-1]
	wantPerms := map[string]string{"contents": "write", "metadata": "read"}
	if len(lastMint.Repositories) != 1 || lastMint.Repositories[0] != "app" || !maps.Equal(lastMint.Permissions, wantPerms) {
		t.Fatalf("unexpected land mint: %+v", lastMint)
	}
	var recordedLease string
	if err := f.d.Owner.QueryRow(ctx, `SELECT coalesce(land_lease_id::text, '') FROM secret_github_tokens WHERE derived_credential_id = $1`, landTok.CredentialID).
		Scan(&recordedLease); err != nil || recordedLease != leaseID {
		t.Fatalf("land_lease_id = %q, want %q (err=%v)", recordedLease, leaseID, err)
	}

	// Releasing the lease causes Sweep to revoke the land token upstream immediately.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_land_leases SET released_at = $1 WHERE id = $2`, f.clk.now(), leaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if !gh.revoked(landTok.Token.Reveal()) {
		t.Fatal("train land token was not revoked upstream when its lease was released")
	}
	// Ending the train revokes the read tokens upstream as well.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_merge_trains SET state = 'superseded', release_phase = 'closed', ended_at = now() WHERE id = $1`, trainID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if !gh.revoked(cred.Token.Reveal()) || !gh.revoked(readProxy.Token.Reveal()) {
		t.Fatal("train read tokens were not revoked upstream when the train ended")
	}
}

func TestTrainCredentialCannotReachNonGitHubEnginesOrOtherRepos(t *testing.T) {
	t.Parallel()
	f, _ := githubSetup(t)
	seedConfirmedLandQueue(t, f, 1, "github.com/acme/app")

	// Set up a Vaultwarden static secret, a GitHub catalog entry for another repo, and PDW in the catalog.
	f.catalog(t, 1, CatalogEntry{Name: "acme/API_KEY", Engine: "static", VaultItemID: "v1", DeliveryDefault: "exec_env", Sensitivity: "low"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/API_KEY", PrincipalKind: "account_default"})
	f.catalog(t, 1, CatalogEntry{Name: "github.com/acme/other", Engine: "github_app", Sensitivity: "low"})
	f.grant(t, 1, GrantSpec{Catalog: "github.com/acme/other", PrincipalKind: "account_default"})

	trainID := seedContainerTrain(t, f, 1, "github.com/acme/app", "host-a", "releasing", "container")
	rootTok, _ := f.mintTrain(t, 1, trainID, "host-a", "it-1-g0")
	gw := f.gateway(t, rootTok, "it-1-g0", "git", "land", "pdw", "secrets", "ssh")

	var denied *DeniedError
	// Vaultwarden Fetch & Proxy refused.
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: rootTok, Host: "host-a", ContainerID: "it-1-g0", Name: "acme/API_KEY"}); !errors.As(err, &denied) {
		t.Fatalf("train Fetch allowed: %v", err)
	}
	if _, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: gw, Host: "host-a", Name: "acme/API_KEY"}); !errors.As(err, &denied) {
		t.Fatalf("train Proxy allowed: %v", err)
	}
	// PDW refused.
	if _, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodGet, Path: "/api/tools"}); !errors.As(err, &denied) {
		t.Fatalf("train PDWToken allowed: %v", err)
	}
	// SSH refused.
	if _, err := f.b.SSHSession(ctx, SSHRequest{GatewayToken: gw, Host: "host-a", Target: "prod", Command: "ls"}); !errors.As(err, &denied) {
		t.Fatalf("train SSHSession allowed: %v", err)
	}
	// Another repository (even if account-default granted in secret_catalog!) is refused.
	if _, err := f.b.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: rootTok, Host: "host-a", ContainerID: "it-1-g0", Repo: "github.com/acme/other"}); !errors.As(err, &denied) {
		t.Fatalf("train accessed catalog repo: %v", err)
	}
	if _, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/other", Profile: "read"}); !errors.As(err, &denied) {
		t.Fatalf("train proxy accessed catalog repo: %v", err)
	}
}

func TestTrainGitHubRefusesUnconfirmedOrStoppedQueue(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(t *testing.T, f fixture, trainID string)
	}{
		{"stopped", func(t *testing.T, f fixture, _ string) {
			_, err := f.d.Owner.Exec(ctx, `UPDATE repo_queue_settings SET stopped = true, stopped_at = now() WHERE account_id = 1`)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"mode_shadow", func(t *testing.T, f fixture, _ string) {
			_, err := f.d.Owner.Exec(ctx, `UPDATE repo_queue_settings SET mode = 'shadow' WHERE account_id = 1`)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"file_mode_shadow", func(t *testing.T, f fixture, _ string) {
			_, err := f.d.Owner.Exec(ctx, `UPDATE repo_queue_settings SET file_mode = 'shadow' WHERE account_id = 1`)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"updated_after_confirm", func(t *testing.T, f fixture, _ string) {
			_, err := f.d.Owner.Exec(ctx, `UPDATE repo_queue_settings SET updated_at = updated_at + interval '1 second' WHERE account_id = 1`)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"no_seal", func(t *testing.T, f fixture, _ string) {
			_, err := f.d.Owner.Exec(ctx, `UPDATE repo_queue_settings SET land_seal = NULL WHERE account_id = 1`)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"no_binding", func(t *testing.T, f fixture, _ string) {
			_, err := f.d.Owner.Exec(ctx, `UPDATE repo_queue_settings SET land_binding = NULL WHERE account_id = 1`)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"runtime_not_container", func(t *testing.T, f fixture, trainID string) {
			_, err := f.d.Owner.Exec(ctx, `UPDATE repo_merge_trains SET runtime = 'host' WHERE id = $1`, trainID)
			if err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, _ := githubSetup(t)
			seedConfirmedLandQueue(t, f, 1, "github.com/acme/app")
			trainID := seedContainerTrain(t, f, 1, "github.com/acme/app", "host-a", "releasing", "container")
			rootTok, _ := f.mintTrain(t, 1, trainID, "host-a", "it-1-g0")
			gw := f.gateway(t, rootTok, "it-1-g0", "git", "land")
			f.trainLandLease(t, 1, "github.com/acme/app", trainID, 10*time.Minute)

			tc.mutate(t, f, trainID)

			var denied *DeniedError
			if _, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"}); !errors.As(err, &denied) {
				t.Fatalf("%s: expected DeniedError, got %v", tc.name, err)
			}
		})
	}
}

// checkRepoFakeGitHub serves the GitHub REST endpoints used by Broker.GitHubCheckRepo.
type checkRepoFakeGitHub struct {
	t     *testing.T
	srv   *httptest.Server
	key   *rsa.PrivateKey
	appID string

	mu            sync.Mutex
	installed     bool
	suspended     bool
	perms         map[string]string
	defaultBranch string
	branchSHAs    map[string]string
	rules         []map[string]any
	rulesets      map[string]string // ruleset_id -> current_user_can_bypass ("never", "always", or "403")
	files         map[string]string // path -> content
	history       []map[string]any  // the default branch's commits, newest first
	mints         int
	deletes       int
	activeTokens  map[string]bool
}

func newCheckRepoFakeGitHub(t *testing.T) *checkRepoFakeGitHub {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g := &checkRepoFakeGitHub{
		t:             t,
		key:           key,
		appID:         "777888",
		installed:     true,
		perms:         map[string]string{"contents": "write", "metadata": "read", "pull_requests": "read"},
		defaultBranch: "main",
		branchSHAs:    map[string]string{"main": strings.Repeat("a", 40)},
		rules: []map[string]any{
			{"type": "deletion", "ruleset_id": 10},
			{"type": "non_fast_forward", "ruleset_id": 10},
		},
		rulesets: map[string]string{"10": "never"},
		files: map[string]string{
			".intelligence/queue.txt":    "mode land\n",
			".intelligence/release.json": `{"branch":"main","lane":"prod"}`,
		},
		activeTokens: map[string]bool{},
	}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *checkRepoFakeGitHub) keyPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(g.key)})
}

func (g *checkRepoFakeGitHub) app(t *testing.T) *GitHubApp {
	t.Helper()
	a, err := NewGitHubApp(GitHubConfig{AppID: g.appID, APIURL: g.srv.URL, HTTP: g.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (g *checkRepoFakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/private-repo/installation":
		if !g.installed {
			writeGH(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		var susp *string
		if g.suspended {
			s := "2026-01-01T00:00:00Z"
			susp = &s
		}
		writeGH(w, http.StatusOK, map[string]any{
			"id":                   99,
			"app_id":               777888,
			"repository_selection": "all",
			"suspended_at":         susp,
			"permissions":          g.perms,
		})
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/99/access_tokens":
		var in struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.mints++
		tVal := "ghs_check_token_" + string(rune('a'+g.mints))
		g.activeTokens[tVal] = true
		writeGH(w, http.StatusCreated, map[string]any{
			"token":        tVal,
			"expires_at":   time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions":  in.Permissions,
			"repositories": []map[string]string{{"name": in.Repositories[0]}},
		})
	case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
		if !g.activeTokens[tok] {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
			return
		}
		delete(g.activeTokens, tok)
		g.deletes++
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/private-repo":
		if !g.activeTokens[tok] {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "need token"})
			return
		}
		writeGH(w, http.StatusOK, map[string]any{"default_branch": g.defaultBranch, "private": true})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/private-repo/branches/"):
		if !g.activeTokens[tok] {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "need token"})
			return
		}
		br := strings.TrimPrefix(r.URL.Path, "/repos/acme/private-repo/branches/")
		sha, ok := g.branchSHAs[br]
		if !ok {
			writeGH(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		writeGH(w, http.StatusOK, map[string]any{"name": br, "commit": map[string]string{"sha": sha}})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/private-repo/commits" && g.activeTokens[tok]:
		writeGH(w, http.StatusOK, g.history)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/private-repo/rules/branches/"):
		if !g.activeTokens[tok] {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "need token"})
			return
		}
		writeGH(w, http.StatusOK, g.rules)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/private-repo/rulesets/"):
		if !g.activeTokens[tok] {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "need token"})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/repos/acme/private-repo/rulesets/")
		mode, ok := g.rulesets[id]
		if !ok || mode == "403" {
			writeGH(w, http.StatusForbidden, map[string]string{"message": "Forbidden"})
			return
		}
		writeGH(w, http.StatusOK, map[string]any{"current_user_can_bypass": mode})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/private-repo/contents/"):
		if !g.activeTokens[tok] {
			writeGH(w, http.StatusUnauthorized, map[string]string{"message": "need token"})
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/repos/acme/private-repo/contents/")
		content, ok := g.files[p]
		if !ok {
			writeGH(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		writeGH(w, http.StatusOK, map[string]any{
			"type":     "file",
			"encoding": "base64",
			"size":     len(content),
			"sha":      strings.Repeat("b", 40),
			"content":  base64.StdEncoding.EncodeToString([]byte(content)) + "\n",
		})
	default:
		writeGH(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
	}
}

func TestGitHubCheckRepoAndSocketClient(t *testing.T) {
	t.Parallel()
	f := setup(t)
	gh := newCheckRepoFakeGitHub(t)
	f.b.GitHub = gh.app(t)
	if err := f.b.PutRoot(ctx, 1, GitHubAppKeyRoot, gh.keyPEM()); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "b.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(srvCtx, f.b, ln, "test") }()
	t.Cleanup(func() { stop(); <-done })
	client := NewClient(path)

	// Happy path over Unix socket, including default branch discovery (Branch: "").
	got, err := client.GitHubCheckRepo(ctx, GitHubCheckRepoRequest{AccountID: 1, Repo: "github.com/Acme/Private-Repo"})
	if err != nil {
		t.Fatalf("GitHubCheckRepo: %v", err)
	}
	if !got.OK || got.Code != "" || got.AppID != "777888" || got.Repo != "github.com/acme/private-repo" ||
		got.Branch != "main" || got.BaseSHA != strings.Repeat("a", 40) || !got.Revoked || got.Bypass != ReleaseBypassNever {
		t.Fatalf("unexpected check result: %+v", got)
	}
	if !slices.Equal(got.Rules, []string{"deletion", "non_fast_forward"}) {
		t.Fatalf("rules = %v", got.Rules)
	}
	if !got.QueueFile.Found || got.QueueFile.Content != "mode land\n" || got.QueueFile.SHA != strings.Repeat("b", 40) {
		t.Fatalf("queue file = %+v", got.QueueFile)
	}
	if !got.ReleaseFile.Found || got.ReleaseFile.Content != `{"branch":"main","lane":"prod"}` {
		t.Fatalf("release file = %+v", got.ReleaseFile)
	}
	gh.mu.Lock()
	if gh.mints != 1 || gh.deletes != 1 || len(gh.activeTokens) != 0 {
		t.Fatalf("token leak: mints=%d deletes=%d active=%d", gh.mints, gh.deletes, len(gh.activeTokens))
	}
	gh.mu.Unlock()

	// Missing files are reported as Found: false without failing the check.
	gh.mu.Lock()
	delete(gh.files, ".intelligence/release.json")
	gh.mu.Unlock()
	got, err = client.GitHubCheckRepo(ctx, GitHubCheckRepoRequest{AccountID: 1, Repo: "github.com/acme/private-repo", Branch: "main"})
	if err != nil || !got.OK || got.ReleaseFile.Found || !got.QueueFile.Found {
		t.Fatalf("missing release.json: %+v %v", got, err)
	}

	// Branch rules missing: OK is false with code rules_missing, while BaseSHA and files are still returned.
	gh.mu.Lock()
	gh.rules = []map[string]any{{"type": "deletion", "ruleset_id": 10}}
	gh.mu.Unlock()
	got, err = client.GitHubCheckRepo(ctx, GitHubCheckRepoRequest{AccountID: 1, Repo: "github.com/acme/private-repo", Branch: "main"})
	if err != nil || got.OK || got.Code != "rules_missing" || got.BaseSHA != strings.Repeat("a", 40) || !got.QueueFile.Found {
		t.Fatalf("rules_missing: %+v %v", got, err)
	}

	// App can bypass branch rules -> can_bypass.
	gh.mu.Lock()
	gh.rules = []map[string]any{{"type": "deletion", "ruleset_id": 10}, {"type": "non_fast_forward", "ruleset_id": 10}}
	gh.rulesets["10"] = "always"
	gh.mu.Unlock()
	got, err = client.GitHubCheckRepo(ctx, GitHubCheckRepoRequest{AccountID: 1, Repo: "github.com/acme/private-repo", Branch: "main"})
	if err != nil || got.OK || got.Code != "can_bypass" || got.Bypass != ReleaseBypassCan {
		t.Fatalf("can_bypass: %+v %v", got, err)
	}

	// Workflows permission is refused before minting any token.
	gh.mu.Lock()
	gh.rulesets["10"] = "never"
	gh.perms = map[string]string{"contents": "write", "metadata": "read", "workflows": "write"}
	mintsBefore := gh.mints
	gh.mu.Unlock()
	got, err = client.GitHubCheckRepo(ctx, GitHubCheckRepoRequest{AccountID: 1, Repo: "github.com/acme/private-repo", Branch: "main"})
	if err != nil || got.OK || got.Code != "workflows" {
		t.Fatalf("workflows perm: %+v %v", got, err)
	}
	gh.mu.Lock()
	if gh.mints != mintsBefore {
		t.Fatalf("minted token despite workflows permission")
	}
	// Missing contents:write is refused before minting any token.
	gh.perms = map[string]string{"contents": "read", "metadata": "read"}
	gh.mu.Unlock()
	got, err = client.GitHubCheckRepo(ctx, GitHubCheckRepoRequest{AccountID: 1, Repo: "github.com/acme/private-repo", Branch: "main"})
	if err != nil || got.OK || got.Code != "no_write" {
		t.Fatalf("no_write perm: %+v %v", got, err)
	}

	// Bad requests return ErrBadRequest.
	for _, bad := range []GitHubCheckRepoRequest{
		{AccountID: 0, Repo: "github.com/acme/private-repo"},
		{AccountID: 1, Repo: "bad-repo"},
		{AccountID: 1, Repo: "github.com/acme/private-repo", Branch: "bad..branch"},
	} {
		if _, err := client.GitHubCheckRepo(ctx, bad); !errors.Is(err, ErrBadRequest) {
			t.Errorf("bad request %+v: got %v, want ErrBadRequest", bad, err)
		}
	}

	// Missing account key returns OK: false, Code: no_key.
	got, err = client.GitHubCheckRepo(ctx, GitHubCheckRepoRequest{AccountID: 2, Repo: "github.com/acme/private-repo", Branch: "main"})
	if err != nil || got.OK || got.Code != "no_key" {
		t.Fatalf("missing key: %+v %v", got, err)
	}

	// Unconfigured github_app engine returns ErrEngine.
	f.b.GitHub = nil
	if _, err := client.GitHubCheckRepo(ctx, GitHubCheckRepoRequest{AccountID: 1, Repo: "github.com/acme/private-repo", Branch: "main"}); !errors.Is(err, ErrEngine) {
		t.Fatalf("nil engine: got %v, want ErrEngine", err)
	}
}

// TestBrokerWorksPreMigrationWhenTrainColumnMissing verifies rolling-deploy safety when
// secret-broker starts before the server applies the migration adding run_credentials.train_id:
// existing workflow runs' Fetch and GitHubProxy calls must still succeed without Postgres 42703.
func TestBrokerWorksPreMigrationWhenTrainColumnMissing(t *testing.T) {
	t.Parallel()
	f, _ := githubSetup(t)
	f.catalog(t, 1, CatalogEntry{Name: "acme/PRE_MIG", Engine: "static", VaultItemID: "v1", DeliveryDefault: "exec_env", Sensitivity: "low"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/PRE_MIG", PrincipalKind: "account_default"})
	f.vault.item("v1", "secret-val", nil)
	f.request(t, 1, f.run, "acme/PRE_MIG")

	tok, _ := f.mint(t, 1, f.run, "c1")
	gw := f.gateway(t, tok, "c1", "git")

	if _, err := f.d.Owner.Exec(ctx, `ALTER TABLE run_credentials DROP CONSTRAINT run_credentials_one_owner`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `ALTER TABLE run_credentials DROP COLUMN train_id CASCADE`); err != nil {
		t.Fatal(err)
	}

	lease, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "acme/PRE_MIG"})
	if err != nil || lease.Value.Reveal() != "secret-val" {
		t.Fatalf("Fetch pre-migration: %+v %v", lease, err)
	}
	ghTok, err := f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/app", Profile: "read"})
	if err != nil || ghTok.Token.Reveal() == "" {
		t.Fatalf("GitHubProxy pre-migration: %+v %v", ghTok, err)
	}
}

type interceptTransport struct {
	base http.RoundTripper
	on   func(*http.Request)
}

func (t interceptTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.on != nil {
		t.on(r)
	}
	return t.base.RoundTrip(r)
}

// TestTrainLandMintRechecksInCommitTxAndRevokesOnRace verifies that if the queue is stopped, the
// land lease is released, or the train's root credential is revoked while GitHub's token mint HTTP
// call is in flight, the broker refuses to return the write token and immediately revokes it
// upstream.
func TestTrainLandMintRechecksInCommitTxAndRevokesOnRace(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		wantUnaut bool
		race      func(t *testing.T, f fixture, trainID, leaseID string)
	}{
		{
			name: "queue_stopped_mid_mint",
			race: func(t *testing.T, f fixture, _, _ string) {
				if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_queue_settings SET stopped = true, stopped_at = now() WHERE account_id = 1`); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "lease_released_mid_mint",
			race: func(t *testing.T, f fixture, _, leaseID string) {
				if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_land_leases SET released_at = $1 WHERE id = $2`, f.clk.now(), leaseID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "root_revoked_mid_mint",
			wantUnaut: true,
			race: func(t *testing.T, f fixture, trainID, _ string) {
				if _, err := f.d.Owner.Exec(ctx, `UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'manual' WHERE train_id = $1 AND revoked_at IS NULL`, trainID); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, gh := githubSetup(t)
			seedConfirmedLandQueue(t, f, 1, "github.com/acme/app")
			trainID := seedContainerTrain(t, f, 1, "github.com/acme/app", "host-a", "releasing", "container")
			rootTok, _ := f.mintTrain(t, 1, trainID, "host-a", "it-1-g0")
			gw := f.gateway(t, rootTok, "it-1-g0", "git", "land")
			leaseID := f.trainLandLease(t, 1, "github.com/acme/app", trainID, 10*time.Minute)

			var once sync.Once
			base := gh.srv.Client().Transport
			if base == nil {
				base = http.DefaultTransport
			}
			app, err := NewGitHubApp(GitHubConfig{
				AppID:  gh.appID,
				APIURL: gh.srv.URL,
				HTTP: &http.Client{Transport: interceptTransport{
					base: base,
					on: func(r *http.Request) {
						if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens") {
							once.Do(func() { tc.race(t, f, trainID, leaseID) })
						}
					},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			f.b.GitHub = app

			_, err = f.b.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"})
			if tc.wantUnaut {
				if !errors.Is(err, ErrUnauthorized) {
					t.Fatalf("%s: got %v, want ErrUnauthorized", tc.name, err)
				}
			} else {
				var denied *DeniedError
				if !errors.As(err, &denied) {
					t.Fatalf("%s: got %v, want DeniedError", tc.name, err)
				}
			}
			mints, deletes, _ := gh.state()
			if len(mints) != 1 || deletes != 1 || !gh.revoked(mints[0].Token) {
				t.Fatalf("%s: expected 1 minted token immediately revoked upstream, got mints=%d deletes=%d", tc.name, len(mints), deletes)
			}
		})
	}
}
