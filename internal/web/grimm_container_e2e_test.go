package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// A V2 Grimm session's container against a real server: the host creates it keyed by the
// session's id, mints the session's run credential, reports its phases to the session's route and
// serves its Paseo daemon; it keeps no checkpoints; removal revokes the credential and cleans up.
func TestGrimmSessionContainerLifecycle(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(*Config) {})
	publishTestImage(t, d, testImageDigest)
	acct := h.fixture.acct
	key := keyOf(t, h, "host-a")
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	ctx := t.Context()

	root := t.TempDir()
	src, bare := filepath.Join(root, "src"), filepath.Join(root, "app.git")
	e2eGit(t, root, "init", "-q", "-b", "main", src)
	_ = os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644)
	e2eGit(t, src, "add", ".")
	e2eGit(t, src, "commit", "-q", "-m", "first")
	e2eGit(t, root, "clone", "-q", "--bare", src, bare)
	repo := (&url.URL{Scheme: "file", Path: bare}).String()

	var sessionID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO grimm_sessions (account_id, host, repo, title, branch, runtime, pool)
		VALUES ($1, 'host-a', $2, 'Session', 'grimm/s1', 'container', 'default') RETURNING id::text`, acct.ID, repo).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}

	eng := &fakeEngine{t: t, daemon: paseotest.New(t, e2eDaemonToken), specs: map[string]runner.ContainerSpec{},
		stops: map[string]context.CancelFunc{}, dones: map[string]chan struct{}{}, runs: map[string]string{}}
	nw := &fakeNetwork{created: map[string]int{}, removed: map[string]int{}}
	state, err := os.MkdirTemp("", "ir")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	m, err := runner.NewManager(runner.HostConfig{StateDir: state, Server: srv.URL, Key: func() (string, error) { return key, nil },
		Engine: eng, Network: nw, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		GatewayURL: "https://gateway.invalid:8443", GitName: "Grimm", GitEmail: "grimm@example.com", ReadyTimeout: 30 * time.Second,
		Heartbeat: time.Hour, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	spec := runner.CreateSpec{RunID: sessionID, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
		Repo: repo, Branch: "grimm/s1", Providers: []string{"claude"}, CPUs: 2, MemoryMB: 4096, Session: true}

	// The plain run route refuses the session's id: it is no workflow run.
	asRun := spec
	asRun.Session = false
	if _, err := m.Create(ctx, asRun); err == nil {
		t.Fatal("a session's container was created on the run routes")
	}

	res, err := m.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if res.Container != "ir-"+strings.ReplaceAll(sessionID, "-", "")[:12]+"-g0" || res.Head != e2eGit(t, bare, "rev-parse", "main") {
		t.Fatalf("created %+v", res)
	}
	phase := func() string {
		var p string
		if err := d.Owner.QueryRow(ctx, `SELECT phase FROM grimm_session_containers WHERE session_id = $1`, sessionID).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := phase(); p != "ready" {
		t.Fatalf("phase %s", p)
	}
	if got := countRows(t, d, `SELECT count(*) FROM grimm_session_container_events WHERE session_id = $1`, sessionID); got < 2 {
		t.Errorf("%d phase events", got)
	}
	if got := countRows(t, d, `SELECT count(*) FROM run_credentials WHERE grimm_session_id = $1 AND revoked_at IS NULL`, sessionID); got != 1 {
		t.Fatalf("%d live session credentials", got)
	}
	pc, err := m.Paseo(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc.DaemonStatus(ctx); err != nil {
		t.Fatalf("the session's daemon over its socket: %v", err)
	}
	if _, err := m.Checkpoint(ctx, sessionID, "manual", nil); !errors.Is(err, runner.ErrSessionCheckpoint) {
		t.Fatalf("checkpoint of a session: %v", err)
	}

	rm, err := m.Remove(ctx, sessionID, true)
	if err != nil {
		t.Fatal(err)
	}
	if rm.Checkpoint != nil || rm.CheckpointError != "" {
		t.Fatalf("remove %+v: a session collects nothing", rm)
	}
	if p := phase(); p != "removed" {
		t.Fatalf("phase %s after removal", p)
	}
	if got := countRows(t, d, `SELECT count(*) FROM run_credentials WHERE grimm_session_id = $1 AND revoked_at IS NULL`, sessionID); got != 0 {
		t.Fatalf("%d live session credentials after removal", got)
	}
	if got := countRows(t, d, `SELECT count(*) FROM run_containers`); got != 0 {
		t.Errorf("%d run_containers rows for a session", got)
	}
	runDir := filepath.Join(state, strings.ReplaceAll(sessionID, "-", "")[:12])
	if _, err := os.Stat(runDir); !os.IsNotExist(err) || nw.removed[sessionID] == 0 {
		t.Fatal("the session's directory or network is left")
	}
}

// A session's phase report comes only from the host it is placed on, for a container session.
func TestGrimmSessionContainerReportIsRefusedOffItsHost(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(*Config) {})
	publishTestImage(t, d, testImageDigest)
	acct := h.fixture.acct
	keyA, keyB := keyOf(t, h, "host-a"), keyOf(t, h, "host-b")
	var container, paseoSession string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO grimm_sessions (account_id, host, repo, title, branch, runtime)
		VALUES ($1, 'host-a', 'https://github.com/acme/app', 'c', 'grimm/c', 'container') RETURNING id::text`, acct.ID).Scan(&container); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO grimm_sessions (account_id, host, repo, title, branch)
		VALUES ($1, 'host-a', '/w/app', 'p', 'grimm/p') RETURNING id::text`, acct.ID).Scan(&paseoSession); err != nil {
		t.Fatal(err)
	}
	body := `{"container_id":"ir-x-g0","generation":0,"phase":"creating"}`
	for _, c := range []struct {
		key, id string
		want    int
	}{{keyB, container, http.StatusForbidden}, {keyA, paseoSession, http.StatusConflict}, {keyA, container, http.StatusOK}} {
		rec := call(t, anon(h), http.MethodPost, "/api/v2/grimm/sessions/"+c.id+"/container", body, map[string]string{"Authorization": "Bearer " + c.key})
		if rec.Code != c.want {
			t.Errorf("report for %s: %d %s, want %d", c.id, rec.Code, rec.Body.String(), c.want)
		}
	}
}
