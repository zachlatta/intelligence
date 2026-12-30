package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

const testGate = "0123abcd-0000-4000-8000-0000000b0801"

// gateEngine's containers are the gate's own directories on this host, in which it really runs.
type gateEngine struct {
	*startEngine
	spec    ContainerSpec
	runErr  error
	pullErr error
	pulled  []string
	failing int // how many removals fail first
}

func (e *gateEngine) host(p string) string {
	for _, m := range e.spec.Mounts {
		if p == m.Target || strings.HasPrefix(p, m.Target+"/") {
			return m.Source + strings.TrimPrefix(p, m.Target)
		}
	}
	return p
}

func (e *gateEngine) Run(_ context.Context, s ContainerSpec) error {
	if e.runErr != nil {
		return e.runErr
	}
	e.spec = s
	e.mu.Lock()
	e.running[s.Name] = true
	e.mu.Unlock()
	return nil
}

func (e *gateEngine) EnsureImage(_ context.Context, image string) error {
	e.pulled = append(e.pulled, image)
	return e.pullErr
}

func (e *gateEngine) RemoveRun(ctx context.Context, id string) error {
	if e.failing > 0 {
		e.failing--
		return errors.New("the daemon is busy")
	}
	return e.startEngine.RemoveRun(ctx, id)
}

func (e *gateEngine) ExecStreams(ctx context.Context, _, _, dir string, argv []string, stdout, stderr io.Writer) (int, error) {
	if dir != BotWorkDir || argv[0] != RunnerBinary || argv[1] != "runner" {
		return -1, errors.New("not a gate's exec")
	}
	code := mainWith(ctx, argv[2:], func(k string) string { return e.host(e.spec.Env[k]) }, []string{"PATH=" + os.Getenv("PATH")}, stdout, stderr)
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	return code, nil
}

type gateRig struct {
	m     *Manager
	eng   *gateEngine
	net   *startNetwork
	state string
	mu    sync.Mutex
	calls []string // "<path> <run token> <container>"
	noTok bool     // the server mints no credential
}

func (g *gateRig) called(prefix string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func newGateRig(t *testing.T) *gateRig {
	t.Helper()
	g := &gateRig{eng: &gateEngine{startEngine: &startEngine{running: map[string]bool{}}}, net: &startNetwork{}}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.mu.Lock()
		g.calls = append(g.calls, r.URL.Path+" "+r.Header.Get(runTokenHeader)+" "+r.Header.Get(ContainerHeader))
		no := g.noTok
		g.mu.Unlock()
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/credentials") && no:
			http.Error(w, `{"message":"no"}`, http.StatusConflict)
		case strings.HasSuffix(p, "/credentials"):
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "irt_gate", "generation": 0, "hard_expires_at": time.Now().Add(2 * time.Minute)})
		case strings.HasSuffix(p, "/gateway-tokens"):
			if in["providers"] != nil || len(in["routes"].([]any)) != 1 {
				http.Error(w, `{"message":"too much"}`, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "igt_gate", "expires_at": time.Now().Add(2 * time.Minute)})
		case strings.HasSuffix(p, "/sql"):
			_, _ = io.WriteString(w, `{"rows":[["one"]]}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(hs.Close)
	state, err := os.MkdirTemp("", "ig") // a socket's path must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	g.state = state
	g.m, err = NewManager(HostConfig{StateDir: state, Server: hs.URL, Key: func() (string, error) { return "hk_test", nil }, GatewayURL: "http://gateway.invalid",
		Engine: g.eng, Network: g.net, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})), Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.m.Close)
	return g
}

func (g *gateRig) gate(command string) (BotGate, *bytes.Buffer, *bytes.Buffer) {
	var out, errb bytes.Buffer
	return BotGate{ID: testGate, BotID: botOfTurn, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64), Command: command,
		Routes: []string{"pdw"}, Limit: 20 * time.Second, Stdout: &out, Stderr: &errb,
		Files: func(dir string) error { return os.WriteFile(filepath.Join(dir, "note.md"), []byte("a note"), 0o600) }}, &out, &errb
}

// gone checks that nothing of the gate is left on the host, and that its credential is revoked.
func (g *gateRig) gone(t *testing.T, revoked int) {
	t.Helper()
	if g.eng.live() != 0 || len(g.net.left()) != 0 {
		t.Errorf("left: %d containers, networks %v", g.eng.live(), g.net.left())
	}
	if left, err := os.ReadDir(g.state); err != nil || len(left) != 0 {
		t.Errorf("left on disk: %v (%v)", left, err)
	}
	if n := g.called("/api/v2/run-credentials/revoke irt_gate"); n != revoked {
		t.Errorf("revoked %d times, want %d", n, revoked)
	}
}

func TestBotGateRunsInAContainerOfItsOwn(t *testing.T) {
	t.Parallel()
	g := newGateRig(t)
	spec, out, errb := g.gate(`cat note.md; echo; pwd; echo "$INTELLIGENCE_BOT_ID $INTELLIGENCE_BOT_GATE_ID t:$INTELLIGENCE_BOT_TURN_ID r:$INTELLIGENCE_RUN_ID"
echo "$PDW_SECRET_TOKEN $PDW_API_URL $INTELLIGENCE_GATEWAY_URL"; echo oops >&2; exit 3`)
	res, err := g.m.RunBotGate(t.Context(), spec)
	if err != nil || res.Code != 3 || res.TimedOut || res.Err != nil {
		t.Fatalf("gate = %+v (%v)", res, err)
	}
	lines := strings.Split(out.String(), "\n")
	if len(lines) != 5 || lines[0] != "a note" || !strings.HasSuffix(lines[1], "/work/bot") || lines[2] != botOfTurn+" "+testGate+" t: r:" ||
		!strings.HasPrefix(lines[3], RelayPlaceholder+" http://127.0.0.1:") || !strings.HasSuffix(lines[3], "/pdw ") || errb.String() != "oops\n" {
		t.Fatalf("out %q, err %q", lines, errb.String())
	}
	s := g.eng.spec
	if s.Name != "ir-0123abcd0000-g0" || s.Entrypoint != RunnerBinary || !slices.Equal(s.Cmd, []string{"runner", "bot-gate", "wait", "120"}) ||
		len(s.Network) == 0 || s.CPUs != botGateCPUs || s.MemoryMB != botGateMemoryMB || s.Labels[LabelRun] != testGate {
		t.Fatalf("container = %+v", s)
	}
	for k, v := range s.Env {
		if strings.Contains(v, "irt_") || strings.Contains(v, "igt_") || strings.Contains(v, "hk_") {
			t.Errorf("%s holds a credential", k)
		}
	}
	if g.called("/api/v2/bot-gates/"+testGate+"/credentials") != 1 || !slices.Equal(g.eng.pulled, []string{spec.Image}) {
		t.Fatalf("calls %v, pulls %v", g.calls, g.eng.pulled)
	}
	g.gone(t, 1)
}

// However a gate ends, its container, network, directory and credential are gone before it answers.
func TestBotGateAlwaysCleansUp(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set      func(*gateRig, *BotGate)
		cancel   bool
		timedOut bool
		wantErr  string
		revoked  int
	}{
		"timeout":         {set: func(_ *gateRig, b *BotGate) { b.Command, b.Limit = "sleep 30", 200*time.Millisecond }, timedOut: true, revoked: 1},
		"canceled":        {set: func(_ *gateRig, b *BotGate) { b.Command = "sleep 30" }, cancel: true, wantErr: "context canceled", revoked: 1},
		"no image":        {set: func(g *gateRig, _ *BotGate) { g.eng.pullErr = errors.New("no such image") }, wantErr: "no such image"},
		"no credential":   {set: func(g *gateRig, _ *BotGate) { g.noTok = true }, wantErr: "credential"},
		"no container":    {set: func(g *gateRig, _ *BotGate) { g.eng.runErr = errors.New("no room") }, wantErr: "no room", revoked: 1},
		"bad files":       {set: func(_ *gateRig, b *BotGate) { b.Files = func(string) error { return errors.New("bad path") } }, wantErr: "bad path"},
		"a busy removal":  {set: func(g *gateRig, _ *BotGate) { g.eng.failing = 2 }, revoked: 1},
		"another's route": {set: func(_ *gateRig, b *BotGate) { b.Routes = []string{"git"} }, wantErr: "no gateway route but pdw"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGateRig(t)
			b, _, _ := g.gate("true")
			c.set(g, &b)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.cancel {
				time.AfterFunc(200*time.Millisecond, cancel)
			}
			res, err := g.m.RunBotGate(ctx, b)
			if (err != nil) != (c.wantErr != "") || err != nil && !strings.Contains(err.Error(), c.wantErr) || res.TimedOut != c.timedOut {
				t.Fatalf("gate = %+v (%v)", res, err)
			}
			g.gone(t, c.revoked)
		})
	}
}

// A container that cannot be removed is an error, its credential revoked all the same; the host
// client's next start clears it away.
func TestBotGateLeftBehindGoesAtTheNextStart(t *testing.T) {
	t.Parallel()
	g := newGateRig(t)
	g.eng.failing = 3
	b, _, _ := g.gate("true")
	if _, err := g.m.RunBotGate(t.Context(), b); err == nil || !strings.Contains(err.Error(), "the daemon is busy") {
		t.Fatalf("err = %v", err)
	}
	if g.eng.live() != 1 || g.called("/api/v2/run-credentials/revoke irt_gate") != 1 {
		t.Fatalf("live %d, calls %v", g.eng.live(), g.calls)
	}
	if err := g.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.gone(t, 1)
}

// A gate's agent socket serves its own read-only SQL, with its credential added by the host, and
// nothing else: no turn's command, workflow run's move, secret or Git credential.
func TestBotGateSocketServesOnlyItsSQL(t *testing.T) {
	t.Parallel()
	g := newGateRig(t)
	b, _, _ := g.gate("true")
	checked := false
	b.Command = "sleep 2"
	done := make(chan error, 1)
	go func() { _, err := g.m.RunBotGate(t.Context(), b); done <- err }()
	sock := filepath.Join(g.state, "0123abcd0000", "io", AgentSockName)
	for range 200 {
		if _, err := os.Stat(sock); err == nil {
			checked = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !checked {
		t.Fatal("the gate has no agent socket")
	}
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	post := func(path string) int {
		resp, err := c.Post("http://agent"+path, "application/json", strings.NewReader(`{"query":"SELECT 1"}`))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("/v2/bot-gates/" + testGate + "/sql"); code != http.StatusOK {
		t.Fatalf("its SQL: %d", code)
	}
	if g.called("/api/bot-gates/"+testGate+"/sql irt_gate ir-0123abcd0000-g0") != 1 {
		t.Fatalf("calls %v", g.calls)
	}
	for _, p := range []string{"/v2/bot-gates/" + otherTurn + "/sql", "/v2/bot-gates/" + testGate + "/credentials", "/api/sql", "/api/bot-gates/" + testGate + "/sql",
		"/v2/bot-turns/" + testGate + "/sql", "/v2/bot-turns/" + testGate + "/reply", "/api/workflow-runs/" + testGate + "/moves",
		"/api/workflow-runs/" + testGate + "/secrets/fetch", "/api/workflow-runs/" + testGate + "/schedule/end", gitCredentialRoute, TryRoute} {
		if code := post(p); code != http.StatusForbidden {
			t.Errorf("%s: %d", p, code)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	g.gone(t, 1)
}

func TestDockerExecStreams(t *testing.T) {
	t.Parallel()
	docker := filepath.Join(t.TempDir(), "docker")
	// A process that another test forks while the script is open for writing would keep it busy.
	syscall.ForkLock.RLock()
	err := os.WriteFile(docker, []byte("#!/bin/sh\necho \"$*\"\necho warn >&2\ncase \"$*\" in *slow*) exec sleep 30;; esac\nexit 7\n"), 0o700)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	d := Docker{Command: docker}
	code, err := d.ExecStreams(t.Context(), "box", "1:2", "/work/bot", []string{"a", "b c"}, &out, &errb)
	if code != 7 || err != nil || out.String() != "exec --user 1:2 --workdir /work/bot box a b c\n" || errb.String() != "warn\n" {
		t.Fatalf("%d %v %q %q", code, err, out.String(), errb.String())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := d.ExecStreams(ctx, "box", "1:2", "/work/bot", []string{"slow"}, &out, &errb); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cut: %v", err)
	}
}

// A gate gets none of its bot's kept sessions, keeps none, even if asked to, and leaves them where they are.
func TestABotGateHasNoSession(t *testing.T) {
	t.Parallel()
	g := newGateRig(t)
	kept := claudeSession()
	kept.BotID = botOfTurn
	from := filepath.Join(t.TempDir(), "home")
	writeSession(t, filepath.Join(from, claudeFile), sessContent)
	if err := g.m.sessions.keep(from, kept); err != nil {
		t.Fatal(err)
	}
	spec, out, errb := g.gate(`cd "$HOME" && mkdir -p .claude/projects/-work-bot && echo planted > .claude/projects/-work-bot/` + sessID2 + `.jsonl && find . -type f`)
	files := spec.Files
	spec.Files = func(dir string) error {
		own := kept
		own.TurnID = testGate
		if err := g.m.KeepBotSession(own); !errors.Is(err, ErrNoRun) {
			t.Errorf("its session is to be kept: %v", err)
		}
		if err := g.m.PutBotSession(testGate, kept); !errors.Is(err, ErrNoRun) {
			t.Errorf("it was given its bot's session: %v", err)
		}
		return files(dir)
	}
	res, err := g.m.RunBotGate(t.Context(), spec)
	if err != nil || res.Code != 0 || strings.TrimSpace(out.String()) != "./.claude/projects/-work-bot/"+sessID2+".jsonl" {
		t.Fatalf("gate = %+v (%v): %q %q", res, err, out, errb)
	}
	if got := filesUnder(t, g.m.sessions.dir); !g.m.sessions.has(kept) || len(got) != 2 {
		t.Fatalf("kept after it: %v", got)
	}
}
