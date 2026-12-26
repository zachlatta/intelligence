package runner

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// sockRig is a run directory whose agent socket forwards to a server answering every request.
func sockRig(t *testing.T) (m *Manager, newRun func(container string) *run, sock string) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get(ContainerHeader))
	}))
	t.Cleanup(upstream.Close)
	dir, err := os.MkdirTemp("", "ir") // short: a Unix socket's path is at most 107 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Mkdir(filepath.Join(dir, "io"), 0o700); err != nil {
		t.Fatal(err)
	}
	m = &Manager{cfg: HostConfig{Server: upstream.URL, Key: func() (string, error) { return "hk_test", nil }, Client: upstream.Client()}}
	newRun = func(container string) *run {
		r := &run{dir: dir, st: state{RunID: startRun, Container: container}}
		r.setRoot(rootCredential{Token: "irt_test"})
		t.Cleanup(func() { m.stopRun(r) })
		return r
	}
	return m, newRun, filepath.Join(dir, "io", AgentSockName)
}

// sockAnswers is the container whose agent socket answers at sock.
func sockAnswers(t *testing.T, sock string) string {
	t.Helper()
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://agent/api/workflow-runs/"+startRun+"/"+scheduleEndAction, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("the agent socket does not answer: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the agent socket answered %d %q (%v)", resp.StatusCode, b, err)
	}
	return string(b)
}

// An older generation's agent socket that closes only after the newer one is bound (its server may
// not have been serving yet when it was closed) leaves the newer one's in place, answering.
func TestALateCloseOfAnOlderGenerationKeepsTheNewAgentSocket(t *testing.T) {
	t.Parallel()
	m, newRun, sock := sockRig(t)
	older, newer := newRun("older"), newRun("newer")
	if err := m.serveAgentSock(older); err != nil {
		t.Fatal(err)
	}
	if got := sockAnswers(t, sock); got != "older" { // so its server is serving: closing it closes its listener
		t.Fatalf("answered by %q, want the older generation", got)
	}
	if err := m.serveAgentSock(newer); err != nil {
		t.Fatal(err)
	}
	m.stopRun(older)
	if got := sockAnswers(t, sock); got != "newer" {
		t.Fatalf("answered by %q, want the newer generation", got)
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("agent socket: %v (%v), want mode 0600", fi, err)
	}
	if left, err := filepath.Glob(filepath.Join(newer.dir, "*")); err != nil || len(left) != 1 {
		t.Fatalf("the run's directory has %v (%v), want only io", left, err)
	}
}

// Stopping a run closes its agent socket even when its server had not begun to serve, so a quick
// restart always ends with the last generation's socket.
func TestQuickRestartsKeepTheLastAgentSocket(t *testing.T) {
	t.Parallel()
	m, newRun, sock := sockRig(t)
	for range 200 {
		r := newRun("quick")
		if err := m.serveAgentSock(r); err != nil {
			t.Fatal(err)
		}
		m.stopRun(r)
		// Asked of the listener, not by dialing: a process another test is forking can hold a copy of
		// the closed socket for a moment.
		if err := r.sock.l.(*net.UnixListener).SetDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("a stopped run's agent socket is still open (%v)", err)
		}
	}
	if err := m.serveAgentSock(newRun("last")); err != nil {
		t.Fatal(err)
	}
	if got := sockAnswers(t, sock); got != "last" {
		t.Fatalf("answered by %q, want the last generation", got)
	}
}
