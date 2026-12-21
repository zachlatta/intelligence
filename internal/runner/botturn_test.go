package runner

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

const (
	botTurnRun = "0123abcd-0000-4000-8000-0000000b0700"
	botOfTurn  = "0123abcd-0000-4000-8000-0000000b0701"
	otherTurn  = "0123abcd-0000-4000-8000-0000000b0702"
)

// A container bot's turn starts as a run container whose credential is the turn's, gets its own
// /work/bot, and an agent socket that serves its own turn's commands and nothing else, each with
// the turn's run credential and container added host-side.
func TestABotTurnContainerIsBoundToItsTurn(t *testing.T) {
	t.Parallel()
	type call struct{ path, root, container, key, idem string }
	var mu sync.Mutex
	var calls []call
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		calls = append(calls, call{r.URL.Path, r.Header.Get(runTokenHeader), r.Header.Get(ContainerHeader), r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key")})
		mu.Unlock()
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/credentials"):
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "irt_" + in["container_id"].(string), "generation": 0, "hard_expires_at": time.Now().Add(24 * time.Hour)})
		case strings.HasSuffix(p, "/gateway-tokens"):
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "igt_test", "expires_at": time.Now().Add(time.Hour)})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	t.Cleanup(hs.Close)
	state, err := os.MkdirTemp("", "ib")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	eng := &startEngine{up: map[int]bool{0: true}, running: map[string]bool{}}
	var spec ContainerSpec
	m, err := NewManager(HostConfig{StateDir: state, Server: hs.URL, Key: func() (string, error) { return "hk_test", nil },
		Engine: specEngine{eng, &spec}, Network: &startNetwork{}, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		Heartbeat: time.Hour, StopGrace: time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	res, err := m.Create(t.Context(), CreateSpec{RunID: botTurnRun, BotID: botOfTurn, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
		Branch: "bot", NoPaseo: true, Routes: []string{"pdw"}})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	first := calls[0]
	mu.Unlock()
	if first.path != "/api/v2/bot-turns/"+botTurnRun+"/credentials" {
		t.Fatalf("credential minted at %s", first.path)
	}
	if spec.Env[EnvBotID] != botOfTurn || spec.Env[EnvBotTurnID] != botTurnRun || spec.Env[EnvBotDir] != BotWorkDir || spec.Env[EnvPDW] != "on" {
		t.Fatalf("env %v", spec.Env)
	}
	dir, err := m.BotDir(botTurnRun)
	if st, serr := os.Stat(dir); err != nil || serr != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
		t.Fatalf("bot dir %s: %v %v", dir, err, serr)
	}
	if _, err := m.BotDir(otherTurn); err == nil {
		t.Fatal("another turn has a bot dir here")
	}
	sock := filepath.Join(filepath.Dir(dir), "..", "io", AgentSockName)
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
	post := func(path string) int {
		req, err := http.NewRequest(http.MethodPost, "http://sock"+path, strings.NewReader(`{"text":"hi"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "launch-1")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("/v2/bot-turns/" + botTurnRun + "/reply"); code != http.StatusOK {
		t.Fatalf("own turn's reply: %d", code)
	}
	mu.Lock()
	last := calls[len(calls)-1]
	mu.Unlock()
	if last.path != "/api/bot-turns/"+botTurnRun+"/reply" || last.root != "irt_"+res.Container || last.container != res.Container || last.key != "Bearer hk_test" {
		t.Fatalf("forwarded %+v", last)
	}
	// Its routines, goals and agent session's routes (README, Bots: Agent sessions) go through too, a
	// launch with its Idempotency-Key, so a retry never starts a second run.
	for _, p := range []string{"/routines", "/goals", "/agent-session", "/runs/0123abcd/approve", "/runs/" + otherTurn + "/input",
		"/workflows/" + otherTurn + "/runs"} {
		if code := post("/v2/bot-turns/" + botTurnRun + p); code != http.StatusOK {
			t.Fatalf("own turn's %s: %d", p, code)
		}
		mu.Lock()
		last := calls[len(calls)-1]
		mu.Unlock()
		if last.path != "/api/bot-turns/"+botTurnRun+p || last.root != "irt_"+res.Container || last.container != res.Container || last.idem != "launch-1" {
			t.Fatalf("forwarded %+v", last)
		}
	}
	// GET /v2/bot-turns/<this turn>/goals (with optional query) is forwarded to /api/bot-turns/<this turn>/goals.
	getReq, err := http.NewRequest(http.MethodGet, "http://sock/v2/bot-turns/"+botTurnRun+"/goals?status=open", nil)
	if err != nil {
		t.Fatal(err)
	}
	getResp, err := client.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("own turn's GET /goals: %d", getResp.StatusCode)
	}
	mu.Lock()
	lastGet := calls[len(calls)-1]
	mu.Unlock()
	if lastGet.path != "/api/bot-turns/"+botTurnRun+"/goals" || lastGet.root != "irt_"+res.Container || lastGet.container != res.Container {
		t.Fatalf("forwarded GET /goals: %+v", lastGet)
	}
	// GET /v2/bot-turns/<other turn>/goals is forbidden.
	badGet, err := http.NewRequest(http.MethodGet, "http://sock/v2/bot-turns/"+otherTurn+"/goals", nil)
	if err != nil {
		t.Fatal(err)
	}
	badResp, err := client.Do(badGet)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("other turn's GET /goals: %d, want 403", badResp.StatusCode)
	}
	before := len(calls)
	for _, p := range []string{"/v2/bot-turns/" + otherTurn + "/reply", "/v2/bot-turns/" + botTurnRun + "/finish",
		"/api/workflow-runs/" + botTurnRun + "/moves", gitCredentialRoute, "/v2/bot-turns/" + botTurnRun + "/../" + otherTurn + "/reply",
		"/v2/bot-turns/" + botTurnRun + "/runs/" + otherTurn + "/merge", "/v2/bot-turns/" + botTurnRun + "/workflows/x/runs",
		"/v2/bot-turns/" + botTurnRun + "/agent-session/claim"} {
		if code := post(p); code != http.StatusForbidden {
			t.Errorf("%s: %d", p, code)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != before {
		t.Fatalf("refused routes reached the server: %v", calls[before:])
	}
}

// specEngine keeps the spec a turn's container started with, so the test can check its bot env.
type specEngine struct {
	*startEngine
	spec *ContainerSpec
}

func (e specEngine) Run(ctx context.Context, s ContainerSpec) error {
	*e.spec = s
	return e.startEngine.Run(ctx, s)
}
