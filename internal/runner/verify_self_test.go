package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeServer is an isolated stand-in for the Intelligence server's /healthz: each answer is what
// the current step says (a status code, a status and a version), or a dropped connection, so a
// test can play a deploy through a restart.
type fakeServer struct {
	srv   *httptest.Server
	mu    sync.Mutex
	step  healthStep
	polls atomic.Int64
	paths []string
	auth  []string
}

type healthStep struct {
	code     int    // 0: drop the connection (the server is restarting)
	status   string // "ok" when healthy
	version  string
	database string
	raw      string // a body of its own, instead of the JSON
}

func newFakeServer(t *testing.T, s healthStep) *fakeServer {
	f := &fakeServer{step: s}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.polls.Add(1) // under the lock, with the step it answers: a test waiting on polls sees it served
		s := f.step
		f.paths = append(f.paths, r.Method+" "+r.URL.RequestURI())
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		if s.code == 0 {
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					_ = c.Close()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s.code)
		if s.raw != "" {
			_, _ = io.WriteString(w, s.raw)
			return
		}
		b, _ := json.Marshal(map[string]string{"status": s.status, "version": s.version, "database": s.database})
		_, _ = w.Write(b)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) set(s healthStep) {
	f.mu.Lock()
	f.step = s
	f.mu.Unlock()
}

func healthy(version string) healthStep {
	return healthStep{code: http.StatusOK, status: "ok", version: version, database: "ok"}
}

// selfSock serves a run's agent socket (the real agentProxy) on a unix socket, in front of server,
// and returns the socket's path.
func selfSock(t *testing.T, server string) string {
	t.Helper()
	// A unix socket's path is short: keep it out of the test's long temporary directory.
	dir, err := os.MkdirTemp("", "isock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, AgentSockName)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: HostConfig{Server: server, Key: func() (string, error) { return "host-key", nil }, Client: http.DefaultClient}}
	r := &run{st: state{RunID: "11111111-2222-3333-4444-555555555555", Container: "ir-111111112222-g0"}}
	srv := &http.Server{Handler: agentProxy{m: m, r: r}, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// selfRig is a land rig whose gates.yaml verifies the deploy against the Intelligence server
// itself, with the run's agent socket in front of a fake server.
type selfRig struct {
	*landRig
	server *fakeServer
	sock   string
}

// shippedDeployKeys is the deploy_ lines of this repository's own gates.yaml, exactly as shipped,
// so the self-deploy tests verify with its configuration rather than a copy of it.
func shippedDeployKeys(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", GatesFile))
	if err != nil {
		t.Fatal(err)
	}
	var keys strings.Builder
	for _, line := range strings.Split(string(src), "\n") {
		if strings.HasPrefix(line, "deploy_") {
			keys.WriteString(line + "\n")
		}
	}
	return keys.String()
}

func newSelfRig(t *testing.T, first healthStep) *selfRig {
	t.Helper()
	f := newFakeServer(t, first)
	gates := shippedDeployKeys(t) + "checks:\n  - {name: readme, run: test -f README.md}\n"
	cfg, err := ParseGatesConfig([]byte(gates))
	if err != nil || cfg.Deploy == nil || *cfg.Deploy != (DeployConfig{VersionURL: SelfDeployURL, Timeout: SelfDeployTimeout, OnFailure: DeployReport}) {
		t.Fatalf("the shipped deploy keys %q: %+v %v", gates, cfg.Deploy, err)
	}
	g := newLandRig(t, gates)
	return &selfRig{landRig: g, server: f, sock: selfSock(t, f.srv.URL)}
}

func (s *selfRig) verifySelf(sha, base string, timeout time.Duration) VerifyResult {
	s.t.Helper()
	return s.verifySelfAt(sha, base, timeout, nil)
}

// verifySelfAt is verifySelf with a clock of its own for the timeout (nil: the machine's).
func (s *selfRig) verifySelfAt(sha, base string, timeout time.Duration, now func() time.Time) VerifyResult {
	s.t.Helper()
	env := append(s.env(), EnvAgentSock+"="+s.sock, "GIT_AUTHOR_NAME=Run", "GIT_AUTHOR_EMAIL=run@example.com")
	res, err := RunVerify(context.Background(), env, s.clone, VerifyOptions{Sha: sha, Base: base, Branch: "main",
		Scratch: filepath.Join(s.t.TempDir(), "verify"), Interval: 10 * time.Millisecond, Timeout: timeout, now: now})
	if err != nil {
		s.t.Fatalf("RunVerify: %v", err)
	}
	return res
}

// pollClock moves 100 ms with each poll the server gets, so a timeout of 300 ms is over at the third
// one however slow the machine is.
func (s *selfRig) pollClock() func() time.Time {
	start := time.Now()
	return func() time.Time { return start.Add(time.Duration(s.server.polls.Load()) * 100 * time.Millisecond) }
}

func (s *selfRig) landOne() LandResult {
	s.t.Helper()
	sha := s.commit(s.clone, "add a", map[string]string{"a.txt": "a\n"})
	l := s.land(sha, "", nil)
	if l.Outcome != LandLanded {
		s.t.Fatalf("land %+v", l)
	}
	return l
}

// The run's agent socket forwards one fixed read, GET /v2/server-health, to the server's own
// /healthz: without the host key, the run credential or anything of the request's, and nothing else.
func TestAgentSocketForwardsOnlyTheServersOwnHealth(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t, healthy(strings.Repeat("a", 40)))
	sock := selfSock(t, f.srv.URL)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	send := func(method, target string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://agent"+target, strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer forged")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for _, c := range []struct{ method, target string }{
		{http.MethodPost, SelfHealthRoute},
		{http.MethodGet, SelfHealthRoute + "?url=https://app.example.com/"},
		{http.MethodGet, SelfHealthRoute + "/x"},
		{http.MethodGet, "/v2/server-health/../../api/sql"},
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/api/sql"},
		{http.MethodGet, "/https://app.example.com/healthz"},
		{http.MethodGet, gitCredentialRoute},
	} {
		if code, _ := send(c.method, c.target); code != http.StatusForbidden {
			t.Errorf("%s %s: %d, want 403", c.method, c.target, code)
		}
	}
	if n := f.polls.Load(); n != 0 {
		t.Fatalf("%d refused requests reached the server", n)
	}
	code, body := send(http.MethodGet, SelfHealthRoute)
	if code != http.StatusOK || !strings.Contains(body, strings.Repeat("a", 40)) {
		t.Fatalf("server health: %d %s", code, body)
	}
	// What the server answers passes through, an unhealthy one included.
	f.set(healthStep{code: http.StatusServiceUnavailable, status: "database unreachable", version: "v"})
	if code, body := send(http.MethodGet, SelfHealthRoute); code != http.StatusServiceUnavailable || !strings.Contains(body, "database unreachable") {
		t.Fatalf("unhealthy: %d %s", code, body)
	}
	// A server that is down is a 502 from the socket, not a hang.
	f.set(healthStep{})
	if code, _ := send(http.MethodGet, SelfHealthRoute); code != http.StatusBadGateway {
		t.Fatalf("down: %d, want 502", code)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, p := range f.paths {
		if p != "GET /healthz" || f.auth[i] != "" {
			t.Fatalf("forwarded %q with Authorization %q", p, f.auth[i])
		}
	}
}

// The host never passes on what the server's address answers as it is: only a summary it
// re-encodes from validated fields (status, database, version), with 200 for a healthy server and
// 503 for one that says it is not, or one generic failure. An ingress's error page, a diagnostic in
// an extra field or a header, an oversized or malformed body: none reach the guest.
func TestAgentSocketReturnsOnlyAValidatedHealthSummary(t *testing.T) {
	t.Parallel()
	const secret = "ingress-diagnostic-10-0-0-1-upstream-pod-xyz"
	sha := strings.Repeat("a", 40)
	generic := `{"error":"` + selfHealthFailure + `","message":"` + selfHealthFailure + `"}` + "\n"
	for name, c := range map[string]struct {
		code     int
		body     string
		wantCode int
		want     string
	}{
		"healthy": {200, `{"status":"ok","version":"` + sha + `","database":"ok"}`, 200,
			`{"status":"ok","database":"ok","version":"` + sha + `"}` + "\n"},
		"dev build": {200, `{"status":"ok","version":"dev","database":"ok"}`, 200, `{"status":"ok","database":"ok","version":"dev"}` + "\n"},
		"database unreachable": {503, `{"status":"database unreachable","version":"` + sha + `"}`, 503,
			`{"status":"database unreachable","database":"","version":"` + sha + `"}` + "\n"},
		"extra field on 200": {200, `{"status":"ok","version":"` + sha + `","database":"ok","debug":"` + secret + `","n":{"x":1}}`, 200,
			`{"status":"ok","database":"ok","version":"` + sha + `"}` + "\n"},
		"extra field on 503": {503, `{"status":"database unreachable","version":"` + sha + `","error":"` + secret + `"}`, 503,
			`{"status":"database unreachable","database":"","version":"` + sha + `"}` + "\n"},
		"ingress html 502":      {502, `<html><body><h1>502 Bad Gateway</h1>` + secret + `</body></html>`, 502, generic},
		"ingress json 502":      {502, `{"message":"` + secret + `"}`, 502, generic},
		"valid json on 500":     {500, `{"status":"ok","version":"` + sha + `","database":"ok"}`, 502, generic},
		"redirect":              {302, `{"status":"ok","version":"` + sha + `","database":"ok"}`, 502, generic},
		"html 200":              {200, `<html>` + sha + secret + `</html>`, 502, generic},
		"truncated":             {200, `{"status":"ok","version":"` + sha, 502, generic},
		"trailing data":         {200, `{"status":"ok","version":"dev","database":"ok"} ` + secret, 502, generic},
		"array":                 {200, `[{"status":"ok"}]`, 502, generic},
		"wrong type":            {200, `{"status":"ok","version":12345678,"database":"ok"}`, 502, generic},
		"no version":            {200, `{"status":"ok","database":"ok"}`, 502, generic},
		"no status":             {200, `{"version":"dev","database":"ok"}`, 502, generic},
		"diagnostic in status":  {503, `{"status":"` + secret + ` <a href=x>","version":"dev"}`, 502, generic},
		"diagnostic in version": {200, `{"status":"ok","version":"dev ` + secret + `","database":"ok"}`, 502, generic},
		"diagnostic in db":      {200, `{"status":"ok","version":"dev","database":"` + secret + `"}`, 502, generic},
		"long status":           {503, `{"status":"` + strings.Repeat("x", 100) + `","version":"dev"}`, 502, generic},
		"oversized":             {200, `{"status":"ok","version":"dev","database":"ok","pad":"` + strings.Repeat("x", 64<<10) + `"}`, 502, generic},
		"empty":                 {200, ``, 502, generic},
	} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("X-Upstream-Debug", secret)
			w.Header().Set("Location", "https://app.example.com/")
			w.WriteHeader(c.code)
			_, _ = io.WriteString(w, c.body)
		}))
		m := &Manager{cfg: HostConfig{Server: up.URL, Key: func() (string, error) { return "host-key", nil }, Client: http.DefaultClient}}
		rec := httptest.NewRecorder()
		agentProxy{m: m, r: &run{}}.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, SelfHealthRoute, nil))
		up.Close()
		if rec.Code != c.wantCode || rec.Body.String() != c.want {
			t.Errorf("%s: %d %q, want %d %q", name, rec.Code, rec.Body.String(), c.wantCode, c.want)
		}
		for k, v := range rec.Header() {
			if k != "Content-Type" && k != "Cache-Control" {
				t.Errorf("%s: header %s: %v reached the guest", name, k, v)
			}
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type %q", name, ct)
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("%s: the upstream diagnostic reached the guest", name)
		}
	}
}

// The server reports the landed commit, healthy: verified, through the agent socket alone (the run
// has no proxy here, and the server's address is nowhere in the run's environment or gates.yaml).
func TestRunVerifySelfVerifiesTheLandedCommit(t *testing.T) {
	t.Parallel()
	s := newSelfRig(t, healthy(""))
	l := s.landOne()
	s.server.set(healthy(l.Landed))
	res := s.verifySelf(l.Landed, l.Base, 5*time.Second)
	if res.Outcome != VerifyVerified || res.Seen != l.Landed || res.URL != SelfDeployURL || res.Policy != DeployReport {
		t.Fatalf("verify %+v", res)
	}
	if !strings.Contains(res.Detail, "healthy") {
		t.Fatalf("detail %q", res.Detail)
	}
}

// A wrong deploy (an unrelated commit) never verifies: timed out, saying what it runs, no revert.
func TestRunVerifySelfWrongDeploy(t *testing.T) {
	t.Parallel()
	s := newSelfRig(t, healthy(""))
	l := s.landOne()
	gitT(t, s.other, "checkout", "-q", "-b", "side", l.Base)
	other := s.commit(s.other, "elsewhere", map[string]string{"c.txt": "c\n"})
	gitT(t, s.other, "push", "-q", "origin", other+":refs/heads/side")
	gitT(t, s.clone, "fetch", "-q", "origin", "side")
	s.server.set(healthy(other))
	res := s.verifySelf(l.Landed, l.Base, 300*time.Millisecond)
	if res.Outcome != VerifyTimedOut || res.Seen != other || res.Revert != "" || !strings.Contains(res.Detail, "last reported "+other) {
		t.Fatalf("verify %+v", res)
	}
	// Nor does a made-up commit the repository does not have.
	s.server.set(healthy(strings.Repeat("e", 40)))
	if res := s.verifySelf(l.Landed, l.Base, 200*time.Millisecond); res.Outcome != VerifyTimedOut || res.Seen != strings.Repeat("e", 40) {
		t.Fatalf("unknown commit: %+v", res)
	}
	if s.remoteMain() != l.Landed {
		t.Fatalf("main moved to %s: report only", s.remoteMain())
	}
}

// A stale deploy (still the commit the land rebased on, an ancestor of the landed one) never
// verifies.
func TestRunVerifySelfStaleDeploy(t *testing.T) {
	t.Parallel()
	s := newSelfRig(t, healthy(""))
	l := s.landOne()
	s.server.set(healthy(l.Base))
	res := s.verifySelfAt(l.Landed, l.Base, 300*time.Millisecond, s.pollClock())
	if res.Outcome != VerifyTimedOut || res.Seen != l.Base || res.WaitedMS != 300 || res.Polls != 3 || !strings.Contains(res.Detail, "never reported "+short(l.Landed)) {
		t.Fatalf("verify %+v", res)
	}
}

// A failed deploy: the server runs the landed commit but is not healthy (its database unreachable,
// a 200 that is not ok, an answer that is not its health). It never verifies, and the detail says why.
func TestRunVerifySelfFailedDeploy(t *testing.T) {
	t.Parallel()
	s := newSelfRig(t, healthy(""))
	l := s.landOne()
	for name, c := range map[string]struct {
		step healthStep
		want string
	}{
		"database": {healthStep{code: http.StatusServiceUnavailable, status: "database unreachable", version: l.Landed}, "database unreachable"},
		"not ok":   {healthStep{code: http.StatusOK, status: "draining", version: l.Landed, database: "ok"}, "draining"},
		"no db":    {healthStep{code: http.StatusOK, status: "ok", version: l.Landed, database: "down"}, "database down"},
		// The host gives a generic failure for anything it cannot validate, never its body.
		"html":  {healthStep{code: http.StatusOK, raw: "<html>" + l.Landed + "</html>"}, "answered 502: " + selfHealthFailure},
		"error": {healthStep{code: http.StatusInternalServerError, raw: "boom " + l.Landed}, "answered 502: " + selfHealthFailure},
	} {
		s.server.set(c.step)
		res := s.verifySelf(l.Landed, l.Base, 200*time.Millisecond)
		if res.Outcome != VerifyTimedOut || res.Policy != DeployReport || res.Revert != "" || res.NoRevert != "" || !strings.Contains(res.Detail, c.want) {
			t.Errorf("%s: verify %+v", name, res)
		}
	}
}

// A deploy that never comes back (the server stays down) times out, saying the last poll failed.
func TestRunVerifySelfTimesOut(t *testing.T) {
	t.Parallel()
	s := newSelfRig(t, healthStep{})
	l := s.landOne()
	res := s.verifySelfAt(l.Landed, l.Base, 300*time.Millisecond, s.pollClock())
	if res.Outcome != VerifyTimedOut || res.WaitedMS != 300 || res.Polls != 3 ||
		!strings.Contains(res.Detail, "the last poll failed") || !strings.Contains(res.Detail, "502") ||
		res.Policy != DeployReport || res.Revert != "" || res.NoRevert != "" || !res.Failed() {
		t.Fatalf("verify %+v", res)
	}
	// No agent socket at all: the same, never a fetch elsewhere.
	env := append(s.env(), EnvAgentSock+"="+filepath.Join(t.TempDir(), "none.sock"))
	res, err := RunVerify(t.Context(), env, s.clone, VerifyOptions{Sha: l.Landed, Base: l.Base, Branch: "main",
		Scratch: filepath.Join(t.TempDir(), "v"), Interval: 10 * time.Millisecond, Timeout: 100 * time.Millisecond})
	if err != nil || res.Outcome != VerifyTimedOut || !strings.Contains(res.Detail, "agent socket") {
		t.Fatalf("no socket: %+v %v", res, err)
	}
}

// A restart: the old release, then the server gone, then up but its database not yet, then the
// landed commit, healthy: verified once it is all of that, not before.
func TestRunVerifySelfThroughARestart(t *testing.T) {
	t.Parallel()
	s := newSelfRig(t, healthy(""))
	l := s.landOne()
	s.server.set(healthy(l.Base))
	steps := []healthStep{
		{}, // dropped connections while the old process stops
		{code: http.StatusBadGateway, raw: "bad gateway"},
		{code: http.StatusServiceUnavailable, status: "database unreachable", version: l.Landed},
		healthy(l.Landed),
	}
	// Each step moves on only once the server has answered the one before, whatever the timing,
	// so every step is seen; a verify before the last step would leave the server short of it.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for _, st := range steps {
			for n := s.server.polls.Load(); s.server.polls.Load() <= n; {
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
				}
			}
			s.server.set(st)
		}
	}()
	res := s.verifySelf(l.Landed, l.Base, 10*time.Second)
	s.server.mu.Lock()
	last := s.server.step
	s.server.mu.Unlock()
	if res.Outcome != VerifyVerified || res.Seen != l.Landed || last != healthy(l.Landed) || res.Polls < 2 {
		t.Fatalf("verify %+v, server at %+v", res, last)
	}
}

// A later land deployed on top: a confirmed descendant of the landed commit verifies; the server's
// short or unconfirmed version does not stand in for one.
func TestRunVerifySelfAcceptsAConfirmedDescendant(t *testing.T) {
	t.Parallel()
	s := newSelfRig(t, healthy(""))
	l := s.landOne()
	later := s.moveMain("add b", map[string]string{"b.txt": "b\n"})
	s.server.set(healthy(later))
	res := s.verifySelf(l.Landed, l.Base, 5*time.Second)
	if res.Outcome != VerifyVerified || res.Seen != later {
		t.Fatalf("verify %+v", res)
	}
	// Twelve digits of the later commit cannot be confirmed as a descendant.
	s.server.set(healthy(later[:12]))
	if res := s.verifySelf(l.Landed, l.Base, 200*time.Millisecond); res.Outcome != VerifyTimedOut {
		t.Fatalf("a short descendant verified: %+v", res)
	}
	// The landed commit's own short id is enough, as with any deploy.
	s.server.set(healthy(l.Landed[:12]))
	if res := s.verifySelf(l.Landed, l.Base, 5*time.Second); res.Outcome != VerifyVerified {
		t.Fatalf("short landed id: %+v", res)
	}
	// Hex elsewhere in the answer (another field) never counts: only its version.
	s.server.set(healthStep{code: http.StatusOK, raw: fmt.Sprintf(`{"status":"ok","database":"ok","version":"dev","note":%q}`, l.Landed)})
	if res := s.verifySelf(l.Landed, l.Base, 200*time.Millisecond); res.Outcome != VerifyTimedOut || res.Seen != "dev" {
		t.Fatalf("matched outside version: %+v", res)
	}
}
