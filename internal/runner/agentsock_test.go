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
	if len(argv) > 6 && argv[0] == "git" {
		switch argv[6] {
		case "rev-list":
			return ExecResult{Output: "2\n"}, nil
		case "status": // a tracked edit, a renamed file (two records) and a new file
			return ExecResult{Output: " M report.md\x00R  new.md\x00old.md\x00?? notes.txt\x00"}, nil
		}
	}
	return ExecResult{Output: e.head + "\n"}, nil
}

// A move that changes step or records a review reaches the server with the run's HEAD as the host
// reads it, never as the agent says: an agent's own X-Intelligence-Runner-* headers are dropped.
// Other moves and routes carry none.
func TestAgentSocketStampsHeadOnGateMoves(t *testing.T) {
	const runID = "11111111-2222-3333-4444-555555555555"
	head := strings.Repeat("ab", 20)
	type hit struct{ move, head, agents, ahead, uncommitted string }
	var mu sync.Mutex
	var hits []hit
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		hits = append(hits, hit{body["move"], r.Header.Get(HeadHeader), r.Header.Get(AgentsHeader), r.Header.Get(AheadHeader), r.Header.Get(UncommittedHeader)})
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
		req.Header.Set(AheadHeader, "0") // an agent's claim that nothing needs delivering
		req.Header.Set(UncommittedHeader, "0")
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
		if h.head != head || h.agents != "" || h.ahead != "2" || h.uncommitted != "3" {
			t.Errorf("%s reached the server with head %q agents %q ahead %q uncommitted %q", h.move, h.head, h.agents, h.ahead, h.uncommitted)
		}
	}
	if hits[2].head != "" || hits[2].agents != "" || hits[2].ahead != "" || hits[2].uncommitted != "" {
		t.Errorf("status carried %+v", hits[2])
	}
	// HEAD with the runner; what lies past origin's default branch with git itself, so a container
	// whose mounted runner predates the check answers too.
	if len(eng.argv) != 6 || strings.Join(eng.argv[0], " ") != "intelligence runner head" ||
		strings.Join(eng.argv[1], " ") != "git --no-optional-locks -c core.fsmonitor=false -C app rev-list --count HEAD --not refs/remotes/origin/HEAD" ||
		strings.Join(eng.argv[2], " ") != "git --no-optional-locks -c core.fsmonitor=false -C app status --porcelain=v1 -z --untracked-files=all" {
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

// A checkpoint says what its checkout held past origin's base branch: its bundle (commits HEAD has
// that the base lacks) and its diff (uncommitted changes, ignored files left out).
func TestCheckpointDelivery(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		meta Meta
		want Delivery
	}{
		{Meta{}, Delivery{}},
		{Meta{Bundle: &File{}}, Delivery{Ahead: 1}},
		{Meta{Diff: &File{}}, Delivery{Uncommitted: 1}},
		{Meta{Bundle: &File{}, Diff: &File{}}, Delivery{Ahead: 1, Uncommitted: 1}},
	} {
		if got := deliveryOf(c.meta); got == nil || *got != c.want {
			t.Errorf("%+v: %+v, want %+v", c.meta, got, c.want)
		}
	}
}
