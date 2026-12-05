package runner

import (
	"bytes"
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
)

// gitCredentialRoute is the agent socket's route for `intelligence git-credential get`
// (gitcredential.Route), forwarded to the server's.
const gitCredentialRoute = "/v2/git-credential"

// runAgentRoute is a server route an agent in the run's container may call through its socket, for
// its own run only: moves, suggestions, answers and secret fetches.
var runAgentRoute = regexp.MustCompile(`^/api/workflow-runs/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/(moves|suggestions|answers|answer-resolution|secrets/fetch)$`)

// agentProxy serves one run container's agent socket. The container never holds the host key or
// its run credential: the proxy adds them host-side, so whatever the container sends is bound to
// this run and this container.
type agentProxy struct {
	m *Manager
	r *run
}

func sockMessage(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg, "error": msg})
}

func (p agentProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.URL.RawPath != "" || path.Clean(r.URL.Path) != r.URL.Path {
		sockMessage(w, http.StatusForbidden, "the run's agent socket serves only its git-credential and workflow-run routes")
		return
	}
	// RunID and Container never change for a run; the credential may be renewed at any time.
	runID, container, root := p.r.st.RunID, p.r.st.Container, p.r.currentRoot()
	var target string
	var body io.Reader
	var withRoot bool
	switch {
	case r.URL.Path == gitCredentialRoute:
		var in struct {
			Host string `json:"host"`
			Path string `json:"path"`
		}
		dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			sockMessage(w, http.StatusBadRequest, "want {\"host\", \"path\"}")
			return
		}
		b, _ := json.Marshal(map[string]string{"container_id": container, "host": in.Host, "path": in.Path})
		target, body, withRoot = "/api/v2/run-credentials/git-credential", bytes.NewReader(b), true
	case p.r.st.Session:
		// A Grimm session's container is no workflow run: it has no run routes to call.
		sockMessage(w, http.StatusForbidden, "a Grimm session's agent socket serves only its git-credential route")
		return
	default:
		m := runAgentRoute.FindStringSubmatch(r.URL.Path)
		if m == nil || m[1] != runID {
			sockMessage(w, http.StatusForbidden, "the run's agent socket serves only its git-credential and this run's workflow routes")
			return
		}
		target, body = r.URL.Path, io.LimitReader(r.Body, 8<<20)
	}
	key, err := p.m.cfg.Key()
	if err != nil || strings.TrimSpace(key) == "" {
		sockMessage(w, http.StatusServiceUnavailable, "the host has no key to reach the server with")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(p.m.cfg.Server, "/")+target, body)
	if err != nil {
		sockMessage(w, http.StatusBadGateway, err.Error())
		return
	}
	for _, h := range []string{"Accept", "X-Paseo-Agent-Id"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(key))
	if withRoot {
		req.Header.Set(runTokenHeader, root)
	}
	// No client timeout: a workflow wait can hold its request open.
	c := &http.Client{Transport: p.m.cfg.Client.Transport}
	resp, err := c.Do(req)
	if err != nil {
		sockMessage(w, http.StatusBadGateway, "the run's agent socket could not reach the server")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// serveAgentSock serves the run's agent socket in its io directory.
func (m *Manager) serveAgentSock(r *run) error {
	sock := filepath.Join(r.dir, "io", AgentSockName)
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("the run's agent socket: %w", err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = l.Close()
		return err
	}
	srv := &http.Server{Handler: agentProxy{m: m, r: r}, ReadHeaderTimeout: 10 * time.Second}
	r.sock = srv
	go func() { _ = srv.Serve(l) }()
	return nil
}
