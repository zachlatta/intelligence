package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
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

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// gitCredentialShimEnv makes this test binary be `intelligence git-credential <its value>` (TestMain).
const gitCredentialShimEnv = "INTELLIGENCE_WEB_TEST_GIT_CREDENTIAL"

// installGitCredentialShim is a directory for a run container's PATH whose `intelligence` runs the
// real git credential helper, from this test binary.
func installGitCredentialShim(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" = git-credential ] || exit 2\n%s=\"$2\" exec %q\n", gitCredentialShimEnv, exe)
	if err := os.WriteFile(filepath.Join(bin, "intelligence"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// The requests a clone makes of a Git server, in order: the capabilities, the ref listing (protocol
// v2's ls-refs) and the objects.
const (
	gitInfoRefs = "info/refs"
	gitLsRefs   = "ls-refs"
	gitFetch    = "fetch"
)

// gitFault answers the next authenticated request of kind on with code.
type gitFault struct {
	on   string
	code int
}

// fakeGitHub is https://github.com/acme/app as a run container's git reaches it: a CONNECT proxy
// (the gateway's) in front of a TLS server for github.com on loopback, which serves a bare
// repository to a token the GitHub App fixture minted and did not revoke. The proxy tunnels
// github.com:443 there and refuses anything else, so nothing reaches the real one.
type fakeGitHub struct {
	bare, caFile, proxy string
	app                 *loopbackGitHubApp

	mu       sync.Mutex
	faults   []gitFault
	requests []gitRequest
	refused  []string // CONNECT targets other than github.com:443
}

type gitRequest struct {
	kind, token string
	code        int
}

func newFakeGitHub(t *testing.T, app *loopbackGitHubApp, faults ...gitFault) *fakeGitHub {
	t.Helper()
	root := t.TempDir()
	o := &fakeGitHub{bare: filepath.Join(root, "app.git"), caFile: filepath.Join(root, "ca.pem"), app: app, faults: faults}
	src := filepath.Join(root, "src")
	e2eGit(t, root, "init", "-q", "-b", "main", src)
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, src, "add", ".")
	e2eGit(t, src, "commit", "-q", "-m", "first")
	e2eGit(t, root, "clone", "-q", "--bare", src, o.bare)
	e2eGit(t, o.bare, "config", "uploadpack.allowFilter", "true")
	e2eGit(t, o.bare, "config", "uploadpack.allowAnySHA1InWant", "true")

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "github.com"}, DNSNames: []string{"github.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(o.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(o.serve))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { o.connect(w, r, srv.Listener.Addr().String()) }))
	t.Cleanup(proxy.Close)
	o.proxy = strings.TrimPrefix(proxy.URL, "http://")
	return o
}

func (o *fakeGitHub) connect(w http.ResponseWriter, r *http.Request, to string) {
	if r.Method != http.MethodConnect || r.Host != "github.com:443" {
		o.mu.Lock()
		o.refused = append(o.refused, r.Method+" "+r.Host)
		o.mu.Unlock()
		http.Error(w, "only github.com:443", http.StatusForbidden)
		return
	}
	up, err := net.Dial("tcp", to)
	if err != nil {
		http.Error(w, "no origin", http.StatusBadGateway)
		return
	}
	defer func() { _ = up.Close() }()
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	down, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = down.Close() }()
	_, _ = io.WriteString(down, "HTTP/1.1 200 Connection Established\r\n\r\n")
	go func() {
		_, _ = io.Copy(up, rw)
		_ = up.Close()
	}()
	_, _ = io.Copy(down, up)
}

func (o *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	user, token, _ := r.BasicAuth()
	if user != "x-access-token" || !o.app.live(token) {
		if token != "" {
			o.note(gitRequest{kind: "refused", token: token, code: http.StatusUnauthorized})
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "auth required", http.StatusUnauthorized)
		return
	}
	var body []byte
	kind, args := "", []string{"upload-pack", "--stateless-rpc"}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/acme/app/info/refs" && r.URL.Query().Get("service") == "git-upload-pack":
		kind, args = gitInfoRefs, append(args, "--advertise-refs")
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
	case r.Method == http.MethodPost && r.URL.Path == "/acme/app/git-upload-pack":
		rd := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "bad gzip", http.StatusBadRequest)
				return
			}
			rd = z
		}
		body, _ = io.ReadAll(rd)
		kind = gitFetch
		if bytes.Contains(body, []byte("command=ls-refs")) {
			kind = gitLsRefs
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	default:
		http.NotFound(w, r)
		return
	}
	if code := o.fault(kind); code != 0 {
		o.note(gitRequest{kind: kind, token: token, code: code})
		w.Header().Del("Content-Type")
		w.WriteHeader(code)
		return
	}
	o.note(gitRequest{kind: kind, token: token, code: http.StatusOK})
	cmd := exec.CommandContext(r.Context(), "git", append(args, o.bare)...)
	cmd.Env = append(os.Environ(), "GIT_PROTOCOL="+r.Header.Get("Git-Protocol"))
	cmd.Stdin, cmd.Stdout = bytes.NewReader(body), w
	_ = cmd.Run()
}

// fault is the code the next fault answers a request of kind with, once; 0 when it is not for it.
func (o *fakeGitHub) fault(kind string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.faults) == 0 || o.faults[0].on != kind {
		return 0
	}
	code := o.faults[0].code
	o.faults = o.faults[1:]
	return code
}

func (o *fakeGitHub) note(q gitRequest) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.requests = append(o.requests, q)
}

func (o *fakeGitHub) seen() []gitRequest {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]gitRequest(nil), o.requests...)
}

// live says whether token is one the App minted and has not revoked.
func (g *loopbackGitHubApp) live(token string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range g.mints {
		if m.Token == token {
			return !g.revoked[token]
		}
	}
	return false
}

// watchedRunContainers is the host's real runner, with a look at the state before and after each
// create.
type watchedRunContainers struct {
	hostclient.RunContainers
	before, after func(runner.CreateSpec)
}

func (w *watchedRunContainers) Create(ctx context.Context, spec runner.CreateSpec) (runner.CreateResult, error) {
	if w.before != nil {
		w.before(spec)
	}
	res, err := w.RunContainers.Create(ctx, spec)
	if w.after != nil {
		w.after(spec)
	}
	return res, err
}

// loopbackGitEnv keeps a test container's git off the real github.com. The machine's own proxy
// exceptions must not reach it: one that names github.com would have git skip the test's proxy.
// Should it still connect directly, github.com is pinned to loopback, where nothing listens on 443.
func loopbackGitEnv() []string {
	return []string{"NO_PROXY=", "no_proxy=", "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.curloptResolve", "GIT_CONFIG_VALUE_0=github.com:443:127.0.0.1"}
}

// TestLoopbackGitEnvPinsGitHub: even with no proxy at all, git with that environment only tries
// loopback.
func TestLoopbackGitEnvPinsGitHub(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("git", "ls-remote", "https://github.com/acme/app")
	cmd.Env = append(os.Environ(), append(loopbackGitEnv(), "HOME="+t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_CURL_VERBOSE=1",
		"HTTPS_PROXY=", "https_proxy=", "ALL_PROXY=", "all_proxy=")...)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "127.0.0.1:443") {
		t.Fatalf("git did not stay on loopback (%v):\n%s", err, out)
	}
}

// refListingRig is a server, a host, a gateway, a secret broker and a GitHub App, all on loopback
// with a disposable database and account, whose run containers clone https://github.com/acme/app
// with the real git from a fake GitHub that fails as told.
type refListingRig struct {
	*v2Rig
	ch     *pdwChain
	app    *loopbackGitHubApp
	github *fakeGitHub
	wf     string
}

func newRefListingRig(t *testing.T, faults ...gitFault) *refListingRig {
	t.Helper()
	app := newLoopbackGitHubApp(t, time.Now)
	engine, err := secretbroker.NewGitHubApp(secretbroker.GitHubConfig{AppID: app.appID, APIURL: app.srv.URL, HTTP: app.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	gh := newFakeGitHub(t, app, faults...)
	g, ch := newPDWRigWith(t, func(c *runner.HostConfig) { c.GatewayProxy = gh.proxy }, engine)
	g.eng.Mu.Lock()
	g.eng.Environ = append(loopbackGitEnv(), "GIT_SSL_CAINFO="+gh.caFile,
		"PATH="+installGitCredentialShim(t)+string(os.PathListSeparator)+os.Getenv("PATH"))
	g.eng.Mu.Unlock()

	ctx := t.Context()
	r := &refListingRig{v2Rig: g, ch: ch, app: app, github: gh, wf: g.workflow("Factory Task", v2GitHubDefinition())}
	acct := g.h.fixture.acct.ID
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.GitHubAppKeyRoot, app.keyPEM()); err != nil {
		t.Fatal(err)
	}
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.Grant(ctx, acct, "owner", secretbroker.GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: r.wf}); err != nil {
		t.Fatal(err)
	}
	return r
}

// launch starts a run and places it on the host, its create queued.
func (g *refListingRig) launch() string {
	g.t.Helper()
	run := g.start(g.wf, "Fix the bug")
	g.pass()
	return run
}

func (g *refListingRig) wantCommands(got []string, want string) {
	g.t.Helper()
	if s := strings.Join(got, ","); s != want {
		g.t.Fatalf("the host ran %s, want %s", s, want)
	}
}

func (g *refListingRig) runDir(run string) string {
	return filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12])
}

// wantRetired fails unless every credential of run's generation gen (all of them when gen < 0) is
// revoked and its container and directory are gone from the host.
func (g *refListingRig) wantRetired(run string, gen int) {
	g.t.Helper()
	if n := countRows(g.t, g.d, `SELECT count(*) FROM run_credentials WHERE run_id = $1 AND ($2 < 0 OR generation = $2) AND revoked_at IS NULL`, run, gen); n != 0 {
		g.t.Errorf("%d run credentials of generation %d are live", n, gen)
	}
	if n := countRows(g.t, g.d, `SELECT count(*) FROM derived_credentials d JOIN run_credentials c ON c.id = d.run_credential_id
		WHERE c.run_id = $1 AND ($2 < 0 OR c.generation = $2) AND d.revoked_at IS NULL`, run, gen); n != 0 {
		g.t.Errorf("%d derived credentials of generation %d are live", n, gen)
	}
	g.eng.Mu.Lock()
	for name, id := range g.eng.Runs {
		if id == run {
			g.t.Errorf("container %s is still on the host", name)
		}
	}
	g.eng.Mu.Unlock()
	if _, err := os.Stat(g.runDir(run)); !os.IsNotExist(err) {
		g.t.Errorf("the run's directory is still on the host (%v)", err)
	}
}

// again delivers every finished command of run to the engine once more, as a repeated update from
// the host does, and fails if that queues anything.
func (g *refListingRig) again(run string) {
	g.t.Helper()
	ctx := g.t.Context()
	rows, err := g.d.Owner.Query(ctx, `SELECT id::text, status, error FROM commands WHERE args->>'runId' = $1 ORDER BY created_at`, run)
	if err != nil {
		g.t.Fatal(err)
	}
	var updates []hostclient.CommandUpdate
	for rows.Next() {
		var u hostclient.CommandUpdate
		if err := rows.Scan(&u.ID, &u.Status, &u.Error); err != nil {
			g.t.Fatal(err)
		}
		updates = append(updates, u)
	}
	if err := rows.Err(); err != nil {
		g.t.Fatal(err)
	}
	for _, u := range updates {
		if err := g.reg.UpdateCommand(ctx, "host-a", u, time.Now()); err != nil {
			g.t.Fatal(err)
		}
		if err := g.h.srv.wf.CommandUpdated(ctx, u.ID); err != nil {
			g.t.Fatal(err)
		}
	}
	g.pass()
	if cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now()); err != nil || len(cmds) != 0 {
		g.t.Fatalf("repeated updates queued %d commands (%v)", len(cmds), err)
	}
}

// createErrors is each of run's create commands' error, oldest generation first.
func (g *refListingRig) createErrors(run string) []string {
	g.t.Helper()
	var out []string
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT array_agg(status || ': ' || error ORDER BY (args->>'generation')::int) FROM commands
		WHERE kind = 'run_container_create' AND args->>'runId' = $1`, run).Scan(&out); err != nil {
		g.t.Fatal(err)
	}
	return out
}

func (g *refListingRig) wantRun(run, status string, retries, retryEvents, alerts int) {
	g.t.Helper()
	var gotStatus string
	var gotRetries int
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT status, start_retries FROM workflow_runs WHERE id = $1`, run).Scan(&gotStatus, &gotRetries); err != nil {
		g.t.Fatal(err)
	}
	events := countRows(g.t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'start_retry'`, run)
	gotAlerts := countRows(g.t, g.d, `SELECT count(*) FROM notices WHERE kind IN ('run.failed', 'run.stalled') AND run_id = $1`, run)
	if gotStatus != status || gotRetries != retries || events != retryEvents || gotAlerts != alerts {
		g.t.Fatalf("run is %s with %d retries, %d retry events and %d alerts, want %s, %d, %d and %d (creates: %q)",
			gotStatus, gotRetries, events, gotAlerts, status, retries, retryEvents, alerts, g.createErrors(run))
	}
}

const (
	refListing404 = "error: RPC failed; HTTP 404 curl 22 The requested URL returned error: 404\nfatal: expected flush after ref listing"
	refRetryText  = "Retry 1 of 1 now, in a new container. The container start failed (GitHub ref listing interrupted)."
)

// GitHub answers a clone's ref listing with 404 once: the run recovers completely, once, in a new
// generation. The first one's credentials, container and checkout are gone before the second
// starts, which clones afresh with its own credentials, and its agent reaches PDW with them.
func TestInterruptedRefListingRecoversOnce(t *testing.T) {
	t.Parallel()
	g := newRefListingRig(t, gitFault{gitLsRefs, http.StatusNotFound})
	ctx := t.Context()
	var firstTokens, creates int
	var run string
	g.w.RunContainers = &watchedRunContainers{RunContainers: g.m, before: func(spec runner.CreateSpec) {
		creates++
		if spec.Generation != 1 {
			return
		}
		g.wantRetired(run, 0)
		if n := countRows(t, g.d, `SELECT count(*) FROM commands WHERE kind = 'run_container_remove' AND args->>'runId' = $1 AND status = 'succeeded'`, run); n != 1 {
			t.Errorf("generation 1 started after %d successful removals, want 1", n)
		}
		firstTokens = len(g.github.seen())
		// The broker's sweep deletes the first generation's GitHub token upstream.
		if _, err := g.ch.broker.Sweep(ctx); err != nil {
			t.Error(err)
		}
	}}
	run = g.launch()
	g.wantCommands(g.deliver(), "run_container_create,run_container_remove,run_container_create,create_workspace")
	g.wantRun(run, workflow.Running, 1, 1, 0)
	if creates != 2 {
		t.Fatalf("%d creates, want 2", creates)
	}

	// The first failure stays readable; the event says only the fixed reason.
	errs := g.createErrors(run)
	if len(errs) != 2 || !strings.HasPrefix(errs[0], "failed: the run container failed: git clone: exit status 128: Cloning into '") ||
		!strings.HasSuffix(errs[0], "\n"+refListing404) || errs[1] != "succeeded: " {
		t.Fatalf("create commands: %q", errs)
	}
	var text string
	if err := g.d.Owner.QueryRow(ctx, `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'start_retry'`, run).Scan(&text); err != nil || text != refRetryText {
		t.Fatalf("retry event %q (%v), want %q", text, err, refRetryText)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND (kind = 'error' OR text LIKE '%RPC failed%')`, run); n != 0 {
		t.Fatalf("%d events carry the failure, want 0", n)
	}

	// One GitHub token a generation, read-only; the first is not used again and is revoked.
	mints, _, revoked := g.app.snapshot()
	if len(mints) != 2 || mints[0].Token == mints[1].Token || !revoked[mints[0].Token] || revoked[mints[1].Token] {
		t.Fatalf("%d GitHub tokens minted, first revoked %v", len(mints), len(mints) > 0 && revoked[mints[0].Token])
	}
	for i, q := range g.github.seen() {
		want := mints[0].Token
		if i >= firstTokens {
			want = mints[1].Token
		}
		if q.token != want || q.kind == "refused" {
			t.Fatalf("request %d (%s, %d) did not use its generation's token", i, q.kind, q.code)
		}
	}
	if len(g.github.refused) != 0 {
		t.Fatalf("git asked the proxy for %v", g.github.refused)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL AND generation = 1`, run); n != 1 {
		t.Fatalf("%d live credentials for generation 1, want 1", n)
	}

	// A whole, fresh checkout on the run's branch.
	var branch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT branch FROM workflow_runs WHERE id = $1`, run).Scan(&branch); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(g.runDir(run), "work")
	if b, err := os.ReadFile(filepath.Join(work, "app", "README.md")); err != nil || string(b) != "hello\n" {
		t.Fatalf("checkout: %q %v", b, err)
	}
	if head, want := e2eGit(t, filepath.Join(work, "app"), "rev-parse", "HEAD"), e2eGit(t, g.github.bare, "rev-parse", "main"); head != want {
		t.Fatalf("checkout at %s, want %s", head, want)
	}
	if got := e2eGit(t, filepath.Join(work, "app"), "branch", "--show-current"); got != branch {
		t.Fatalf("checkout on %q, want %q", got, branch)
	}
	if _, err := os.Stat(filepath.Join(work, "app.clone")); !os.IsNotExist(err) {
		t.Fatalf("an unfinished clone is left (%v)", err)
	}

	// PDW starts in the new generation, and only there.
	if b, err := os.ReadFile(filepath.Join(g.runHome(run), ".claude", "CLAUDE.md")); err != nil || !strings.Contains(string(b), "pdw call skills__skill_read") {
		t.Fatalf("the agents are not told to read start-here (%v)", err)
	}
	if code, body, _ := g.pdwCall(run, "skills__skill_read", startHereCall); code != http.StatusOK || !strings.Contains(body, "End of start-here.") {
		t.Fatalf("start-here: %d %s", code, body)
	}
	if calls := g.ch.pdw.answered(); len(calls) != 1 || calls[0] != "skills__skill_read intelligence-run-"+run+"-1" {
		t.Fatalf("PDW answered %q, want one read by generation 1", calls)
	}

	// Hearing of the same results again starts nothing: one worker, one delivery.
	g.again(run)
	g.wantRun(run, workflow.Running, 1, 1, 0)
	if n := countRows(t, g.d, `SELECT count(*) FROM commands WHERE args->>'runContainer' = $1`, run); n != 1 {
		t.Fatalf("%d agent commands, want the orchestrator's one", n)
	}
}

// Two interrupted ref listings end the run: one retry, then a failure that nothing resumes.
func TestInterruptedRefListingTwiceEndsTheRun(t *testing.T) {
	t.Parallel()
	g := newRefListingRig(t, gitFault{gitLsRefs, http.StatusNotFound}, gitFault{gitLsRefs, http.StatusNotFound})
	run := g.launch()
	g.wantCommands(g.deliver(), "run_container_create,run_container_remove,run_container_create,run_container_remove")
	g.wantRun(run, workflow.Failed, 1, 1, 1)
	for i, e := range g.createErrors(run) {
		if !strings.HasSuffix(e, "\n"+refListing404) {
			t.Fatalf("create %d: %q", i, e)
		}
	}
	if mints, _, _ := g.app.snapshot(); len(mints) != 2 {
		t.Fatalf("%d GitHub tokens minted, want 2", len(mints))
	}
	g.wantRetired(run, -1)
	g.again(run)
	g.wantRun(run, workflow.Failed, 1, 1, 1)
}

// Other answers from GitHub to the same clone are not retried. The runs share one rig, in turn: a
// rig each would crowd the image build's small Postgres.
func TestOtherCloneFailuresAreNotRetried(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		fault gitFault
		want  string // in git's own words
	}{
		{"repository not found", gitFault{gitInfoRefs, http.StatusNotFound}, "not found"},
		{"forbidden", gitFault{gitInfoRefs, http.StatusForbidden}, "error: 403"},
		{"ref listing forbidden", gitFault{gitLsRefs, http.StatusForbidden}, "HTTP 403"},
		{"ref listing unavailable", gitFault{gitLsRefs, http.StatusServiceUnavailable}, "HTTP 503"},
		{"objects not found", gitFault{gitFetch, http.StatusNotFound}, "HTTP 404"},
	}
	var faults []gitFault
	for _, tc := range cases {
		faults = append(faults, tc.fault)
	}
	g := newRefListingRig(t, faults...)
	for _, tc := range cases {
		run := g.launch()
		if kinds := strings.Join(g.deliver(), ","); kinds != "run_container_create,run_container_remove" {
			t.Fatalf("%s: the host ran %s, want one create and its removal", tc.name, kinds)
		}
		g.wantRun(run, workflow.Failed, 0, 0, 1)
		if errs := g.createErrors(run); len(errs) != 1 || !strings.Contains(errs[0], "git clone: exit status 128") || !strings.Contains(errs[0], tc.want) {
			t.Fatalf("%s: create commands: %q, want %q", tc.name, errs, tc.want)
		}
		g.wantRetired(run, -1)
	}
}

// A run that ended while its first clone failed stays ended.
func TestInterruptedRefListingDoesNotResumeACanceledRun(t *testing.T) {
	t.Parallel()
	g := newRefListingRig(t, gitFault{gitLsRefs, http.StatusNotFound})
	var run string
	g.w.RunContainers = &watchedRunContainers{RunContainers: g.m, after: func(runner.CreateSpec) {
		if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", "{}", sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Errorf("cancel: %d %s", rec.Code, rec.Body)
		}
	}}
	run = g.launch()
	g.wantCommands(g.deliver(), "run_container_create,run_container_remove")
	g.wantRun(run, workflow.Canceled, 0, 0, 0)
	if errs := g.createErrors(run); len(errs) != 1 || !strings.HasSuffix(errs[0], refListing404) {
		t.Fatalf("create commands: %q", errs)
	}
	g.wantRetired(run, -1)
	g.again(run)
	g.wantRun(run, workflow.Canceled, 0, 0, 0)
}
