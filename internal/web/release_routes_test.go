package web

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gateway"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const forgeAppID = "4242"

// fakeForge is GitHub for one public repository: Git over HTTP on a bare repository of the test's own disk,
// where anyone reads and a token alone writes, and the parts of the REST API that releases use.
type fakeForge struct {
	t        *testing.T
	remote   string
	tls, api *httptest.Server
	bundle   []byte // a run's signed commits, in object storage

	mu        sync.Mutex
	perms     map[string]string // the App's
	tokens    map[string]map[string]string
	live      map[string]bool
	jwts      []string
	mints     int
	pushes    int  // every git-receive-pack POST that came, whoever sent it
	noReads   bool // the public repository cannot be read just now
	dropPush  bool // the push is applied, and its answer never comes
	readLogin bool // a read came with a login
}

func newFakeForge(t *testing.T, remote string) *fakeForge {
	t.Helper()
	f := &fakeForge{t: t, remote: remote, tokens: map[string]map[string]string{}, live: map[string]bool{}, perms: map[string]string{"contents": "write", "metadata": "read"}}
	f.tls, f.api = httptest.NewTLSServer(f), httptest.NewServer(f)
	t.Cleanup(f.tls.Close)
	t.Cleanup(f.api.Close)
	return f
}

func (f *fakeForge) main() string { return e2eGit(f.t, f.remote, "rev-parse", "refs/heads/main") }

func (f *fakeForge) counts() (mints, pushes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mints, f.pushes
}

// asked is how many requests came with the App's own login.
func (f *fakeForge) asked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.jwts)
}

func (f *fakeForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	say := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	path := strings.TrimPrefix(r.URL.Path, "/repos/acme/app/")
	login, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	app := strings.HasPrefix(login, "eyJ")
	f.mu.Lock()
	if app {
		f.jwts = append(f.jwts, login)
	}
	f.mu.Unlock()
	switch {
	case r.URL.Path == "/bundle":
		_, _ = w.Write(f.bundle)
	case strings.HasPrefix(r.URL.Path, "/acme/app.git/"):
		f.git(w, r)
	case path == "installation" && app:
		f.mu.Lock()
		defer f.mu.Unlock()
		say(http.StatusOK, map[string]any{"id": 7, "app_id": json.Number(forgeAppID), "repository_selection": "selected", "suspended_at": nil, "permissions": f.perms})
	case strings.HasSuffix(r.URL.Path, "/access_tokens") && app:
		var in struct {
			Permissions map[string]string `json:"permissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		token := "ghs_" + hex.EncodeToString(b)
		f.mu.Lock()
		f.mints++
		f.tokens[token], f.live[token] = in.Permissions, true
		f.mu.Unlock()
		say(http.StatusCreated, map[string]any{"token": token, "expires_at": time.Now().Add(time.Hour), "permissions": in.Permissions, "repositories": []any{map[string]string{"name": "app"}}})
	case r.URL.Path == "/installation/token" && r.Method == http.MethodDelete:
		f.mu.Lock()
		delete(f.live, login)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case path == "rules/branches/main":
		say(http.StatusOK, []any{map[string]any{"type": "deletion", "ruleset_id": 1}, map[string]any{"type": "non_fast_forward", "ruleset_id": 1}})
	case path == "rulesets/1":
		say(http.StatusOK, map[string]any{"id": 1, "current_user_can_bypass": "never"})
	case path == "branches/main":
		say(http.StatusOK, map[string]any{"commit": map[string]string{"sha": f.main()}})
	case strings.HasPrefix(path, "commits/"):
		if exec.Command("git", "-C", f.remote, "cat-file", "-e", strings.TrimPrefix(path, "commits/")+"^{commit}").Run() != nil {
			say(http.StatusUnprocessableEntity, map[string]string{"message": "No commit found for SHA: " + strings.TrimPrefix(path, "commits/")})
			return
		}
		say(http.StatusOK, map[string]string{"sha": strings.TrimPrefix(path, "commits/")})
	case strings.HasPrefix(path, "compare/"):
		from, to, _ := strings.Cut(strings.TrimPrefix(path, "compare/"), "...")
		out, err := exec.Command("git", "-C", f.remote, "merge-base", from, to).Output()
		if err != nil {
			say(http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		common, status := strings.TrimSpace(string(out)), "diverged"
		switch common {
		case from:
			status = "ahead"
		case to:
			status = "behind"
		}
		say(http.StatusOK, map[string]any{"status": status, "base_commit": map[string]string{"sha": from}, "merge_base_commit": map[string]string{"sha": common}})
	case path == "contents/"+runner.ReleaseFile:
		out, err := exec.Command("git", "-C", f.remote, "show", "main:"+runner.ReleaseFile).Output()
		if err != nil {
			say(http.StatusNotFound, map[string]string{})
			return
		}
		_, _ = w.Write(out)
	default:
		say(http.StatusNotFound, map[string]string{"message": "Not Found"})
	}
}

func (f *fakeForge) git(w http.ResponseWriter, r *http.Request) {
	service := r.URL.Query().Get("service")
	post := r.Method == http.MethodPost
	if post {
		service = filepath.Base(r.URL.Path)
	}
	f.mu.Lock()
	if post && service == "git-receive-pack" {
		f.pushes++
	}
	if service == "git-upload-pack" {
		if f.noReads {
			f.mu.Unlock()
			http.Error(w, "try again later", http.StatusServiceUnavailable)
			return
		}
		f.readLogin = f.readLogin || r.Header.Get("Authorization") != ""
	} else {
		_, token, _ := r.BasicAuth()
		if !f.live[token] || f.tokens[token]["contents"] != "write" {
			f.mu.Unlock()
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
	}
	drop := post && service == "git-receive-pack" && f.dropPush
	if drop {
		f.noReads = true // so that nobody learns how it ended until the test lets them
	}
	f.mu.Unlock()
	args := []string{strings.TrimPrefix(service, "git-"), "--stateless-rpc"}
	if !post {
		args = append(args, "--advertise-refs")
		w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
		_, _ = fmt.Fprintf(w, "%04x# service=%s\n0000", len(service)+15, service)
	} else {
		w.Header().Set("Content-Type", "application/x-"+service+"-result")
	}
	cmd := exec.CommandContext(r.Context(), "git", append(args, f.remote)...)
	cmd.Stdin = r.Body
	out, err := cmd.Output()
	if drop {
		panic(http.ErrAbortHandler)
	}
	if err == nil {
		_, _ = w.Write(out)
	}
}

// oneBundle is object storage with one object, at url.
type oneBundle struct{ url string }

func (b oneBundle) PresignPutSized(string, int64, time.Duration) (string, error) {
	return b.url, nil
}
func (b oneBundle) PresignGet(string, time.Duration) (string, error) { return b.url, nil }
func (oneBundle) Head(context.Context, string) (int64, bool, error)  { return 0, false, nil }
func (oneBundle) Delete(context.Context, string) error               { return nil }

// pushRig is the whole way of a release on this machine: a server set up for releases, its secret broker on
// a socket and as its own database role, a release host with a run of its own on a TLS stream, and a
// forge. Nothing in it is on until turnOn.
type pushRig struct {
	t            *testing.T
	d            dbtest.DB
	h            *testServer
	wf           *workflow.Engine
	srv          *httptest.Server
	forge        *fakeForge
	settings     workflow.ReleaseSettings
	socket       string
	stopBroker   func()
	keyPEM       []byte
	hostDir      string
	hostKey      string
	seed         string
	base, sha    string
	run          string
	stopHost     func()
	serverLogs   func() string
	brokerConfig secretbroker.ReleaseConfig
	serverKey    ed25519.PublicKey
	memberKey    ed25519.PublicKey

	mu      sync.Mutex
	said    strings.Builder // by the broker and the host
	opened  int             // how often the App's key was
	onClaim func()          // after a claim was answered
	onPush  func(r *http.Request)
	grant   string // the last grant that a claim got or that came to the relay, and the push with it
	push    []byte

	claims, relays int    // requests to claim, and of Git to the relay
	brokerPushes   int    // pushes that the server handed to the broker
	relayStatus    int    // of the last answer to a push
	relayBody      []byte // and what it said
	gitEnv         string // the environment of the host's git while it pushed; "" where it cannot be read
}

// countedBroker is the server's way to the broker.
type countedBroker struct {
	workflow.ReleaseBroker
	g *pushRig
}

func (c countedBroker) ReleasePush(ctx context.Context, s hostclient.SignedTrainGrant, body io.Reader) (secretbroker.ReleaseResult, error) {
	c.g.mu.Lock()
	c.g.brokerPushes++
	c.g.mu.Unlock()
	return c.ReleaseBroker.ReleasePush(ctx, s, body)
}

// answer passes an answer on and keeps it.
type answer struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (a *answer) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a *answer) Write(b []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	a.body.Write(b)
	return a.ResponseWriter.Write(b)
}

func (a *answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// gitEnviron is the environment of the git process that pushes to relay now, on a system that shows it.
func gitEnviron(relay string) string {
	all, _ := filepath.Glob("/proc/[0-9]*/environ")
	for _, path := range all {
		if env, err := os.ReadFile(path); err == nil && bytes.Contains(env, []byte("=http."+relay+".extraHeader")) {
			return string(env)
		}
	}
	return ""
}

func (g *pushRig) logf(format string, args ...any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fmt.Fprintf(&g.said, format+"\n", args...)
}

func (g *pushRig) one(q string, args ...any) (s string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), q, args...).Scan(&s); err != nil {
		g.t.Fatal(g.clean("%s: %v", q, err))
	}
	return s
}

func (g *pushRig) exec(q string, args ...any) {
	g.t.Helper()
	if _, err := g.d.Owner.Exec(g.t.Context(), q, args...); err != nil {
		g.t.Fatal(g.clean("%s: %v", q, err))
	}
}

func newPushRig(t *testing.T, mod ...func(*Config)) *pushRig {
	t.Helper()
	g := &pushRig{t: t, d: dbtest.New(t), serverLogs: webtest.CaptureServerLog(t)}
	account := fixtureFor(t, g.d).acct.ID
	rules := runner.ReleaseRules{Branch: "main", Lane: "shared", Watch: "2m", MigrationOrder: "timestamp", Migrations: []string{"schema/"}, Schema: []string{"models/"},
		Ancestors: []string{}, Conditional: map[string]string{}, CI: []string{"checks"}, Preflight: "test -f file",
		// A check that finds a login in its environment fails.
		Suite: "test -f change && ! env | grep -qi -e bearer -e x-intelligence -e _token= -e _key=", Docker: "test -f file", Compatibility: "true",
		Health: "app", BotStart: "any", Post: []string{"smoke"}}
	g.repository(rules)

	signer := func(name string, member bool) (*fleet.TrainSigner, ed25519.PublicKey) {
		pub, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return &fleet.TrainSigner{Key: key, Member: member, Target: runner.TrainTarget{Account: account, GitHubRepoID: 7, Repo: queueRepo, Host: name, Branch: "main", Lane: "shared",
			Version: "v", Authority: "pin", PolicyDigest: runner.TrainDigest(rules)}}, pub
	}
	host, hostPub := signer("host-1", false)
	member, memberPub := signer("host-1", true)
	second, secondPub := signer("host-2", false)
	g.serverKey, g.memberKey = hostPub, memberPub
	g.settings = workflow.ReleaseSettings{Account: account, Repo: queueRepo, Branch: "main", AppID: forgeAppID, Rules: rules,
		Hosts: []workflow.ReleaseHost{{Name: "host-1", Signer: host}, {Name: "host-2", Signer: second}}, Members: map[string]*fleet.TrainSigner{"host-1": member}}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g.keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	dir, err := os.MkdirTemp("", "release") // a socket's path has a short limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	g.socket = filepath.Join(dir, "broker.sock")
	g.brokerConfig = secretbroker.ReleaseConfig{AppID: forgeAppID, Account: account, Repo: queueRepo, Branch: "main", APIURL: g.forge.api.URL, GitURL: g.forge.api.URL,
		HostKeys: map[string]ed25519.PublicKey{"host-1": hostPub, "host-2": secondPub}, Logf: g.logf}
	g.startBroker(0)

	box, err := secretbox.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	lifetime, end := context.WithCancel(context.Background()) // the last look at the pages is after the test
	g.h = newServer(t, g.d, g.d.Owner, "v", append([]func(*Config){func(c *Config) {
		c.Context, c.SecretBox, c.PublicURL = lifetime, box, "https://intelligence.example.com"
		c.Releases = ReleaseConfig{Settings: &g.settings, Broker: countedBroker{secretbroker.NewClient(g.socket), g}, GitHub: PublicGitHub{API: g.forge.api.URL}}
	}}, mod...)...)
	ensureChanges(g.h)
	g.hostKey = keyOf(t, g.h, "host-1")
	g.wf = g.h.srv.wf
	g.wf.Bundles = oneBundle{g.forge.tls.URL + "/bundle"}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	t.Cleanup(func() {
		if g.stopHost != nil {
			g.stopHost()
		}
		pages := ""
		for _, page := range []string{"/queue/releases", "/audit"} {
			rec := get(t, g.h, page, nil)
			if rec.Code != http.StatusOK {
				t.Errorf("%s: %d", page, rec.Code)
			}
			pages += rec.Body.String()
		}
		end()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := g.wf.WaitReleases(ctx); err != nil {
			t.Error("work on a release goes on after the server's end")
		}
		if g.hostDir != "" {
			g.waitHistory(ctx)
		}
		g.noLeaks(pages)
	})
	g.exec("INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES ($1, $2, 'shadow', 'land')", account, queueRepo)
	return g
}

// repository makes the forge's repository, and a run's change on top of it.
func (g *pushRig) repository(rules runner.ReleaseRules) {
	t := g.t
	policy, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(t.TempDir(), "app.git")
	g.seed = t.TempDir()
	e2eGit(t, g.seed, "init", "-qb", "main")
	for path, body := range map[string]string{runner.ReleaseFile: string(policy), runner.QueueFile: "mode land\n", "file": "base"} {
		writeIn(t, g.seed, path, body)
	}
	e2eGit(t, g.seed, "add", ".")
	e2eGit(t, g.seed, "commit", "-qm", "initial")
	e2eGit(t, g.seed, "clone", "-q", "--bare", g.seed, remote)
	g.forge = newFakeForge(t, remote)
	g.base = g.forge.main()
	writeIn(t, g.seed, "change", "new")
	e2eGit(t, g.seed, "add", ".")
	e2eGit(t, g.seed, "commit", "-qm", "change")
	g.sha = e2eGit(t, g.seed, "rev-parse", "HEAD")
	if g.forge.bundle, err = runner.ChangeBundle(t.Context(), os.Environ(), g.seed, g.base, g.sha, runner.MaxChangeBundle); err != nil {
		t.Fatal(err)
	}
}

// startBroker is a new broker process, whose clock is ahead of the real one. As after any start it takes no
// push for the first 47 seconds; warm lets those go by.
func (g *pushRig) startBroker(ahead time.Duration) (warm func()) {
	t := g.t
	t.Helper()
	if g.stopBroker != nil {
		g.stopBroker()
	}
	boxed, err := secretbox.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	b := &secretbroker.Broker{DB: dbtest.SecretBroker(t, g.d), Box: boxed}
	if err := b.PutRoot(t.Context(), g.settings.Account, secretbroker.GitHubReleaseKeyRoot, g.keyPEM); err != nil {
		t.Fatal(g.clean("%v", err))
	}
	c := g.brokerConfig
	open := b.ReleaseKey(c.Account)
	c.Key = func(ctx context.Context) (secretbroker.Value, error) {
		g.mu.Lock()
		g.opened++
		g.mu.Unlock()
		return open(ctx)
	}
	c.State = secretbroker.ReleaseStates(b.DB, c.Account, c.Repo, c.Branch)
	if b.Release, err = secretbroker.NewReleaseEngine(c); err != nil {
		t.Fatal(err)
	}
	engine := reflect.ValueOf(b.Release).Elem()
	clock := func() time.Time { return time.Now().Add(ahead) }
	private(engine, "now").Set(reflect.ValueOf(clock))
	started := private(engine, "started")
	started.Set(reflect.ValueOf(clock()))
	warm = func() { started.Set(reflect.ValueOf(clock().Add(-48 * time.Second))) }
	if ahead == 0 {
		warm()
	}
	ln, err := secretbroker.Listen(g.socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = secretbroker.Serve(ctx, b, ln, "v") }()
	var once sync.Once
	g.stopBroker = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(g.stopBroker)
	return warm
}

// serve is the server, and what a test does between its answers.
func (g *pushRig) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	onClaim, onPush := g.onClaim, g.onPush
	claim := strings.HasSuffix(r.URL.Path, "/claim")
	if claim {
		g.claims++
	}
	relay, _, git := strings.Cut(r.URL.Path, "/git/")
	if git {
		g.relays++
	}
	g.mu.Unlock()
	if relay != "" && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
		env := gitEnviron(g.srv.URL + relay + "/git")
		a := &answer{ResponseWriter: w}
		w = a
		defer func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.relayStatus, g.relayBody = a.status, a.body.Bytes()
		}()
		if len(r.TransferEncoding) != 0 || r.ContentLength < 100 {
			g.t.Error("the push did not come in one request with its size")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			g.t.Error(err)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		g.mu.Lock()
		g.grant, g.push = r.Header.Get(secretbroker.ReleaseGrantHeader), body
		if env != "" {
			g.gitEnv = env
		}
		g.mu.Unlock()
		if onPush != nil {
			onPush(r)
		}
	}
	if !claim {
		g.h.ServeHTTP(w, r)
		return
	}
	a := &answer{ResponseWriter: w}
	g.h.ServeHTTP(a, r)
	var signed hostclient.SignedTrainGrant
	if json.Unmarshal(a.body.Bytes(), &signed) == nil && len(signed.Signature) != 0 {
		if raw, err := json.Marshal(signed); err == nil { // as the host sends it to the relay
			g.mu.Lock()
			g.grant = base64.StdEncoding.EncodeToString(raw)
			g.mu.Unlock()
		}
	}
	if onClaim != nil {
		onClaim()
	}
}

func (g *pushRig) browser(path, body string) *httptest.ResponseRecorder {
	return call(g.t, g.h, http.MethodPost, path, body, sameOriginFetch)
}

// checkLogin is the owner's check of the release login.
func (g *pushRig) checkLogin() (answer secretbroker.ReleaseAppCheck) {
	g.t.Helper()
	rec := g.browser("/api/queue/check-login", `{"repo":"`+queueRepo+`"}`)
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &answer) != nil {
		g.t.Fatal(g.clean("check login: %d %s", rec.Code, rec.Body))
	}
	return answer
}

func (g *pushRig) mode(mode string) {
	g.t.Helper()
	if rec := g.browser("/api/queue/settings", `{"repo":"`+queueRepo+`","mode":"`+mode+`"}`); rec.Code != http.StatusOK {
		g.t.Fatalf("%s: %d %s", mode, rec.Code, rec.Body)
	}
}

func (g *pushRig) formToken() string {
	g.t.Helper()
	s, err := g.wf.ReleaseStatus(g.t.Context(), g.settings.Account, queueRepo)
	if err != nil || s.Binding == "" {
		g.t.Fatal(g.clean("release status: %+v %v", s, err))
	}
	return s.Binding
}

// The owner's browser can still hold the form or the login check of the previous server.
func TestQueueConfirmChangedSetup(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"policy", "app", "branch", "unbound"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			g := newPushRig(t)
			g.host()
			if !g.checkLogin().OK {
				t.Fatal("the original login failed")
			}
			page := get(t, g.h, "/queue/releases", nil)
			_, form, ok := strings.Cut(page.Body.String(), `data-binding="`)
			token, _, _ := strings.Cut(form, `"`)
			if !ok || token != g.formToken() {
				t.Fatal("missing setup on the owner's form")
			}
			next := g.settings
			switch change {
			case "policy":
				next.Rules.Watch = "3m"
			case "app":
				next.AppID = "1234"
			case "branch":
				next.Branch, next.Rules.Branch = "stable", "stable"
			case "unbound":
				g.exec("UPDATE repo_queue_settings SET land_check=land_check-'binding'")
			}
			next.Hosts = slices.Clone(next.Hosts)
			for i, host := range next.Hosts {
				signer := *host.Signer
				signer.Target.Branch, signer.Target.PolicyDigest = next.Branch, next.Policy()
				next.Hosts[i].Signer = &signer
			}
			server := newServer(t, g.d, g.d.Owner, "v", func(c *Config) {
				c.SecretBox, c.Releases = g.wf.SecretBox, g.h.srv.cfg.Releases
				c.Releases.Settings = &next
			})
			status, err := server.srv.wf.ReleaseStatus(t.Context(), next.Account, queueRepo)
			if err != nil || status.Binding == "" {
				t.Fatalf("new setup: %+v %v", status, err)
			}
			want := "The release setup changed. Reload the page."
			if change != "policy" {
				token, want = status.Binding, "Check the release login first."
				if !slices.ContainsFunc(status.Needs, func(n workflow.ReleaseNeed) bool { return n.Code == "check_login" }) {
					t.Error("readiness accepted the old login")
				}
			}
			submit := func() {
				t.Helper()
				rec := call(t, server, http.MethodPost, "/api/queue/settings", landBody(testPassword, token), sameOriginFetch)
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), want) {
					t.Errorf("stale confirmation: %d %s, want 409 %s", rec.Code, rec.Body, want)
				}
				if n := g.one("SELECT num_nonnulls(land_confirmed_at,land_seal,land_binding,land_policy)::text FROM repo_queue_settings"); n != "0" {
					t.Fatal("wrote a confirmation")
				}
			}
			submit()
			if change == "app" || change == "branch" {
				keys := g.keys()
				rec := call(t, server, http.MethodPost, "/api/queue/check-login", `{"repo":"`+queueRepo+`"}`, sameOriginFetch)
				if rec.Code != http.StatusConflict || g.keys() != keys {
					t.Errorf("broker disagreement: %d %s", rec.Code, rec.Body)
				}
				submit()
			}
			if change != "policy" {
				if err := server.srv.wf.SaveReleaseCheck(t.Context(), workflow.QueueActor{Account: next.Account, SessionID: "owner"}, queueRepo,
					secretbroker.ReleaseAppCheck{OK: true, Binding: next.Binding()}); err != nil {
					t.Fatal(err)
				}
			}
			if rec := call(t, server, http.MethodPost, "/api/queue/settings", landBody(testPassword, status.Binding), sameOriginFetch); rec.Code != http.StatusOK {
				t.Fatalf("fresh confirmation: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// turnOn is the owner turning landing on, as they do on /queue.
func (g *pushRig) turnOn() {
	g.t.Helper()
	if a := g.checkLogin(); !a.OK || a.Branch == nil || a.Branch.Tip != g.base || a.Branch.Bypass != secretbroker.ReleaseBypassNever {
		g.t.Fatal(g.clean("the login check: %+v", a))
	}
	if rec := g.browser("/api/queue/settings", landBody(testPassword, g.formToken())); rec.Code != http.StatusOK {
		g.t.Fatal(g.clean("land: %d %s", rec.Code, rec.Body))
	}
	if gate, err := g.wf.ReleaseGate(g.t.Context(), g.settings.Account, queueRepo); err != nil || gate != workflow.ReleasesLand {
		g.t.Fatal(g.clean("the gate is %s, %v", gate, err))
	}
}

// host starts host-1's client: the release host, and the host of the run too.
func (g *pushRig) host() {
	t := g.t
	t.Helper()
	if g.hostDir == "" {
		g.hostDir = filepath.Join(t.TempDir(), "releases")
		if err := os.Mkdir(g.hostDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: g.srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()
	line := filepath.Join(t.TempDir(), "line")
	target := g.settings.Hosts[0].Signer.Target
	git := &runner.GitHubTrain{Target: target, Dir: g.hostDir, Rules: g.settings.Rules, Isolation: runner.PlainTrainChecks{ExpectedUID: &uid,
		Env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, Lock: func(context.Context, string, string) (func(), []*os.File, error) {
			f, err := os.OpenFile(line, os.O_CREATE|os.O_RDONLY, 0o600)
			if err != nil {
				return nil, nil, err
			}
			return func() { _ = f.Close() }, []*os.File{f}, nil
		}}}
	fields := reflect.ValueOf(git).Elem()
	private(fields, "testGit").SetString(g.forge.tls.URL + "/acme/app.git")
	private(fields, "testCA").SetString(ca)
	key := g.hostKey
	service := &hostclient.TrainService{Git: git, ServerKey: g.serverKey, Server: g.srv.URL, Key: func(context.Context) (string, error) { return key, nil },
		Member: hostclient.ReleaseMember(hostclient.ReleaseMemberOptions{Dir: func(context.Context, string) (string, error) { return g.seed, nil }, Repo: queueRepo}),
		Check: func(_ context.Context, head, _ string) (hostclient.TrainObservation, error) {
			return hostclient.TrainObservation{Head: head, Result: "waiting", At: time.Now().UTC()}, nil
		}}
	private(reflect.ValueOf(service).Elem(), "testTLS").Set(reflect.ValueOf(g.srv.Client().Transport.(*http.Transport).TLSClientConfig))
	daemon := paseotest.New(t, "tok")
	ctx, cancel := context.WithCancel(t.Context())
	c := &hostclient.Client{Name: "host-1", Version: "v", Settle: 10 * time.Millisecond, Logf: g.logf,
		Watcher: &hostclient.Watcher{RetryEvery: 20 * time.Millisecond, Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: daemon.URL(), Token: "tok", ClientID: "test"})
		}, Train: &hostclient.TrainEndpoint{Target: target, ServerKey: g.serverKey, MemberKey: g.memberKey, Executor: service}},
		Link: &hostclient.Link{Server: g.srv.URL, Host: "host-1", RetryEvery: 20 * time.Millisecond, Token: key, HTTP: g.srv.Client()}}
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	g.stopHost = func() { cancel(); <-done }
	g.until("host-1 is online", func() bool {
		return g.one("SELECT count(*)::text FROM host_status WHERE name = 'host-1' AND available AND client_version = 'v'") == "1"
	})
}

func (g *pushRig) until(what string, ok func() bool) {
	g.t.Helper()
	for end := time.Now().Add(60 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			g.t.Fatalf("%s: never.\n%s", what, g.report())
		}
	}
}

// report is where the releases and the changes are and why, and what the broker and the host said, cleaned.
func (g *pushRig) report() string {
	g.t.Helper()
	releases := g.one("SELECT coalesce(string_agg(host||' '||release_phase||': '||why, '; ' ORDER BY created_at), '') FROM repo_merge_trains WHERE release_phase IS NOT NULL")
	changes := g.one("SELECT coalesce(string_agg(status||': '||detail, '; '), '') FROM repo_land_requests")
	g.mu.Lock()
	said := g.said.String()
	g.mu.Unlock()
	return g.clean("releases: %s\nchanges: %s\nsaid: %s", releases, changes, said)
}

// phase drives the engine until the release is in one of phases.
func (g *pushRig) phase(phases ...string) string {
	g.t.Helper()
	at := ""
	g.until("the release is "+strings.Join(phases, " or "), func() bool {
		g.tick()
		at = g.one("SELECT coalesce((SELECT release_phase FROM repo_merge_trains WHERE release_phase IS NOT NULL ORDER BY created_at LIMIT 1), '')")
		for _, p := range phases {
			if p == at {
				return true
			}
		}
		return false
	})
	return at
}

func (g *pushRig) tick() {
	g.t.Helper()
	if err := g.wf.ReconcileLand(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

// approved is a run on host-1 at its land step, whose change was signed off after landing was turned on.
func (g *pushRig) approved() {
	t := g.t
	t.Helper()
	patch, err := runner.PatchIDs(t.Context(), os.Environ(), g.seed, g.base, g.sha)
	if err != nil {
		t.Fatal(err)
	}
	account := g.settings.Account
	wf := g.one(`INSERT INTO workflows(account_id,name,version,created_at,updated_at) VALUES($1,'task',1,now(),now()) RETURNING id::text`, account)
	g.exec(`INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at) VALUES($1,1,$2,'{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}',now())`, wf, account)
	g.run = g.one(`INSERT INTO workflow_runs(account_id,workflow_id,version,host,title,input,status,step,repo,runtime,workspace_id,created_at,updated_at,orchestrator_id)
		VALUES($1,$2,1,'host-1','A change','in','running',1,$3,'paseo','ws-1',now(),now(),'operator') RETURNING id::text`, account, wf, "https://"+queueRepo)
	event := g.one(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,$2,now(),'signoff_approved',0,'') RETURNING id::text`, g.run, account)
	g.exec(`INSERT INTO signoff_changes(account_id,run_id,step,sha,base,created_at,approved_at,approved_event_id,patch) VALUES($1,$2,0,$3,$4,now(),now(),$5::text::bigint,$6)`,
		account, g.run, g.sha, g.base, event, patch)
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,$2,now(),'next',0,1,'')", g.run, account)
	g.exec(`INSERT INTO repo_change_bundles(account_id,run_id,repo,host,head,base,object_key,size_bytes,sha256,created_at,upload_expires_at,uploaded_at,expires_at)
		VALUES($1,$2,$3,'host-1',$4,$5,'objects/change',$6,$7,now(),now(),now(),now()+interval '1 day')`,
		account, g.run, queueRepo, g.sha, g.base, len(g.forge.bundle), fmt.Sprintf("%x", sha256.Sum256(g.forge.bundle)))
}

func (g *pushRig) handOver() error {
	_, err := g.wf.MoveRun(workflow.WithCallerAgentID(g.t.Context(), "operator"), "host-1", g.run, workflow.Move{Move: "land", Train: true, Change: &workflow.SignoffChange{Head: g.sha}})
	return err
}

// release takes the change as far as its push, whatever becomes of that.
func (g *pushRig) release() string {
	g.t.Helper()
	g.turnOn()
	g.host()
	g.approved()
	if err := g.handOver(); err != nil {
		g.t.Fatal(err)
	}
	return g.phase("pushing", "uncertain", "deploying", "watching", "stopped", "restarted", "blocked", "closed")
}

func (g *pushRig) keys() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.opened
}

// asHost sends a request of host-1's, with its key and the headers given.
func (g *pushRig) asHost(method, path string, header map[string]string, body []byte) *http.Response {
	g.t.Helper()
	req, err := http.NewRequestWithContext(g.t.Context(), method, g.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+keyOf(g.t, g.h, "host-1"))
	for k, v := range header {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := g.srv.Client().Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// waitHistory waits for a history fetch that outlives the host's commands: GitHubTrain.history takes this
// lock before it starts one, and holds it until transport has removed its temporary home.
func (g *pushRig) waitHistory(ctx context.Context) {
	g.t.Helper()
	f, err := os.Open(filepath.Join(g.hostDir, "history.lock"))
	if os.IsNotExist(err) {
		return // No history fetch started. The caller still walks the entire folder.
	}
	if err != nil {
		g.t.Error("cannot open the release history lock")
		return
	}
	defer f.Close()
	for {
		switch syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) {
		case nil:
			return
		case syscall.EWOULDBLOCK, syscall.EINTR:
		default:
			g.t.Error("cannot lock release history")
			return
		}
		select {
		case <-ctx.Done():
			g.t.Error("the release history fetch did not stop")
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// secrets are all that this rig made and nobody may read afterwards: noLeaks looks for each of them, and clean
// takes each of them out. The host's git holds those in host while it pushes, and never those in app.
func (g *pushRig) secrets() (host, app []string) {
	for line := range strings.SplitSeq(string(g.keyPEM), "\n") {
		if !strings.HasPrefix(line, "-----") {
			app = append(app, line)
		}
	}
	f := g.forge
	f.mu.Lock()
	app = append(app, f.jwts...)
	for token := range f.tokens {
		app = append(app, token, base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)))
	}
	f.mu.Unlock()
	g.mu.Lock()
	host = []string{g.hostKey, g.grant}
	g.mu.Unlock()
	none := func(s string) bool { return s == "" }
	return slices.DeleteFunc(host, none), slices.DeleteFunc(app, none)
}

// clean formats what a test prints, with a fixed word for each of the rig's secrets: a test's output is public.
// The caller holds neither the rig's lock nor the forge's.
func (g *pushRig) clean(format string, args ...any) string {
	s := fmt.Sprintf(format, args...)
	host, app := g.secrets()
	all := slices.Concat(host, app)
	slices.SortFunc(all, func(a, b string) int { return len(b) - len(a) }) // one can be a part of another
	for _, secret := range all {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	return s
}

// noLeaks looks for each secret there was in all that anybody can read afterwards.
func (g *pushRig) noLeaks(pages string) {
	t := g.t
	ctx := context.Background()
	f := g.forge
	f.mu.Lock()
	for token := range f.tokens {
		if f.live[token] {
			t.Error("a token was not deleted")
		}
	}
	if f.readLogin {
		t.Error("a read of the public repository came with a login")
	}
	f.mu.Unlock()
	look := func(where, text string, secrets ...string) {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("a secret is in %s", where)
			}
		}
	}
	g.mu.Lock()
	said, gitEnv := g.said.String(), g.gitEnv
	g.mu.Unlock()
	host, app := g.secrets()
	all := slices.Concat(host, app)
	look("the logs", said+g.serverLogs(), all...)
	look("the environment", strings.Join(os.Environ(), "\n"), all...)
	look("the pages", pages, all...)
	look("the environment of the host's git", gitEnv, app...) // it has the host's key and the grant, and no more
	for _, table := range []string{"audit_events", "commands", "repo_merge_trains", "repo_queue_settings", "repo_queue_events", "repo_land_requests", "workflow_run_events"} {
		var text string
		if err := g.d.Owner.QueryRow(ctx, "SELECT coalesce(string_agg(x::text, ' '), '') FROM "+table+" x").Scan(&text); err != nil {
			t.Error(g.clean("%s: %v", table, err))
		}
		look(table, text, all...)
	}
	if g.hostDir != "" {
		if err := filepath.WalkDir(g.hostDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			look("the host's release folder", string(data), all...)
			return err
		}); err != nil {
			t.Error(g.clean("the host's release folder was not all read: %v", err))
		}
	}
}

func TestReleaseLands(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	if got := g.release(); got != "deploying" && got != "watching" && got != "pushing" && got != "uncertain" {
		t.Fatalf("the release ended as %s", got)
	}
	g.phase("deploying", "watching")
	tip := g.one("SELECT tip_sha FROM repo_merge_trains WHERE release_phase IS NOT NULL")
	if mints, pushes := g.forge.counts(); g.forge.main() != tip || tip == g.base || pushes != 1 || mints < 3 {
		t.Fatalf("main is at %s, want %s; %d pushes, %d tokens", g.forge.main(), tip, pushes, mints)
	}
	if e2eGit(t, g.forge.remote, "show", "main:change") != "new" {
		t.Fatal("the approved change is not on main")
	}
	want := "merge_queue.check_login browser done, merge_queue.push_grant host_key done, merge_queue.push host_key done, merge_queue.push_result host_key done"
	if got := g.one("SELECT string_agg(action||' '||actor_kind||' '||result, ', ' ORDER BY id) FROM audit_events WHERE action IN ('merge_queue.check_login','merge_queue.push_grant','merge_queue.push','merge_queue.push_result')"); got != want {
		t.Fatalf("the audit log has %s", got)
	}
	if got := g.one("SELECT summary->>'outcome'||' '||(summary->>'tip') FROM audit_events WHERE action='merge_queue.push_result'"); got != "sent "+tip {
		t.Fatalf("the push is logged as %s", got)
	}
	if got := g.one("SELECT string_agg(DISTINCT summary->>'command', ',') FROM audit_events WHERE action LIKE 'merge_queue.push%'"); got != g.one("SELECT id::text FROM commands WHERE args->>'op' = 'push'") {
		t.Fatalf("the rows of one push name the commands %s", got)
	}
	host, app := g.secrets()
	if len(host) != 2 || g.clean("%s", strings.Join(slices.Concat(host, app), " ")) != strings.Repeat("[redacted] ", len(host)+len(app)-1)+"[redacted]" {
		t.Error("a secret is left in what a test prints")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, err := os.Stat("/proc/self/environ"); err == nil && (!strings.Contains(g.gitEnv, g.grant) || !strings.Contains(g.gitEnv, g.hostKey)) {
		t.Error("the environment of the host's git was not seen")
	}
}

// A server told to stop goes on answering until the next one has the requests, but starts nothing more of
// a release: that is the next server's.
func TestReleaseWorkEndsBeforeTheServerDoes(t *testing.T) {
	t.Parallel()
	lifetime, end := context.WithCancel(context.Background())
	defer end()
	g := newPushRig(t, func(c *Config) { c.Releases.Lifetime = lifetime })
	g.turnOn()
	g.host()
	g.approved()
	if err := g.handOver(); err != nil {
		t.Fatal(err)
	}
	end()
	g.tick()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := g.wf.WaitReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if got := g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase IS NOT NULL"); got != "0" {
		t.Fatalf("a server that stops started %s releases", got)
	}
	if rec := get(t, g.h, "/queue/releases", nil); rec.Code != http.StatusOK {
		t.Fatalf("it answers /queue with %d", rec.Code)
	}
}

// TestReleaseNeedsOneConnection: what a release does in a transaction reads through that one alone. When it
// waited for a second connection from the pool, while those who had them waited for the row it had locked,
// nobody went on until the push had run out of time.
func TestReleaseNeedsOneConnection(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	g.turnOn()
	g.host()
	g.approved()
	busy := make([]*pgxpool.Conn, 0, g.d.Owner.Config().MaxConns-1)
	giveBack := func() {
		for _, c := range busy {
			c.Release()
		}
		busy = busy[:0]
	}
	defer giveBack()
	for range cap(busy) {
		c, err := g.d.Owner.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		busy = append(busy, c)
	}
	ctx, cancel := context.WithTimeout(workflow.WithCallerAgentID(t.Context(), "operator"), 20*time.Second)
	defer cancel()
	_, err := g.wf.MoveRun(ctx, "host-1", g.run, workflow.Move{Move: "land", Train: true, Change: &workflow.SignoffChange{Head: g.sha}})
	giveBack()
	if err != nil {
		t.Fatalf("with one connection free, the handover did not end: %v", err)
	}
	g.phase("deploying", "watching")
}

// TestReleaseNothingOutsideLand: in shadow, off, and stopped, a server that is set up for releases opens no
// key, makes no token, pushes nothing and has no release routes.
func TestReleaseNothingOutsideLand(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	g.host()
	g.approved()
	id := "00000000-0000-4000-8000-000000000001"
	routes := func(when string) {
		t.Helper()
		jsonType := map[string]string{"Content-Type": "application/json"}
		for _, r := range []struct {
			method, path string
			header       map[string]string
			body         string
		}{
			{http.MethodPost, "/claim", jsonType, `{"digest":"x","lease":"` + id + `"}`},
			{http.MethodPost, "/bundles/" + id, jsonType, "{}"},
			{http.MethodPost, "/step", jsonType, `{"digest":"x"}`},
			{http.MethodGet, "/git/info/refs?service=git-receive-pack", nil, ""},
			{http.MethodPost, "/git/git-receive-pack", map[string]string{"Content-Type": "application/x-git-receive-pack-request"}, strings.Repeat("0", 200)},
		} {
			for name, h := range map[string]map[string]string{"as a host does": r.header, "with no key": {"Authorization": ""}, "with a wrong key": {"Authorization": "Bearer x"},
				"with no type": {}, "with another type": {"Content-Type": "text/plain"}, "from another site": {"Sec-Fetch-Site": "cross-site"}} {
				if resp := g.asHost(r.method, "/api/queue/releases/"+id+r.path, h, []byte(r.body)); resp.StatusCode != http.StatusNotFound {
					t.Errorf("%s: %s %s answered %d", when, r.path, name, resp.StatusCode)
				}
			}
		}
	}
	quiet := func(when string) {
		t.Helper()
		if err := g.handOver(); err == nil {
			t.Errorf("%s: a change was handed over", when)
		}
		for range 3 {
			g.tick()
		}
		routes(when)
		if n := g.one("SELECT count(*)::text FROM commands WHERE kind = $1", hostclient.MergeQueueReleaseKind); n != "0" {
			t.Errorf("%s: %s release commands", when, n)
		}
	}
	quiet("shadow")
	g.mode("off")
	quiet("off")
	g.exec("UPDATE repo_queue_settings SET mode = 'land'")
	quiet("a mode nobody confirmed")
	if mints, pushes := g.forge.counts(); mints != 0 || pushes != 0 || g.keys() != 0 || g.forge.asked() != 0 || g.forge.main() != g.base {
		t.Fatalf("%d tokens, %d pushes, the key opened %d times, %d requests as the App", mints, pushes, g.keys(), g.forge.asked())
	}

	// The owner's check is all that opens the key here, and its token cannot write.
	g.mode("shadow")
	if a := g.checkLogin(); !a.OK {
		t.Fatalf("the login check: %+v", a)
	}
	g.forge.mu.Lock()
	for _, perms := range g.forge.tokens {
		if perms["contents"] != "read" {
			t.Errorf("the check's token may %v", perms)
		}
	}
	g.forge.mu.Unlock()
	if mints, pushes := g.forge.counts(); mints != 1 || pushes != 0 || g.keys() != 1 {
		t.Fatalf("the check made %d tokens and %d pushes, and opened the key %d times", mints, pushes, g.keys())
	}
	quiet("shadow, checked")

	// Off, while a release that was sent is still followed.
	g.exec(`INSERT INTO repo_merge_trains(account_id,repo,mode,state,host,release_phase,release_lane,release_build,created_at)
		VALUES($1,$2,'land','releasing','host-1','stopped','shared','{}',now())`, g.settings.Account, queueRepo)
	if gate, err := g.wf.ReleaseGate(t.Context(), g.settings.Account, queueRepo); err != nil || gate != workflow.ReleasesDraining {
		t.Fatalf("the gate is %s, %v", gate, err)
	}
	routes("draining")
}

// TestReleaseRoutesOnAServerWithoutReleases: one that is not set up has none of the routes either.
func TestReleaseRoutesOnAServerWithoutReleases(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	for method, paths := range map[string][]string{http.MethodPost: {"claim", "bundles/x", "step", "git/git-receive-pack"}, http.MethodGet: {"git/info/refs"}} {
		for _, path := range paths {
			if rec := call(t, anon(h), method, "/api/queue/releases/x/"+path, "", nil); rec.Code != http.StatusNotFound {
				t.Errorf("%s: %d", path, rec.Code)
			}
		}
	}
	if rec := call(t, h, http.MethodPost, "/api/queue/check-login", `{"repo":"`+queueRepo+`"}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("a login check with nothing set up: %d %s", rec.Code, rec.Body)
	}
}

// auditFails makes the database refuse each row of the audit log for action.
func (g *pushRig) auditFails(action string) {
	g.t.Helper()
	g.exec("CREATE TABLE a_test_audit_fails ()") // dbtest sees a new table, and makes this database again
	g.exec("CREATE FUNCTION a_test_audit_fails() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'no audit row'; END$$")
	g.exec("CREATE TRIGGER a_test_audit_fails BEFORE INSERT ON audit_events FOR EACH ROW WHEN (NEW.action = '" + action + "') EXECUTE FUNCTION a_test_audit_fails()")
}

// pushOver hands the change over, and drives the engine only until it queues the push: looking again would
// start unrelated inspections while the host is trying to answer. It returns the push's command once that is
// over, and a time on the server's clock from before the host came.
func (g *pushRig) pushOver() (string, time.Time) {
	t := g.t
	t.Helper()
	g.turnOn()
	since := g.h.srv.cfg.Now().Truncate(time.Microsecond)
	g.host()
	g.approved()
	if err := g.handOver(); err != nil {
		t.Fatal("could not hand over the change")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var id string
	for ; ctx.Err() == nil; time.Sleep(20 * time.Millisecond) {
		if id == "" {
			var ids []string
			if err := g.d.Owner.QueryRow(ctx, "SELECT ARRAY(SELECT id::text FROM commands WHERE args->>'op'='push')").Scan(&ids); err != nil {
				if ctx.Err() != nil {
					break
				}
				t.Fatal("cannot read push command IDs")
			}
			if len(ids) == 0 {
				if err := g.wf.ReconcileLand(ctx); err != nil && ctx.Err() == nil {
					t.Fatal("cannot advance the release to its push")
				}
				continue
			}
			if len(ids) != 1 {
				t.Fatalf("expected one push command, found %v", ids)
			}
			id = ids[0]
		}
		c, err := g.h.srv.reg.Command(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			t.Fatalf("cannot read push %s", id)
		}
		if c.Finished() || !c.FinishedAt.IsZero() {
			if !c.FinishedAt.Before(c.ExpiresAt) {
				break // it expired, or its answer came too late
			}
			return id, since
		}
	}
	if id == "" {
		t.Fatalf("no push command was queued.\n%s", g.report())
	}
	t.Errorf("push %s did not finish in time.\n%s", id, g.report())
	return id, since
}

// checkUnknown needs the push to have one receipt, in time and for this change, that says nobody knows its end.
func (g *pushRig) checkUnknown(id string, since time.Time) {
	g.t.Helper()
	// Read the receipt, its assignment and the number of pushes in one snapshot.
	// A different push must never stand in for the one we saw queued.
	c := fleet.Command{ID: id}
	var sentAt, startedAt, finishedAt *time.Time
	var phase, train, lease, epoch, inputs string
	var pushes, attempt int
	err := g.d.Owner.QueryRow(g.t.Context(), `SELECT c.host,c.kind,c.args,c.status,c.error,c.attempts,c.result,
		c.created_at,c.sent_at,c.started_at,c.finished_at,c.expires_at,
		t.release_phase,t.id::text,t.release_lease::text,t.release_epoch::text,t.inputs,t.release_attempt,
		(SELECT count(*) FROM commands WHERE args->>'op'='push')
		FROM commands c JOIN repo_merge_trains t ON t.command_id=c.id AND t.host=c.host
		JOIN repo_land_requests q ON q.train_id=t.id AND q.lease_id=t.release_lease
		WHERE c.id=$1 AND c.args->>'op'='push' AND q.run_id=$2 AND q.sha=$3`,
		id, g.run, g.sha).Scan(&c.Host, &c.Kind, &c.Args, &c.Status, &c.Error, &c.Attempts, &c.Result,
		&c.CreatedAt, &sentAt, &startedAt, &finishedAt, &c.ExpiresAt, &phase, &train, &lease, &epoch, &inputs, &attempt, &pushes)
	if err != nil {
		g.t.Fatalf("cannot read push %s with its train and land request", id)
	}
	observed := g.h.srv.cfg.Now().Truncate(time.Microsecond)
	a, argErr := hostclient.DecodeTrainArgs(c.Args)
	r, resultErr := hostclient.DecodeTrainResult(c.Result, c.ID, a)
	bound := pushes == 1 && argErr == nil && a.Op == "push" && a.Target == g.settings.Hosts[0].Signer.Target &&
		a.TrainID == train && a.Lease == lease && a.Epoch == epoch && a.InputDigest == inputs && a.Attempt == attempt &&
		a.Build != nil && len(a.Build.Train.Items) == 1 && a.Build.Train.Items[0].RunID == g.run && a.Build.Train.Items[0].Sha == g.sha &&
		c.Kind == hostclient.MergeQueueReleaseKind && c.Host == a.Target.Host && c.Attempts == 1
	// Claim can sample sent_at before creation. The host's word that it started is only progress: the
	// host goes on when that is lost, and one that comes after the receipt is not kept. So started_at
	// is printed, and proves nothing.
	timely := sentAt != nil && finishedAt != nil &&
		!c.CreatedAt.Before(since) && !sentAt.Before(since) &&
		!finishedAt.Before(c.CreatedAt) && !finishedAt.Before(*sentAt) && !finishedAt.After(observed) &&
		c.ExpiresAt.Sub(c.CreatedAt) == 45*time.Second && finishedAt.Before(c.ExpiresAt)
	code := c.Error
	if code != "" && code != "release_invalid" && code != "release_unsigned" {
		code = "other"
	}
	_, sent := g.forge.counts()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.t.Logf("push=%s count=%d phase=%s status=%s code=%q attempts=%d created=%v sent=%v started=%v expires=%v finished=%v "+
		"resultPresent=%t valid=%t claims=%d relays=%d HTTP=%d broker=%d forge=%d",
		c.ID, pushes, phase, c.Status, code, c.Attempts, c.CreatedAt, sentAt, startedAt, c.ExpiresAt, finishedAt,
		c.Result != nil, resultErr == nil, g.claims, g.relays, g.relayStatus, g.brokerPushes, sent)
	if !bound || !timely || c.Status != hostclient.CommandSucceeded || c.Error != "" || resultErr != nil || r.Push == nil || r.Push.Result != "unknown" {
		g.t.Errorf("push %s: want one timely, valid unknown receipt", c.ID)
	}
}

// TestReleaseNothingUnaudited: what cannot be put in the audit log is not done, and a push whose end cannot
// be is unknown to the host too. No push is made twice for it.
func TestReleaseNothingUnaudited(t *testing.T) {
	t.Parallel()
	t.Run("the login check", func(t *testing.T) {
		t.Parallel()
		g := newPushRig(t)
		g.auditFails("merge_queue.check_login")
		if rec := g.browser("/api/queue/check-login", `{"repo":"`+queueRepo+`"}`); rec.Code != http.StatusInternalServerError {
			t.Error(g.clean("%d %s", rec.Code, rec.Body))
		}
		if n := g.one("SELECT count(*)::text FROM repo_queue_settings WHERE land_check IS NOT NULL OR land_checked_at IS NOT NULL"); n != "0" {
			t.Error("the check was kept")
		}
		if rec := g.browser("/api/queue/settings", landBody(testPassword, g.formToken())); rec.Code != http.StatusConflict {
			t.Error(g.clean("land: %d %s", rec.Code, rec.Body))
		}
	})
	for _, c := range []struct {
		action               string
		brokerPushes, pushes int
		relays, relay        int
	}{
		{"merge_queue.push_grant", 0, 0, 0, 0},
		{"merge_queue.push", 0, 0, 2, http.StatusInternalServerError},
		{"merge_queue.push_result", 1, 1, 2, http.StatusBadGateway},
	} {
		t.Run(c.action, func(t *testing.T) {
			t.Parallel()
			g := newPushRig(t)
			g.auditFails(c.action)
			g.checkUnknown(g.pushOver())
			if c.relay == 0 {
				if n := g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase IN ('pushing','uncertain','deploying','watching')"); n != "0" {
					t.Error("the release may push, and no log says so")
				}
			}
			if _, pushes := g.forge.counts(); pushes != c.pushes || (g.forge.main() == g.base) != (c.pushes == 0) {
				t.Errorf("%d pushes, main at %s", pushes, g.forge.main())
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.claims != 1 || g.relays != c.relays || g.brokerPushes != c.brokerPushes || g.relayStatus != c.relay || c.relay == http.StatusBadGateway && len(g.relayBody) != 0 {
				t.Errorf("%d claims, %d relay requests, %d broker calls, relay answered %d with %d bytes", g.claims, g.relays, g.brokerPushes, g.relayStatus, len(g.relayBody))
			}
		})
	}
}

// TestReleaseTurnedOff: Off reaches a push at every point before the broker has it.
func TestReleaseTurnedOff(t *testing.T) {
	t.Parallel()
	off := func(g *pushRig) { g.mode("off") }
	for name, at := range map[string]func(*pushRig){
		"after the grant": func(g *pushRig) { g.onClaim = func() { off(g) } },
		"as the push comes": func(g *pushRig) {
			g.onPush = func(*http.Request) { off(g) }
		},
		"after the push came": func(g *pushRig) {
			g.onPush = func(r *http.Request) { r.Body = &atEnd{Reader: r.Body, then: func() { off(g) }} }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newPushRig(t)
			at(g)
			g.release()
			g.until("the host has answered", func() bool {
				return g.one("SELECT count(*)::text FROM commands WHERE args->>'op' = 'push' AND finished_at IS NOT NULL") == "1"
			})
			if _, pushes := g.forge.counts(); pushes != 0 || g.forge.main() != g.base {
				t.Fatalf("%d pushes after Off", pushes)
			}
			g.mu.Lock()
			if g.brokerPushes != 0 || name != "after the grant" && g.relayStatus != http.StatusNotFound {
				t.Errorf("the relay answered %d, and asked the broker %d times", g.relayStatus, g.brokerPushes)
			}
			g.mu.Unlock()
			g.forge.mu.Lock()
			defer g.forge.mu.Unlock()
			for _, perms := range g.forge.tokens {
				if perms["contents"] == "write" {
					t.Error("a token that can write was made after Off")
				}
			}
		})
	}
}

// atEnd calls then as its Reader ends.
type atEnd struct {
	io.Reader
	then func()
	once sync.Once
}

func (a *atEnd) Read(p []byte) (int, error) {
	n, err := a.Reader.Read(p)
	if err == io.EOF {
		a.once.Do(a.then)
	}
	return n, err
}

func (*atEnd) Close() error { return nil }

func TestReleaseMainMoved(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	moved := ""
	g.onPush = func(*http.Request) {
		work := filepath.Join(t.TempDir(), "other")
		e2eGit(t, g.seed, "clone", "-q", g.forge.remote, work)
		writeIn(t, work, "other", "1")
		e2eGit(t, work, "add", ".")
		e2eGit(t, work, "commit", "-qm", "somebody else's")
		e2eGit(t, work, "push", "-q", "origin", "HEAD:main")
		moved = e2eGit(t, work, "rev-parse", "HEAD")
	}
	g.release()
	g.until("the push is over", func() bool {
		return g.one("SELECT count(*)::text FROM audit_events WHERE action = 'merge_queue.push_result'") == "1"
	})
	if got := g.one("SELECT result||' '||(summary->>'release_result_code') FROM audit_events WHERE action = 'merge_queue.push_result'"); got != "refused moved" {
		t.Fatalf("the push was %s", got)
	}
	if _, pushes := g.forge.counts(); pushes != 0 || g.forge.main() != moved {
		t.Fatalf("%d pushes, main at %s", pushes, g.forge.main())
	}
}

// TestReleaseLostAnswer: GitHub takes the push, and its answer is lost. The broker starts again and forgets
// what it sent; everything that could send the push once more is tried, and GitHub gets one push in all.
func TestReleaseLostAnswer(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	g.forge.dropPush = true
	g.release()
	g.until("the host has answered", func() bool {
		return g.one("SELECT count(*)::text FROM commands WHERE args->>'op' = 'push' AND finished_at IS NOT NULL") == "1"
	})
	if got := g.one("SELECT result->'train'->'push'->>'result' FROM commands WHERE args->>'op' = 'push'"); got != "unknown" {
		t.Fatalf("the host says %s", got)
	}
	if got := g.one("SELECT summary->>'outcome' FROM audit_events WHERE action = 'merge_queue.push_result'"); got != "unknown" {
		t.Fatalf("the audit log says %s", got)
	}
	g.mu.Lock()
	if g.relayStatus != http.StatusBadGateway || len(g.relayBody) != 0 || g.claims != 1 || g.relays != 2 {
		t.Errorf("the relay answered %d %q, after %d claims and %d requests of Git", g.relayStatus, g.relayBody, g.claims, g.relays)
	}
	g.mu.Unlock()
	command := g.one("SELECT id::text FROM commands WHERE args->>'op' = 'push'")
	g.mu.Lock()
	header, push := g.grant, g.push
	g.mu.Unlock()
	var signed hostclient.SignedTrainGrant
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil || json.Unmarshal(raw, &signed) != nil {
		t.Fatal("the relay got no grant")
	}
	one := func(when string) {
		t.Helper()
		if _, pushes := g.forge.counts(); pushes != 1 || g.forge.main() != signed.Grant.Tip {
			t.Fatalf("%s: %d pushes, main at %s", when, pushes, g.forge.main())
		}
	}
	one("the first push")

	// A new process, which knows of no lease that was used, takes nothing while it is cold.
	g.startBroker(time.Nanosecond)
	client := secretbroker.NewClient(g.socket)
	send := func(when string, s hostclient.SignedTrainGrant) secretbroker.ReleaseResult {
		t.Helper()
		r, err := client.ReleasePush(t.Context(), s, bytes.NewReader(push))
		if err != nil || r.Outcome != secretbroker.ReleaseRefused {
			t.Fatalf("%s: %+v, %v", when, r, err)
		}
		one(when)
		return r
	}
	again := signed
	again.Grant.Expires = time.Now().UTC().Add(40 * time.Second)
	again.Signature = ed25519.Sign(g.settings.Hosts[0].Signer.Key, hostclient.GrantBytes(again.Grant))
	if r := send("a cold broker", again); r.Code != "grant_expired" {
		t.Fatalf("a cold broker says %s", r.Code)
	}
	// 47 seconds later the grant of the push is over, whoever brings it.
	warm := g.startBroker(48 * time.Second)
	warm()
	if r := send("the old grant", signed); r.Code != "grant_expired" {
		t.Fatalf("the old grant: %s", r.Code)
	}
	// Even one signed anew for the same lease, which the server never does, finds that main moved.
	again.Grant.Expires = time.Now().UTC().Add(48*time.Second + 40*time.Second)
	again.Signature = ed25519.Sign(g.settings.Hosts[0].Signer.Key, hostclient.GrantBytes(again.Grant))
	send("a new grant for the same lease", again)

	// The host's command comes once more: it answers from its record, and asks for no other permission.
	resp := g.asHost(http.MethodPost, "/api/queue/releases/"+command+"/claim", map[string]string{"Content-Type": "application/json"},
		fmt.Appendf(nil, `{"digest":%q,"lease":%q}`, signed.Grant.Digest, signed.Grant.Lease))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a second claim: %d", resp.StatusCode)
	}
	g.stopHost()
	const receipt = "SELECT coalesce((result->'train'->'push')::text, '') FROM commands WHERE id = $1"
	first := g.one(receipt, command)
	// Nobody can read the branch, so nothing settles the release before its command came again.
	if at := g.one("SELECT release_phase FROM repo_merge_trains WHERE release_phase IS NOT NULL"); at != "pushing" && at != "uncertain" {
		t.Fatalf("the release is %s already", at)
	}
	g.host()
	g.mu.Lock()
	claims, relays := g.claims, g.relays
	g.mu.Unlock()
	g.exec("UPDATE repo_merge_trains SET release_until = now() + interval '1 minute' WHERE command_id = $1", command)
	g.exec(`UPDATE commands SET status = 'queued', finished_at = NULL, result = NULL, expires_at = now() + interval '40 seconds', created_at = now() WHERE id = $1`, command)
	g.exec(fleet.NotifySQL, fleet.CommandsTopic("host-1"))
	g.until("the command came a second time and has an answer", func() bool {
		return g.one("SELECT (attempts = 2 AND status = 'succeeded' AND finished_at IS NOT NULL)::text FROM commands WHERE id = $1", command) == "true"
	})
	if got := g.one(receipt, command); got != first || first == "" {
		t.Fatalf("the second receipt is %s, the first was %s", got, first)
	}
	g.mu.Lock()
	if g.claims != claims || g.relays != relays {
		t.Errorf("the second delivery made %d claims and %d requests of Git", g.claims-claims, g.relays-relays)
	}
	g.mu.Unlock()
	one("a redelivered command")
	if n := g.one("SELECT count(*)::text FROM audit_events WHERE action = 'merge_queue.push_grant'"); n != "1" {
		t.Fatalf("%s permissions to push", n)
	}
	g.startBroker(0)
	g.forge.mu.Lock()
	g.forge.noReads = false
	g.forge.mu.Unlock()
	g.phase("deploying", "watching") // the branch shows that it went through
	one("the end")
}

// TestReleaseHostLost: the host goes away with its permission and never pushes. The owner settles it by what
// the branch holds.
func TestReleaseReturningHostCannotWatch(t *testing.T) {
	t.Parallel()
	for _, loss := range []string{"receipt", "signing"} {
		t.Run(loss, func(t *testing.T) {
			t.Parallel()
			g := newPushRig(t)
			g.release()
			g.phase("deploying")
			id := g.one("SELECT id::text FROM repo_merge_trains WHERE release_phase='deploying'")
			settle := func() *httptest.ResponseRecorder {
				return g.browser("/api/queue/trains/"+id+"/resolve", `{"why":"cannot verify this deployment"}`)
			}
			if rec := settle(); rec.Code != http.StatusConflict {
				t.Fatal("resolved before the push window closed")
			}
			g.exec("UPDATE repo_merge_trains SET release_until=now()-interval '2 minutes'")
			g.exec("UPDATE commands SET expires_at=now()-interval '2 minutes' WHERE args->>'op'='push'")
			if rec := settle(); rec.Code != http.StatusConflict {
				t.Fatalf("resolved while the host could still watch: %d %s", rec.Code, rec.Body)
			}
			g.stopHost()
			g.until("host disconnected", func() bool {
				return g.one("SELECT online::text FROM host_status WHERE name='host-1'") == "false"
			})
			if loss == "receipt" {
				g.hostDir = "" // reconnect on a new disk, without the .build receipt
				g.host()
			} else {
				rep := wfReport()
				rep.Name, rep.Version = "host-1", "v"
				sendReport(t, g.h, rep)
			}
			if got := g.one("SELECT available::text FROM host_status WHERE name='host-1'"); got != "true" {
				t.Fatal("returning host is offline")
			}
			if page := get(t, g.h, "/queue/releases", nil); !strings.Contains(page.Body.String(), `data-resolve="`+id+`"`) {
				t.Error("owner has no recovery action")
			}
			if rec := settle(); rec.Code != http.StatusOK {
				t.Fatalf("resolve: %d %s", rec.Code, rec.Body)
			}
			if got := g.one(`SELECT t.release_phase||' '||s.stopped||' '||(l.released_at IS NOT NULL)||' '||
				(q.landed_sha=t.tip_sha)||' '||q.status||' '||v.status FROM repo_merge_trains t
				JOIN repo_queue_settings s USING(account_id,repo) JOIN repo_land_leases l ON l.id=t.release_lease
				JOIN repo_land_requests q ON q.train_id=t.id JOIN repo_deploy_verifications v ON v.land_request_id=q.id WHERE t.id=$1`, id); got != "closed true true true failed failed" {
				t.Fatal(got)
			}
			if page := get(t, g.h, "/queue/releases", nil); !strings.Contains(page.Body.String(), "Landed, not checked") {
				t.Error("missing unverified delivery")
			}
			if rec := settle(); rec.Code != http.StatusConflict {
				t.Fatal("settled the same delivery twice")
			}
			if _, pushes := g.forge.counts(); pushes != 1 {
				t.Fatalf("%d pushes", pushes)
			}
		})
	}
}

func TestReleaseHostLost(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	gone := make(chan struct{})
	g.onClaim = sync.OnceFunc(func() { close(gone) })
	block := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(block) })
	defer unblock()
	g.onPush = func(*http.Request) { <-block }
	go func() { <-gone; g.stopHost() }()
	at := g.release()
	if at != "pushing" && at != "uncertain" {
		t.Fatalf("the release is %s", at)
	}
	g.until("the host is gone", func() bool {
		return g.one("SELECT count(*)::text FROM host_status WHERE name = 'host-1' AND online") == "0"
	})
	g.mode("off") // so that a push that was already on its way is refused
	unblock()
	id := g.one("SELECT id::text FROM repo_merge_trains WHERE release_phase IS NOT NULL")
	settle := func() *httptest.ResponseRecorder {
		return g.browser("/api/queue/trains/"+id+"/resolve", `{"why":"its host is gone"}`)
	}
	if rec := settle(); rec.Code != http.StatusConflict {
		t.Fatalf("settled while the push may still come: %d %s", rec.Code, rec.Body)
	}
	g.exec("UPDATE repo_merge_trains SET release_until = now() - interval '2 minutes'")
	g.exec("UPDATE commands SET expires_at = now() - interval '2 minutes' WHERE args->>'op' = 'push'")
	// An answer of GitHub's that proves nothing settles nothing.
	const rows = "SELECT (SELECT string_agg(x::text, ' ') FROM repo_merge_trains x)||(SELECT string_agg(x::text, ' ') FROM repo_land_requests x)"
	before, main := g.one(rows), g.wf.MainTip
	for name, h := range unclearGitHubs(g.base) {
		srv := httptest.NewServer(h)
		g.wf.MainTip = PublicGitHub{API: srv.URL}.Contains
		if rec := settle(); rec.Code != http.StatusConflict {
			t.Errorf("%s: settled: %d %s", name, rec.Code, rec.Body)
		}
		srv.Close()
	}
	if g.one(rows) != before {
		t.Error("the release or its changes moved")
	}
	g.wf.MainTip = main
	if rec := settle(); rec.Code != http.StatusOK {
		t.Fatalf("settle: %d %s", rec.Code, rec.Body)
	}
	if got := g.one("SELECT state||' '||release_phase FROM repo_merge_trains WHERE id = $1", id); !strings.HasPrefix(got, "failed") && !strings.HasPrefix(got, "superseded") {
		t.Fatalf("the release is %s", got)
	}
	if _, pushes := g.forge.counts(); pushes != 0 || g.forge.main() != g.base {
		t.Fatalf("%d pushes", pushes)
	}
	if n := g.one("SELECT count(*)::text FROM audit_events WHERE action = 'merge_queue.resolve_stuck'"); n != "1" {
		t.Fatalf("%s rows of the audit log", n)
	}
}

// TestReleaseLoginNotRight: with no key, or an App that may do too little or too much, landing stays off.
func TestReleaseLoginNotRight(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	refused := func(name, code string) {
		t.Helper()
		if a := g.checkLogin(); a.OK || a.Code != code || a.Reason == "" {
			t.Errorf("%s: %+v", name, a)
		}
		if got := g.one("SELECT (summary->>'ok')||' '||(summary->>'release_result_code') FROM audit_events WHERE action = 'merge_queue.check_login' ORDER BY id DESC LIMIT 1"); got != "false "+code {
			t.Errorf("%s: the audit log has %s", name, got)
		}
		if rec := g.browser("/api/queue/settings", landBody(testPassword, g.formToken())); rec.Code != http.StatusConflict {
			t.Errorf("%s: land answers %d %s", name, rec.Code, rec.Body)
		}
	}
	perms := func(p map[string]string) {
		g.forge.mu.Lock()
		defer g.forge.mu.Unlock()
		g.forge.perms = p
	}
	perms(map[string]string{"contents": "read", "metadata": "read"})
	refused("read only", "no_write")
	perms(map[string]string{"contents": "write", "metadata": "read", "workflows": "write"})
	refused("workflows", "workflows")
	perms(map[string]string{"contents": "write", "metadata": "read", "administration": "write"})
	refused("too wide", "too_wide")
	perms(map[string]string{"contents": "write", "metadata": "read"})
	g.exec("DELETE FROM secret_broker_roots")
	refused("no key", "no_key")
	g.stopBroker()
	if rec := g.browser("/api/queue/check-login", `{"repo":"`+queueRepo+`"}`); rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), g.socket) {
		t.Errorf("no broker: %d %s", rec.Code, rec.Body)
	}
	if rec := g.browser("/api/queue/check-login", `{"repo":"github.com/acme/other"}`); rec.Code != http.StatusConflict {
		t.Errorf("another repository: %d %s", rec.Code, rec.Body)
	}
	key := map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, "host-1"), "Content-Type": "application/json"}
	if rec := call(t, anon(g.h), http.MethodPost, "/api/queue/check-login", `{"repo":"`+queueRepo+`"}`, key); rec.Code != http.StatusForbidden {
		t.Errorf("a host checks the login: %d", rec.Code)
	}
	if mints, pushes := g.forge.counts(); mints != 0 || pushes != 0 {
		t.Errorf("%d tokens, %d pushes", mints, pushes)
	}
}

// TestReleaseGrantAtTheRelay: only this server's own grant, for this host and this command and while it
// holds, gets as far as the broker.
func TestReleaseGrantAtTheRelay(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	g.turnOn()
	const command, other = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	grant := func(change func(*runner.TrainGrant), key ed25519.PrivateKey) string {
		r := runner.TrainGrant{Target: g.settings.Hosts[0].Signer.Target, CommandID: command, Digest: strings.Repeat("a", 64), TrainID: other, Epoch: other, Lease: other,
			Base: g.base, Tip: g.sha, Expires: time.Now().UTC().Add(30 * time.Second)}
		if change != nil {
			change(&r)
		}
		raw, err := json.Marshal(hostclient.SignedTrainGrant{Grant: r, Signature: ed25519.Sign(key, hostclient.GrantBytes(r))})
		if err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	mine := g.settings.Hosts[0].Signer.Key
	ask := func(header string) (refs, push int) {
		h := map[string]string{secretbroker.ReleaseGrantHeader: header, "Content-Type": "application/x-git-receive-pack-request"}
		return g.asHost(http.MethodGet, "/api/queue/releases/"+command+"/git/info/refs?service=git-receive-pack", h, nil).StatusCode,
			g.asHost(http.MethodPost, "/api/queue/releases/"+command+"/git/git-receive-pack", h, bytes.Repeat([]byte("0"), 200)).StatusCode
	}
	keys := g.keys()
	for name, header := range map[string]string{
		"none": "", "no base64": "%%%", "no JSON": "aGVsbG8=",
		"the member's key":   grant(nil, g.settings.Members["host-1"].Key),
		"another host's key": grant(nil, g.settings.Hosts[1].Signer.Key),
		"another host":       grant(func(r *runner.TrainGrant) { r.Target.Host = "host-2" }, g.settings.Hosts[1].Signer.Key),
		"another command":    grant(func(r *runner.TrainGrant) { r.CommandID = other }, mine),
		"over":               grant(func(r *runner.TrainGrant) { r.Expires = time.Now().UTC().Add(-time.Second) }, mine),
	} {
		if refs, push := ask(header); refs != http.StatusForbidden || push != http.StatusForbidden {
			t.Errorf("%s: %d and %d", name, refs, push)
		}
	}
	// A true one gets to the broker, which knows of no such release.
	if refs, push := ask(grant(nil, mine)); refs != http.StatusOK || push != http.StatusOK {
		t.Fatalf("this server's own grant: %d and %d", refs, push)
	}
	if got := g.one("SELECT string_agg(result||' '||(summary->>'release_result_code'), ',') FROM audit_events WHERE action = 'merge_queue.push_result'"); got != "refused state_mismatch" {
		t.Fatalf("the audit log has %s", got)
	}
	resp := g.asHost(http.MethodGet, "/api/queue/releases/"+command+"/git/info/refs?service=git-receive-pack", map[string]string{"Authorization": ""}, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no host key: %d", resp.StatusCode)
	}
	resp = g.asHost(http.MethodGet, "/api/queue/releases/"+command+"/git/info/refs?service=git-upload-pack", map[string]string{secretbroker.ReleaseGrantHeader: grant(nil, mine)}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("the relay serves reads: %d", resp.StatusCode)
	}
	if _, pushes := g.forge.counts(); pushes != 0 || g.keys() != keys {
		t.Fatalf("%d pushes, the key opened %d more times", pushes, g.keys()-keys)
	}
}

// TestReleaseCommandsNeedAnEncryptedConnection: a release command is signed only on TLS to the server, or on
// the word of a proxy that the settings name, at the connection's own address.
func TestReleaseCommandsNeedAnEncryptedConnection(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	g.turnOn()
	plain := httptest.NewServer(g.h)
	t.Cleanup(plain.Close)
	trains := private(reflect.ValueOf(g.wf).Elem(), "trains")
	it := trains.MapRange()
	it.Next()
	bound := reflect.New(trains.Type().Elem()).Elem()
	bound.Set(it.Value())
	cleaned := private(private(bound, "sampling").Elem(), "cleaned").Addr().Interface().(*sync.Map)
	const https = "https://intelligence.example.com"
	proxyNeed := func() bool {
		t.Helper()
		s, err := g.wf.ReleaseStatus(t.Context(), g.settings.Account, queueRepo)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(s.Needs, func(n workflow.ReleaseNeed) bool { return n.Code == "proxy" })
	}
	header := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			h[kv[i]] = append(h[kv[i]], kv[i+1])
		}
		return h
	}
	// The connection's own address is always 127.0.0.1 here.
	for _, c := range []struct {
		name, proxies, public string
		srv                   *httptest.Server
		header                http.Header
		signed                bool
	}{
		{"a forged header from a peer that is not listed", "192.0.2.1", https, plain, header("X-Forwarded-Proto", "https"), false},
		{"and a forged address of the proxy", "192.0.2.1", https, plain, header("X-Forwarded-Proto", "https", "X-Forwarded-For", "192.0.2.1", "X-Real-Ip", "192.0.2.1", "Forwarded", "for=192.0.2.1;proto=https"), false},
		{"the proxy says http", "127.0.0.1", https, plain, header("X-Forwarded-Proto", "http"), false},
		{"the proxy says nothing", "127.0.0.1", https, plain, header(), false},
		{"the proxy passes a second header on", "127.0.0.1", https, plain, header("X-Forwarded-Proto", "https", "X-Forwarded-Proto", "https"), false},
		{"the proxy adds to a header", "127.0.0.1", https, plain, header("X-Forwarded-Proto", "https,http"), false},
		{"other capitals", "127.0.0.1", https, plain, header("X-Forwarded-Proto", "HTTPS"), false},
		{"no proxy is named", "", https, plain, header("X-Forwarded-Proto", "https"), false},
		{"the server's own address is not encrypted", "127.0.0.1", "http://intelligence.example.com", plain, header("X-Forwarded-Proto", "https"), false},
		{"the named proxy says https", "127.0.0.1", https, plain, header("X-Forwarded-Proto", "https"), true},
		{"TLS to the server itself", "", "", g.srv, header(), true},
	} {
		proxies, err := gateway.ParseForwarders(c.proxies)
		if err != nil {
			t.Fatal(err)
		}
		g.h.srv.cfg.Releases.Proxies, g.h.srv.cfg.PublicURL = proxies, c.public
		h := c.header
		h.Set("Authorization", "Bearer "+keyOf(t, g.h, "host-1"))
		conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(c.srv.URL, "http")+hostclient.StreamPath("host-1"), &websocket.DialOptions{HTTPHeader: h, HTTPClient: c.srv.Client()})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		conn.SetReadLimit(hostclient.MaxFrame)
		hello, err := hostclient.ReadFrame(t.Context(), conn)
		if err != nil || hello.Hello == nil {
			t.Fatalf("%s: no hello: %v", c.name, err)
		}
		b := webtest.NewHost(t, conn, *hello.Hello)
		rep := wfReport()
		rep.Version = "v"
		if ack := b.Call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatalf("%s: %s", c.name, ack.Error)
		}
		if proxyNeed() == c.signed {
			t.Errorf("%s: /queue says the opposite of what this connection is", c.name)
		}
		g.exec("DELETE FROM commands")
		// Simulate a stream change between selection and dispatch. Even when
		// the scheduler thinks this connection signs, the stream must refuse.
		detach := func() {}
		if !c.signed {
			detach = g.h.srv.releaseStreams.attach(g.one("SELECT stream_id::text FROM hosts WHERE name='host-1'"), true)
		}
		cleaned.Clear() // the server asks its hosts to clean up at once: a signed command like any other
		g.tick()
		const last = "SELECT coalesce((SELECT status||' '||error FROM commands WHERE kind = 'merge_queue_release'), '')"
		if !c.signed {
			g.until(c.name+": the command is refused", func() bool { return g.one(last) == "failed release_unsigned" })
			detach()
			short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			if f, err := b.ReadFrame(short); err == nil && f.Command != nil && f.Command.Kind == hostclient.MergeQueueReleaseKind {
				t.Errorf("%s: a release command was sent", c.name)
			}
			cancel()
		} else {
			wait, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			var got *hostclient.Command
			for got == nil {
				f, err := b.ReadFrame(wait)
				if err != nil {
					t.Fatalf("%s: no release command: %v; %s", c.name, err, g.one(last))
				}
				if f.Command != nil && f.Command.Kind == hostclient.MergeQueueReleaseKind {
					got = f.Command
				}
			}
			cancel()
			arg, err := hostclient.DecodeTrainArgs(got.Args)
			if err != nil || !ed25519.Verify(g.serverKey, arg.SigningBytes(*got), got.TrainSignature) {
				t.Errorf("%s: the command's signature is not the server's: %v", c.name, err)
			}
		}
		_ = conn.CloseNow()
		g.until("the stream has ended", func() bool {
			return g.one("SELECT count(*)::text FROM host_status WHERE name = 'host-1' AND online") == "0"
		})
		if proxyNeed() {
			t.Errorf("%s: /queue still speaks of a connection that is gone", c.name)
		}
	}
}

// TestReleaseStreams: /queue asks for the connection of a host that is online with this version, and of
// that host's current stream, whichever of its streams came here or ended first.
func TestReleaseStreams(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	streams := &g.h.srv.releaseStreams
	need := func(when, want string) {
		t.Helper()
		s, err := g.wf.ReleaseStatus(t.Context(), g.settings.Account, queueRepo)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, n := range s.Needs {
			if n.Code == "proxy" || n.Code == "no_host" {
				got += n.Code
			}
		}
		if got != want {
			t.Errorf("%s: /queue asks for %q, want %q", when, got, want)
		}
	}
	// takes makes id the host's stream, as the database has it.
	takes := func(host, id string) {
		t.Helper()
		if err := g.h.srv.reg.Attach(t.Context(), host, id, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	need("no host", "no_host")
	for host, version := range map[string]string{"host-1": "v", "host-2": "old"} {
		rep := wfReport()
		rep.Name, rep.Version = host, version
		sendReport(t, g.h, rep) // on a stream with no TLS
	}
	need("a host with this version, not encrypted", "proxy")
	const encrypted = "00000000-0000-4000-8000-000000000001"
	takes("host-2", encrypted)
	streams.attach(encrypted, true)
	need("and an encrypted one with an old version", "proxy")

	// Two streams of host-1 overlap. The older one was slow, and is noted here after the newer one.
	const older, newer = "00000000-0000-4000-8000-00000000000a", "00000000-0000-4000-8000-00000000000b"
	for _, signs := range []bool{true, false} {
		want := map[bool]string{true: "", false: "proxy"}[signs]
		takes("host-1", older)
		takes("host-1", newer)
		endNewer := streams.attach(newer, signs)
		endOlder := streams.attach(older, !signs)
		need(fmt.Sprintf("the newer stream is encrypted: %v", signs), want)
		endOlder()
		need(fmt.Sprintf("the newer stream is encrypted: %v, and the older one ended", signs), want)
		endNewer()
		need("the newer one ended here too", "proxy")
	}
}

// unclearGitHubs are answers that do not say whether a commit is on the branch, which is at base.
func unclearGitHubs(base string) map[string]http.HandlerFunc {
	say := func(w http.ResponseWriter, status int, body string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	after := func(next func(w http.ResponseWriter, r *http.Request, commit string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/branches/") {
				say(w, http.StatusOK, `{"commit":{"sha":"`+base+`"}}`)
				return
			}
			next(w, r, filepath.Base(r.URL.Path))
		}
	}
	compared := func(answer func(from string) string) http.HandlerFunc {
		return after(func(w http.ResponseWriter, r *http.Request, name string) {
			if strings.Contains(r.URL.Path, "/commits/") {
				say(w, http.StatusOK, `{"sha":"`+name+`"}`)
				return
			}
			from, _, _ := strings.Cut(name, "...")
			say(w, http.StatusOK, answer(from))
		})
	}
	other, zero := strings.Repeat("c", 40), strings.Repeat("0", 40)
	comparison := func(status, common string) http.HandlerFunc {
		return compared(func(from string) string {
			if common == "" {
				common = from
			}
			return `{"status":"` + status + `","base_commit":{"sha":"` + from + `"},"merge_base_commit":{"sha":"` + common + `"}}`
		})
	}
	return map[string]http.HandlerFunc{
		"no repository": func(w http.ResponseWriter, _ *http.Request) { say(w, http.StatusNotFound, `{"message":"Not Found"}`) },
		"too many requests": func(w http.ResponseWriter, _ *http.Request) {
			say(w, http.StatusForbidden, `{"message":"API rate limit exceeded"}`)
		},
		"a branch at no commit's name": func(w http.ResponseWriter, _ *http.Request) {
			say(w, http.StatusOK, `{"commit":{"sha":"main"}}`)
		},
		"the commit is not told": after(func(w http.ResponseWriter, _ *http.Request, _ string) { say(w, http.StatusForbidden, `{}`) }),
		"the commit is not found": after(func(w http.ResponseWriter, _ *http.Request, _ string) {
			say(w, http.StatusNotFound, `{"message":"Not Found"}`)
		}),
		"a 422 about something else": after(func(w http.ResponseWriter, _ *http.Request, _ string) {
			say(w, http.StatusUnprocessableEntity, `{"message":"Validation Failed"}`)
		}),
		"a 422 about another commit": after(func(w http.ResponseWriter, _ *http.Request, _ string) {
			say(w, http.StatusUnprocessableEntity, `{"message":"No commit found for SHA: `+other+`"}`)
		}),
		"another commit":    after(func(w http.ResponseWriter, _ *http.Request, _ string) { say(w, http.StatusOK, `{"sha":"`+other+`"}`) }),
		"a bare comparison": compared(func(string) string { return `{"status":"diverged"}` }),
		"another comparison": compared(func(string) string {
			return `{"status":"diverged","base_commit":{"sha":"` + other + `"},"merge_base_commit":{"sha":"` + other + `"}}`
		}),
		"a branch at no commit": func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/branches/") {
				say(w, http.StatusOK, `{"commit":{"sha":"`+zero+`"}}`)
				return
			}
			say(w, http.StatusUnprocessableEntity, `{"message":"No commit found for SHA: `+filepath.Base(r.URL.Path)+`"}`)
		},
		"diverged from no commit":             comparison("diverged", zero),
		"behind no commit":                    comparison("behind", zero),
		"diverged at the commit itself":       comparison("diverged", ""),
		"diverged at the branch's own commit": comparison("diverged", base),
		"behind, at a third commit":           comparison("behind", other),
		"behind, at the commit itself":        comparison("behind", ""),
		"ahead, at a third commit":            comparison("ahead", other),
		"identical, though they are not":      comparison("identical", ""),
	}
}

// TestReleaseSetupSaysWhatIsMissing: a server with some of its settings binds nothing, and says which.
func TestReleaseSetupSaysWhatIsMissing(t *testing.T) {
	t.Parallel()
	needs := func(mod func(*Config)) string {
		t.Helper()
		g := newPushRig(t, mod)
		s, err := g.wf.ReleaseStatus(t.Context(), g.settings.Account, queueRepo)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, n := range s.Needs {
			out = append(out, n.Code+": "+n.Text)
		}
		return strings.Join(out, "\n")
	}
	if got := needs(func(c *Config) {
		c.Releases = ReleaseConfig{Missing: []string{"RELEASE_BRANCH", "RELEASE_RULES (not valid)"}}
	}); got != "server_setup: The server's release settings are missing: RELEASE_BRANCH, RELEASE_RULES (not valid)." {
		t.Errorf("some settings: %s", got)
	}
	if got := needs(func(c *Config) { c.Releases.Broker = nil }); got != "server_setup: The server's release settings are missing: BROKER_SOCKET." {
		t.Errorf("no broker: %s", got)
	}
	if got := needs(func(c *Config) { s := *c.Releases.Settings; s.Branch = "other"; c.Releases.Settings = &s }); !strings.HasPrefix(got, "server_setup: ") || strings.Contains(got, "\n") {
		t.Errorf("settings that do not fit: %s", got)
	}
	got := needs(func(*Config) {})
	for _, want := range []string{"no_host: ", "check_login: ", "confirm: "} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "server_setup") || strings.Contains(got, "proxy: ") || strings.Contains(got, "rules_differ") {
		t.Errorf("a whole setup: %s", got)
	}
	differ := newPushRig(t)
	e2eGit(t, differ.seed, "checkout", "-q", "-B", "main", differ.base)
	writeIn(t, differ.seed, runner.ReleaseFile, "{}")
	e2eGit(t, differ.seed, "commit", "-qam", "other rules")
	e2eGit(t, differ.seed, "push", "-q", differ.forge.remote, "HEAD:main")
	if !differ.wf.ReleaseSetup.RulesDiffer(t.Context(), queueRepo) {
		t.Error("other rules on main are not seen")
	}
}

// TestPublicGitHubContains: only what GitHub says of a branch it could show is an answer.
func TestPublicGitHubContains(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	gh := PublicGitHub{API: g.forge.api.URL}
	ask := func(name, repo, commit string, want bool) {
		t.Helper()
		if got, err := gh.Contains(t.Context(), repo, "main", commit); err != nil || got != want {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	ask("the tip", queueRepo, g.base, true)
	ask("a commit nobody pushed", queueRepo, g.sha, false)
	e2eGit(t, g.seed, "push", "-q", g.forge.remote, "HEAD:refs/heads/side")
	ask("a commit on top of the branch", queueRepo, g.sha, false)
	e2eGit(t, g.seed, "checkout", "-q", "--detach", g.base)
	writeIn(t, g.seed, "other", "1")
	e2eGit(t, g.seed, "add", ".")
	e2eGit(t, g.seed, "commit", "-qm", "main goes on elsewhere")
	e2eGit(t, g.seed, "push", "-q", g.forge.remote, "HEAD:refs/heads/main")
	ask("a commit of another branch", queueRepo, g.sha, false)
	ask("an older commit", queueRepo, g.base, true)
	for name, h := range unclearGitHubs(g.base) {
		srv := httptest.NewServer(h)
		if got, err := (PublicGitHub{API: srv.URL}).Contains(t.Context(), queueRepo, "main", g.sha); err == nil || got {
			t.Errorf("%s: %v %v", name, got, err)
		}
		srv.Close()
	}
}

type stubReleaseBroker struct {
	mu      sync.Mutex
	checked []string
}

func (b *stubReleaseBroker) ReleaseCheck(_ context.Context, s secretbroker.SignedReleaseCheck) (secretbroker.ReleaseAppCheck, error) {
	b.mu.Lock()
	b.checked = append(b.checked, s.Check.Repo)
	b.mu.Unlock()
	return secretbroker.ReleaseAppCheck{OK: true, Binding: s.Check.Binding}, nil
}

func (b *stubReleaseBroker) ReleaseBranch(context.Context, secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error) {
	return secretbroker.ReleaseBranch{OK: true}, nil
}

func (b *stubReleaseBroker) ReleasePush(context.Context, hostclient.SignedTrainGrant, io.Reader) (secretbroker.ReleaseResult, error) {
	return secretbroker.ReleaseResult{Outcome: secretbroker.ReleaseRefused, Code: "stub"}, nil
}

func TestMultiRepoReleaseRoutes(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	account := fixtureFor(t, d).acct.ID
	makeRepo := func(repo, lane, hostName string, repoID int64) (workflow.ReleaseSettings, ed25519.PrivateKey) {
		rules := runner.ReleaseRules{
			Branch: "main", Lane: lane, Watch: "2m", MigrationOrder: "timestamp",
			Migrations: []string{"schema/"}, Schema: []string{"models/"}, Ancestors: []string{},
			Conditional: map[string]string{}, CI: []string{"checks"}, Preflight: "true",
			Suite: "true", Docker: "true", Compatibility: "true", Health: "app", BotStart: "any", Post: []string{"smoke"},
		}
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		signer := &fleet.TrainSigner{
			Key: key,
			Target: runner.TrainTarget{
				Account: account, GitHubRepoID: repoID, Repo: repo, Host: hostName,
				Branch: "main", Lane: lane, Version: "v", Authority: "pin", PolicyDigest: runner.TrainDigest(rules),
			},
		}
		return workflow.ReleaseSettings{
			Account: account, Repo: repo, Branch: "main", AppID: forgeAppID, Rules: rules,
			Hosts: []workflow.ReleaseHost{{Name: hostName, Signer: signer}},
		}, key
	}

	repoA, keyA := makeRepo("github.com/acme/alpha", "lane-a", "host-1", 11)
	repoB, keyB := makeRepo("github.com/acme/beta", "lane-b", "host-2", 22)
	broker := &stubReleaseBroker{}
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.SecretBox = box
		c.PublicURL = "https://intelligence.example.com"
		c.Releases = ReleaseConfig{
			Repos:  []workflow.ReleaseSettings{repoA, repoB},
			Broker: broker,
		}
	})
	for _, repo := range []string{repoA.Repo, repoB.Repo} {
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES ($1, $2, 'shadow', 'land')`, account, repo); err != nil {
			t.Fatal(err)
		}
	}

	// Both repos can run check-login independently.
	for _, repo := range []string{repoA.Repo, repoB.Repo} {
		rec := call(t, h, http.MethodPost, "/api/queue/check-login", `{"repo":"`+repo+`"}`, sameOriginFetch)
		if rec.Code != http.StatusOK {
			t.Fatalf("check-login %s: %d %s", repo, rec.Code, rec.Body)
		}
	}
	if len(broker.checked) != 2 {
		t.Fatalf("broker checked %v, want 2 repos", broker.checked)
	}

	// Confirm only repoB to land; repoA stays shadow.
	statusB, err := h.srv.wf.ReleaseStatus(t.Context(), account, repoB.Repo)
	if err != nil || statusB.Binding == "" {
		t.Fatalf("statusB: %+v %v", statusB, err)
	}
	landB, err := json.Marshal(map[string]any{"repo": repoB.Repo, "mode": "land", "password": testPassword, "landBinding": statusB.Binding})
	if err != nil {
		t.Fatal(err)
	}
	if rec := call(t, h, http.MethodPost, "/api/queue/settings", string(landB), sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("turn on repoB: %d %s", rec.Code, rec.Body)
	}

	host1Key := keyOf(t, h, "host-1")
	host2Key := keyOf(t, h, "host-2")
	makeGrantHeader := func(s workflow.ReleaseSettings, key ed25519.PrivateKey, cmdID string) string {
		g := runner.TrainGrant{
			Target: s.Hosts[0].Signer.Target, CommandID: cmdID, Digest: strings.Repeat("a", 64),
			TrainID: cmdID, Epoch: cmdID, Lease: cmdID, Base: strings.Repeat("1", 40), Tip: strings.Repeat("2", 40),
			Expires: time.Now().UTC().Add(time.Minute),
		}
		signed := hostclient.SignedTrainGrant{Grant: g, Signature: ed25519.Sign(key, hostclient.GrantBytes(g))}
		raw, _ := json.Marshal(signed)
		return base64.StdEncoding.EncodeToString(raw)
	}

	// repoB is landing: info/refs succeeds with repoB's grant.
	const cmdB = "00000000-0000-4000-8000-000000000010"
	reqB := httptest.NewRequest(http.MethodGet, "/api/queue/releases/"+cmdB+"/git/info/refs?service=git-receive-pack", nil)
	reqB.Header.Set("Authorization", "Bearer "+host2Key)
	reqB.Header.Set(secretbroker.ReleaseGrantHeader, makeGrantHeader(repoB, keyB, cmdB))
	recB := httptest.NewRecorder()
	h.ServeHTTP(recB, reqB)
	if recB.Code != http.StatusOK {
		t.Fatalf("repoB info/refs: %d %s", recB.Code, recB.Body)
	}

	// repoA is still shadow: info/refs MUST return 404 even though repoB is landing!
	const cmdA = "00000000-0000-4000-8000-000000000011"
	reqA := httptest.NewRequest(http.MethodGet, "/api/queue/releases/"+cmdA+"/git/info/refs?service=git-receive-pack", nil)
	reqA.Header.Set("Authorization", "Bearer "+host1Key)
	reqA.Header.Set(secretbroker.ReleaseGrantHeader, makeGrantHeader(repoA, keyA, cmdA))
	recA := httptest.NewRecorder()
	h.ServeHTTP(recA, reqA)
	if recA.Code != http.StatusNotFound {
		t.Fatalf("repoA info/refs while shadow: %d %s, want 404", recA.Code, recA.Body)
	}
}
