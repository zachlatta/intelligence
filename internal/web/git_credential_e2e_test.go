package web

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gitcredential"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// loopbackGitHubApp is an isolated loopback GitHub App fixture verifying App JWTs, read-only
// single-repository token requests, and upstream DELETE /installation/token revocations.
type loopbackGitHubApp struct {
	srv   *httptest.Server
	key   *rsa.PrivateKey
	appID string
	now   func() time.Time

	mu      sync.Mutex
	mints   []loopbackGitHubMint
	revoked map[string]bool
	deletes int
}

type loopbackGitHubMint struct {
	Repositories []string
	Permissions  map[string]string
	Token        string
}

func newLoopbackGitHubApp(t *testing.T, now func() time.Time) *loopbackGitHubApp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g := &loopbackGitHubApp{key: key, appID: "123456", now: now, revoked: map[string]bool{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *loopbackGitHubApp) keyPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(g.key)})
}

func (g *loopbackGitHubApp) checkJWT(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	var head struct{ Alg string }
	var claims struct {
		Iss      string `json:"iss"`
		Iat, Exp int64
	}
	for i, v := range []any{&head, &claims} {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil || json.Unmarshal(b, v) != nil {
			return false
		}
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&g.key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		return false
	}
	now := g.now().Unix()
	return head.Alg == "RS256" && claims.Iss == g.appID && claims.Iat <= now && claims.Exp > now && claims.Exp-claims.Iat <= 600
}

func (g *loopbackGitHubApp) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/installation":
		if !g.checkJWT(r) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"bad jwt"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "account": map[string]string{"login": "acme"}})

	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
		if !g.checkJWT(r) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"bad jwt"}`))
			return
		}
		var in struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		b := make([]byte, 18)
		_, _ = rand.Read(b)
		tok := "ghs_" + hex.EncodeToString(b)
		exp := g.now().Add(time.Hour).Truncate(time.Second)
		g.mints = append(g.mints, loopbackGitHubMint{Repositories: in.Repositories, Permissions: in.Permissions, Token: tok})
		var repos []map[string]string
		for _, name := range in.Repositories {
			repos = append(repos, map[string]string{"name": name, "full_name": "acme/" + name})
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":                tok,
			"expires_at":           exp.Format(time.RFC3339),
			"permissions":          in.Permissions,
			"repository_selection": "selected",
			"repositories":         repos,
		})

	case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		var found bool
		for _, m := range g.mints {
			if m.Token == tok {
				found = true
				break
			}
		}
		if !found || g.revoked[tok] {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		g.revoked[tok] = true
		g.deletes++
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *loopbackGitHubApp) snapshot() (mints []loopbackGitHubMint, deletes int, revoked map[string]bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	rev := make(map[string]bool, len(g.revoked))
	for k, v := range g.revoked {
		rev[k] = v
	}
	return append([]loopbackGitHubMint(nil), g.mints...), g.deletes, rev
}

// End-to-end V2 git-credential test wiring the actual host agent socket (runner.Manager), actual
// Intelligence server API, actual secretbroker.Client over a Unix socket, actual secretbroker.Broker,
// disposable Postgres database, and a loopback GitHub App fixture.
//
// Exercises:
//   - read-only single-repository selection and wrong-repository refusal
//   - no second GitHub installation token while the existing lease is current
//   - same-generation issuance via the normal server API (simulating host upgrade during checkout)
//     with surviving home/cache directories: fresh token used, never stale cached token
//   - current refusal after revoking the second root credential
//   - both upstream DELETE /installation/token revocations and cleared sealed payloads
//   - no host credentials or GitHub tokens written into run files
func TestV2GitCredentialSameGenerationRotationEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.New(t)

	// Start the real secret broker on a real Unix socket with a loopback GitHub App fixture.
	gh := newLoopbackGitHubApp(t, time.Now)
	ghApp, err := secretbroker.NewGitHubApp(secretbroker.GitHubConfig{
		AppID:  gh.appID,
		APIURL: gh.srv.URL,
		HTTP:   gh.srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sealingKey := make([]byte, 32)
	for i := range sealingKey {
		sealingKey[i] = byte(i + 1)
	}
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(sealingKey))
	if err != nil {
		t.Fatal(err)
	}
	broker := &secretbroker.Broker{DB: d.Owner, Box: box, GitHub: ghApp}
	brokerSockDir, err := os.MkdirTemp("", "sb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(brokerSockDir) })
	brokerSock := filepath.Join(brokerSockDir, "broker.sock")
	brokerLn, err := secretbroker.Listen(brokerSock)
	if err != nil {
		t.Fatal(err)
	}
	brokerCtx, stopBroker := context.WithCancel(ctx)
	brokerDone := make(chan error, 1)
	go func() { brokerDone <- secretbroker.Serve(brokerCtx, broker, brokerLn, "test") }()
	t.Cleanup(func() { stopBroker(); <-brokerDone })
	brokerClient := secretbroker.NewClient(brokerSock)

	// Start the real Intelligence server backed by the disposable DB and real broker client.
	s3 := newFakeS3(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.RunCheckpoints = s3.store()
		c.GitCredentials = brokerClient
	})
	publishTestImage(t, d, testImageDigest)
	acct := h.fixture.acct
	key := keyOf(t, h, "host-a")
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)

	// Seed sealed GitHub App private key and V2 container run for github.com/acme/app.
	if err := broker.PutRoot(ctx, acct.ID, secretbroker.GitHubAppKeyRoot, gh.keyPEM()); err != nil {
		t.Fatal(err)
	}
	var wf, runID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Factory', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo_url)
		VALUES ($1, $2, 1, 'host-a', 'V2 Run', 'in', 'running', now(), now(), 'container', 'github.com/acme/app') RETURNING id::text`, acct.ID, wf).Scan(&runID); err != nil {
		t.Fatal(err)
	}

	// Local bare repo for fakeEngine's runner.Prepare startup.
	repoRoot := t.TempDir()
	src, bare := filepath.Join(repoRoot, "src"), filepath.Join(repoRoot, "app.git")
	e2eGit(t, repoRoot, "init", "-q", "-b", "main", src)
	_ = os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644)
	e2eGit(t, src, "add", ".")
	e2eGit(t, src, "commit", "-q", "-m", "first")
	e2eGit(t, repoRoot, "clone", "-q", "--bare", src, bare)
	repoURL := (&url.URL{Scheme: "file", Path: bare}).String()

	// Start generation 0 through the real runner.Manager and real server API.
	stateDir, err := os.MkdirTemp("", "ir")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	newManager := func() *runner.Manager {
		eng := &fakeEngine{t: t, daemon: paseotest.New(t, e2eDaemonToken), specs: map[string]runner.ContainerSpec{},
			stops: map[string]context.CancelFunc{}, dones: map[string]chan struct{}{}, runs: map[string]string{}}
		nw := &fakeNetwork{created: map[string]int{}, removed: map[string]int{}}
		m, err := runner.NewManager(runner.HostConfig{
			StateDir: stateDir, Server: srv.URL, Key: func() (string, error) { return key, nil },
			Client: srv.Client(), Engine: eng, Network: nw, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
			GatewayURL: "https://gateway.invalid:8443", GatewayProxy: "gateway.invalid:3128",
			GitName: "Run", GitEmail: "run@example.com", ReadyTimeout: 30 * time.Second,
			Heartbeat: time.Hour, Logf: t.Logf,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		return m
	}

	m1 := newManager()
	image := "ghcr.io/acme/intelligence-runtime@" + testImageDigest
	spec := runner.CreateSpec{
		RunID: runID, Generation: 0, Image: image,
		Repo: repoURL, Branch: "wf-v2-e2e", Providers: []string{"claude"}, CPUs: 2, MemoryMB: 4096,
	}
	res1, err := m1.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(stateDir, strings.ReplaceAll(runID, "-", "")[:12])
	sockPath := filepath.Join(runDir, "io", runner.AgentSockName)
	runHome := filepath.Join(runDir, "work", "home")
	xdgDir := filepath.Join(t.TempDir(), "xdg")
	cacheDir := filepath.Join(t.TempDir(), "cache")

	gitCredGet := func(repoPath string) (int, string, string) {
		var out, errb bytes.Buffer
		env := map[string]string{
			runner.EnvAgentSock:                 sockPath,
			"HOME":                              runHome,
			"XDG_RUNTIME_DIR":                   xdgDir,
			"INTELLIGENCE_GIT_CREDENTIAL_CACHE": cacheDir, // the helper's removed cache: ignored
		}
		code := gitcredential.Run(ctx, []string{"get"}, func(k string) string { return env[k] },
			strings.NewReader("protocol=https\nhost=github.com\npath="+repoPath+"\n\n"), &out, &errb, time.Now)
		return code, out.String(), errb.String()
	}

	extractPassword := func(out string) string {
		for _, line := range strings.Split(out, "\n") {
			if pw, ok := strings.CutPrefix(line, "password="); ok {
				return pw
			}
		}
		return ""
	}

	// 1. Wrong repository is refused.
	code, out, errStr := gitCredGet("acme/other.git")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errStr, "not granted") {
		t.Fatalf("wrong repo: code=%d out=%q err=%q", code, out, errStr)
	}

	// 2. Allowed repository mints a read-only, single-repo installation token.
	code, out, errStr = gitCredGet("acme/app.git")
	if code != 0 || errStr != "" {
		t.Fatalf("first get: code=%d out=%q err=%q", code, out, errStr)
	}
	tok1 := extractPassword(out)
	if !strings.HasPrefix(tok1, "ghs_") {
		t.Fatalf("first get token=%q", tok1)
	}
	mints, _, _ := gh.snapshot()
	if len(mints) != 1 || len(mints[0].Repositories) != 1 || mints[0].Repositories[0] != "app" ||
		mints[0].Permissions["contents"] != "read" || mints[0].Permissions["metadata"] != "read" || len(mints[0].Permissions) != 2 {
		t.Fatalf("unexpected read-only mint: %+v", mints)
	}

	// 3. Second lookup while the existing lease is current reuses tok1 at the broker without
	// minting a second GitHub installation token.
	code, out, errStr = gitCredGet("acme/app.git")
	if code != 0 || errStr != "" || extractPassword(out) != tok1 {
		t.Fatalf("lease reuse: code=%d out=%q err=%q", code, out, errStr)
	}
	mints, _, _ = gh.snapshot()
	if len(mints) != 1 {
		t.Fatalf("broker minted %d tokens while lease was current, want 1", len(mints))
	}

	// 4. Simulate host upgrade/restart during checkout: same generation (0), same container ID,
	// same surviving work/home directory, fresh root credential via the normal server API.
	m1.Close()
	m2 := newManager()
	res2, err := m2.Create(ctx, spec)
	if err != nil {
		t.Fatalf("same-generation restart Create: %v", err)
	}
	if res2.Container != res1.Container {
		t.Fatalf("expected same-generation container %s, got %s", res1.Container, res2.Container)
	}

	// Sweep revokes tok1 upstream and clears its sealed payload.
	if _, err := broker.Sweep(ctx); err != nil {
		t.Fatalf("broker sweep 1: %v", err)
	}
	_, deletes, rev := gh.snapshot()
	if deletes != 1 || !rev[tok1] {
		t.Fatalf("expected tok1 revoked upstream after same-generation reissue: deletes=%d rev=%v", deletes, rev)
	}

	// Next git-credential get MUST contact the broker with the fresh root credential and return
	// a fresh token (tok2 != tok1), never stale tok1.
	code, out, errStr = gitCredGet("acme/app.git")
	if code != 0 || errStr != "" {
		t.Fatalf("after same-generation reissue: code=%d out=%q err=%q", code, out, errStr)
	}
	tok2 := extractPassword(out)
	if !strings.HasPrefix(tok2, "ghs_") || tok2 == tok1 {
		t.Fatalf("expected fresh tok2 != tok1; got tok2=%q tok1=%q", tok2, tok1)
	}
	mints, _, _ = gh.snapshot()
	if len(mints) != 2 {
		t.Fatalf("expected 2 total mints after rotation, got %d", len(mints))
	}

	// Another lookup while tok2's lease is current does NOT mint a third token.
	code, out, errStr = gitCredGet("acme/app.git")
	if code != 0 || errStr != "" || extractPassword(out) != tok2 {
		t.Fatalf("tok2 lease reuse: code=%d out=%q err=%q", code, out, errStr)
	}
	mints, _, _ = gh.snapshot()
	if len(mints) != 2 {
		t.Fatalf("broker minted %d tokens while tok2 lease was current, want 2", len(mints))
	}

	// 5. Revoke the second root credential through the normal server API
	// (POST /api/v2/run-credentials/revoke) and verify current refusal, both upstream revocations,
	// and cleared sealed payloads.
	var hostState struct {
		Root string `json:"root"`
	}
	rawState, err := os.ReadFile(filepath.Join(runDir, "run.json"))
	if err != nil {
		t.Fatalf("read host run.json: %v", err)
	}
	if err := json.Unmarshal(rawState, &hostState); err != nil || !strings.HasPrefix(hostState.Root, "irt_") {
		t.Fatalf("parse host run.json root: %v", err)
	}
	revokeReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v2/run-credentials/revoke",
		strings.NewReader(`{"container_id":"`+res2.Container+`","reason":"manual"}`))
	if err != nil {
		t.Fatal(err)
	}
	revokeReq.Header.Set("Content-Type", "application/json")
	revokeReq.Header.Set("Authorization", "Bearer "+key)
	revokeReq.Header.Set(runTokenHeader, hostState.Root)
	revokeResp, err := srv.Client().Do(revokeReq)
	if err != nil {
		t.Fatalf("POST /api/v2/run-credentials/revoke: %v", err)
	}
	revokeBody, _ := io.ReadAll(revokeResp.Body)
	_ = revokeResp.Body.Close()
	if revokeResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v2/run-credentials/revoke: status=%d body=%s", revokeResp.StatusCode, revokeBody)
	}
	if _, err := broker.Sweep(ctx); err != nil {
		t.Fatalf("broker sweep 2: %v", err)
	}

	// Current refusal: git-credential get must fail and never return tok1 or tok2.
	code, out, errStr = gitCredGet("acme/app.git")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errStr, "run credential not accepted") ||
		strings.Contains(out, tok1) || strings.Contains(out, tok2) ||
		strings.Contains(errStr, tok1) || strings.Contains(errStr, tok2) {
		t.Fatalf("refusal after second revoke: code=%d out=%q err=%q", code, out, errStr)
	}

	// Verify both upstream revocations happened.
	_, deletes, rev = gh.snapshot()
	if deletes != 2 || !rev[tok1] || !rev[tok2] {
		t.Fatalf("expected both tokens revoked upstream: deletes=%d rev=%v", deletes, rev)
	}

	// Verify both secret_github_tokens rows have cleared sealed payloads and revoke_result = 'ok'.
	var totalTokens, unsealedCleared, okResults int
	if err := d.Owner.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE t.sealed IS NULL),
		       count(*) FILTER (WHERE d.revoke_result = 'ok')
		FROM derived_credentials d
		JOIN secret_github_tokens t ON t.derived_credential_id = d.id
		JOIN run_credentials rc ON rc.id = d.run_credential_id
		WHERE rc.run_id = $1::uuid AND d.kind = 'github_installation'`, runID).Scan(&totalTokens, &unsealedCleared, &okResults); err != nil {
		t.Fatal(err)
	}
	if totalTokens != 2 || unsealedCleared != 2 || okResults != 2 {
		t.Fatalf("github token rows: total=%d sealed_cleared=%d revoke_ok=%d, want 2/2/2", totalTokens, unsealedCleared, okResults)
	}

	// 6. Verify no host credentials (host key, irt_ root) or GitHub tokens appear in any container-
	// visible run files (work/, io/, XDG_RUNTIME_DIR, cache), and no host key or GitHub token
	// appears anywhere in the host's runDir.
	checkTree := func(tree string, forbidden []string) {
		_ = filepath.WalkDir(tree, func(p string, de fs.DirEntry, err error) error {
			if err != nil || de.IsDir() || de.Type()&fs.ModeSocket != 0 {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			s := string(b)
			for _, secret := range forbidden {
				if strings.Contains(s, secret) {
					t.Fatalf("secret %q found in run file %s", secret, p)
				}
			}
			return nil
		})
	}
	for _, tree := range []string{filepath.Join(runDir, "work"), filepath.Join(runDir, "io"), xdgDir, cacheDir} {
		checkTree(tree, []string{key, tok1, tok2, "ghs_", "irt_"})
	}
	checkTree(runDir, []string{key, tok1, tok2, "ghs_"})
}
