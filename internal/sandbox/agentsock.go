package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

const (
	// AgentSockEnv names the agent socket inside a sandbox. The CLIs (intelligence grimm,
	// workflow, secret) prefer it over the host key when it is set.
	AgentSockEnv = "INTELLIGENCE_AGENT_SOCK"
	// AgentSockPath is where a sandbox's agent socket shows inside its container.
	AgentSockPath = "/run/intelligence/agent.sock"
	// SessionHeader names, on a request the agent socket forwards, the Grimm session whose sandbox
	// it came from. The socket sets it host-side (a caller in the sandbox cannot choose it), and the
	// server then serves only that session's agents and linked runs.
	SessionHeader = "X-Intelligence-Sandbox-Session"
	// agentSockDirName is the directory, in the sandbox's state directory, that holds its socket
	// and is mounted at the socket's directory in the container.
	agentSockDirName = "agent"
	// maxAgentBody caps a forwarded request body (the grimm route takes up to about 1 MiB).
	maxAgentBody = 8 << 20
)

// agentRoute is a server route an agent in a sandbox may call through its socket: the grimm agent
// route, and a run's moves, suggestions, answers and secret fetch.
var agentRoute = regexp.MustCompile(`^/api/grimm/agent$|^/api/workflow-runs/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/(moves|suggestions|answers|answer-resolution|secrets/fetch)$`)

// agentHeaders are the only request headers the socket passes on.
var agentHeaders = []string{"Content-Type", "Accept", "X-Paseo-Agent-Id"}

// AgentRouteAllowed reports whether the agent socket forwards method and urlPath.
func AgentRouteAllowed(method, urlPath string) bool {
	return method == http.MethodPost && path.Clean(urlPath) == urlPath && agentRoute.MatchString(urlPath)
}

// AgentProxy serves one sandbox's agent socket: it forwards that session's grimm, workflow-run and
// secret routes to the server with the host key added host-side and the session named in
// SessionHeader, and refuses every other route. The key never enters the sandbox.
type AgentProxy struct {
	SessionID string
	Server    string                 // the server's base URL
	Key       func() (string, error) // the host key, read when a request comes
	Client    *http.Client           // default: no timeout (grimm wait holds a request open)
}

func agentMessage(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

func (p *AgentProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.RawPath != "" || !AgentRouteAllowed(r.Method, r.URL.Path) {
		agentMessage(w, http.StatusForbidden, fmt.Sprintf("the sandbox agent socket refuses %s %s: it serves only this session's grimm, workflow-run and secret routes", r.Method, r.URL.Path))
		return
	}
	key, err := p.Key()
	if err != nil || strings.TrimSpace(key) == "" {
		agentMessage(w, http.StatusServiceUnavailable, "the sandbox agent socket has no host key to reach the server with")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(p.Server, "/")+r.URL.Path, io.LimitReader(r.Body, maxAgentBody))
	if err != nil {
		agentMessage(w, http.StatusBadGateway, "the sandbox agent socket: "+err.Error())
		return
	}
	for _, h := range agentHeaders {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(key))
	req.Header.Set(SessionHeader, p.SessionID)
	c := p.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		agentMessage(w, http.StatusBadGateway, "the sandbox agent socket could not reach the server: "+err.Error())
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// agentSock is a socket the host serves until its sandbox is removed or the host client stops.
type agentSock struct {
	srv  *http.Server
	path string
}

func (m *Manager) agentSockDir(sessionID string) string {
	return filepath.Join(m.stateDir(), sessionID, agentSockDirName)
}

func (m *Manager) hostKey() (string, error) {
	if strings.TrimSpace(m.KeyFile) == "" {
		return "", errors.New("no host key file")
	}
	b, err := os.ReadFile(m.KeyFile)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// serveAgentSock serves sessionID's agent socket on the host, if it is not served already.
func (m *Manager) serveAgentSock(sessionID string) error {
	if strings.TrimSpace(m.Server) == "" {
		return errors.New("sandbox agent socket: no server URL")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.socks[sessionID]; ok {
		return nil
	}
	dir := m.agentSockDir(sessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	sock := filepath.Join(dir, filepath.Base(AgentSockPath))
	if len(sock) > 107 {
		return fmt.Errorf("sandbox agent socket path %s is too long for a Unix socket: set a shorter HOST_SANDBOX_STATE_DIR", sock)
	}
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("sandbox agent socket: %w", err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = l.Close()
		return err
	}
	srv := &http.Server{Handler: &AgentProxy{SessionID: sessionID, Server: m.Server, Key: m.hostKey, Client: m.Client},
		ReadHeaderTimeout: 10 * time.Second}
	if m.socks == nil {
		m.socks = map[string]*agentSock{}
	}
	m.socks[sessionID] = &agentSock{srv: srv, path: sock}
	go func() { _ = srv.Serve(l) }()
	return nil
}

// stopAgentSock stops serving sessionID's agent socket and removes it.
func (m *Manager) stopAgentSock(sessionID string) {
	m.mu.Lock()
	s := m.socks[sessionID]
	delete(m.socks, sessionID)
	m.mu.Unlock()
	if s != nil {
		_ = s.srv.Close()
	}
	_ = os.Remove(filepath.Join(m.agentSockDir(sessionID), filepath.Base(AgentSockPath)))
}

// ServeAgentSockets serves the agent socket of every sandbox on this host made with one: a
// restarted host client picks them up again.
func (m *Manager) ServeAgentSockets() error {
	if !m.AgentSock {
		return nil
	}
	list, err := m.List()
	if err != nil {
		return err
	}
	var errs []error
	for _, meta := range list {
		if meta.AgentSock {
			errs = append(errs, m.serveAgentSock(meta.SessionID))
		}
	}
	return errors.Join(errs...)
}

// Close stops serving every agent socket (the sockets stay until a sandbox is removed, and are
// served again by ServeAgentSockets).
func (m *Manager) Close() {
	m.mu.Lock()
	socks := m.socks
	m.socks = nil
	m.mu.Unlock()
	for _, s := range socks {
		_ = s.srv.Close()
	}
}

// SyncLoginMirrors refreshes every sandbox's login mirror from the leases: a refreshed token
// follows, an ended lease's login is wiped. The host client runs it on a timer.
func (m *Manager) SyncLoginMirrors() error {
	list, err := m.List()
	if err != nil {
		return err
	}
	var errs []error
	for _, meta := range list {
		if meta.LoginMirror != "" && meta.CredentialsDir != "" {
			errs = append(errs, devboxsecrets.Dir{Path: meta.CredentialsDir}.SyncMirror(meta.LoginMirror))
		}
	}
	return errors.Join(errs...)
}
