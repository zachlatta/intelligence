package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/paseo"
)

func testLeases(token string) []devboxsecrets.Lease {
	return []devboxsecrets.Lease{
		{Provider: "claude", Login: "ada@example.com", Slot: 1, Active: true, File: []byte(`{"claudeAiOauth":{"accessToken":"` + token + `-a"}}`)},
		{Provider: "claude", Login: "grace@example.com", Slot: 2, File: []byte(`{"claudeAiOauth":{"accessToken":"` + token + `-g"}}`)},
		{Provider: "codex", Login: "ada@example.com", File: []byte(`{"tokens":{"access_token":"` + token + `-c"}}`)},
	}
}

func TestLeaseSync(t *testing.T) {
	t.Parallel()
	dir := devboxsecrets.Dir{Path: t.TempDir()}
	var next []devboxsecrets.Lease
	var fetchErr error
	changes := 0
	s := &LeaseSync{Dir: dir, Fetch: func(context.Context) ([]devboxsecrets.Lease, error) { return next, fetchErr },
		Changed: func(context.Context) { changes++ }, Logf: t.Logf}
	next = testLeases("one")
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir.Path, devboxsecrets.ClaudeFile))
	if err != nil || !strings.Contains(string(b), "one-a") || changes != 1 {
		t.Fatalf("after first sync: %s %v (%d changes)", b, err, changes)
	}
	// an unchanged sync is quiet
	if err := s.SyncOnce(t.Context()); err != nil || changes != 1 {
		t.Fatalf("again: %v (%d changes)", err, changes)
	}
	// a failed fetch keeps what the devbox holds: the tokens are still good until they end
	fetchErr = errors.New("server away")
	if err := s.SyncOnce(t.Context()); err == nil {
		t.Fatal("failed fetch is not an error")
	}
	if _, err := os.Stat(filepath.Join(dir.Path, devboxsecrets.CodexFile)); err != nil {
		t.Fatalf("failed fetch wiped: %v", err)
	}
	// revoked: the server leases nothing, and the files go
	fetchErr, next = nil, nil
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(dir.Path); len(es) != 0 || changes != 2 {
		t.Fatalf("after revoke: %d files, %d changes", len(es), changes)
	}
}

func TestFetchLeases(t *testing.T) {
	t.Parallel()
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		if r.Method != http.MethodPost || r.URL.Path != "/api/broker/leases/sync" || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "wrong route", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"leases": testLeases("srv")})
	}))
	defer srv.Close()
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("hk_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := &Keys{File: keyFile, Server: srv.URL, Host: "devbox-1"}
	ls, err := FetchLeases(srv.Client(), srv.URL, keys)(t.Context())
	if err != nil || len(ls) != 3 || !strings.Contains(string(ls[0].File), "srv-a") {
		t.Fatalf("fetch: %+v %v", ls, err)
	}
	if auth.Load() != "Bearer hk_test" {
		t.Fatalf("auth %v", auth.Load())
	}
	// a server without the broker, or refusing, is an error, never an empty lease set (which wipes)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "nope", http.StatusServiceUnavailable) })
	if _, err := FetchLeases(srv.Client(), srv.URL, keys)(t.Context()); err == nil {
		t.Fatal("503 read as no leases")
	}
}

// switch_login on a devbox switches its leased Claude login in RAM; elsewhere cswap does.
func TestSwitchLoginPrefersLeases(t *testing.T) {
	t.Parallel()
	dir := devboxsecrets.Dir{Path: t.TempDir()}
	fallback := func(context.Context, string, string) (int, error) { return 7, nil }
	sw := SwitchWithLeases(dir, fallback)
	if slot, err := sw(t.Context(), "claude", "grace@example.com"); err != nil || slot != 7 {
		t.Fatalf("no leases: %d %v", slot, err)
	}
	if _, err := dir.Apply(testLeases("x"), time.Now()); err != nil {
		t.Fatal(err)
	}
	slot, err := sw(t.Context(), "claude", "grace@example.com")
	if err != nil || slot != 2 {
		t.Fatalf("leased: %d %v", slot, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir.Path, devboxsecrets.ClaudeFile))
	if !strings.Contains(string(b), "x-g") {
		t.Fatalf("active %s", b)
	}
	// a host with both: its own cswap login is switched by cswap, never refused for want of a lease
	if slot, err := sw(t.Context(), "claude", "own@example.com"); err != nil || slot != 7 {
		t.Fatalf("own login on a host with leases: %d %v", slot, err)
	}
	if b2, _ := os.ReadFile(filepath.Join(dir.Path, devboxsecrets.ClaudeFile)); string(b2) != string(b) {
		t.Fatal("a cswap switch changed the leased active file")
	}
	// with no cswap (a devbox), a login it has no lease of still fails
	none := SwitchWithLeases(dir, func(context.Context, string, string) (int, error) { return 0, errors.New("cswap: not installed") })
	if _, err := none(t.Context(), "claude", "nobody@example.com"); err == nil {
		t.Fatal("switched to an unleased login with no cswap")
	}
	if slot, err := none(t.Context(), "claude", "Grace@Example.com"); err != nil || slot != 2 {
		t.Fatalf("leased login, any case: %d %v", slot, err)
	}
}

func leasedDir(t *testing.T) devboxsecrets.Dir {
	t.Helper()
	d := devboxsecrets.Dir{Path: t.TempDir()}
	if _, err := d.Apply([]devboxsecrets.Lease{
		{Provider: "claude", Login: "first@example.com", Slot: 1, File: []byte(`{"claudeAiOauth":{"accessToken":"a1"}}`)},
		{Provider: "claude", Login: "second@example.com", Slot: 2, File: []byte(`{"claudeAiOauth":{"accessToken":"a2"}}`)},
		{Provider: "codex", Login: "first@example.com", File: []byte(`{"tokens":{"access_token":"c1"}}`)},
		{Provider: "codex", Login: "second@example.com", File: []byte(`{"tokens":{"access_token":"c2"}}`)},
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	return d
}

// A spawn's login becomes pointers in the agent's env: Claude's credential directory
// (CLAUDE_SECURESTORAGE_CONFIG_DIR, so ~/.claude stays shared), Codex's home (CODEX_HOME, even
// for one Codex login: ~/.codex/auth.json is the host's own grant), agy's HOME, and the login's
// name. A leased login whose lease is gone refuses the spawn rather than falling back to another
// account; a login the host does not lease is its own sign-in, as before.
func TestLoginEnv(t *testing.T) {
	t.Parallel()
	d := leasedDir(t)
	env, err := LoginEnv(&d, "claude", "Second@Example.com")
	if err != nil {
		t.Fatal(err)
	}
	if env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] != filepath.Join(d.Path, "claude", "second@example.com") ||
		env["INTELLIGENCE_LOGIN"] != "claude:second@example.com" || env["INTELLIGENCE_CREDENTIALS_DIR"] != env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] {
		t.Fatalf("claude env %v", env)
	}
	env, err = LoginEnv(&d, "codex", "first@example.com")
	if err != nil || env["CODEX_HOME"] != filepath.Join(d.Path, "codex", "first@example.com") {
		t.Fatalf("codex env %v %v", env, err)
	}
	// the host's own login (a cswap slot, ~/.codex's), not leased here: no pointers, as before
	if env, err := LoginEnv(&d, "claude", "own@example.com"); err != nil || len(env) != 1 || env["INTELLIGENCE_LOGIN"] != "claude:own@example.com" {
		t.Fatalf("own login: %v %v", env, err)
	}
	// a leased login whose file is gone refuses the spawn, naming it
	_ = os.Remove(filepath.Join(d.Path, "claude", "first@example.com", ".credentials.json"))
	if _, err := LoginEnv(&d, "claude", "first@example.com"); err == nil || !strings.Contains(err.Error(), "first@example.com") {
		t.Fatalf("lease gone: %v", err)
	}
	// no login, or no lease directory at all: nothing changes
	if env, err := LoginEnv(&d, "claude", ""); err != nil || len(env) != 0 {
		t.Fatalf("no login: %v %v", env, err)
	}
	if env, err := LoginEnv(nil, "claude", "first@example.com"); err != nil || env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] != "" {
		t.Fatalf("no lease dir: %v %v", env, err)
	}
	// one Codex login on a long-lived host: its own CODEX_HOME, never ~/.codex's grant
	one := devboxsecrets.Dir{Path: t.TempDir()}
	_, _ = one.Apply([]devboxsecrets.Lease{{Provider: "codex", Login: "first@example.com", File: []byte(`{}`)}}, time.Now())
	if env, err := LoginEnv(&one, "codex", "first@example.com"); err != nil || env["CODEX_HOME"] != filepath.Join(one.Path, "codex", "first@example.com") {
		t.Fatalf("one codex login: %v %v", env, err)
	}
}

// Two Antigravity logins on one devbox each start agy with their own HOME, whose
// .gemini/antigravity-cli holds that login's lease.
func TestLoginEnvAntigravityHomes(t *testing.T) {
	t.Parallel()
	d := devboxsecrets.Dir{Path: t.TempDir(), Home: t.TempDir()}
	if _, err := d.Apply([]devboxsecrets.Lease{
		{Provider: "antigravity", Login: "first@example.com", File: []byte(`{"access_token":"g1"}`)},
		{Provider: "antigravity", Login: "second@example.com", File: []byte(`{"access_token":"g2"}`)},
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	homes := map[string]bool{}
	for _, login := range []string{"first@example.com", "second@example.com"} {
		env, err := LoginEnv(&d, "antigravity", login)
		if err != nil {
			t.Fatal(err)
		}
		home := env["HOME"]
		if home != filepath.Join(d.Path, "agy", login, "home") || env["INTELLIGENCE_CREDENTIALS_DIR"] != filepath.Join(home, ".gemini", "antigravity-cli") {
			t.Fatalf("%s env %v", login, env)
		}
		b, err := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token"))
		if err != nil || !strings.Contains(string(b), map[string]string{"first@example.com": "g1", "second@example.com": "g2"}[login]) {
			t.Fatalf("%s token %s %v", login, b, err)
		}
		homes[home] = true
	}
	if len(homes) != 2 {
		t.Fatalf("homes %v", homes)
	}
}

// create_agent with a login starts the agent with its login's pointers in Paseo's env.
func TestCreateAgentPassesTheLoginsDir(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	dir := leasedDir(t)
	w := &Watcher{
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: tok, ClientID: "test"})
		},
		RetryEvery: 50 * time.Millisecond, TurnPoll: 20 * time.Millisecond, Credentials: &dir,
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	raw, _ := json.Marshal(CreateAgentArgs{Cwd: t.TempDir(), Provider: "claude", Login: "first@example.com"})
	if _, err := execute(t, w, CreateAgentKind, string(raw)); err != nil {
		t.Fatal(err)
	}
	reqs := d.Requests("agent.create.request")
	env, _ := reqs[len(reqs)-1]["env"].(map[string]any)
	if env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] != filepath.Join(dir.Path, "claude", "first@example.com") {
		t.Fatalf("env %v", env)
	}
	// the host's own login (not leased): no pointers, as before this host leased anything
	raw, _ = json.Marshal(CreateAgentArgs{Cwd: t.TempDir(), Provider: "claude", Login: "own@example.com"})
	if _, err := execute(t, w, CreateAgentKind, string(raw)); err != nil {
		t.Fatal(err)
	}
	reqs = d.Requests("agent.create.request")
	if env, _ := reqs[len(reqs)-1]["env"].(map[string]any); env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] != nil || env["INTELLIGENCE_LOGIN"] != "claude:own@example.com" {
		t.Fatalf("own login env %v", env)
	}
	// a leased login whose lease is gone: refused, never run on another account
	_ = os.Remove(filepath.Join(dir.Path, "claude", "second@example.com", ".credentials.json"))
	raw, _ = json.Marshal(CreateAgentArgs{Cwd: t.TempDir(), Provider: "claude", Login: "second@example.com"})
	if _, err := execute(t, w, CreateAgentKind, string(raw)); err == nil {
		t.Fatal("started an agent on a leased login with no lease file")
	}
}

// A PDW token in the bundle lands in RAM and ~/.config/pdw/config.json points at it, so the pdw
// CLI (and every agent) is signed in; a host with its own pdw login keeps it.
func TestLeaseSyncLinksPDWConfig(t *testing.T) {
	t.Parallel()
	dir := devboxsecrets.Dir{Path: t.TempDir()}
	home := t.TempDir()
	bundle := LeaseBundle{PDW: &devboxsecrets.PDWCredentials{BaseURL: "https://pdw.example.com", ClientName: "box", Token: "pdw_t_s", TokenID: "t"}}
	s := &LeaseSync{Dir: dir, FetchBundle: func(context.Context) (LeaseBundle, error) { return bundle, nil }, PDWHome: home, Logf: t.Logf}
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".config", "pdw", "config.json")
	if target, err := os.Readlink(link); err != nil || target != dir.PDWConfigPath() {
		t.Fatalf("config.json -> %q, %v", target, err)
	}
	if b, err := os.ReadFile(link); err != nil || !strings.Contains(string(b), "pdw_t_s") {
		t.Fatalf("through the link: %s %v", b, err)
	}
	// again: nothing to do
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	// a host's own login (a regular file) is never replaced
	own := t.TempDir()
	ownCfg := filepath.Join(own, ".config", "pdw", "config.json")
	if err := os.MkdirAll(filepath.Dir(ownCfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownCfg, []byte(`{"token":"own"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.PDWHome = own
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(ownCfg); string(b) != `{"token":"own"}` {
		t.Fatalf("the host's own login was replaced: %s", b)
	}
}

func TestFetchLeaseBundleReadsPDW(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"leases": []any{},
			"pdw": map[string]any{"basePath": "/api/host-pdw", "clientName": "box", "token": "pdw_t_s", "tokenId": "t", "expiresAt": "2026-12-05T01:00:00Z"}})
	}))
	defer srv.Close()
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("hk_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := FetchLeaseBundle(srv.Client(), srv.URL, &Keys{File: keyFile, Server: srv.URL, Host: "devbox-1"}, nil, nil)(t.Context())
	if err != nil || b.PDW == nil || b.PDW.Token != "pdw_t_s" || b.PDW.ClientName != "box" || b.PDW.ExpiresAt.IsZero() {
		t.Fatalf("bundle %+v %v", b.PDW, err)
	}
	if b.PDW.BaseURL != srv.URL+"/api/host-pdw" {
		t.Fatalf("PDW goes to %s, want the server this host syncs with", b.PDW.BaseURL)
	}
}

func TestLeaseSyncTriggersAntigravityRotationCallbackOnlyOnRotation(t *testing.T) {
	t.Parallel()
	dir := devboxsecrets.Dir{Path: t.TempDir()}
	var leases []devboxsecrets.Lease
	rotations := 0
	s := &LeaseSync{
		Dir: dir,
		Fetch: func(context.Context) ([]devboxsecrets.Lease, error) {
			return leases, nil
		},
		OnAntigravityRotated: func(context.Context) {
			rotations++
		},
		Logf: t.Logf,
	}

	// Initial write of Antigravity lease is not a rotation.
	leases = []devboxsecrets.Lease{
		{Provider: "antigravity", Login: "a@example.com", File: []byte(`{"access_token":"tok-1"}`)},
	}
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rotations != 0 {
		t.Fatalf("after initial write: rotations=%d, want 0", rotations)
	}

	// Identical sync is not a rotation.
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rotations != 0 {
		t.Fatalf("after unchanged sync: rotations=%d, want 0", rotations)
	}

	// Token refresh on Antigravity triggers rotation callback.
	leases = []devboxsecrets.Lease{
		{Provider: "antigravity", Login: "a@example.com", File: []byte(`{"access_token":"tok-2"}`)},
	}
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rotations != 1 {
		t.Fatalf("after agy token refresh: rotations=%d, want 1", rotations)
	}

	// Updating only a Claude lease does not trigger Antigravity rotation.
	leases = []devboxsecrets.Lease{
		{Provider: "antigravity", Login: "a@example.com", File: []byte(`{"access_token":"tok-2"}`)},
		{Provider: "claude", Login: "c@example.com", Slot: 1, File: []byte(`{"access_token":"c-1"}`)},
	}
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rotations != 1 {
		t.Fatalf("after claude-only change: rotations=%d, want 1", rotations)
	}

	// Adding a second Antigravity login is not a rotation of an existing login.
	leases = []devboxsecrets.Lease{
		{Provider: "antigravity", Login: "a@example.com", File: []byte(`{"access_token":"tok-2"}`)},
		{Provider: "antigravity", Login: "b@example.com", File: []byte(`{"access_token":"tok-b1"}`)},
		{Provider: "claude", Login: "c@example.com", Slot: 1, File: []byte(`{"access_token":"c-1"}`)},
	}
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rotations != 1 {
		t.Fatalf("after adding second agy login: rotations=%d, want 1", rotations)
	}

	// Rotating the second Antigravity login (which is not the legacy top-level file) triggers rotation.
	leases = []devboxsecrets.Lease{
		{Provider: "antigravity", Login: "a@example.com", File: []byte(`{"access_token":"tok-2"}`)},
		{Provider: "antigravity", Login: "b@example.com", File: []byte(`{"access_token":"tok-b2"}`)},
		{Provider: "claude", Login: "c@example.com", Slot: 1, File: []byte(`{"access_token":"c-1"}`)},
	}
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rotations != 2 {
		t.Fatalf("after second agy login refresh: rotations=%d, want 2", rotations)
	}
}
