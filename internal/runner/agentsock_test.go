package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func TestRequestRouteSocket(t *testing.T) {
	const path = "/v2/bot-turns/22222222-2222-4222-8222-222222222222/request"
	if !botTurnSockRoute.MatchString(path) || botTurnSockRoute.MatchString(path+"/dismiss") {
		t.Fatal("only the carrier turn route belongs on the socket")
	}
}

func TestProposalRoutePassSocket(t *testing.T) {
	const prefix = "/v2/bot-turns/22222222-2222-4222-8222-222222222222/proposals/abc/"
	if !botTurnSockRoute.MatchString(prefix+"pass") || botTurnSockRoute.MatchString(prefix+"pass/again") {
		t.Fatal("expected only the exact pass route")
	}
}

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
		path, auth, runToken, agent, container string
		body                                   map[string]string
	}
	var mu sync.Mutex
	var hits []hit
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		hits = append(hits, hit{path: r.URL.Path, auth: r.Header.Get("Authorization"), runToken: r.Header.Get(runTokenHeader),
			agent: r.Header.Get("X-Paseo-Agent-Id"), container: r.Header.Get(ContainerHeader), body: body})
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
		{http.MethodPost, "/api/workflow-runs/" + other + "/schedule/end"},
		{http.MethodPost, "/api/workflow-runs/" + runID + "/schedule/delete"},
		{http.MethodDelete, "/api/workflow-schedules/" + other},
		{http.MethodPost, "/api/workflow-schedules/" + other + "/pause"},
		{http.MethodPost, "/api/workflow-schedules"},
		{http.MethodPost, "/api/hosts/agents"},
		{http.MethodPost, "/api/boxes"},
		{http.MethodPost, "/api/boxes/" + runID + "/attach"},
		{http.MethodPost, "/api/boxes/" + runID + "/exec"},
		{http.MethodGet, "/api/boxes/display"},
		{http.MethodPost, "/api/sql"},
		{http.MethodPost, "/api/bot-turns/" + runID + "/sql"},
		{http.MethodPost, "/v2/bot-turns/" + runID + "/sql"},
		{http.MethodPost, "/v2/bot-turns/" + other + "/sql"},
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
	// The end of the run's schedule goes with the run's credential and container; a move does not.
	if code := send(http.MethodPost, "/api/workflow-runs/"+runID+"/schedule/end", `{"scheduleId":"`+other+`"}`); code != http.StatusOK {
		t.Fatalf("schedule end: %d", code)
	}
	if e := hits[2]; e.path != "/api/workflow-runs/"+runID+"/schedule/end" || e.auth != "Bearer "+hostKey || e.runToken != root ||
		e.container != r.st.Container || mv.container != "" {
		t.Fatalf("schedule end was forwarded as %+v", e)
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
		case "log":
			if argv[7] == "-1" {
				return ExecResult{Output: "1700000000\n"}, nil
			}
			return ExecResult{Output: e.head + "\tHEAD@{1700000000}\tcheckout: moving from a to b\n"}, nil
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
	type hit struct{ move, head, agents, ahead, uncommitted, committed, landed string }
	var mu sync.Mutex
	var hits []hit
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		hits = append(hits, hit{body["move"], r.Header.Get(HeadHeader), r.Header.Get(AgentsHeader), r.Header.Get(AheadHeader), r.Header.Get(UncommittedHeader),
			r.Header.Get(CommittedHeader), r.Header.Get(LandedHeader)})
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
		req.Header.Set(AgentsAllHeader, EncodeRunAgentsAll([]RunAgent{{ID: "forged"}}))
		req.Header.Set(AheadHeader, "0") // an agent's claim that nothing needs delivering
		req.Header.Set(UncommittedHeader, "0")
		req.Header.Set(CommittedHeader, "1")
		req.Header.Set(LandedHeader, strings.Repeat("0", 40))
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
		if h.head != head || h.agents != "" || h.ahead != "2" || h.uncommitted != "3" || h.committed != "1700000000" || h.landed != "" {
			t.Errorf("reached the server as %+v", h)
		}
	}
	if hits[2].head != "" || hits[2].agents != "" || hits[2].ahead != "" || hits[2].uncommitted != "" || hits[2].committed != "" || hits[2].landed != "" {
		t.Errorf("status carried %+v", hits[2])
	}
	// HEAD with the runner; what lies past origin's default branch with git itself, so a container
	// whose mounted runner predates the check answers too.
	if len(eng.argv) != 10 || strings.Join(eng.argv[0], " ") != "intelligence runner head" ||
		strings.Join(eng.argv[1], " ") != "git --no-optional-locks -c core.fsmonitor=false -C app rev-list --count HEAD --not refs/remotes/origin/HEAD" ||
		strings.Join(eng.argv[2], " ") != "git --no-optional-locks -c core.fsmonitor=false -C app status --porcelain=v1 -z --untracked-files=all" {
		t.Errorf("ran %v", eng.argv)
	}

	agents, ok := DecodeRunAgents(EncodeRunAgents([]RunAgent{{ID: "a", Parent: "o"}}))
	if !ok || len(agents) != 1 || agents[0].Parent != "o" || agents[0].Archived {
		t.Errorf("legacy round trip %+v %v", agents, ok)
	}
	// Legacy EncodeRunAgents refuses archived entries so an older server never sees them as active.
	if enc := EncodeRunAgents([]RunAgent{{ID: "a", Parent: "o", Archived: true}}); enc != "" {
		t.Errorf("legacy EncodeRunAgents encoded an archived agent: %q", enc)
	}
	allAgents, ok := DecodeRunAgentsAll(EncodeRunAgentsAll([]RunAgent{{ID: "a", Parent: "o"}, {ID: "b", Parent: "o", Archived: true}}))
	if !ok || len(allAgents) != 2 || allAgents[0].Archived || !allAgents[1].Archived {
		t.Errorf("versioned round trip %+v %v", allAgents, ok)
	}
	for _, bad := range []string{
		"",
		"!!",
		EncodeRunAgents([]RunAgent{{ID: ""}}),
		EncodeRunAgents([]RunAgent{{ID: "dup", Parent: "o"}, {ID: "dup", Parent: "other"}}),
		base64.RawURLEncoding.EncodeToString([]byte(`[{"id":"a"}]{}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`[{"id":"` + strings.Repeat("x", 201) + `"}]`)),
		base64.RawURLEncoding.EncodeToString([]byte(`[{"id":"a","archived":true}]`)),
	} {
		if _, ok := DecodeRunAgents(bad); ok {
			t.Errorf("DecodeRunAgents accepted %q", bad)
		}
	}
	for _, badAll := range []string{
		"",
		"!!",
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":2,"agents":[{"id":"a"}]}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"agents":[{"id":"a"}],"extra":true}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"agents":[{"id":"a"}]}{}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"agents":[{"id":"dup"},{"id":"dup"}]}`)),
	} {
		if _, ok := DecodeRunAgentsAll(badAll); ok {
			t.Errorf("DecodeRunAgentsAll accepted %q", badAll)
		}
	}
	// Over-limit inventory must be refused rather than silently truncated.
	over := make([]RunAgent, maxRunAgents+1)
	for i := range over {
		over[i] = RunAgent{ID: fmt.Sprintf("a-%03d", i)}
	}
	if enc := EncodeRunAgents(over); enc != "" {
		t.Errorf("EncodeRunAgents truncated %d agents instead of refusing", len(over))
	}
	if enc := EncodeRunAgentsAll(over); enc != "" {
		t.Errorf("EncodeRunAgentsAll truncated %d agents instead of refusing", len(over))
	}
	rawOver, _ := json.Marshal(over)
	if _, ok := DecodeRunAgents(base64.RawURLEncoding.EncodeToString(rawOver)); ok {
		t.Errorf("DecodeRunAgents accepted %d agents (> %d)", len(over), maxRunAgents)
	}
	rawOverAll, _ := json.Marshal(RunAgentsInventory{V: RunAgentsInventoryVersion, Agents: over})
	if _, ok := DecodeRunAgentsAll(base64.RawURLEncoding.EncodeToString(rawOverAll)); ok {
		t.Errorf("DecodeRunAgentsAll accepted %d agents (> %d)", len(over), maxRunAgents)
	}

	// Cross-header consistency & both rollout directions:
	visOnly := EncodeRunAgents([]RunAgent{{ID: "orch"}, {ID: "rev-live", Parent: "orch"}})
	fullInv := EncodeRunAgentsAll([]RunAgent{
		{ID: "orch"},
		{ID: "rev-live", Parent: "orch"},
		{ID: "rev-retired", Parent: "orch", Archived: true},
	})
	// New runner -> new server (both headers consistent): succeeds with full live+archived list.
	if got, ok := DecodeRunnerAgentHeaders([]string{visOnly}, []string{fullInv}); !ok || len(got) != 3 {
		t.Fatalf("consistent headers = %+v (ok=%v), want 3", got, ok)
	}
	// Old runner -> new server (legacy header only): succeeds with visible list.
	if got, ok := DecodeRunnerAgentHeaders([]string{visOnly}, nil); !ok || len(got) != 2 {
		t.Fatalf("old runner headers = %+v (ok=%v), want 2", got, ok)
	}
	// New runner -> old (630fda50) server decoder: reads only AgentsHeader, ignores unknown fields,
	// and never sees the retired checker as active.
	var oldDecoded []struct {
		ID     string `json:"id"`
		Parent string `json:"parent,omitempty"`
	}
	rawVis, _ := base64.RawURLEncoding.DecodeString(visOnly)
	if err := json.Unmarshal(rawVis, &oldDecoded); err != nil || len(oldDecoded) != 2 {
		t.Fatalf("630fda50 decoder on legacy header: %+v (%v)", oldDecoded, err)
	}
	for _, a := range oldDecoded {
		if a.ID == "rev-retired" {
			t.Fatalf("630fda50 decoder saw retired checker as active in legacy AgentsHeader")
		}
	}
	// Missing, duplicate, and contradictory header combinations are rejected.
	wrongParentVis := EncodeRunAgents([]RunAgent{{ID: "orch"}, {ID: "rev-live", Parent: "other"}})
	extraVis := EncodeRunAgents([]RunAgent{{ID: "orch"}, {ID: "rev-live", Parent: "orch"}, {ID: "rev-retired", Parent: "orch"}})
	missingActiveVis := EncodeRunAgents([]RunAgent{{ID: "orch"}})
	for _, tc := range []struct {
		name        string
		legacy, all []string
	}{
		{"missing both", nil, nil},
		{"duplicate legacy", []string{visOnly, visOnly}, []string{fullInv}},
		{"duplicate all", []string{visOnly}, []string{fullInv, fullInv}},
		{"contradictory parent", []string{wrongParentVis}, []string{fullInv}},
		{"archived leaked into legacy", []string{extraVis}, []string{fullInv}},
		{"missing active in legacy", []string{missingActiveVis}, []string{fullInv}},
	} {
		if _, ok := DecodeRunnerAgentHeaders(tc.legacy, tc.all); ok {
			t.Errorf("DecodeRunnerAgentHeaders accepted %s", tc.name)
		}
	}
}

// Pre-transition session metadata sync runs BEFORE a stamped move (review, next, done, etc.),
// reuses the validated live+archived roster (including native Gemini plugin-session decoding),
// bounds the extra time, keeps failure diagnostics generic, retains heartbeat/checkpoint retries
// on refusal or timeout, and preserves move authorization and outcomes.
func TestAgentSocketPreTransitionSessionSync(t *testing.T) {
	t.Parallel()
	const (
		runID     = "11111111-2222-3333-4444-555555555555"
		sessOrch  = "11111111-1111-4111-8111-111111111111"
		sessBuild = "22222222-2222-4222-8222-222222222222"
		sessRev   = "33333333-3333-4333-8333-333333333333"
	)

	type mode int
	const (
		syncOK mode = iota
		syncRefuse
		syncTimeout
	)

	for _, tc := range []struct {
		name string
		m    mode
	}{
		{"success", syncOK},
		{"refusal", syncRefuse},
		{"timeout", syncTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			daemon := paseotest.New(t, "test-tok")
			orch := paseotest.Agent("orch-1", "ws", "running")
			orch["provider"] = "antigravity"
			orch["labels"] = map[string]any{}
			orch["persistence"] = map[string]any{
				"sessionId": `plugin:{"version":1,"data":{"sessionId":"` + sessOrch + `"}}`,
				"metadata":  map[string]any{"secret": "never-logged"},
			}
			builder := paseotest.Agent("builder-1", "ws", "closed")
			builder["provider"] = "codex"
			builder["labels"] = map[string]any{"paseo.parent-agent-id": "orch-1"}
			builder["archivedAt"] = "2026-12-20T12:00:00.000Z"
			builder["persistence"] = map[string]any{"sessionId": sessBuild}
			daemon.SetAgents(orch, builder)

			var mu sync.Mutex
			var order []string
			var syncedAgents []agentSession
			var stampedVisibleHeader, stampedAllHeader string
			failNextSync := tc.m == syncRefuse || tc.m == syncTimeout

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				switch r.URL.Path {
				case "/api/v2/runs/" + runID + "/container/agent-sessions":
					order = append(order, "agent-sessions")
					fail := failNextSync
					mu.Unlock()
					if fail && tc.m == syncTimeout {
						select {
						// Hang until the host's sync timeout cancels the request; the fallback is far
						// longer than any bound below, so reaching it means the timeout was not enforced.
						case <-time.After(10 * time.Second):
						case <-r.Context().Done():
						}
						return
					}
					if fail && tc.m == syncRefuse {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(w, `{"error":"secret-upstream-detail-never-log"}`)
						return
					}
					var rep agentSessionsReport
					_ = json.Unmarshal(b, &rep)
					mu.Lock()
					syncedAgents = rep.Agents
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"run_id":"`+runID+`","recorded":2}`)
				case "/api/workflow-runs/" + runID + "/moves":
					order = append(order, "moves")
					stampedVisibleHeader = r.Header.Get(AgentsHeader)
					stampedAllHeader = r.Header.Get(AgentsAllHeader)
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"message":"ok"}`)
				default:
					mu.Unlock()
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(upstream.Close)

			var logMu sync.Mutex
			var logs []string
			m := &Manager{
				cfg: HostConfig{
					Server:             upstream.URL,
					Key:                func() (string, error) { return "host-key", nil },
					Client:             upstream.Client(),
					SessionSyncTimeout: 80 * time.Millisecond,
					Logf: func(f string, a ...any) {
						logMu.Lock()
						logs = append(logs, fmt.Sprintf(f, a...))
						logMu.Unlock()
					},
				},
				api:  api{server: upstream.URL, key: func() (string, error) { return "host-key", nil }, client: upstream.Client()},
				runs: map[string]*run{},
			}
			pc, err := paseo.Dial(t.Context(), paseo.Target{URL: daemon.URL(), Token: "test-tok"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pc.Close() })

			r := &run{
				st:    state{RunID: runID, Container: "ir-111111112222-g0", Generation: 0, Paseo: true},
				paseo: pc,
			}
			m.runs[runID] = r

			sock := httptest.NewServer(agentProxy{m: m, r: r})
			t.Cleanup(sock.Close)

			start := time.Now()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, sock.URL+"/api/workflow-runs/"+runID+"/moves",
				strings.NewReader(`{"move":"next"}`))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := sock.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			elapsed := time.Since(start)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("move status = %d, want 200 (move outcome must be preserved)", resp.StatusCode)
			}
			if tc.m == syncTimeout && elapsed >= 5*time.Second {
				t.Fatalf("timeout took %v, want the 80ms sync timeout to cut the hung sync short", elapsed)
			}

			mu.Lock()
			gotOrder := strings.Join(order, ",")
			gotVisible := stampedVisibleHeader
			gotAll := stampedAllHeader
			gotSynced := append([]agentSession(nil), syncedAgents...)
			mu.Unlock()
			if gotOrder != "agent-sessions,moves" {
				t.Fatalf("request order = %q, want agent-sessions,moves", gotOrder)
			}
			// Legacy AgentsHeader carries ONLY visible (unarchived) agents so older servers never
			// mistake archived agents for active ones.
			visDecoded, ok := DecodeRunAgents(gotVisible)
			if !ok || len(visDecoded) != 1 || visDecoded[0].ID != "orch-1" {
				t.Fatalf("legacy visible AgentsHeader = %+v (ok=%v), want [orch-1] only", visDecoded, ok)
			}
			// Versioned AgentsAllHeader carries both live and archived agents.
			decoded, ok := DecodeRunAgentsAll(gotAll)
			if !ok || len(decoded) != 2 {
				t.Fatalf("stamped AgentsAllHeader = %+v (ok=%v), want 2", decoded, ok)
			}
			var sawArchived bool
			for _, a := range decoded {
				if a.ID == "builder-1" && a.Archived && a.Parent == "orch-1" {
					sawArchived = true
				}
			}
			if !sawArchived {
				t.Fatalf("builder-1 archived flag/parent missing: %+v", decoded)
			}
			// Only one fetch_agents_request read was used (roster reused, not fetched twice).
			if reqs := daemon.Requests("fetch_agents_request"); len(reqs) != 1 {
				t.Fatalf("fetch_agents_request count = %d, want 1 (reused roster)", len(reqs))
			}

			switch tc.m {
			case syncOK:
				if len(gotSynced) != 2 {
					t.Fatalf("synced agents = %+v, want 2", gotSynced)
				}
				var sawAgy, sawCodex bool
				for _, a := range gotSynced {
					if a.ID == "orch-1" && a.Provider == "antigravity" && a.SessionID == sessOrch {
						sawAgy = true
					}
					if a.ID == "builder-1" && a.Provider == "codex" && a.SessionID == sessBuild {
						sawCodex = true
					}
				}
				if !sawAgy || !sawCodex {
					t.Fatalf("synced agents = %+v, want decoded antigravity and codex sessions", gotSynced)
				}
				// Unchanged roster on next move skips duplicate agent-sessions POST.
				req2, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, sock.URL+"/api/workflow-runs/"+runID+"/moves",
					strings.NewReader(`{"move":"review"}`))
				resp2, err := sock.Client().Do(req2)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp2.Body.Close()
				mu.Lock()
				gotOrder2 := strings.Join(order, ",")
				mu.Unlock()
				if gotOrder2 != "agent-sessions,moves,moves" {
					t.Fatalf("unchanged second move order = %q, want agent-sessions,moves,moves", gotOrder2)
				}
				// Adding a reviewer triggers a new pre-transition sync before review.
				rev := paseotest.Agent("reviewer-1", "ws", "running")
				rev["provider"] = "claude"
				rev["labels"] = map[string]any{"paseo.parent-agent-id": "orch-1"}
				rev["persistence"] = map[string]any{"sessionId": sessRev}
				daemon.SetAgents(orch, builder, rev)
				req3, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, sock.URL+"/api/workflow-runs/"+runID+"/moves",
					strings.NewReader(`{"move":"review"}`))
				resp3, err := sock.Client().Do(req3)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp3.Body.Close()
				mu.Lock()
				gotOrder3 := strings.Join(order, ",")
				mu.Unlock()
				if gotOrder3 != "agent-sessions,moves,moves,agent-sessions,moves" {
					t.Fatalf("changed third move order = %q, want agent-sessions,moves,moves,agent-sessions,moves", gotOrder3)
				}
			case syncRefuse, syncTimeout:
				// Failure diagnostics must be generic (never leak upstream body or guest metadata).
				logMu.Lock()
				allLogs := strings.Join(logs, "\n")
				logMu.Unlock()
				if allLogs == "" || strings.Contains(allLogs, "secret-upstream-detail") || strings.Contains(allLogs, "never-logged") {
					t.Fatalf("logs = %q, want generic diagnostic without upstream/guest detail", allLogs)
				}
				// Heartbeat / checkpoint retry must still send the unsent sessions once server recovers.
				mu.Lock()
				failNextSync = false
				mu.Unlock()
				if err := m.ReportAgentSessions(t.Context(), runID); err != nil {
					t.Fatalf("retry ReportAgentSessions: %v", err)
				}
				mu.Lock()
				n := len(syncedAgents)
				mu.Unlock()
				if n != 2 {
					t.Fatalf("retry synced %d agents, want 2", n)
				}
			}
		})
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
