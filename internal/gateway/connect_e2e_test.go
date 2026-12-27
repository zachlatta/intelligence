package gateway

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// connectE2E is the CONNECT proxy as deployed, against Postgres: real igt_ tokens checked by
// gatewayauth, and egress rows written to gateway_egress.
type connectE2E struct {
	f        dbFixture
	store    *runcreds.Store
	verifier *gatewayauth.Verifier
	addr     string
	dns      *fakeDNS
	logs     *lockedBuffer
}

func newConnectE2E(t *testing.T) *connectE2E {
	t.Helper()
	e := &connectE2E{f: newDBFixture(t), logs: &lockedBuffer{}, dns: newFakeDNS("git.example.com", "registry.example.com", "example.com")}
	pool := e.f.pool(t)
	e.store = &runcreds.Store{DB: e.f.d.Owner, Now: e.f.clk.now}
	e.verifier = &gatewayauth.Verifier{DB: pool, Now: e.f.clk.now}
	egress := &Egress{Store: &EgressDBStore{DB: pool}, SpoolDir: t.TempDir(), FlushEvery: 20 * time.Millisecond, Logf: e.logs.logf}
	runUntilCleanup(t, func(c context.Context) { _ = e.verifier.Run(c) })
	runUntilCleanup(t, func(c context.Context) { egress.Run(c) })
	eventually(t, "listening", e.verifier.Listening)
	p := &ConnectProxy{Verifier: e.verifier, WhoIs: &fakeWhoIs{host: "host-a"}, Egress: egress, Resolve: e.dns.resolve,
		AllowPrivate: true, Logf: e.logs.logf}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.addr = ln.Addr().String()
	go func() { _ = p.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	return e
}

func (e *connectE2E) mint(t *testing.T) (tok, id string) {
	t.Helper()
	sec, g, err := e.store.MintHostGateway(context.Background(), 1, "host-a", runcreds.GatewaySpec{Providers: []string{"claude"}, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return sec.Reveal(), g.ID
}

func (e *connectE2E) proxyURL(tok string) string {
	return (&url.URL{Scheme: "http", Host: e.addr, User: url.UserPassword("run", tok)}).String()
}

// egressFor is the bytes each way and connections in gateway_egress for sni, over all minutes.
func (e *connectE2E) egressFor(t *testing.T, sni string) (up, down, conns int64) {
	t.Helper()
	if err := e.f.d.Owner.QueryRow(context.Background(), `SELECT coalesce(sum(bytes_up), 0), coalesce(sum(bytes_down), 0),
		coalesce(sum(connections), 0) FROM gateway_egress WHERE account_id = 1 AND run_id IS NULL AND host = 'host-a' AND host_sni = $1`,
		sni).Scan(&up, &down, &conns); err != nil {
		t.Fatal(err)
	}
	return up, down, conns
}

// toolEnv is a clean environment for git and npm: no proxy or config from the machine running
// the tests.
func toolEnv(home string) []string {
	return []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		"npm_config_update_notifier=false"}
}

func run(t *testing.T, dir string, env []string, name string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, args[0], err, out)
	}
}

func TestGitCloneThroughTheConnectProxy(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	e := newConnectE2E(t)
	tmp := t.TempDir()
	env := append(toolEnv(tmp), "GIT_TEMPLATE_DIR="+gittest.Template(t))
	work := filepath.Join(tmp, "work")
	run(t, tmp, env, "git", "init", "-q", work)
	content := strings.Repeat("through the gateway\n", 5000)
	if err := os.WriteFile(filepath.Join(work, "README"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, work, env, "git", "add", "README")
	run(t, work, env, "git", "commit", "-q", "-m", "first")
	root := filepath.Join(tmp, "served")
	run(t, tmp, env, "git", "clone", "-q", "--bare", work, filepath.Join(root, "repo.git"))
	run(t, filepath.Join(root, "repo.git"), env, "git", "repack", "-a", "-d", "-q")
	run(t, filepath.Join(root, "repo.git"), env, "git", "update-server-info")

	ca := newTestCA(t, "git.example.com")
	_, port := ca.tlsServer(t, http.FileServer(http.Dir(root))) // git's dumb HTTP protocol
	tok, _ := e.mint(t)
	out := filepath.Join(tmp, "clone")
	run(t, tmp, env, "git", "-c", "http.proxy="+e.proxyURL(tok), "-c", "http.sslCAInfo="+ca.pemPath,
		"clone", "-q", "https://git.example.com:"+port+"/repo.git", out)
	got, err := os.ReadFile(filepath.Join(out, "README"))
	if err != nil || string(got) != content {
		t.Fatalf("cloned README: %d bytes, %v", len(got), err)
	}
	eventually(t, "git's egress rows", func() bool {
		up, down, conns := e.egressFor(t, "git.example.com")
		return up > 0 && down > 0 && conns > 0
	})
	if strings.Contains(e.logs.String(), tok) {
		t.Error("the token reached the log")
	}
}

// npmPackage is a tarball of a one-file package, as a registry serves it.
func npmPackage(t *testing.T, name, version string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for file, body := range map[string]string{
		"package/package.json": `{"name":"` + name + `","version":"` + version + `","main":"index.js"}`,
		"package/index.js":     "module.exports = 'through the gateway';\n",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: file, Mode: 0o644, Size: int64(len(body)), ModTime: time.Unix(0, 0)}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestNpmInstallThroughTheConnectProxy(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm is not installed")
	}
	e := newConnectE2E(t)
	const name, version = "gw-test-pkg", "1.0.0"
	tgz := npmPackage(t, name, version)
	sum512 := sha512.Sum512(tgz)
	sum1 := sha1.Sum(tgz)
	ca := newTestCA(t, "registry.example.com")
	var base string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /"+name, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name": name, "dist-tags": map[string]string{"latest": version},
			"versions": map[string]any{version: map[string]any{"name": name, "version": version, "dist": map[string]string{
				"tarball":   base + name + "/-/" + name + "-" + version + ".tgz",
				"integrity": "sha512-" + base64.StdEncoding.EncodeToString(sum512[:]),
				"shasum":    hex.EncodeToString(sum1[:]),
			}}},
		})
	})
	mux.HandleFunc("GET /"+name+"/-/"+name+"-"+version+".tgz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(tgz)
	})
	_, port := ca.tlsServer(t, mux)
	base = "https://registry.example.com:" + port + "/"

	tmp := t.TempDir()
	proj := filepath.Join(tmp, "proj")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "package.json"), []byte(`{"name":"proj","version":"1.0.0","private":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "npmrc"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tok, _ := e.mint(t)
	proxy := e.proxyURL(tok)
	run(t, proj, toolEnv(tmp), "npm", "install", name+"@"+version, "--registry="+base, "--proxy="+proxy, "--https-proxy="+proxy,
		"--noproxy=", "--cafile="+ca.pemPath, "--cache="+filepath.Join(tmp, "cache"), "--userconfig="+filepath.Join(tmp, "npmrc"),
		"--no-audit", "--no-fund", "--loglevel=error")
	got, err := os.ReadFile(filepath.Join(proj, "node_modules", name, "index.js"))
	if err != nil || !strings.Contains(string(got), "through the gateway") {
		t.Fatalf("installed package: %q, %v", got, err)
	}
	eventually(t, "npm's egress rows", func() bool {
		up, down, conns := e.egressFor(t, "registry.example.com")
		return up > 0 && down > int64(len(tgz)) && conns > 0
	})
}

func TestConnectRefusesARevokedTokenWithinTwoSeconds(t *testing.T) {
	t.Parallel()
	e := newConnectE2E(t)
	ca := newTestCA(t, "example.com")
	_, port := ca.tlsServer(t, http.NotFoundHandler())
	h := &connectHarness{addr: e.addr}
	tok, id := e.mint(t)
	if resp, _, _ := h.connect(t, "example.com:"+port, basic("run", tok)); resp.StatusCode != http.StatusOK {
		t.Fatalf("before revocation: status %d", resp.StatusCode)
	}
	if resp, _, _ := h.connect(t, "example.com:"+port, basic("run", newGatewayToken(t))); resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("an unknown token: status %d, want 407", resp.StatusCode)
	}
	if err := e.store.RevokeGateway(context.Background(), 1, id); err != nil {
		t.Fatal(err)
	}
	revoked := time.Now()
	for {
		resp, _, _ := h.connect(t, "example.com:"+port, basic("run", tok))
		if resp.StatusCode == http.StatusProxyAuthRequired {
			break
		}
		if time.Since(revoked) > 2*time.Second {
			t.Fatalf("a revoked token still opens tunnels %v after its revocation", time.Since(revoked))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
