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
	if _, err := sw(t.Context(), "claude", "nobody@example.com"); err == nil {
		t.Fatal("switched to an unleased login")
	}
}
