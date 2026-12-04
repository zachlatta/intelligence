package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// seen is what the fake server received from the agent socket.
type seen struct {
	mu   sync.Mutex
	reqs []*http.Request
	body []string
}

func (s *seen) handler(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.reqs = append(s.reqs, r.Clone(context.Background()))
	s.body = append(s.body, string(b))
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"message":"ok from server"}`)
}

func (s *seen) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reqs)
}

func (s *seen) last() (*http.Request, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reqs[len(s.reqs)-1], s.body[len(s.body)-1]
}

func unixClient(sock string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
}

func post(t *testing.T, c *http.Client, path string, header map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://agent.sock"+path, strings.NewReader(`{"verb":"status"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The agent socket forwards a session's grimm, workflow-run and secret routes to the server with
// the host key added host-side and the session named, and refuses every other route without
// reaching the server.
func TestAgentProxyForwardsOnlyTheSessionsRoutes(t *testing.T) {
	t.Parallel()
	var s seen
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()
	sid := "11111111-2222-3333-4444-555555555555"
	p := &AgentProxy{SessionID: sid, Server: srv.URL + "/", Key: func() (string, error) { return "host-secret-key", nil }}
	h := httptest.NewServer(p)
	defer h.Close()
	c := h.Client()
	run := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	for _, path := range []string{
		"/api/grimm/agent",
		"/api/workflow-runs/" + run + "/secrets/fetch",
		"/api/workflow-runs/" + run + "/moves",
		"/api/workflow-runs/" + run + "/suggestions",
		"/api/workflow-runs/" + run + "/answers",
		"/api/workflow-runs/" + run + "/answer-resolution",
	} {
		req, _ := http.NewRequest(http.MethodPost, h.URL+path, strings.NewReader(`{"verb":"status"}`))
		req.Header.Set("Content-Type", "application/json")
		// a caller in the sandbox cannot pick the key or the session
		req.Header.Set("Authorization", "Bearer forged")
		req.Header.Set(SessionHeader, "99999999-2222-3333-4444-555555555555")
		req.Header.Set("X-Paseo-Agent-Id", "agent-7")
		req.Header.Set("Cookie", "intelligence_session=stolen")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "ok from server") {
			t.Fatalf("%s = %d %s, want forwarded", path, resp.StatusCode, b)
		}
		got, body := s.last()
		if got.URL.Path != path || got.Method != http.MethodPost || body != `{"verb":"status"}` {
			t.Fatalf("server got %s %s %q", got.Method, got.URL.Path, body)
		}
		if a := got.Header.Get("Authorization"); a != "Bearer host-secret-key" {
			t.Fatalf("%s Authorization = %q, want the host key added host-side", path, a)
		}
		if v := got.Header.Get(SessionHeader); v != sid {
			t.Fatalf("%s session header = %q, want %q", path, v, sid)
		}
		if v := got.Header.Get("X-Paseo-Agent-Id"); v != "agent-7" {
			t.Fatalf("%s agent header = %q", path, v)
		}
		if v := got.Header.Get("Cookie"); v != "" {
			t.Fatalf("%s forwarded a cookie %q", path, v)
		}
	}
	forwarded := s.count()

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/hosts/host-1/intermittent"},
		{http.MethodPost, "/api/broker/enroll"},
		{http.MethodPost, "/api/workflow-runs/" + run + "/reply"},
		{http.MethodPost, "/api/workflow-runs/" + run + "/secrets"},
		{http.MethodPost, "/api/workflow-runs/not-a-uuid/moves"},
		{http.MethodPost, "/api/workflow-runs/" + run + "/../../hosts/x/secrets/fetch"},
		{http.MethodPost, "/api/workflow-runs/" + run + "%2fsecrets/fetch"},
		{http.MethodPost, "/api/grimm/sessions/" + run + "/run-links/1/approve"},
		{http.MethodGet, "/api/grimm/agent"},
		{http.MethodPost, "/api/sql"},
		{http.MethodPost, "/"},
	} {
		req, _ := http.NewRequest(tc.method, h.URL+tc.path, strings.NewReader(`{}`))
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s = %d %s, want refused", tc.method, tc.path, resp.StatusCode, b)
		}
		var out struct{ Message string }
		if json.Unmarshal(b, &out) != nil || !strings.Contains(out.Message, "agent socket") {
			t.Errorf("%s %s refusal = %s", tc.method, tc.path, b)
		}
	}
	if n := s.count(); n != forwarded {
		t.Fatalf("refused routes reached the server: %d requests, want %d", n, forwarded)
	}

	// no key, no forwarding
	p.Key = func() (string, error) { return "", errors.New("no key") }
	req, _ := http.NewRequest(http.MethodPost, h.URL+"/api/grimm/agent", strings.NewReader(`{}`))
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || s.count() != forwarded {
		t.Fatalf("keyless = %d", resp.StatusCode)
	}
}

// keyedHome is a host home that holds the host key, as `intelligence host` keeps it.
func keyedHome(t *testing.T) (home, keyFile string) {
	t.Helper()
	home = t.TempDir()
	dir := filepath.Join(home, ".config", "intelligence")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile = filepath.Join(dir, "host.key")
	if err := os.WriteFile(keyFile, []byte("host-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, keyFile
}

func dockerRunMounts(args []string) (mounts []string, env []string, network string) {
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "-v":
			mounts = append(mounts, args[i+1])
		case "-e":
			env = append(env, args[i+1])
		case "--network":
			network = args[i+1]
		}
	}
	return mounts, env, network
}

// With HOST_SANDBOX_AGENT_SOCK on, a sandbox sees neither the host key nor the whole lease
// directory: it mounts its agent socket at /run/intelligence, only its own login's directory
// read-only, and runs on a bridge network.
func TestCreateWithAgentSockHidesTheHostKey(t *testing.T) {
	t.Parallel()
	home, keyFile := keyedHome(t)
	leases := t.TempDir()
	loginDir := filepath.Join(leases, "claude-a")
	other := filepath.Join(leases, "claude-b")
	for _, d := range []string{loginDir, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var s seen
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()

	var runArgs []string
	r := &fakeRunner{runFunc: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "inspect":
			return nil, errors.New("No such object")
		case "run":
			runArgs = append([]string(nil), args...)
			return []byte("cafe\n"), nil
		}
		return nil, nil
	}}
	// a short state dir: a Unix socket path is at most 107 bytes
	stateDir, err := os.MkdirTemp("", "sbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	m := &Manager{StateDir: stateDir, HomeDir: home, Runner: r, CredentialsDir: leases,
		AgentSock: true, Server: srv.URL, KeyFile: keyFile,
		LoginDir: func(provider, login string) (string, error) {
			if provider == "claude" && login == "a@example.com" {
				return loginDir, nil
			}
			return "", errors.New("not leased")
		}}
	t.Cleanup(m.Close)
	workDir := t.TempDir()
	sid := "11111111-2222-3333-4444-555555555555"
	meta, err := m.Create(context.Background(), CreateOpts{SessionID: sid, WorkDir: workDir, Login: "claude:a@example.com"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	mounts, env, network := dockerRunMounts(runArgs)
	if network != "bridge" {
		t.Fatalf("network = %q, want bridge", network)
	}
	keyDir := filepath.Dir(keyFile)
	for _, mnt := range mounts {
		src := strings.SplitN(mnt, ":", 2)[0]
		if isSubpath(src, keyDir) || isSubpath(src, keyFile) {
			t.Fatalf("mount %q exposes the host key", mnt)
		}
		if src == leases {
			t.Fatalf("mount %q exposes every leased login", mnt)
		}
		if isSubpath(src, other) {
			t.Fatalf("mount %q exposes another login", mnt)
		}
	}
	for _, kv := range env {
		if strings.Contains(kv, "host-secret-key") {
			t.Fatalf("env %q carries the host key", kv)
		}
	}
	if !containsArg(mounts, loginDir+":"+loginDir+":ro") {
		t.Fatalf("mounts %v: want the login's own directory read-only", mounts)
	}
	sockDir := filepath.Join(stateDir, sid, "agent")
	if !containsArg(mounts, sockDir+":/run/intelligence:rw") {
		t.Fatalf("mounts %v: want the agent socket directory at /run/intelligence", mounts)
	}
	if !containsArg(env, AgentSockEnv+"="+AgentSockPath) {
		t.Fatalf("env %v: want %s", env, AgentSockEnv)
	}
	if !meta.AgentSock || meta.CredentialsDir != loginDir {
		t.Fatalf("meta = %+v", meta)
	}

	// the socket is served host-side and adds the key and the session
	c := unixClient(filepath.Join(sockDir, "agent.sock"))
	if code, body := post(t, c, "/api/grimm/agent", map[string]string{"X-Paseo-Agent-Id": "mgr"}); code != http.StatusOK {
		t.Fatalf("grimm via socket = %d %s", code, body)
	}
	got, _ := s.last()
	if got.Header.Get("Authorization") != "Bearer host-secret-key" || got.Header.Get(SessionHeader) != sid {
		t.Fatalf("server got headers %v", got.Header)
	}
	if code, _ := post(t, c, "/api/hosts/host-1/archived", nil); code != http.StatusForbidden || s.count() != 1 {
		t.Fatalf("other route via socket = %d (server saw %d)", code, s.count())
	}

	// a spawn bound to another login cannot run in it
	if err := checkCredentialsMounted(meta, []string{"INTELLIGENCE_CREDENTIALS_DIR=" + filepath.Join(other, ".claude"), "INTELLIGENCE_LOGIN=claude:b@example.com"}); err == nil {
		t.Fatal("another login ran in a sandbox that mounts only its own")
	}
	if err := checkCredentialsMounted(meta, []string{"INTELLIGENCE_CREDENTIALS_DIR=" + filepath.Join(loginDir, ".claude")}); err != nil {
		t.Fatalf("own login: %v", err)
	}

	// a restarted host client serves the socket again; removing the sandbox stops it
	m2 := &Manager{StateDir: stateDir, HomeDir: home, Runner: r, AgentSock: true, Server: srv.URL, KeyFile: keyFile}
	t.Cleanup(m2.Close)
	m.Close()
	if err := m2.ServeAgentSockets(); err != nil {
		t.Fatal(err)
	}
	if code, body := post(t, c, "/api/grimm/agent", nil); code != http.StatusOK {
		t.Fatalf("after restart = %d %s", code, body)
	}
	if err := m2.Remove(context.Background(), RemoveOpts{SessionID: sid}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sockDir, "agent.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket after remove: %v", err)
	}
}

// With the flag off a sandbox is made as before: host network, the host's intelligence config and
// the whole lease directory.
func TestCreateWithoutAgentSockIsUnchanged(t *testing.T) {
	t.Parallel()
	home, keyFile := keyedHome(t)
	leases := t.TempDir()
	var runArgs []string
	r := &fakeRunner{runFunc: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "inspect":
			return nil, errors.New("No such object")
		case "run":
			runArgs = append([]string(nil), args...)
			return []byte("cafe\n"), nil
		}
		return nil, nil
	}}
	m := &Manager{StateDir: t.TempDir(), HomeDir: home, Runner: r, CredentialsDir: leases, KeyFile: keyFile}
	meta, err := m.Create(context.Background(), CreateOpts{SessionID: "abc", WorkDir: t.TempDir(), Login: "claude:a@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	mounts, env, network := dockerRunMounts(runArgs)
	keyDir := filepath.Dir(keyFile)
	if network != "host" || !containsArg(mounts, keyDir+":"+keyDir+":ro") || !containsArg(mounts, leases+":"+leases+":rw") {
		t.Fatalf("network %q mounts %v", network, mounts)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, AgentSockEnv+"=") {
			t.Fatalf("env %q with the flag off", kv)
		}
	}
	if meta.AgentSock || meta.CredentialsDir != leases {
		t.Fatalf("meta = %+v", meta)
	}
}

func containsArg(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
