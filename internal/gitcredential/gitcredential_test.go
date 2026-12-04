package gitcredential

import (
	"bytes"
	"context"
	"encoding/json"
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
	path    string
	mu      sync.Mutex
	calls   []map[string]string
	granted map[string]bool
	n       int
	ttl     time.Duration
	now     func() time.Time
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
	repo := in["host"] + "/" + in["path"]
	if !s.granted[repo] {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "secret refused: " + repo + " is not granted to this run: it is not the run's repository"})
		return
	}
	s.n++
	_ = json.NewEncoder(w).Encode(map[string]any{"repo": repo, "profile": "read", "token": "ghs_fake" + strconv.Itoa(s.n),
		"expires_at": s.now().Add(s.ttl).UTC().Format(time.RFC3339)})
}

func (s *fakeSock) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func run(t *testing.T, sock, cache string, now func() time.Time, input string, args ...string) (int, string, string) {
	t.Helper()
	env := map[string]string{"INTELLIGENCE_AGENT_SOCK": sock, "INTELLIGENCE_GIT_CREDENTIAL_CACHE": cache}
	var out, errb bytes.Buffer
	code := Run(context.Background(), args, func(k string) string { return env[k] }, strings.NewReader(input), &out, &errb, now)
	return code, out.String(), errb.String()
}

const getApp = "protocol=https\nhost=github.com\npath=acme/app.git\n\n"

func TestGetAsksTheSocketAndCachesUntilTenMinutesBeforeExpiry(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	s := newFakeSock(t, clk.now)
	cache := filepath.Join(t.TempDir(), "cache")
	code, out, errs := run(t, s.path, cache, clk.now, getApp, "get")
	if code != 0 || errs != "" {
		t.Fatalf("%d %q", code, errs)
	}
	want := "username=x-access-token\npassword=ghs_fake1\npassword_expiry_utc=" + strconv.FormatInt(clk.t.Add(time.Hour).Unix(), 10) + "\n"
	if out != want {
		t.Fatalf("out %q, want %q", out, want)
	}
	if s.count() != 1 || s.calls[0]["host"] != "github.com" || s.calls[0]["path"] != "acme/app" {
		t.Fatalf("calls %v", s.calls)
	}
	// The cache is private.
	fi, err := os.Stat(cache)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir %v %v", fi.Mode(), err)
	}
	files, _ := os.ReadDir(cache)
	if len(files) != 1 {
		t.Fatalf("cache files %v", files)
	}
	if fi, err := os.Stat(filepath.Join(cache, files[0].Name())); err != nil || fi.Mode().Perm() != 0o600 || strings.Contains(files[0].Name(), "acme") {
		t.Fatalf("cache file %s %v %v", files[0].Name(), fi.Mode(), err)
	}
	// Cached while more than ten minutes are left; the same repository however git spells it.
	clk.t = clk.t.Add(49 * time.Minute)
	for _, in := range []string{getApp, "protocol=https\nhost=github.com\npath=Acme/App\n"} {
		if code, out, _ := run(t, s.path, cache, clk.now, in, "get"); code != 0 || !strings.Contains(out, "password=ghs_fake1\n") || s.count() != 1 {
			t.Fatalf("cached: %d %q calls %d", code, out, s.count())
		}
	}
	clk.t = clk.t.Add(2 * time.Minute)
	if code, out, _ := run(t, s.path, cache, clk.now, getApp, "get"); code != 0 || !strings.Contains(out, "password=ghs_fake2\n") || s.count() != 2 {
		t.Fatalf("refreshed: %d %q calls %d", code, out, s.count())
	}
	// erase (git's answer to a refused token) drops the cache; store keeps nothing.
	if code, out, _ := run(t, s.path, cache, clk.now, getApp, "store"); code != 0 || out != "" {
		t.Fatalf("store %d %q", code, out)
	}
	if code, _, _ := run(t, s.path, cache, clk.now, getApp, "erase"); code != 0 {
		t.Fatalf("erase %d", code)
	}
	if code, out, _ := run(t, s.path, cache, clk.now, getApp, "get"); code != 0 || !strings.Contains(out, "password=ghs_fake3\n") {
		t.Fatalf("after erase: %d %q", code, out)
	}
}

func TestGetFailsClearlyForUngrantedRepositories(t *testing.T) {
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
	// Another host is not ours: no answer, so git tries its other helpers.
	before := s.count()
	code, out, errs = run(t, s.path, cache, clk.now, "protocol=https\nhost=gitlab.com\npath=acme/app.git\n", "get")
	if code != 0 || out != "" || errs != "" || s.count() != before {
		t.Fatalf("other host: %d %q %q", code, out, errs)
	}
	code, _, errs = run(t, s.path, cache, clk.now, "", "frobnicate")
	if code != 2 || !strings.Contains(errs, "get") {
		t.Fatalf("unknown op: %d %q", code, errs)
	}
}

func TestGetWorksWithoutACache(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Now()}
	s := newFakeSock(t, clk.now)
	// A cache directory others can write to is not used.
	shared := t.TempDir()
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		code, out, _ := run(t, s.path, shared, clk.now, getApp, "get")
		if code != 0 || !strings.Contains(out, "password=ghs_fake"+strconv.Itoa(i)+"\n") {
			t.Fatalf("%d %q", code, out)
		}
	}
	if files, _ := os.ReadDir(shared); len(files) != 0 {
		t.Fatalf("cached in a shared directory: %v", files)
	}
}
