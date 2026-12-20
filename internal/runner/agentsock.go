package runner

import (
	"bytes"
	"context"
	"encoding/base64"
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

// maxMoveBody bounds a request to a run route through the socket.
const maxMoveBody = 8 << 20

// Headers the agent socket sets on a move that changes step or records a review, for the server's
// gate checks (README, V2 workflow runs, Gate attestations). An agent cannot set them: the socket
// forwards only Accept and X-Paseo-Agent-Id of what it sends.
const (
	HeadHeader   = "X-Intelligence-Runner-Head"   // the run's checkout's HEAD
	AgentsHeader = "X-Intelligence-Runner-Agents" // the run's agents, base64url JSON []RunAgent
)

// RunAgent is one agent in a run's container, as its Paseo daemon has it.
type RunAgent struct {
	ID        string    `json:"id"`
	Parent    string    `json:"parent,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// maxRunAgents bounds the agents a move carries.
const maxRunAgents = 500

// stampedMoves are the moves the socket adds HEAD and the run's agents to.
var stampedMoves = map[string]bool{"next": true, "skip": true, "done": true, "back": true, "review": true, "land": true}

func movesStamped(body []byte) bool {
	var m struct {
		Move string `json:"move"`
	}
	return json.Unmarshal(body, &m) == nil && stampedMoves[m.Move]
}

// EncodeRunAgents encodes at most maxRunAgents of agents, as base64url JSON, for AgentsHeader.
func EncodeRunAgents(agents []RunAgent) string {
	if len(agents) > maxRunAgents {
		agents = agents[:maxRunAgents]
	}
	b, _ := json.Marshal(agents)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeRunAgents reads AgentsHeader's value; ok is false when it is missing or malformed.
func DecodeRunAgents(v string) ([]RunAgent, bool) {
	if v == "" {
		return nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return nil, false
	}
	var out []RunAgent
	if json.Unmarshal(b, &out) != nil || len(out) > maxRunAgents {
		return nil, false
	}
	for _, a := range out {
		if a.ID == "" {
			return nil, false
		}
	}
	return out, true
}

// runnerReport is the run's HEAD (none without a checkout) and its agents, encoded (none when its
// Paseo daemon cannot say), read within a few seconds.
func (m *Manager) runnerReport(ctx context.Context, r *run) (head, agents string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if r.st.Repo != "" && m.cfg.Engine != nil {
		if res, err := m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, WorkDir, []string{"intelligence", "runner", "head"}); err == nil && res.ExitCode == 0 {
			if h := strings.TrimSpace(res.Output); shaRE.MatchString(h) {
				head = h
			}
		}
	}
	if c, err := m.Paseo(ctx, r.st.RunID); err == nil {
		if list, err := c.Agents(ctx); err == nil {
			out := make([]RunAgent, 0, len(list))
			for _, a := range list {
				out = append(out, RunAgent{ID: a.ID, Parent: a.ParentAgentID(), CreatedAt: a.CreatedAt})
			}
			agents = EncodeRunAgents(out)
		}
	}
	return head, agents
}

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
	if r.Method == http.MethodGet && r.URL.Path == SelfHealthRoute && r.URL.RawQuery == "" && r.URL.RawPath == "" {
		p.serverHealth(w, r)
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.URL.RawPath != "" || path.Clean(r.URL.Path) != r.URL.Path {
		sockMessage(w, http.StatusForbidden, "the run's agent socket serves only its git-credential and workflow-run routes")
		return
	}
	// RunID and Container never change for a run; the credential may be renewed at any time.
	runID, container, root := p.r.st.RunID, p.r.st.Container, p.r.currentRoot()
	var target string
	var body io.Reader
	var withRoot, stamp bool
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
	default:
		m := runAgentRoute.FindStringSubmatch(r.URL.Path)
		if m == nil || m[1] != runID {
			sockMessage(w, http.StatusForbidden, "the run's agent socket serves only its git-credential and this run's workflow routes")
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, maxMoveBody+1))
		if err != nil || len(b) > maxMoveBody {
			sockMessage(w, http.StatusRequestEntityTooLarge, "the request is over 8 MiB")
			return
		}
		target, body = r.URL.Path, bytes.NewReader(b)
		if m[2] == "moves" {
			stamp = movesStamped(b)
		}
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
	if stamp {
		// What the run's HEAD and agents are, from the host, never from the agent: the server's gate
		// attestations and reviewer checks rest on them.
		head, agents := p.m.runnerReport(r.Context(), p.r)
		if head != "" {
			req.Header.Set(HeadHeader, head)
		}
		if agents != "" {
			req.Header.Set(AgentsHeader, agents)
		}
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

// serverHealth answers SelfHealthRoute with the /healthz of the server this host reports to (Deploy
// verification of the Intelligence server itself): a fixed GET, with no key, credential, header,
// query or body of the run's, so it reads only what the server's health check shows anyone who
// reaches it: its status and the commit it runs.
func (p agentProxy) serverHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.m.cfg.Server, "/")+"/healthz", nil)
	if err != nil {
		sockMessage(w, http.StatusBadGateway, "the host has no server to ask")
		return
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	c := &http.Client{Transport: p.m.cfg.Client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // the server's own answer, never one elsewhere
	}}
	resp, err := c.Do(req)
	if err != nil {
		sockMessage(w, http.StatusBadGateway, "the run's agent socket could not reach the server")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		sockMessage(w, http.StatusBadGateway, "the server's health check broke off")
		return
	}
	if v := resp.Header.Get("Content-Type"); v != "" {
		w.Header().Set("Content-Type", v)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(b)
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
