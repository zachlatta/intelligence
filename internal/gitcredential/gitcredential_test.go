package gitcredential

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSock is agent.sock: it answers POST /v2/git-credential with a token for the repositories it
// grants, as the host agent would after asking the broker.
type fakeSock struct {
	path       string
	mu         sync.Mutex
	calls      []map[string]string
	granted    map[string]bool
	fixedToken string    // when non-empty, returned on every granted call (broker lease reuse)
	expiresAt  time.Time // when non-zero, returned verbatim instead of now+ttl
	rejectCode int       // when non-zero, every call fails with this HTTP status
	rejectMsg  string
	rawBody    string // when non-empty, returned verbatim with 200 OK
	n          int
	ttl        time.Duration
	now        func() time.Time
}

func newFakeSock(t *testing.T, now func() time.Time) *fakeSock {
	t.Helper()
	dir, err := os.MkdirTemp("", "gc") // short: a Unix socket path is at most 107 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &fakeSock{path: filepath.Join(dir, "agent.sock"), granted: map[string]bool{"github.com/acme/app": true}, ttl: time.Hour, now: now}
	ln, err := net.Listen("unix", s.path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return s
}

func (s *fakeSock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost || r.URL.Path != "/v2/git-credential" {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "the agent socket refuses " + r.URL.Path})
		return
	}
	var in map[string]string
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.calls = append(s.calls, in)
	if s.rejectCode != 0 {
		w.WriteHeader(s.rejectCode)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": s.rejectMsg})
		return
	}
	if s.rawBody != "" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(s.rawBody))
		return
	}
	repo := in["host"] + "/" + strings.ToLower(in["path"])
	if !s.granted[repo] {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "secret refused: " + repo + " is not granted to this run: it is not the run's repository"})
		return
	}
	tok := s.fixedToken
	if tok == "" {
		s.n++
		tok = "ghs_fake" + strconv.Itoa(s.n)
	}
	exp := s.expiresAt
	if exp.IsZero() {
		exp = s.now().Add(s.ttl)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"repo": repo, "profile": "read", "token": tok,
		"expires_at": exp.UTC().Format(time.RFC3339)})
}

func (s *fakeSock) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *fakeSock) setReject(code int, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectCode, s.rejectMsg = code, msg
}

func (s *fakeSock) setFixedToken(tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fixedToken = tok
}

func (s *fakeSock) setExpiresAt(exp time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expiresAt = exp
}

// legacyCacheEnv named the token cache the helper kept before it stopped caching; tests set it to
// show a stale cache there is ignored.
const legacyCacheEnv = "INTELLIGENCE_GIT_CREDENTIAL_CACHE"

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func runEnv(t *testing.T, env map[string]string, now func() time.Time, input string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Run(context.Background(), args, func(k string) string { return env[k] }, strings.NewReader(input), &out, &errb, now)
	return code, out.String(), errb.String()
}

func run(t *testing.T, sock, cache string, now func() time.Time, input string, args ...string) (int, string, string) {
	t.Helper()
	return runEnv(t, map[string]string{"INTELLIGENCE_AGENT_SOCK": sock, legacyCacheEnv: cache}, now, input, args...)
}

func legacyCacheFile(dir, repo string) string {
	sum := sha256.Sum256([]byte(repo))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")
}

func seedLegacyCache(t *testing.T, dir, repo, tok string, exp time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := legacyCacheFile(dir, repo)
	b, err := json.Marshal(map[string]any{"token": tok, "expires_at": exp.UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertNoTokenUnder(t *testing.T, root, tok string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err == nil && strings.Contains(string(b), tok) {
			t.Fatalf("persisted token %q found in %s", tok, p)
		}
		return nil
	})
}

const getApp = "protocol=https\nhost=github.com\npath=acme/app.git\n\n"

// Stale cache files in any of the three legacy cache locations (INTELLIGENCE_GIT_CREDENTIAL_CACHE,
// $XDG_RUNTIME_DIR/intelligence-git-credential, $HOME/.cache/intelligence/git-credential) must
// never be reused, and no fresh GitHub token may be persisted in any of them.
func TestGetIgnoresAllThreeLegacyCacheLocationsAndPersistsNothing(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	staleExp := clk.t.Add(55 * time.Minute)

	cases := []struct {
		name     string
		setupEnv func(t *testing.T, sock, root string) (env map[string]string, cacheDir string)
	}{
		{
			name: "legacyCacheEnv",
			setupEnv: func(t *testing.T, sock, root string) (map[string]string, string) {
				dir := filepath.Join(root, "explicit-cache")
				return map[string]string{"INTELLIGENCE_AGENT_SOCK": sock, legacyCacheEnv: dir}, dir
			},
		},
		{
			name: "XDG_RUNTIME_DIR",
			setupEnv: func(t *testing.T, sock, root string) (map[string]string, string) {
				xdg := filepath.Join(root, "xdg")
				return map[string]string{"INTELLIGENCE_AGENT_SOCK": sock, "XDG_RUNTIME_DIR": xdg}, filepath.Join(xdg, "intelligence-git-credential")
			},
		},
		{
			name: "HOME",
			setupEnv: func(t *testing.T, sock, root string) (map[string]string, string) {
				home := filepath.Join(root, "home")
				return map[string]string{"INTELLIGENCE_AGENT_SOCK": sock, "HOME": home}, filepath.Join(home, ".cache", "intelligence", "git-credential")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newFakeSock(t, clk.now)
			root := t.TempDir()
			env, cacheDir := tc.setupEnv(t, s.path, root)

			// Seed a valid-looking unexpired stale token in the legacy cache location.
			seedLegacyCache(t, cacheDir, "github.com/acme/app", "ghs_stale_revoked", staleExp)

			// First read must contact the socket and return the fresh token, never the stale one.
			code, out, errs := runEnv(t, env, clk.now, getApp, "get")
			if code != 0 || errs != "" {
				t.Fatalf("get 1: code=%d err=%q", code, errs)
			}
			want1 := "username=x-access-token\npassword=ghs_fake1\npassword_expiry_utc=" + strconv.FormatInt(clk.t.Add(time.Hour).Unix(), 10) + "\n"
			if out != want1 {
				t.Fatalf("get 1 out=%q, want %q", out, want1)
			}
			if s.count() != 1 || s.calls[0]["host"] != "github.com" || s.calls[0]["path"] != "acme/app" {
				t.Fatalf("calls=%v", s.calls)
			}
			assertNoTokenUnder(t, root, "ghs_fake1")

			// Second read (even immediately, with different casing) must still contact the socket.
			code, out, errs = runEnv(t, env, clk.now, "protocol=https\nhost=github.com\npath=Acme/App\n", "get")
			if code != 0 || errs != "" || !strings.Contains(out, "password=ghs_fake2\n") || s.count() != 2 {
				t.Fatalf("get 2: code=%d out=%q err=%q calls=%d", code, out, errs, s.count())
			}
			assertNoTokenUnder(t, root, "ghs_fake2")

			// Fresh empty directories receive no new cache directory or durable secret file.
			freshRoot := t.TempDir()
			freshEnv, freshCacheDir := tc.setupEnv(t, s.path, freshRoot)
			code, out, errs = runEnv(t, freshEnv, clk.now, getApp, "get")
			if code != 0 || errs != "" || !strings.Contains(out, "password=ghs_fake3\n") {
				t.Fatalf("fresh get: code=%d out=%q err=%q", code, out, errs)
			}
			if _, err := os.Stat(freshCacheDir); !os.IsNotExist(err) {
				t.Fatalf("helper created cache dir %s (err=%v)", freshCacheDir, err)
			}
			assertNoTokenUnder(t, freshRoot, "ghs_fake3")
		})
	}
}

// Multiple reads keep consulting the socket: when the broker reuses a valid lease, the helper
// returns it; when the grant is rotated or replaced, the helper immediately picks up the new
// token; and when the broker refuses, the helper rejects even after earlier success.
func TestGetHandlesMultipleReadsRotationAndRefusal(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	s := newFakeSock(t, clk.now)
	home := filepath.Join(t.TempDir(), "home")
	xdg := filepath.Join(t.TempDir(), "xdg")
	cache := filepath.Join(t.TempDir(), "cache")
	env := map[string]string{
		"INTELLIGENCE_AGENT_SOCK": s.path,
		"HOME":                    home,
		"XDG_RUNTIME_DIR":         xdg,
		legacyCacheEnv:            cache,
	}

	// Broker reuses a valid scoped credential across multiple reads.
	lease1Exp := clk.t.Add(time.Hour)
	s.setFixedToken("ghs_leased_1")
	s.setExpiresAt(lease1Exp)
	for i := 1; i <= 3; i++ {
		code, out, errs := runEnv(t, env, clk.now, getApp, "get")
		if code != 0 || errs != "" || !strings.Contains(out, "password=ghs_leased_1\n") || s.count() != i {
			t.Fatalf("read %d: code=%d out=%q err=%q calls=%d", i, code, out, errs, s.count())
		}
	}

	// Advance clock past the grant's expiry: an expired response from the socket must be rejected
	// fail-closed without leaking the expired token.
	clk.t = lease1Exp.Add(time.Second)
	code, out, errs := runEnv(t, env, clk.now, getApp, "get")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "expired") ||
		strings.Contains(out, "ghs_") || strings.Contains(errs, "ghs_") || s.count() != 4 {
		t.Fatalf("expired grant: code=%d out=%q err=%q calls=%d", code, out, errs, s.count())
	}

	// Grant is replaced with a fresh current token: immediate rotation is accepted.
	s.setFixedToken("ghs_rotated_2")
	s.setExpiresAt(clk.t.Add(time.Hour))
	code, out, errs = runEnv(t, env, clk.now, getApp, "get")
	if code != 0 || errs != "" || !strings.Contains(out, "password=ghs_rotated_2\n") || s.count() != 5 {
		t.Fatalf("rotated: code=%d out=%q err=%q calls=%d", code, out, errs, s.count())
	}

	// Broker refuses after earlier success (e.g. revoked root or revoked grant): must reject and
	// never leak an earlier token.
	s.setReject(http.StatusUnauthorized, "run credential not accepted")
	code, out, errs = runEnv(t, env, clk.now, getApp, "get")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "run credential not accepted") ||
		strings.Contains(out, "ghs_") || strings.Contains(errs, "ghs_") {
		t.Fatalf("refusal after success: code=%d out=%q err=%q", code, out, errs)
	}

	// store and erase are harmless no-ops and persist nothing.
	for _, op := range []string{"store", "erase"} {
		code, out, errs := runEnv(t, env, clk.now, getApp, op)
		if code != 0 || out != "" || errs != "" {
			t.Fatalf("%s: code=%d out=%q err=%q", op, code, out, errs)
		}
	}
	for _, dir := range []string{home, xdg, cache} {
		assertNoTokenUnder(t, dir, "ghs_")
	}
}

func TestGetFailsClearlyForUngrantedRepositoriesAndOrdinaryHosts(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Now()}
	s := newFakeSock(t, clk.now)
	cache := t.TempDir()
	code, out, errs := run(t, s.path, cache, clk.now, "protocol=https\nhost=github.com\npath=acme/secret.git\n", "get")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "github.com/acme/secret is not granted to this run") || strings.Contains(errs, "secret refused: secret refused") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	// Without a path git did not say which repository: say how to make it.
	code, out, errs = run(t, s.path, cache, clk.now, "protocol=https\nhost=github.com\n", "get")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "useHttpPath") {
		t.Fatalf("no path: %d %q %q", code, out, errs)
	}
	// A V1 agent socket (or none) says so.
	code, out, errs = run(t, filepath.Join(t.TempDir(), "none.sock"), cache, clk.now, getApp, "get")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "agent socket") {
		t.Fatalf("no socket: %d %q %q", code, out, errs)
	}
	// Another host or non-HTTPS protocol is not ours: no answer, so git tries its other helpers
	// (ordinary host behavior unaffected).
	before := s.count()
	for _, in := range []string{
		"protocol=https\nhost=gitlab.com\npath=acme/app.git\n",
		"protocol=https\nhost=example.com\npath=acme/app.git\n",
		"protocol=http\nhost=github.com\npath=acme/app.git\n",
	} {
		code, out, errs = run(t, s.path, cache, clk.now, in, "get")
		if code != 0 || out != "" || errs != "" || s.count() != before {
			t.Fatalf("other host/proto %q: %d %q %q", in, code, out, errs)
		}
	}
	code, _, errs = run(t, s.path, cache, clk.now, "", "frobnicate")
	if code != 2 || !strings.Contains(errs, "get") {
		t.Fatalf("unknown op: %d %q", code, errs)
	}
}

func TestGetNeverLogsCredentialsOnMalformedAnswer(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	s := newFakeSock(t, clk.now)
	s.rawBody = `{"token":"ghs_secret_with_newline\ninjected","expires_at":"2026-12-04T13:00:00Z"}`
	code, out, errs := run(t, s.path, t.TempDir(), clk.now, getApp, "get")
	if code == 0 || out != "quit=1\n" || strings.Contains(errs, "ghs_secret") || strings.Contains(out, "ghs_secret") {
		t.Fatalf("malformed token leaked: code=%d out=%q err=%q", code, out, errs)
	}
}

func TestGetEnforcesExpiryAgainstHelperClock(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	s := newFakeSock(t, clk.now)
	cache := filepath.Join(t.TempDir(), "cache")

	// 1. Expired response on a 200 socket call (expires_at < now) fails closed without printing the token.
	s.setFixedToken("ghs_already_expired")
	s.setExpiresAt(clk.t.Add(-time.Second))
	code, out, errs := run(t, s.path, cache, clk.now, getApp, "get")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "expired") ||
		strings.Contains(out, "ghs_already_expired") || strings.Contains(errs, "ghs_already_expired") {
		t.Fatalf("expired response: code=%d out=%q err=%q", code, out, errs)
	}

	// 2. Clock boundary (expires_at == now) also fails closed without printing the token.
	s.setFixedToken("ghs_at_boundary")
	s.setExpiresAt(clk.t)
	code, out, errs = run(t, s.path, cache, clk.now, getApp, "get")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "expired") ||
		strings.Contains(out, "ghs_at_boundary") || strings.Contains(errs, "ghs_at_boundary") {
		t.Fatalf("boundary response: code=%d out=%q err=%q", code, out, errs)
	}

	// 3. Usable short-lived grant still current (expires_at > now) is accepted.
	for _, rem := range []time.Duration{time.Second, 30 * time.Second} {
		exp := clk.t.Add(rem)
		s.setFixedToken("ghs_short_lived_current")
		s.setExpiresAt(exp)
		code, out, errs = run(t, s.path, cache, clk.now, getApp, "get")
		want := "username=x-access-token\npassword=ghs_short_lived_current\npassword_expiry_utc=" + strconv.FormatInt(exp.Unix(), 10) + "\n"
		if code != 0 || errs != "" || out != want {
			t.Fatalf("short-lived (%v): code=%d out=%q err=%q, want %q", rem, code, out, errs, want)
		}
	}

	// 4. Subsequent authorization refusal cannot leak the earlier valid grant.
	s.setReject(http.StatusForbidden, "secret refused: github.com/acme/app was revoked")
	code, out, errs = run(t, s.path, cache, clk.now, getApp, "get")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "was revoked") ||
		strings.Contains(out, "ghs_") || strings.Contains(errs, "ghs_") {
		t.Fatalf("refusal after short-lived grant: code=%d out=%q err=%q", code, out, errs)
	}

	// 5. Nil clock defaults to time.Now: accepts current grants and rejects already-expired grants.
	s.setReject(0, "")
	s.setFixedToken("ghs_nil_clock_current")
	s.setExpiresAt(time.Now().Add(time.Minute))
	code, out, errs = run(t, s.path, cache, nil, getApp, "get")
	if code != 0 || errs != "" || !strings.Contains(out, "password=ghs_nil_clock_current\n") {
		t.Fatalf("nil clock current: code=%d out=%q err=%q", code, out, errs)
	}
	s.setFixedToken("ghs_nil_clock_expired")
	s.setExpiresAt(time.Now().Add(-time.Second))
	code, out, errs = run(t, s.path, cache, nil, getApp, "get")
	if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "expired") ||
		strings.Contains(out, "ghs_nil_clock_expired") || strings.Contains(errs, "ghs_nil_clock_expired") {
		t.Fatalf("nil clock expired: code=%d out=%q err=%q", code, out, errs)
	}
}

func TestGetRefusesAnAnswerWithoutExpiry(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	s := newFakeSock(t, clk.now)
	for _, body := range []string{`{"token":"ghs_no_expiry"}`, `{"token":"ghs_zero_expiry","expires_at":"0001-01-01T00:00:00Z"}`} {
		s.rawBody = body
		code, out, errs := run(t, s.path, t.TempDir(), clk.now, getApp, "get")
		if code == 0 || out != "quit=1\n" || !strings.Contains(errs, "has no token") || strings.Contains(out+errs, "ghs_") {
			t.Fatalf("%s: code=%d out=%q err=%q", body, code, out, errs)
		}
	}
}
