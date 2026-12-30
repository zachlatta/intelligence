package runner_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gitcredential"
	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/runner"
)

// TestMain lets git invoke `intelligence git-credential ...` through a tiny shell wrapper in PATH
// that re-executes this test binary, exercising the real gitcredential.Run implementation with
// zero extra build time.
func TestMain(m *testing.M) {
	if os.Getenv("INTELLIGENCE_TEST_GIT_CREDENTIAL_HELPER") == "1" {
		args := []string{}
		if op := os.Getenv("INTELLIGENCE_TEST_GIT_CREDENTIAL_OP"); op != "" {
			args = []string{op}
		}
		os.Exit(gitcredential.Run(context.Background(), args, os.Getenv, os.Stdin, os.Stdout, os.Stderr, time.Now))
	}
	os.Exit(m.Run())
}

// installGitCredentialShim writes an executable `intelligence` script into a temp bin directory
// that dispatches `intelligence git-credential <op>` to this test binary's TestMain.
func installGitCredentialShim(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" != \"git-credential\" ]; then\n  echo \"unexpected subcommand: $1\" >&2\n  exit 2\nfi\nexport INTELLIGENCE_TEST_GIT_CREDENTIAL_HELPER=1\nexport INTELLIGENCE_TEST_GIT_CREDENTIAL_OP=\"$2\"\nexec %q\n", exe)
	path := filepath.Join(bin, "intelligence")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// testGit runs git outside any user or system config.
func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping git integration test in -short mode")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "GIT_TEMPLATE_DIR="+gittest.Template(t), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// makeFilteredBareOrigin creates a bare git repository with uploadpack.allowfilter enabled so
// `git clone --filter=blob:none --no-checkout` followed by `git checkout` performs a separate
// promisor blob fetch against the origin.
func makeFilteredBareOrigin(t *testing.T) (bare string, wantHead string) {
	t.Helper()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	bare = filepath.Join(root, "app.git")
	testGit(t, root, "init", "-q", "-b", "main", src)
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello from filtered origin\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "payload.txt"), []byte(strings.Repeat("blob-data-", 256)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, src, "add", ".")
	testGit(t, src, "commit", "-q", "-m", "initial")
	wantHead = testGit(t, src, "rev-parse", "HEAD")
	testGit(t, root, "clone", "-q", "--bare", src, bare)
	testGit(t, bare, "config", "uploadpack.allowfilter", "true")
	testGit(t, bare, "config", "uploadpack.allowanysha1inwant", "true")
	return bare, wantHead
}

// localGitHubOrigin serves Git Smart HTTP (`git upload-pack --stateless-rpc`) for
// https://github.com/acme/app.git over an HTTP CONNECT proxy terminating TLS with a test CA
// certificate, enforcing HTTP Basic auth against the currently accepted token.
type localGitHubOrigin struct {
	bare     string
	caFile   string
	proxyURL string
	tlsCfg   *tls.Config

	mu               sync.Mutex
	validToken       string
	interruptFetch   bool // when true, the separate promisor blob fetch (POST after 2nd authenticated info/refs) is aborted
	authInfoRefs     int  // authenticated GET /info/refs count (1 = clone, 2 = separate blob fetch)
	unauthInfoRefs   int  // unauthenticated GET /info/refs probes
	blobFetchPosts   int
	seenTokens       []string
	rejectedTokens   []string
	onBlobFetchProbe func() // optional hook invoked on the unauthenticated probe for the separate blob fetch
}

func newLocalGitHubOrigin(t *testing.T, bare, initialToken string) *localGitHubOrigin {
	t.Helper()
	// Generate a test CA and a leaf cert for github.com.
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test GitHub CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "github.com"},
		DNSNames:     []string{"github.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	tlsCert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}

	o := &localGitHubOrigin{
		bare:       bare,
		caFile:     caFile,
		validToken: initialToken,
		tlsCfg:     &tls.Config{Certificates: []tls.Certificate{tlsCert}, MinVersion: tls.VersionTLS12},
	}

	// Internal HTTP server serving git upload-pack over TLS.
	gitSrv := &http.Server{Handler: http.HandlerFunc(o.serveGit), ReadHeaderTimeout: 5 * time.Second}

	// CONNECT proxy accepting `CONNECT github.com:443` and handing the hijacked TLS conn to gitSrv.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "connect only", http.StatusMethodNotAllowed)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = rw.Flush()
		tlsConn := tls.Server(conn, o.tlsCfg)
		// Serve HTTP/1.1 requests over this hijacked TLS connection.
		ln := &singleConnListener{ch: make(chan net.Conn, 1)}
		ln.ch <- tlsConn
		close(ln.ch)
		_ = gitSrv.Serve(ln)
	}))
	t.Cleanup(func() {
		proxy.Close()
		_ = gitSrv.Close()
	})
	o.proxyURL = proxy.URL
	return o
}

type singleConnListener struct {
	ch chan net.Conn
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *singleConnListener) Close() error   { return nil }
func (l *singleConnListener) Addr() net.Addr { return &net.TCPAddr{} }

func (o *localGitHubOrigin) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	hdr := r.Header.Get("Authorization")
	raw, ok := strings.CutPrefix(hdr, "Basic ")
	if !ok {
		if r.Method == http.MethodGet && r.URL.Path == "/acme/app.git/info/refs" {
			o.mu.Lock()
			o.unauthInfoRefs++
			n := o.unauthInfoRefs
			hook := o.onBlobFetchProbe
			o.mu.Unlock()
			if n == 2 && hook != nil {
				hook()
			}
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "auth required", http.StatusUnauthorized)
		return false
	}
	dec, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "bad auth", http.StatusUnauthorized)
		return false
	}
	user, pass, ok := strings.Cut(string(dec), ":")
	o.mu.Lock()
	defer o.mu.Unlock()
	o.seenTokens = append(o.seenTokens, pass)
	if !ok || user != "x-access-token" || pass != o.validToken {
		o.rejectedTokens = append(o.rejectedTokens, pass)
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return false
	}
	return true
}

func pktLine(s string) string {
	return fmt.Sprintf("%04x%s", len(s)+4, s)
}

func (o *localGitHubOrigin) serveGit(w http.ResponseWriter, r *http.Request) {
	if !o.checkAuth(w, r) {
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/acme/app.git/info/refs" && r.URL.Query().Get("service") == "git-upload-pack":
		o.mu.Lock()
		o.authInfoRefs++
		o.mu.Unlock()
		cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", "--advertise-refs", o.bare)
		if proto := r.Header.Get("Git-Protocol"); proto != "" {
			cmd.Env = append(os.Environ(), "GIT_PROTOCOL="+proto)
		}
		out, err := cmd.Output()
		if err != nil {
			http.Error(w, "upload-pack advertise failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, pktLine("# service=git-upload-pack\n")+"0000")
		_, _ = w.Write(out)

	case r.Method == http.MethodPost && r.URL.Path == "/acme/app.git/git-upload-pack":
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		o.mu.Lock()
		isBlobFetch := o.authInfoRefs >= 2
		interrupt := o.interruptFetch && isBlobFetch
		if isBlobFetch {
			o.blobFetchPosts++
		}
		o.mu.Unlock()
		if interrupt {
			// Simulate the connection dropping during the separate promisor blob fetch.
			http.Error(w, "interrupted during blob fetch", http.StatusServiceUnavailable)
			return
		}
		cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", o.bare)
		if proto := r.Header.Get("Git-Protocol"); proto != "" {
			cmd.Env = append(os.Environ(), "GIT_PROTOCOL="+proto)
		}
		cmd.Stdin = bytes.NewReader(body)
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			http.Error(w, "upload-pack failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out.Bytes())

	default:
		http.NotFound(w, r)
	}
}

// testAgentSock is a Unix socket serving POST /v2/git-credential on the exact path runner.Prepare
// configures for INTELLIGENCE_AGENT_SOCK.
type testAgentSock struct {
	srv        *http.Server
	mu         sync.Mutex
	token      string
	rejectCode int
	rejectMsg  string
	calls      int
}

func startAgentSock(t *testing.T, sockPath, tok string) *testAgentSock {
	t.Helper()
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	s := &testAgentSock{token: tok}
	s.srv = &http.Server{Handler: s, ReadHeaderTimeout: 2 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	t.Cleanup(func() { _ = s.srv.Close() })
	return s
}

func (s *testAgentSock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost || r.URL.Path != gitcredential.Route {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "forbidden route"})
		return
	}
	s.calls++
	if s.rejectCode != 0 {
		w.WriteHeader(s.rejectCode)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": s.rejectMsg})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"repo":       "github.com/acme/app",
		"profile":    "read",
		"token":      s.token,
		"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
}

func (s *testAgentSock) setToken(tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = tok
}

func (s *testAgentSock) setReject(code int, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectCode, s.rejectMsg = code, msg
}

func (s *testAgentSock) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func assertNoCredentialsInTree(t *testing.T, root string, forbidden []string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.Contains(filepath.ToSlash(p), "git-credential") {
			t.Fatalf("unexpected git-credential cache file left in %s", p)
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer func() { _ = f.Close() }()
		sc := bufio.NewScanner(io.LimitReader(f, 1<<20))
		for sc.Scan() {
			line := sc.Text()
			for _, tok := range forbidden {
				if strings.Contains(line, tok) {
					t.Fatalf("leftover credential %q found in %s", tok, p)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Regression test: runner.Prepare against a local filtered Git origin (--filter=blob:none),
// interrupted during the separate promisor blob fetch, followed by replacing agent.sock on the
// same path with a rotated token, rotating again during the partial clone retry, verifying
// current refusal afterwards, and confirming no credentials are left in work or home.
func TestPrepareRetryAfterInterruptedBlobFetchAndReplacementSocket(t *testing.T) {
	ctx := t.Context()
	bin := installGitCredentialShim(t)
	bare, wantHead := makeFilteredBareOrigin(t)

	const (
		tok1 = "ghs_initial_revoked_token_111111111111"
		tok2 = "ghs_replacement_clone_token_2222222222"
		tok3 = "ghs_rotated_blob_fetch_token_333333333"
	)

	orig := newLocalGitHubOrigin(t, bare, tok1)
	orig.interruptFetch = true

	// Use a short temp dir so io/agent.sock fits within the Unix socket path limit.
	runRoot, err := os.MkdirTemp("", "irprep")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runRoot) })
	ioDir := filepath.Join(runRoot, "io")
	workDir := filepath.Join(runRoot, "work")
	if err := os.MkdirAll(ioDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(ioDir, runner.AgentSockName)
	sock1 := startAgentSock(t, sockPath, tok1)

	cfg := &runner.Config{
		RunID:    "0123abcd-0000-4000-8000-000000000009",
		Repo:     "https://github.com/acme/app.git",
		Branch:   "wf-retry-1",
		IO:       ioDir,
		Work:     workDir,
		GitName:  "Run",
		GitEmail: "run@example.com",
		Environ: append(os.Environ(),
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GIT_CONFIG_NOSYSTEM=1",
			"HTTPS_PROXY="+orig.proxyURL,
			"https_proxy="+orig.proxyURL,
			"GIT_SSL_CAINFO="+orig.caFile,
			"NO_PROXY=",
			"no_proxy=",
		),
	}

	// Attempt 1: clone --filter=blob:none --no-checkout succeeds with tok1, then checkout's
	// separate promisor blob fetch is interrupted.
	if _, err := runner.Prepare(ctx, cfg); err == nil {
		t.Fatal("attempt 1 unexpectedly succeeded despite interrupted blob fetch")
	}
	if sock1.callCount() == 0 {
		t.Fatal("attempt 1 never consulted agent.sock")
	}

	// Simulate host upgrade/restart: revoke tok1, close the old socket, and bind a replacement
	// socket on the exact same path serving tok2 (and rotate to tok3 right before the separate
	// promisor blob fetch during the retry!).
	_ = sock1.srv.Close()
	sock2 := startAgentSock(t, sockPath, tok2)
	orig.mu.Lock()
	orig.validToken = tok2
	orig.interruptFetch = false
	orig.authInfoRefs = 0
	orig.unauthInfoRefs = 0
	orig.blobFetchPosts = 0
	orig.rejectedTokens = nil
	orig.onBlobFetchProbe = func() {
		// Rotate token right as `git checkout`'s separate promisor blob fetch probes origin,
		// before it invokes `intelligence git-credential get`, to verify mid-partial-clone rotation.
		orig.mu.Lock()
		orig.validToken = tok3
		orig.mu.Unlock()
		sock2.setToken(tok3)
	}
	orig.mu.Unlock()

	// Attempt 2 (retry on the same surviving work and home directories): must NOT send stale tok1,
	// must use tok2 for the clone and tok3 for the separate blob fetch, and must complete cleanly.
	st, err := runner.Prepare(ctx, cfg)
	if err != nil {
		t.Fatalf("retry Prepare failed: %v", err)
	}
	if st.Head != wantHead {
		t.Fatalf("retry HEAD=%s, want %s", st.Head, wantHead)
	}
	// Confirm the promisor blob was actually fetched and checked out.
	payload, err := os.ReadFile(filepath.Join(st.Repo, "payload.txt"))
	if err != nil || !strings.HasPrefix(string(payload), "blob-data-") {
		t.Fatalf("checked out blob payload=%q err=%v", string(payload), err)
	}

	orig.mu.Lock()
	rejected := append([]string(nil), orig.rejectedTokens...)
	authInfoRefs := orig.authInfoRefs
	blobFetchPosts := orig.blobFetchPosts
	seen := append([]string(nil), orig.seenTokens...)
	orig.mu.Unlock()
	if len(rejected) != 0 {
		t.Fatalf("retry sent rejected/stale tokens: %v", rejected)
	}
	if authInfoRefs < 2 || blobFetchPosts < 1 {
		t.Fatalf("expected both filtered clone and separate blob fetch; authInfoRefs=%d blobFetchPosts=%d", authInfoRefs, blobFetchPosts)
	}
	var sawTok2, sawTok3 bool
	for _, tok := range seen {
		if tok == tok2 {
			sawTok2 = true
		}
		if tok == tok3 {
			sawTok3 = true
		}
	}
	if !sawTok2 || !sawTok3 {
		t.Fatalf("expected both replacement clone token and rotated blob-fetch token; seen=%v", seen)
	}
	if sock2.callCount() < 2 {
		t.Fatalf("expected replacement socket to serve both clone and blob fetch, got %d calls", sock2.callCount())
	}

	// Current refusal: switch the replacement socket to refuse; a subsequent git read must fail
	// immediately and never reuse tok2 or tok3.
	sock2.setReject(http.StatusUnauthorized, "run credential not accepted")
	fetchCmd := exec.CommandContext(ctx, "git", "fetch", "origin")
	fetchCmd.Dir = st.Repo
	fetchCmd.Env = append(cfg.Environ,
		"HOME="+filepath.Join(workDir, "home"),
		runner.EnvAgentSock+"="+sockPath,
		"GIT_TERMINAL_PROMPT=0",
	)
	fetchOut, fetchErr := fetchCmd.CombinedOutput()
	if fetchErr == nil {
		t.Fatalf("git fetch succeeded after socket refusal: %s", fetchOut)
	}
	if !strings.Contains(string(fetchOut), "run credential not accepted") {
		t.Fatalf("expected refusal reason in git fetch output, got: %s", fetchOut)
	}
	for _, tok := range []string{tok1, tok2, tok3} {
		if strings.Contains(string(fetchOut), tok) {
			t.Fatalf("credential %q leaked into git fetch output: %s", tok, fetchOut)
		}
	}

	// Inspect the entire work and home directories for any leftover credentials or cache files.
	assertNoCredentialsInTree(t, workDir, []string{tok1, tok2, tok3, "ghs_", "irt_", "igt_"})
}
