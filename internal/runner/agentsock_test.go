package runner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The agent socket adds the host key (and, for git-credential, the run credential) host-side, so
// it must forward only git-credential and this run's own workflow routes, as POSTs, and refuse
// everything else before it reaches the server.
func TestAgentSocketForwardsOnlyThisRunsRoutes(t *testing.T) {
	const (
		runID   = "11111111-2222-3333-4444-555555555555"
		other   = "99999999-2222-3333-4444-555555555555"
		hostKey = "host-key"
		root    = "irt_rootcredentialxxxxxxxxxxxx"
	)
	type hit struct {
		path, auth, runToken, agent string
		body                        map[string]string
	}
	var mu sync.Mutex
	var hits []hit
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		hits = append(hits, hit{path: r.URL.Path, auth: r.Header.Get("Authorization"), runToken: r.Header.Get(runTokenHeader),
			agent: r.Header.Get("X-Paseo-Agent-Id"), body: body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(upstream.Close)
	m := &Manager{cfg: HostConfig{Server: upstream.URL, Key: func() (string, error) { return hostKey, nil }, Client: upstream.Client()}}
	r := &run{st: state{RunID: runID, Container: "ir-111111112222-g0"}}
	r.setRoot(rootCredential{Token: root})
	sock := httptest.NewServer(agentProxy{m: m, r: r})
	t.Cleanup(sock.Close)

	send := func(method, target, body string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, sock.URL+target, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Paseo-Agent-Id", "agent-1")
		resp, err := sock.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	for _, c := range []struct{ method, target string }{
		{http.MethodPost, "/api/workflow-runs/" + other + "/moves"},
		{http.MethodGet, "/api/workflow-runs/" + runID + "/moves"},
		{http.MethodPost, "/api/workflow-runs/" + runID + "/moves?x=1"},
		{http.MethodPost, "/api/workflow-runs/" + runID + "/../" + other + "/moves"},
		{http.MethodPost, "/api/workflow-runs/" + runID + "/cancel"},
		{http.MethodPost, "/api/hosts/agents"},
		{http.MethodPost, "/api/v2/run-credentials/gateway-tokens"},
		{http.MethodPost, GrimmAgentRoute}, // a workflow run's agents are no Grimm session's
		{http.MethodGet, GrimmAgentRoute},
	} {
		if code := send(c.method, c.target, `{}`); code != http.StatusForbidden {
			t.Errorf("%s %s: %d, want 403", c.method, c.target, code)
		}
	}
	if code := send(http.MethodPost, gitCredentialRoute, `{"host":"github.com","path":"a/b","container_id":"ir-other"}`); code != http.StatusBadRequest {
		t.Errorf("git-credential with a container id of its own: %d, want 400", code)
	}
	if len(hits) != 0 {
		t.Fatalf("refused requests reached the server: %+v", hits)
	}

	if code := send(http.MethodPost, "/api/workflow-runs/"+runID+"/moves", `{"move":"next"}`); code != http.StatusOK {
		t.Fatalf("this run's move: %d", code)
	}
	if code := send(http.MethodPost, gitCredentialRoute, `{"host":"github.com","path":"acme/app.git"}`); code != http.StatusOK {
		t.Fatalf("git-credential: %d", code)
	}
	if len(hits) != 2 {
		t.Fatalf("%d requests reached the server, want 2", len(hits))
	}
	mv, gc := hits[0], hits[1]
	if mv.path != "/api/workflow-runs/"+runID+"/moves" || mv.auth != "Bearer "+hostKey || mv.runToken != "" || mv.agent != "agent-1" {
		t.Fatalf("the move was forwarded as %+v", mv)
	}
	if gc.path != "/api/v2/run-credentials/git-credential" || gc.auth != "Bearer "+hostKey || gc.runToken != root ||
		gc.body["container_id"] != r.st.Container || gc.body["path"] != "acme/app.git" {
		t.Fatalf("git-credential was forwarded as %+v", gc)
	}
}

// A Grimm session's container is keyed by the session's id but is no workflow run: its socket
// forwards git-credential and its agents' `intelligence grimm` calls (naming the session, so the
// server serves only its own agents), and refuses even the workflow-run routes of its own id.
func TestASessionsAgentSocketForwardsGitCredentialAndGrimm(t *testing.T) {
	const sessionID = "11111111-2222-3333-4444-555555555555"
	var mu sync.Mutex
	var paths []string
	var grimm http.Header
	var grimmBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		if r.URL.Path == GrimmAgentRoute {
			b, _ := io.ReadAll(r.Body)
			grimm, grimmBody = r.Header.Clone(), string(b)
		}
		mu.Unlock()
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(upstream.Close)
	m := &Manager{cfg: HostConfig{Server: upstream.URL, Key: func() (string, error) { return "host-key", nil }, Client: upstream.Client()}}
	r := &run{st: state{RunID: sessionID, Container: "ir-111111112222-g0", Session: true}}
	r.setRoot(rootCredential{Token: "irt_rootcredentialxxxxxxxxxxxx"})
	sock := httptest.NewServer(agentProxy{m: m, r: r})
	t.Cleanup(sock.Close)
	post := func(target, body string) int {
		t.Helper()
		resp, err := sock.Client().Post(sock.URL+target, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for _, route := range []string{"moves", "suggestions", "answers", "secrets/fetch"} {
		if code := post("/api/workflow-runs/"+sessionID+"/"+route, `{}`); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", route, code)
		}
	}
	if len(paths) != 0 {
		t.Fatalf("refused requests reached the server: %v", paths)
	}
	if code := post(gitCredentialRoute, `{"host":"github.com","path":"acme/app.git"}`); code != http.StatusOK {
		t.Fatalf("git-credential: %d", code)
	}
	if len(paths) != 1 || paths[0] != "/api/v2/run-credentials/git-credential" {
		t.Fatalf("forwarded %v", paths)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, sock.URL+GrimmAgentRoute, strings.NewReader(`{"verb":"roster"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Paseo-Agent-Id", "cmgr")
	req.Header.Set(SessionHeader, "someone-elses-session") // the caller cannot name another session
	resp, err := sock.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grimm: %d", resp.StatusCode)
	}
	if len(paths) != 2 || paths[1] != GrimmAgentRoute || grimmBody != `{"verb":"roster"}` {
		t.Fatalf("forwarded %v with %q", paths, grimmBody)
	}
	if grimm.Get("Authorization") != "Bearer host-key" || grimm.Get("X-Paseo-Agent-Id") != "cmgr" || grimm.Get(SessionHeader) != sessionID ||
		grimm.Get(runTokenHeader) != "" {
		t.Fatalf("grimm forwarded with %v", grimm)
	}
}

// SessionRuns lists only the Grimm session containers, whose agents the host reports.
func TestSessionRunsListsOnlySessionContainers(t *testing.T) {
	const wf, a, b = "11111111-2222-3333-4444-555555555555", "22222222-2222-3333-4444-555555555555", "33333333-2222-3333-4444-555555555555"
	m := &Manager{runs: map[string]*run{
		wf: {st: state{RunID: wf}},
		b:  {st: state{RunID: b, Session: true}},
		a:  {st: state{RunID: a, Session: true}},
	}}
	if got := m.SessionRuns(); len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("SessionRuns = %v", got)
	}
}

// headEngine answers `intelligence runner head` with a fixed commit.
type headEngine struct {
	Engine
	head string
	mu   sync.Mutex
	argv [][]string
}

func (e *headEngine) Exec(_ context.Context, _, _, _ string, argv []string) (ExecResult, error) {
	e.mu.Lock()
	e.argv = append(e.argv, argv)
	e.mu.Unlock()
	return ExecResult{Output: e.head + "\n"}, nil
}

// A move that changes step or records a review reaches the server with the run's HEAD as the host
// reads it, never as the agent says: an agent's own X-Intelligence-Runner-* headers are dropped.
// Other moves and routes carry none.
func TestAgentSocketStampsHeadOnGateMoves(t *testing.T) {
	const runID = "11111111-2222-3333-4444-555555555555"
	head := strings.Repeat("ab", 20)
	type hit struct{ move, head, agents string }
	var mu sync.Mutex
	var hits []hit
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		hits = append(hits, hit{body["move"], r.Header.Get(HeadHeader), r.Header.Get(AgentsHeader)})
		mu.Unlock()
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(upstream.Close)
	eng := &headEngine{head: head}
	m := &Manager{cfg: HostConfig{Server: upstream.URL, Key: func() (string, error) { return "host-key", nil }, Client: upstream.Client(), Engine: eng}}
	r := &run{st: state{RunID: runID, Container: "ir-111111112222-g0", Repo: "https://github.com/acme/app"}}
	sock := httptest.NewServer(agentProxy{m: m, r: r})
	t.Cleanup(sock.Close)
	for _, mv := range []string{"next", "review", "status"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, sock.URL+"/api/workflow-runs/"+runID+"/moves",
			strings.NewReader(`{"move":"`+mv+`"}`))
		req.Header.Set(HeadHeader, strings.Repeat("0", 40))
		req.Header.Set(AgentsHeader, EncodeRunAgents([]RunAgent{{ID: "forged"}}))
		resp, err := sock.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if len(hits) != 3 {
		t.Fatalf("hits %+v", hits)
	}
	for _, h := range hits[:2] {
		if h.head != head || h.agents != "" {
			t.Errorf("%s reached the server with head %q agents %q", h.move, h.head, h.agents)
		}
	}
	if hits[2].head != "" || hits[2].agents != "" {
		t.Errorf("status carried %+v", hits[2])
	}
	if len(eng.argv) != 2 || strings.Join(eng.argv[0], " ") != "intelligence runner head" {
		t.Errorf("ran %v", eng.argv)
	}

	agents, ok := DecodeRunAgents(EncodeRunAgents([]RunAgent{{ID: "a", Parent: "o"}}))
	if !ok || len(agents) != 1 || agents[0].Parent != "o" {
		t.Errorf("round trip %+v %v", agents, ok)
	}
	for _, bad := range []string{"", "!!", EncodeRunAgents([]RunAgent{{ID: ""}})} {
		if _, ok := DecodeRunAgents(bad); ok {
			t.Errorf("decoded %q", bad)
		}
	}
}
