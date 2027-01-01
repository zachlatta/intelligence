package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

const (
	testShell  = "0123abcd-0000-4000-8000-0000000c0801"
	shellImage = "ghcr.io/acme/intelligence-runtime@sha256:"
)

// shellEngine's containers are the sessions' own directories on this host, in which it really runs.
type shellEngine struct {
	*startEngine
	secrets string // stands in for the container's own /tmp
	runErr  error
	pullErr error
	failing int // how many removals fail first
	mu      sync.Mutex
	specs   map[string]ContainerSpec
	inside  func(name string) // runs as a shell starts
}

func (e *shellEngine) Run(_ context.Context, s ContainerSpec) error {
	if e.runErr != nil {
		return e.runErr
	}
	e.mu.Lock()
	e.specs[s.Name] = s
	e.mu.Unlock()
	e.startEngine.mu.Lock()
	defer e.startEngine.mu.Unlock()
	e.running[s.Name] = true
	return nil
}

func (e *shellEngine) HasImage(context.Context, string) bool { return false }
func (e *shellEngine) EnsureImage(ctx context.Context, _ string) error {
	return errors.Join(e.pullErr, ctx.Err())
}

func (e *shellEngine) RemoveRun(ctx context.Context, id string) error {
	e.mu.Lock()
	fail := e.failing > 0
	if fail {
		e.failing--
	}
	e.mu.Unlock()
	if fail {
		return errors.New("the daemon is busy")
	}
	return e.startEngine.RemoveRun(ctx, id)
}

func (e *shellEngine) spec(name string) ContainerSpec {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.specs[name]
}

func (e *shellEngine) Attach(ctx context.Context, name, _, dir string, argv []string, s ShellSpec) (int, error) {
	if dir != WorkDir || !slices.Equal(argv, []string{RunnerBinary, "runner", "shell", "run"}) {
		return -1, fmt.Errorf("not a shell's exec: %s %v", dir, argv)
	}
	if e.inside != nil {
		e.inside(name)
	}
	cs := e.spec(name)
	getenv := func(k string) string {
		switch k {
		case EnvRuntimeEnv:
			return "env"
		case EnvSecretDir:
			return filepath.Join(e.secrets, name)
		}
		for _, kv := range s.Env {
			if n, v, _ := strings.Cut(kv, "="); n == k {
				return v
			}
		}
		v := cs.Env[k]
		for _, m := range cs.Mounts {
			if v == m.Target || strings.HasPrefix(v, m.Target+"/") {
				return m.Source + strings.TrimPrefix(v, m.Target)
			}
		}
		return v
	}
	code := make(chan int, 1)
	go func() {
		code <- mainShell(ctx, argv[3:], getenv, []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1"}, s.Stdin, s.Stdout, s.Stderr)
	}()
	select {
	case <-ctx.Done():
		return -1, ctx.Err()
	case c := <-code:
		return c, nil
	}
}

type shellRig struct {
	m     *Manager
	eng   *shellEngine
	net   *startNetwork
	state string
	repo  string // what the server settles --repo as
	// access is what the server says of the session's PDW and secrets, and pdw the owner's decision on PDW.
	access []ShellAccess
	pdw    string
	asked  any // the secrets it was asked for
	// gateway is what the gateway answers a PDW call with (0: 200), and pdwCalls how many it had.
	gateway  int
	pdwCalls int
	// opening, when set, runs as the server is asked for a session, and may leave without an answer.
	opening  func(w http.ResponseWriter, r *http.Request) (answered bool)
	rootLife time.Duration // of the credentials it mints; 0: a day
	derived  int           // gateway tokens it gave

	mu     sync.Mutex
	ids    int
	opened int
	calls  []string         // "<path> <run token>"
	ends   []map[string]any // what /end was told
	refuse map[string]int   // path suffix → status, for as long as it is there
}

func (g *shellRig) set(suffix string, status int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if status == 0 {
		delete(g.refuse, suffix)
		return
	}
	g.refuse[suffix] = status
}

func (g *shellRig) called(prefix string) int {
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

func newShellRig(t *testing.T, mod ...func(*HostConfig)) *shellRig {
	t.Helper()
	g := &shellRig{net: &startNetwork{}, refuse: map[string]int{}}
	g.eng = &shellEngine{startEngine: &startEngine{running: map[string]bool{}}, secrets: t.TempDir(), specs: map[string]ContainerSpec{}}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.URL.Path == "/api/v2/shells" && g.opening != nil && g.opening(w, r) {
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		g.calls = append(g.calls, r.URL.Path+" "+r.Header.Get(runTokenHeader))
		for suffix, status := range g.refuse {
			if strings.HasSuffix(r.URL.Path, suffix) {
				http.Error(w, `{"message":"the server says no"}`, status)
				return
			}
		}
		switch p := r.URL.Path; {
		case p == "/api/v2/shells":
			id := strings.Replace(testShell, "0123", fmt.Sprintf("%04d", 123+g.opened), 1)
			g.opened++
			if in["id"] != nil {
				id = in["id"].(string)
			}
			repo := ""
			if in["repo"] != "" {
				repo = g.repo
			}
			_ = json.NewEncoder(w).Encode(ShellSession{ID: id, Image: shellImage + strings.Repeat("1", 64), Repo: repo, Providers: []string{"claude", "codex"}, Access: g.access})
			g.asked = in["secrets"]
		case p == "/pdw/api/tools":
			g.pdwCalls++
			if !strings.Contains(r.Header.Get("Authorization"), "igt_shell") {
				http.Error(w, "not the shell's token", http.StatusUnauthorized)
				return
			}
			w.WriteHeader(max(g.gateway, http.StatusOK))
			_, _ = io.WriteString(w, `{}`)
		case p == "/api/sql":
			_ = json.NewEncoder(w).Encode(map[string]any{"rows": [][]any{{g.pdw}}})
		case strings.HasSuffix(p, "/credentials"):
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "irt_shell", "hard_expires_at": time.Now().Add(cmp.Or(g.rootLife, 24*time.Hour))})
		case strings.HasSuffix(p, "/gateway-tokens"):
			if fmt.Sprint(in["routes"]) != "[git pdw secrets]" || fmt.Sprint(in["providers"]) != "[claude codex]" {
				http.Error(w, `{"message":"not a shell's token"}`, http.StatusBadRequest)
				return
			}
			g.derived++
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "igt_shell", "expires_at": time.Now().Add(24 * time.Hour)})
		case strings.HasSuffix(p, "/end"):
			g.ends = append(g.ends, in)
			_, _ = io.WriteString(w, `{}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(hs.Close)
	state, err := os.MkdirTemp("", "is") // a socket's path must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	g.state = state
	cfg := HostConfig{StateDir: state, Server: hs.URL, Key: func() (string, error) { return "hk_test", nil }, GatewayURL: hs.URL,
		Engine: g.eng, Network: g.net, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})), Logf: t.Logf,
		shellID: func() string {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.ids++
			return strings.Replace(testShell, "0123", fmt.Sprintf("%04d", 122+g.ids), 1)
		}}
	for _, f := range mod {
		f(&cfg)
	}
	if g.m, err = NewManager(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.m.Close)
	return g
}

type shellOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *shellOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *shellOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

func (g *shellRig) decide(status string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pdw = status
}

func (g *shellRig) shell(ctx context.Context, script, repo string, secrets ...string) (int, string, string, error) {
	var out, errb shellOutput // a shell that ctx cut off goes on writing
	code, err := g.m.Shell(ctx, ShellSpec{Repo: repo, Secrets: secrets, Stdin: strings.NewReader(script), Stdout: &out, Stderr: &errb})
	return code, out.String(), errb.String(), err
}

// gone checks that nothing of any session is left on the host, and what the server was told of the last.
func (g *shellRig) gone(t *testing.T, reason string, code any) {
	t.Helper()
	if g.eng.live() != 0 || len(g.net.left()) != 0 {
		t.Errorf("left: %d containers, networks %v", g.eng.live(), g.net.left())
	}
	if left, err := os.ReadDir(g.state); err != nil || len(left) != 0 {
		t.Errorf("left on disk: %v (%v)", left, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.ends) == 0 || g.ends[len(g.ends)-1]["reason"] != reason || g.ends[len(g.ends)-1]["exit_code"] != code {
		t.Errorf("the server was told %v, want %s %v", g.ends, reason, code)
	}
}

// sweepUntil sweeps until done: another test's command holds every open file, a record's lock with it,
// for the moment between its fork and its exec.
func (g *shellRig) sweepUntil(t *testing.T, done func() bool) {
	t.Helper()
	for range 200 {
		if g.m.sweepShells(t.Context()); done() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the sweep left it")
}

func (g *shellRig) empty() bool {
	left, err := os.ReadDir(g.state)
	return err == nil && len(left) == 0
}

func TestShellHasWhatAnAgentHasAndLeavesNothing(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	g.access = []ShellAccess{{Name: "pdw", PDW: true, Status: "granted"}}
	code, out, errb, err := g.shell(t.Context(), `pwd; echo "id:$INTELLIGENCE_SHELL_ID run:${INTELLIGENCE_RUN_ID-none}"
echo "$INTELLIGENCE_RUN_TOKEN $INTELLIGENCE_GATEWAY_URL $PDW_API_URL $PDW_SECRET_TOKEN $INTELLIGENCE_SECRETS_URL"
cat ~/.claude/CLAUDE.md | head -1; cat ~/.claude.json; touch ~/work; echo oops >&2; exit 3`, "")
	if err != nil || code != 3 {
		t.Fatalf("shell = %d %v: %s", code, err, errb)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 6 || !strings.HasSuffix(lines[0], "/work/home") || lines[1] != "id:"+testShell+" run:none" ||
		!strings.HasPrefix(lines[2], RelayPlaceholder+" http://127.0.0.1:") || strings.Count(lines[2], "http://127.0.0.1:") != 3 ||
		!strings.HasPrefix(lines[3], "# Startup") || !strings.Contains(lines[4], "hasCompletedOnboarding") || !strings.Contains(errb, "oops\n") {
		t.Fatalf("out %q, err %q", lines, errb)
	}
	s := g.eng.spec("ir-0123abcd0000-g0")
	if s.Entrypoint != RunnerBinary || !slices.Equal(s.Cmd, []string{"runner", "shell", "wait"}) || len(s.Network) == 0 || s.MemoryMB != shellMemoryMB || s.Labels[LabelRun] != testShell {
		t.Fatalf("container = %+v", s)
	}
	for k, v := range s.Env {
		if strings.Contains(v, "irt_") || strings.Contains(v, "igt_") || strings.Contains(v, "hk_") {
			t.Errorf("%s holds a credential", k)
		}
	}
	g.gone(t, ShellExit, 3.0)
}

// The agents are told to use PDW only once it works: from the start, when the owner says yes, or never.
// The person is told what waits and where to decide.
func TestShellTellsAgentsOfPDWOnceItWorks(t *testing.T) {
	t.Parallel()
	const told = `grep -sc "^# Startup" ~/.claude/CLAUDE.md ~/.codex/AGENTS.md ~/.gemini/GEMINI.md | tr '\n' ' '; echo "url:${PDW_API_URL:+set}"`
	const none = "url:"
	for name, c := range map[string]struct {
		access []ShellAccess
		pdw    string // the owner's decision
		script string
		want   string
		says   string
	}{
		"granted":       {[]ShellAccess{{Name: "pdw", PDW: true, Status: "granted"}}, "", told, "1", ""},
		"no PDW at all": {nil, "", told, none, ""},
		"no broker":     {[]ShellAccess{{Name: "pdw", PDW: true, Status: ShellUnavailable}}, "", told, none, "read-only PDW: not available"},
		"refused":       {[]ShellAccess{{Name: "pdw", PDW: true, Status: "denied"}}, "", told, none, "read-only PDW: not for a shell"},
		"waiting":       {[]ShellAccess{{Name: "pdw", PDW: true, Status: shellWaits}}, "pending", "sleep 1;" + told, "url:set", "Waiting for approval, for shell 0123abcd alone: read-only PDW"},
		"denied":        {[]ShellAccess{{Name: "pdw", PDW: true, Status: shellWaits}}, "denied", "sleep 1;" + told, "url:set", "/shells"},
		"approved": {[]ShellAccess{{Name: "pdw", PDW: true, Status: shellWaits}}, "approved",
			"mkdir -p ~/.codex; echo mine > ~/.codex/AGENTS.md; for i in $(seq 100); do grep -qs '^# Startup' ~/.gemini/GEMINI.md && break; sleep 0.1; done; sleep 0.2; head -1 ~/.codex/AGENTS.md;" + told, "mine\n", "/shells"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newShellRig(t, func(c *HostConfig) { c.ShellPoll = 20 * time.Millisecond })
			g.access, g.pdw = c.access, c.pdw
			if name == "approved" { // once the person has written their own instructions
				g.pdw = "pending"
				mine := filepath.Join(g.state, "0123abcd0000", "work", "home", ".codex", "AGENTS.md")
				go func() {
					for t.Context().Err() == nil {
						if b, _ := os.ReadFile(mine); string(b) == "mine\n" {
							g.decide(c.pdw)
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
			code, out, errb, err := g.shell(t.Context(), c.script, "")
			if err != nil || code != 0 {
				t.Fatalf("shell = %d %v: %s", code, err, errb)
			}
			files := strings.Count(out, ":1 ")
			want := map[bool]int{true: 3}[name == "granted" || name == "approved"]
			if files != want || !strings.Contains(out, c.want) || (c.want == none) != strings.HasSuffix(out, "url:\n") || !strings.Contains(errb, c.says) {
				t.Errorf("told %d agents, want %d: %q; said %q", files, want, out, errb)
			}
			g.mu.Lock()
			calls := g.pdwCalls
			g.mu.Unlock()
			if want == 0 && calls != 0 {
				t.Errorf("called PDW %d times before the owner's yes", calls)
			}
			g.gone(t, ShellExit, 0.0)
		})
	}
}

// A grant or a yes is no working PDW: with no engine or issuer behind it the shell goes on, and no agent is
// told to use what would only fail. Once it works, they are told.
func TestShellTellsNoAgentOfPDWThatDoesNotWork(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		status, decision string
		gateway          int
		works            bool
	}{
		"granted, not configured":    {"granted", "", http.StatusServiceUnavailable, false},
		"approved, not configured":   {shellWaits, "approved", http.StatusServiceUnavailable, false},
		"approved, refused":          {shellWaits, "approved", http.StatusForbidden, false},
		"granted, configured later":  {"granted", "", http.StatusServiceUnavailable, true},
		"approved, configured later": {shellWaits, "approved", http.StatusServiceUnavailable, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newShellRig(t, func(c *HostConfig) { c.ShellPoll = 20 * time.Millisecond })
			g.access, g.pdw, g.gateway = []ShellAccess{{Name: "pdw", PDW: true, Status: c.status}}, c.decision, c.gateway
			script := "sleep 1; find ~ -name CLAUDE.md -o -name AGENTS.md -o -name GEMINI.md; echo usable; exit 6"
			if c.works {
				g.eng.inside = func(string) {
					time.AfterFunc(700*time.Millisecond, func() {
						g.mu.Lock()
						defer g.mu.Unlock()
						g.gateway = 0
					})
				}
				script = "test ! -e ~/.claude/CLAUDE.md && echo none; for i in $(seq 200); do test -s ~/.gemini/GEMINI.md && break; sleep 0.1; done; grep -c '^# Startup' ~/.claude/CLAUDE.md; echo usable; exit 6"
			}
			code, out, errb, err := g.shell(t.Context(), script, "")
			want := map[bool]string{false: "usable\n", true: "none\n1\nusable\n"}[c.works]
			if err != nil || code != 6 || out != want {
				t.Errorf("shell = %d %v: %q, want %q; said %q", code, err, out, want, errb)
			}
			g.mu.Lock()
			calls := g.pdwCalls
			g.mu.Unlock()
			if calls == 0 {
				t.Error("nothing looked whether PDW works")
			}
			g.gone(t, ShellExit, 6.0)
		})
	}
}

// The owner decides in the middle of a shell; the question is asked again while the server is away.
func TestShellPDWApprovedMeanwhile(t *testing.T) {
	t.Parallel()
	g := newShellRig(t, func(c *HostConfig) { c.ShellPoll = 20 * time.Millisecond })
	g.access, g.pdw = []ShellAccess{{Name: "pdw", PDW: true, Status: shellWaits}}, "pending"
	g.set("/api/sql", http.StatusBadGateway)
	g.eng.inside = func(string) {
		go func() {
			time.Sleep(300 * time.Millisecond)
			g.decide("approved")
			g.set("/api/sql", 0)
		}()
	}
	code, out, errb, err := g.shell(t.Context(), `test ! -e ~/.claude/CLAUDE.md && echo none
for i in $(seq 100); do test -s ~/.gemini/GEMINI.md && break; sleep 0.1; done; head -1 ~/.claude/CLAUDE.md`, "")
	if err != nil || code != 0 || !strings.HasPrefix(out, "none\n# Startup") {
		t.Errorf("shell = %d %v: %q %s", code, err, out, errb)
	}
}

func TestShellAsksForItsSecrets(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	g.access = []ShellAccess{{Name: "pdw", PDW: true, Status: "granted"}, {Name: "acme/A", Status: shellWaits}, {Name: "acme/B", Status: shellWaits}, {Name: "acme/C", Status: "unknown"}, {Name: "acme/D", Status: "per_use"}}
	_, _, errb, err := g.shell(t.Context(), "true", "", "acme/A", "acme/B", "acme/C", "acme/D")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(g.asked) != "[acme/A acme/B acme/C acme/D]" {
		t.Errorf("asked for %v", g.asked)
	}
	for _, want := range []string{"for shell 0123abcd alone: acme/A, acme/B\n  Approve or deny at http://127.0.0.1", "acme/C: not in the account's secret catalog\n", "acme/D: each use waits"} {
		if !strings.Contains(errb, want) {
			t.Errorf("said %q, want %q", errb, want)
		}
	}
	s := ShellSession{Access: g.access, ApproveAt: "https://intelligence.example.com/shells"}
	if got := strings.Join(s.accessLines("http://inside:8080/"), "\n"); !strings.Contains(got, "at https://intelligence.example.com/shells") || strings.Contains(got, "inside") {
		t.Errorf("lines %q", got)
	}
}

func TestShellStartsInItsRepository(t *testing.T) {
	t.Parallel()
	src, _ := repoWith(t, map[string]string{"README.md": "hello\n"})
	g := newShellRig(t)
	g.repo = src
	code, out, errb, err := g.shell(t.Context(), `cat README.md; git status -sb; git config user.name; mkdir -p ro/x && chmod 0555 ro`, "acme/app")
	if err != nil || code != 0 {
		t.Fatalf("shell = %d %v: %s", code, err, errb)
	}
	if !strings.HasPrefix(out, "hello\n## main...origin/main\n"+DefaultGitName) {
		t.Errorf("out %q", out)
	}
	g.gone(t, ShellExit, 0.0)

	g.repo = "file:///nonexistent/app"
	code, _, errb, err = g.shell(t.Context(), "echo never", "acme/app")
	if err != nil || code != 1 || !strings.Contains(errb, "nonexistent") {
		t.Errorf("a clone that fails = %d %v: %s", code, err, errb)
	}
	g.gone(t, ShellFailed, nil)
}

// However a shell ends, nothing of it is left.
func TestShellAlwaysCleansUp(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set     func(*shellRig)
		cancel  bool
		wantErr string
		reason  string
	}{
		"no image":       {set: func(g *shellRig) { g.eng.pullErr = errors.New("no such image") }, wantErr: "no such image", reason: ShellFailed},
		"no credential":  {set: func(g *shellRig) { g.set("/credentials", http.StatusConflict) }, wantErr: "the server says no", reason: ShellFailed},
		"no token":       {set: func(g *shellRig) { g.set("/gateway-tokens", http.StatusConflict) }, wantErr: "the server says no", reason: ShellFailed},
		"no container":   {set: func(g *shellRig) { g.eng.runErr = errors.New("no room") }, wantErr: "no room", reason: ShellFailed},
		"canceled":       {set: func(*shellRig) {}, cancel: true, wantErr: "context canceled", reason: ShellExit},
		"a busy removal": {set: func(g *shellRig) { g.eng.failing = 2 }, reason: ShellExit},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newShellRig(t)
			c.set(g)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			script := "true"
			if c.cancel {
				script = "sleep 3"
				go func() {
					for ctx.Err() == nil {
						if st, err := ReadStatus(filepath.Join(g.state, "0123abcd0000", "io")); err == nil && st.Phase == PhaseReady {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			_, _, _, err := g.shell(ctx, script, "")
			if (err != nil) != (c.wantErr != "") || err != nil && !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v", err)
			}
			var code any
			if c.wantErr == "" {
				code = 0.0
			}
			g.gone(t, c.reason, code)
		})
	}
}

// Nothing is made on the host for a shell that the server refuses.
func TestShellRefusedByTheServer(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	g.set("/shells", http.StatusConflict)
	if _, _, _, err := g.shell(t.Context(), "true", "acme/none"); err == nil || !strings.Contains(err.Error(), "the server says no") {
		t.Fatalf("err = %v", err)
	}
	g.set("/shells", http.StatusNotFound)
	if _, _, _, err := g.shell(t.Context(), "true", ""); err == nil || !strings.Contains(err.Error(), "too old") {
		t.Fatalf("err = %v", err)
	}
	if left, _ := os.ReadDir(g.state); len(left) != 0 || g.net.created != 0 || len(g.ends) != 0 {
		t.Errorf("made %v, ended %v", left, g.ends)
	}
}

// A shell whose opening got no answer may be open at the server, or become so yet: it is ended by the id
// that the host chose, now or, while the server cannot be told, by a sweep.
func TestShellWhoseOpeningIsLostIsEnded(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		opening func(cancel func()) func(http.ResponseWriter, *http.Request) bool
		away    bool // the server cannot be told of the end at first
	}{
		"interrupted": {func(cancel func()) func(http.ResponseWriter, *http.Request) bool {
			return func(_ http.ResponseWriter, r *http.Request) bool { cancel(); <-r.Context().Done(); return true }
		}, false},
		"answer lost": {func(func()) func(http.ResponseWriter, *http.Request) bool {
			return func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) }
		}, false},
		"server failed": {func(func()) func(http.ResponseWriter, *http.Request) bool {
			return func(w http.ResponseWriter, _ *http.Request) bool {
				http.Error(w, "gone", http.StatusBadGateway)
				return true
			}
		}, false},
		"interrupted, server away": {func(cancel func()) func(http.ResponseWriter, *http.Request) bool {
			return func(_ http.ResponseWriter, r *http.Request) bool { cancel(); <-r.Context().Done(); return true }
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newShellRig(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			g.opening = c.opening(cancel)
			if c.away {
				g.set("/end", http.StatusBadGateway)
			}
			if _, _, _, err := g.shell(ctx, "true", ""); err == nil {
				t.Fatal("it opened")
			}
			if c.away {
				if g.empty() {
					t.Fatal("nothing is left to tell the server with")
				}
				g.set("/end", 0)
				g.sweepUntil(t, g.empty)
			}
			if g.called("/api/v2/shells/"+testShell+"/end") == 0 {
				t.Errorf("the server never heard of the end: %v", g.calls)
			}
			g.gone(t, ShellFailed, nil)
		})
	}
}

// A tree that cannot all be removed leaves the session's record, so that a sweep goes on with the rest.
func TestShellPartlyRemovedIsSweptLater(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	code, _, errb, err := g.shell(t.Context(), fmt.Sprintf("cd ~; for i in $(seq %d); do mkdir d && cd d; done; exit 4", maxUnlockDepth+20), "")
	if code != 4 || err == nil || !strings.Contains(err.Error(), "cleaning up") {
		t.Fatalf("shell = %d %v: %s", code, err, errb)
	}
	dir := filepath.Join(g.state, "0123abcd0000")
	if _, err := os.Stat(filepath.Join(dir, shellRecordName)); err != nil {
		t.Fatalf("its record went first: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "work", "home", "d")); err != nil {
		t.Fatal(err)
	}
	g.sweepUntil(t, g.empty)
	g.gone(t, ShellExit, 4.0)
}

// A new credential whose gateway token could not be had gets one at the next heartbeat: the token from
// before went with the old credential, however far off its own end was.
func TestShellGatewayTokenFollowsItsCredential(t *testing.T) {
	t.Parallel()
	for name, renewed := range map[string]func(g *shellRig, on bool){
		"idle": func(g *shellRig, on bool) { g.set("/heartbeat", map[bool]int{true: http.StatusUnauthorized}[on]) },
		"near its end": func(g *shellRig, on bool) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.rootLife = 0 // the first lasted minutes
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newShellRig(t, func(c *HostConfig) { c.Heartbeat = 20 * time.Millisecond })
			if name != "idle" {
				g.rootLife = 10 * time.Minute
			}
			minted := func() int { return g.called("/api/v2/shells/" + testShell + "/credentials") }
			g.eng.inside = func(string) {
				g.set("/gateway-tokens", http.StatusBadGateway)
				was := minted()
				renewed(g, true)
				for minted() == was {
					time.Sleep(time.Millisecond)
				}
				renewed(g, false)
				time.Sleep(100 * time.Millisecond)
				g.mu.Lock()
				g.derived = 0
				g.mu.Unlock()
				g.set("/gateway-tokens", 0)
			}
			if code, _, errb, err := g.shell(t.Context(), "sleep 1", ""); err != nil || code != 0 {
				t.Fatalf("shell = %d %v: %s", code, err, errb)
			}
			if g.derived != 1 {
				t.Errorf("%d gateway tokens after the failure, want 1", g.derived)
			}
		})
	}
	g := newShellRig(t, func(c *HostConfig) { c.Heartbeat = 20 * time.Millisecond })
	if _, _, _, err := g.shell(t.Context(), "sleep 0.5", ""); err != nil || g.derived != 1 {
		t.Errorf("a shell that needs no renewal had %d gateway tokens (%v)", g.derived, err)
	}
}

// Two shells at once share nothing, and a host client that starts, or sweeps, meanwhile leaves them be.
func TestShellsAtOnceOutliveAHostClientsStart(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	both := make(chan struct{})
	var ready sync.WaitGroup
	ready.Add(2)
	g.eng.inside = func(string) { ready.Done(); <-both }
	done := make(chan string, 2)
	for i := range 2 {
		go func() {
			code, out, _, err := g.shell(t.Context(), fmt.Sprintf("echo $INTELLIGENCE_SHELL_ID; exit %d", i+4), "")
			done <- fmt.Sprint(code, " ", strings.TrimSpace(out), " ", err)
		}()
	}
	ready.Wait()
	if err := g.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.m.bgDone.Wait() // the sweep that goes on until Close is not among what ends by itself
	g.m.sweepShells(t.Context())
	if g.eng.live() != 2 || len(g.net.left()) != 2 {
		t.Errorf("swept away: %d containers, %v", g.eng.live(), g.net.left())
	}
	close(both)
	got := []string{<-done, <-done}
	slices.Sort(got)
	if len(got[0]) != len("4 "+testShell+" <nil>") || got[0][:2] != "4 " || got[1][:2] != "5 " || got[0][2:6] == got[1][2:6] {
		t.Errorf("shells = %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(g.state, "*", shellRecordName)); len(left) != 0 || g.eng.live() != 0 {
		t.Errorf("left %v", left)
	}
}

// A shell whose command was killed is cleared away by the next one, or by the host client; so is one that
// could not be removed, and the server hears of each.
func TestAShellLeftBehindIsClearedAway(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	dir := filepath.Join(g.state, "0123abcd0000")
	f, err := lockShell(dir, testShell) // its command: made a network and a container, then died
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.net.Create(t.Context(), testShell, netfw.Policy{}); err != nil {
		t.Fatal(err)
	}
	if err := g.eng.Run(t.Context(), ContainerSpec{Name: "ir-0123abcd0000-g0"}); err != nil {
		t.Fatal(err)
	}
	g.m.sweepShells(t.Context())
	if g.eng.live() != 1 {
		t.Fatal("swept a shell whose command lives")
	}
	_ = f.Close()
	g.sweepUntil(t, g.empty)
	g.gone(t, ShellLost, nil)

	// The daemon does not remove the container: an error, but the credential ends, and a sweep finishes.
	g.eng.failing = 3
	if _, _, _, err := g.shell(t.Context(), "true", ""); err == nil || !strings.Contains(err.Error(), "the daemon is busy") {
		t.Fatalf("err = %v", err)
	}
	if g.eng.live() != 1 || g.called("/api/v2/shells/"+testShell+"/end") == 0 {
		t.Fatalf("live %d, calls %v", g.eng.live(), g.calls)
	}
	g.sweepUntil(t, g.empty)
	if g.eng.live() != 0 {
		t.Error("left its container")
	}

	// The server is away as a shell ends: only its record stays, and says how it ended.
	g.set("/end", http.StatusBadGateway)
	if code, _, _, err := g.shell(t.Context(), "exit 7", ""); code != 7 || err == nil || !strings.Contains(err.Error(), "telling the server") {
		t.Fatalf("shell = %d %v", code, err)
	}
	left, _ := filepath.Glob(filepath.Join(g.state, "*", "*"))
	if g.eng.live() != 0 || len(left) != 1 || filepath.Base(left[0]) != shellRecordName {
		t.Fatalf("left %v", left)
	}
	g.set("/end", 0)
	g.sweepUntil(t, g.empty)
	g.gone(t, ShellExit, 7.0)

	// A record that says nothing: its command is about to write it, or died before it made anything.
	name := filepath.Join(dir, shellRecordName)
	if err := errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(name, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	g.m.sweepShells(t.Context())
	if _, err := os.Stat(name); err != nil {
		t.Fatalf("swept a record about to be written: %v", err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(name, old, old); err != nil {
		t.Fatal(err)
	}
	g.sweepUntil(t, g.empty)
}

// A credential that ended while the host slept is minted again for the same shell.
func TestShellOutlastsItsCredential(t *testing.T) {
	t.Parallel()
	g := newShellRig(t, func(c *HostConfig) { c.Heartbeat = 20 * time.Millisecond })
	g.set("/heartbeat", http.StatusUnauthorized)
	g.eng.inside = func(string) {
		for g.called("/api/v2/shells/"+testShell+"/credentials") < 2 || g.called("/api/v2/run-credentials/gateway-tokens irt_shell") < 2 {
			time.Sleep(5 * time.Millisecond)
		}
		g.set("/heartbeat", 0)
	}
	code, _, errb, err := g.shell(t.Context(), "sleep 0.2", "")
	if err != nil || code != 0 || strings.Contains(errb, "renewed") {
		t.Fatalf("shell = %d %v: %s", code, err, errb)
	}
	g.gone(t, ShellExit, 0.0)
}

func TestShellSocketServesOnlyGitsCredentials(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	codes := map[string]int{}
	g.eng.inside = func(string) {
		c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(g.state, "0123abcd0000", "io", AgentSockName))
		}}}
		for _, p := range []string{gitCredentialRoute, TryRoute, scheduleRoutes, "/api/sql", "/api/v2/shells", "/v2/bot-turns/" + testShell + "/sql",
			"/api/workflow-runs/" + testShell + "/moves", "/api/workflow-runs/" + testShell + "/secrets/fetch"} {
			resp, err := c.Post("http://agent"+p, "application/json", strings.NewReader(`{"host":"github.com","path":"acme/app"}`))
			if err != nil {
				t.Error(err)
				return
			}
			_ = resp.Body.Close()
			codes[p] = resp.StatusCode
		}
	}
	if _, _, _, err := g.shell(t.Context(), "true", ""); err != nil {
		t.Fatal(err)
	}
	for p, code := range codes {
		if want := map[bool]int{true: http.StatusOK, false: http.StatusForbidden}[p == gitCredentialRoute]; code != want {
			t.Errorf("%s: %d, want %d", p, code, want)
		}
	}
	if len(codes) != 8 || g.called("/api/v2/run-credentials/git-credential irt_shell") != 1 {
		t.Errorf("codes %v, calls %v", codes, g.calls)
	}
}

func TestAttachArgs(t *testing.T) {
	t.Parallel()
	got := attachArgs("c", "1:1", WorkDir, []string{"x"}, ShellSpec{TTY: true, Env: []string{"TERM=xterm"}})
	if !slices.Equal(got, []string{"exec", "--interactive", "--user", "1:1", "--workdir", WorkDir, "--tty", "--env", "TERM=xterm", "c", "x"}) {
		t.Errorf("with a terminal: %v", got)
	}
	if got := attachArgs("c", "1:1", WorkDir, []string{"x"}, ShellSpec{}); slices.Contains(got, "--tty") {
		t.Errorf("without one: %v", got)
	}
}

// Attach passes the exit status on, and ends with ctx.
func TestDockerAttach(t *testing.T) {
	t.Parallel()
	docker := filepath.Join(t.TempDir(), "docker")
	// A parallel fork can inherit a writable descriptor until exec,
	// leaving this fixture temporarily busy when Attach starts it.
	writeDocker := func(script string) {
		t.Helper()
		syscall.ForkLock.RLock()
		err := os.WriteFile(docker, []byte("#!/bin/sh\n"+script+"\n"), 0o755)
		syscall.ForkLock.RUnlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	writeDocker(`read code; [ "$code" != wait ] || exec sleep 20; echo "got $code"; exit "$code"`)
	var out bytes.Buffer
	code, err := Docker{Command: docker}.Attach(t.Context(), "c", "1:1", WorkDir, nil, ShellSpec{Stdin: strings.NewReader("5\n"), Stdout: &out})
	if err != nil || code != 5 || out.String() != "got 5\n" {
		t.Errorf("Attach = %d %v %q", code, err, out.String())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := (Docker{Command: docker}).Attach(ctx, "c", "1:1", WorkDir, nil, ShellSpec{Stdin: strings.NewReader("wait\n")}); !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 10*time.Second {
		t.Errorf("Attach = %v after %s", err, time.Since(began))
	}
	writeDocker("kill -PIPE $$") // its reader went away
	if code, err := (Docker{Command: docker}).Attach(t.Context(), "c", "1:1", WorkDir, nil, ShellSpec{}); err != nil || code != 141 {
		t.Errorf("killed by a signal = %d %v", code, err)
	}
	if _, err := (Docker{Command: "/nonexistent"}).Attach(t.Context(), "c", "1:1", WorkDir, nil, ShellSpec{}); err == nil {
		t.Error("no docker is no error")
	}
}

func TestKnownTerm(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := errors.Join(os.Mkdir(filepath.Join(dir, "s"), 0o755), os.WriteFile(filepath.Join(dir, "s", "screen"), nil, 0o644)); err != nil {
		t.Fatal(err)
	}
	for term, want := range map[string]string{"screen": "screen", "": "xterm-256color", "xterm-new": "xterm-256color", "../s/screen": "xterm-256color", ".": "xterm-256color"} {
		if got := knownTerm(term, dir); got != want {
			t.Errorf("knownTerm(%q) = %q, want %q", term, got, want)
		}
	}
}

// A shell killed by a signal reports it as shells do.
func TestShellKilledBySignal(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	g := newShellRig(t)
	if code, _, errb, err := g.shell(t.Context(), "kill -9 $$", ""); err != nil || code != 137 {
		t.Fatalf("shell = %d %v: %s", code, err, errb)
	}
	g.gone(t, ShellExit, 137.0)
}
