package runner

import (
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

// A Grimm session's container is keyed by the session's id but is no workflow run: its socket
// forwards git-credential and refuses even the workflow-run routes of its own id.
func TestASessionsAgentSocketForwardsOnlyGitCredential(t *testing.T) {
	const sessionID = "11111111-2222-3333-4444-555555555555"
	var mu sync.Mutex
	var paths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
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
}
