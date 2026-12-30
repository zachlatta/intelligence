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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// tryRig is a V2 run of a repository without an environment file, ready, on a host whose containers
// run the real runner.
type tryRig struct {
	*startRig
	eng    *serviceEngine
	work   string
	bare   string
	socket string
}

func newTryRig(t *testing.T, files map[string]string) *tryRig {
	t.Helper()
	rig, eng := newServiceRig(t)
	files["README.md"] = "hello\n"
	repo, src := repoWith(t, files)
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err != nil {
		t.Fatal(err)
	}
	return &tryRig{startRig: rig, eng: eng, work: filepath.Join(rig.dir, "work", "app"), bare: filepath.Join(filepath.Dir(src), "app.git"),
		socket: filepath.Join(rig.dir, "io", AgentSockName)}
}

func (g *tryRig) commit(t *testing.T, files map[string]string) string {
	t.Helper()
	writeFiles(t, g.work, files)
	gitT(t, g.work, "add", "-A")
	gitT(t, g.work, "commit", "-q", "--allow-empty", "-m", "a change")
	return gitT(t, g.work, "rev-parse", "HEAD")
}

// ask is `intelligence environment try`'s request, until ctx ends: the status, and the answer so far.
func (g *tryRig) ask(ctx context.Context, commit string) (code int, said string, res *TryResult) {
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", g.socket)
	}}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://run"+TryRoute, strings.NewReader(`{"commit":"`+commit+`"}`))
	if err != nil {
		return 0, err.Error(), nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err.Error(), nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		var out struct{ Message string }
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.Message, nil
	}
	for dec := json.NewDecoder(resp.Body); ; {
		var u TryUpdate
		if dec.Decode(&u) != nil {
			return resp.StatusCode, said, nil
		}
		if u.Result != nil {
			return resp.StatusCode, said, u.Result
		}
		said += u.Line + "\n"
	}
}

func (g *tryRig) try(t *testing.T, commit string) (string, TryResult) {
	t.Helper()
	code, said, res := g.ask(t.Context(), commit)
	if res == nil {
		t.Fatalf("trying %s: %d %s", commit, code, said)
	}
	return said, *res
}

// tryContainers are the containers left that are not the run's own.
func (g *tryRig) tryContainers() []string {
	return slices.DeleteFunc(g.eng.left(), func(c string) bool {
		return strings.HasPrefix(c, containerOf(0)) || strings.HasPrefix(c, containerOf(1))
	})
}

func (g *tryRig) assertGone(t *testing.T) {
	t.Helper()
	if left := g.tryContainers(); len(left) != 0 {
		t.Errorf("the try left %v", left)
	}
	for _, id := range g.nw.left() {
		if id != startRun {
			t.Errorf("the try left network %s", id)
		}
	}
	if exists(filepath.Join(g.dir, tryDirName)) {
		t.Error("the try left its directory")
	}
}

var tryService = "services:\n  - name: postgres\n    image: " + pgImage + "\n    ready: pg_isready -h 127.0.0.1\n    memoryMB: 700\n"

// A commit whose file is wrong fails its try with the command, exit code and output; the next one
// passes. Each has its services, network and directories to itself, gone when it ends, and the host
// tells the server how it went. The run's own container, pinned environment and logins stay as they are.
func TestTryProvesACommitsEnvironment(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	pinned, _ := os.ReadFile(filepath.Join(g.dir, "io", EnvPinnedName))
	record, _ := os.ReadFile(filepath.Join(g.dir, "run.json"))
	bad := g.commit(t, map[string]string{EnvironmentFile: "version: 1\n" + tryService + "setup: [\"echo token=hunter2; echo no such table; exit 7\"]\n"})
	svc := func(n int) string { return []string{"ir-feed00000000-g0-postgres", "ir-feed00010000-g0-postgres"}[n] }
	g.eng.mu.Lock()
	g.eng.ready[svc(0)], g.eng.ready[svc(1)] = 2, 2
	g.eng.mu.Unlock()
	_, res := g.try(t, bad)
	if res.Result != TryFailed || res.Commit != bad || !strings.Contains(res.Error, "exit 7") || !strings.Contains(res.Error, "no such table") || strings.Contains(res.Error, "hunter2") {
		t.Fatalf("a bad setup: %+v", res)
	}
	g.assertGone(t)

	good := g.commit(t, map[string]string{EnvironmentFile: "version: 1\n" + tryService +
		"setup:\n  - git log --format=%s > made; git rev-parse HEAD origin/main >> made; git rev-parse --abbrev-ref HEAD >> made\n  - ls -a \"$TEST_IO\" > saw; cat \"$TEST_IO/" + GatewayName + "\" >> saw; env >> saw; ls -a \"$HOME\" >> saw\n" +
		"  - cp made saw " + filepath.Join(filepath.Dir(g.bare), "") + "/\ncheck: test -s made\n"})
	said, res := g.try(t, good)
	if res.Result != TryPassed || res.Error != "" {
		t.Fatalf("the fixed file: %+v\n%s", res, said)
	}
	var phases []string
	for _, p := range res.Phases {
		phases = append(phases, p.Phase)
		if !strings.Contains(said, "  "+p.Phase) {
			t.Errorf("it did not print %s:\n%s", p.Phase, said)
		}
	}
	if want := []string{PhaseServices, PhaseSetup, PhaseCheck}; !slices.Equal(phases[len(phases)-3:], want) {
		t.Errorf("phases %v", phases)
	}
	g.assertGone(t)
	made, _ := os.ReadFile(filepath.Join(filepath.Dir(g.bare), "made"))
	if want := "a change\na change\nfirst\n" + good + "\n" + good + "\nwf-task-1\n"; string(made) != want {
		t.Errorf("the checkout it was set up in:\n%s\nwant:\n%s", made, want)
	}
	saw, _ := os.ReadFile(filepath.Join(filepath.Dir(g.bare), "saw"))
	for _, no := range []string{AgentSockName, "igt_test", "irt_", EnvProofName + "\n", "PDW_", "CLAUDE.md"} {
		if strings.Contains(string(saw), no) {
			t.Errorf("the try's setup saw %q:\n%s", no, saw)
		}
	}
	if !strings.Contains(string(saw), "igt_setup") {
		t.Errorf("the try's setup has no way out:\n%s", saw)
	}

	tried := g.srv.tried()
	if len(tried) != 2 || tried[0].Result != TryFailed || tried[0].Commit != bad || tried[1].Result != TryPassed || tried[1].Commit != good {
		t.Errorf("the server was told %+v", tried)
	}
	// The run is as it was.
	if now, _ := os.ReadFile(filepath.Join(g.dir, "io", EnvPinnedName)); string(now) != string(pinned) {
		t.Errorf("the run's pinned environment became %s", now)
	}
	if now, _ := os.ReadFile(filepath.Join(g.dir, "run.json")); string(now) != string(record) {
		t.Errorf("the run's record became %s", now)
	}
	if g.srv.pins != 1 || g.gatewayToken(t) != "igt_test" || g.sockAnswer(t) != http.StatusOK {
		t.Errorf("the run after its tries: %d pins, token %s", g.srv.pins, g.gatewayToken(t))
	}
	if n := len(g.srv.phases()); g.srv.phases()[n-1] != PhaseReady {
		t.Errorf("the run's phases %v", g.srv.phases())
	}
	entries, _ := os.ReadDir(filepath.Join(g.dir, "io"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "try-") {
			t.Errorf("the run's io directory keeps %s", e.Name())
		}
	}
}

// What a try's container is given holds nothing of the run's: its mounts are the try's own (and the
// host's binary and tools, which every container has, read-only), and its environment has no agent
// socket, PDW, token or id of the run's. Its network and its services' are its own.
func TestATryHasNothingToSteal(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	if err := os.WriteFile(filepath.Join(g.dir, "work", "home", "login"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	commit := g.commit(t, map[string]string{EnvironmentFile: "version: 1\n" + strings.Replace(tryService, "    ready: pg_isready -h 127.0.0.1\n", "", 1)})
	if _, res := g.try(t, commit); res.Result != TryPassed {
		t.Fatalf("%+v", res)
	}
	g.eng.mu.Lock()
	defer g.eng.mu.Unlock()
	if len(g.eng.started) != 2 || len(g.eng.specs) != 1 {
		t.Fatalf("%d containers and %d services", len(g.eng.started), len(g.eng.specs))
	}
	s, svc := g.eng.started[1], g.eng.specs[0]
	id := g.srv.tried()[0].ID
	for _, m := range s.Mounts {
		if !m.ReadOnly && !strings.HasPrefix(m.Source, filepath.Join(g.dir, tryDirName)+"/") {
			t.Errorf("it can write %s", m.Source)
		}
		if m.ReadOnly && m.Target != RunnerBinary && m.Target != ToolsDir {
			t.Errorf("it can read %s", m.Source)
		}
	}
	want := []string{"GOTMPDIR", "HOME", EnvRepo, EnvBranch, EnvEnvironment, EnvIO, EnvPaseo, EnvRunID, EnvSecretDir, EnvTry, EnvWork}
	slices.Sort(want)
	if got := sortedKeys(s.Env); !slices.Equal(got, want) {
		t.Errorf("its environment names %v, want %v", got, want)
	}
	for k, v := range s.Env {
		if strings.Contains(v, startRun) || strings.Contains(v, "irt_") || strings.Contains(v, "igt_") {
			t.Errorf("%s=%s", k, v)
		}
	}
	if s.Env[EnvRunID] != id || s.Labels[LabelRun] != id || svc.RunID != id {
		t.Errorf("the try is not itself: %+v %+v", s, svc)
	}
	for _, n := range [][]string{s.Network, svc.Network} {
		if line := strings.Join(n, " "); !strings.Contains(line, "--network ir-feed00000000 ") || strings.Contains(line, "0123abcd") {
			t.Errorf("its network: %s", line)
		}
	}
	if s.MemoryMB != 4096 || s.CPUs != 2 || svc.Service.MemoryMB != 700 || s.Image != g.eng.started[0].Image {
		t.Errorf("its size: %+v", s)
	}
}

// Only the host's proof makes a pass: a setup that writes the container's status, or hands back a proof
// of its own, fails.
func TestATrysSetupCannotPassItself(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	for name, forge := range map[string]string{
		"status": "",
		"proof":  "echo mine > \"$TEST_IO/" + EnvDoneName + "\"; ",
	} {
		commit := g.commit(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [sh ./forge]\ncheck: exit 1\n",
			"forge": forge + "echo '{\"phase\":\"ready\"}' > \"$TEST_IO/" + StatusName + "\"; sleep 3\n"})
		if _, res := g.try(t, commit); res.Result != TryFailed || !strings.Contains(res.Error, "still running") {
			t.Errorf("%s: %+v", name, res)
		}
	}
	for _, s := range g.srv.tried() {
		if s.Result != TryFailed {
			t.Errorf("recorded %+v", s)
		}
	}
}

// An agent asks for a try and can do nothing else about one: its socket has no route to the server's
// record of them.
func TestAnAgentCannotRecordATry(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", g.socket)
	}}}
	for _, p := range []string{"/api/v2/runs/" + startRun + "/environment/tries", "/api/v2/runs/" + startRun + "/environment/tries/x/finish",
		"/api/workflow-runs/" + startRun + "/environment/tries", TryRoute + "/finish"} {
		resp, err := c.Post("http://run"+p, "application/json", strings.NewReader(`{"container_id":"`+containerOf(0)+`","result":"passed"}`))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s answered %d", p, resp.StatusCode)
		}
	}
	if n := len(g.srv.tried()); n != 0 {
		t.Errorf("%d tries", n)
	}
}

var slowEnvironment = "version: 1\n" + "services: [{name: postgres, image: " + pgImage + "}]\nsetup: [\"touch $HOME/began; sleep 60\"]\n"

// begin starts a try that stays in its setup.
func (g *tryRig) begin(t *testing.T) (commit string, end <-chan *TryResult) {
	t.Helper()
	commit = g.commit(t, map[string]string{EnvironmentFile: slowEnvironment})
	out := make(chan *TryResult, 1)
	go func() {
		_, _, res := g.ask(context.Background(), commit)
		out <- res
	}()
	waitFor(t, "setup of the try", func() bool { return exists(filepath.Join(g.dir, tryDirName, "work", "home", "began")) })
	if len(g.tryContainers()) != 2 || len(g.nw.left()) != 2 {
		t.Fatalf("a running try has %v on %v", g.tryContainers(), g.nw.left())
	}
	return commit, out
}

// Whatever ends the run, or the time a try has, removes the try's container, services, network and
// files, and none of it is taken for a pass.
func TestATryIsRemovedOnEveryPath(t *testing.T) {
	t.Parallel()
	gen := 0
	for name, c := range map[string]struct {
		end    func(t *testing.T, g *tryRig)
		result string
	}{
		"the run's end": {func(t *testing.T, g *tryRig) {
			if _, err := g.m.Remove(t.Context(), startRun, false); err != nil {
				t.Fatal(err)
			}
		}, TryInterrupted},
		"a lost host's cleanup": {func(t *testing.T, g *tryRig) {
			if _, err := g.m.RemoveCommand(t.Context(), RemoveRequest{RunID: startRun, ContainerID: containerOf(0), Generation: &gen, Abandoned: true,
				CommandID: landCmd}); err != nil {
				t.Fatal(err)
			}
		}, TryInterrupted},
		"a new container": {func(t *testing.T, g *tryRig) {
			spec := envSpec("file://"+g.bare, 1)
			if _, err := g.m.Create(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
		}, TryInterrupted},
		"the host client stopping": {func(_ *testing.T, g *tryRig) { g.m.Close() }, TryInterrupted},
		"its limit": {func(t *testing.T, g *tryRig) {
			waitFor(t, "end at the limit", func() bool { return g.srv.tried()[0].Result != "" })
		}, TryFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTryRig(t, map[string]string{})
			if c.result == TryFailed {
				g.srv.mu.Lock()
				g.srv.tryTime = 12 // its setup has begun by then, on a busy host too
				g.srv.mu.Unlock()
			}
			g.begin(t)
			c.end(t, g)
			g.assertGone(t)
			if got := g.srv.tried()[0]; got.Result != c.result || (c.result == TryFailed && !strings.Contains(got.Error, "limit, 12s")) {
				t.Errorf("recorded %+v", got)
			}
		})
	}
}

// A host client that died mid-try leaves it running; the next one removes it when it starts, and says
// it was interrupted. A removal of the run by a host client that never saw the try does too.
func TestADeadHostClientsTryIsRemoved(t *testing.T) {
	t.Parallel()
	for name, next := range map[string]func(ctx context.Context, m *Manager) error{
		"it starts":          func(ctx context.Context, m *Manager) error { return m.Resume(ctx) },
		"it removes the run": func(ctx context.Context, m *Manager) error { _, err := m.Remove(ctx, startRun, false); return err },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTryRig(t, map[string]string{})
			// What a killed host client leaves: this process cannot be one, so it is laid out.
			id := "feed0000-0000-4000-8000-00000000c0de"
			dir := filepath.Join(g.dir, tryDirName)
			writeFiles(t, dir, map[string]string{tryRecordName: `{"id":"` + id + `"}`, "work/app/README.md": "hello\n", "io/" + GatewayName: "{}"})
			if err := os.Chmod(filepath.Join(dir, "work", "app"), 0o555); err != nil { // as a setup can leave one
				t.Fatal(err)
			}
			g.srv.mu.Lock()
			g.srv.tries = append(g.srv.tries, stubTry{ID: id})
			g.srv.mu.Unlock()
			g.eng.startEngine.mu.Lock()
			g.eng.running["ir-feed00000000-g0"], g.eng.running["ir-feed00000000-g0-postgres"] = true, true
			g.eng.startEngine.mu.Unlock()
			if _, err := g.nw.Create(t.Context(), id, g.cfg.Policy); err != nil {
				t.Fatal(err)
			}
			if len(g.tryContainers()) != 2 {
				t.Fatalf("left %v", g.tryContainers())
			}
			m, err := NewManager(g.cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.Close)
			if err := next(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			g.assertGone(t)
			if got := g.srv.tried()[0].Result; name == "it starts" && got != TryInterrupted {
				t.Errorf("recorded %q", got)
			}
		})
	}
}

// What a try could not remove is tried again: by the next heartbeat, and before the next try.
func TestATryThatCouldNotBeRemovedIsRemovedLater(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	g.begin(t)
	r := g.m.get(startRun)
	// The network cannot be removed: the record of the try stays.
	g.nw.mu.Lock()
	g.nw.removeErr = os.ErrPermission
	g.nw.mu.Unlock()
	if err := g.m.dropTry(t.Context(), g.dir); err == nil || readTryRecord(g.dir).ID == "" {
		t.Fatalf("a failed removal: %v", err)
	}
	if err := g.m.dropIdleTry(t.Context(), r); err != nil {
		t.Fatalf("a running try is not idle: %v", err)
	}
	g.nw.mu.Lock()
	g.nw.removeErr = nil
	g.nw.mu.Unlock()
	r.tries.stop(time.Minute)
	g.assertGone(t)
}

// A run has one try at a time. A caller that went away finds the same try again, or how it ended.
func TestOneTryAtATime(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	other := g.commit(t, map[string]string{EnvironmentFile: "version: 1\n"})
	go4 := filepath.Join(filepath.Dir(g.bare), "go")
	commit := g.commit(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [\"while [ ! -e " + go4 + " ]; do sleep 0.05; done\"]\n"})
	ctx, cancel := context.WithCancel(t.Context())
	gone := make(chan struct{})
	go func() { defer close(gone); g.ask(ctx, commit) }()
	waitFor(t, "try", func() bool { return len(g.srv.tried()) == 1 })
	if code, msg, _ := g.ask(t.Context(), other); code != http.StatusConflict || !strings.Contains(msg, "one at a time") {
		t.Errorf("a second try: %d %s", code, msg)
	}
	cancel()
	<-gone
	if err := os.WriteFile(go4, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "end", func() bool { return g.srv.tried()[0].Result == TryPassed })
	if said, res := g.try(t, commit); res.Result != TryPassed || !strings.Contains(said, "Trying "+commit[:12]) || len(g.srv.tried()) != 1 {
		t.Errorf("asked again: %+v, %d tries\n%s", res, len(g.srv.tried()), said)
	}
	// Its end was heard: now it is a new one.
	if _, res := g.try(t, commit); res.Result != TryPassed || len(g.srv.tried()) != 2 {
		t.Errorf("tried again: %+v, %d tries", res, len(g.srv.tried()))
	}
}

// A try is over by the time its result can be read: a caller that asks for another commit at that
// moment is not told that one is running.
func TestAnotherTryTheMomentOneEnds(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	r := g.m.get(startRun)
	first, second := gitT(t, g.work, "rev-parse", "HEAD"), g.commit(t, nil) // neither has a file: both are refused
	one, err := g.m.startTry(r, first)
	if err != nil {
		t.Fatal(err)
	}
	// Holding its updates holds its result back at the last step before anyone can read it.
	one.mu.Lock()
	early := len(one.updates)
	for deadline := time.Now().Add(5 * time.Second); !one.ended() && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	two, err := g.m.startTry(r, second)
	one.mu.Unlock()
	if early != 0 {
		t.Fatal("the try ended before the test could hold its result")
	}
	if err != nil {
		t.Fatalf("another commit, as the result is handed out: %v", err)
	}
	// The one that was replaced still tells its caller how it ended.
	for _, c := range []*envTry{one, two} {
		if res := resultOf(t, c); res.Result != TryRefused || res.Commit != c.commit {
			t.Errorf("%s: %+v", c.commit, res)
		}
	}
	// And as a caller meets it: another commit, as soon as each result is read.
	for i := range 10 {
		next, err := g.m.startTry(r, []string{first, second}[i%2])
		if err != nil {
			t.Fatalf("try %d: %v", i, err)
		}
		resultOf(t, next)
	}
}

// resultWriter is a caller of serveTry that does something the moment it is given the result.
type resultWriter struct {
	*httptest.ResponseRecorder
	onResult func() error
}

func (w resultWriter) Write(b []byte) (int, error) {
	if strings.Contains(string(b), `"result":{`) {
		if err := w.onResult(); err != nil {
			return 0, err
		}
	}
	return w.ResponseRecorder.Write(b)
}

// The same commit, asked for the moment its result is read, is a new try, not the old result again.
// A result that could not be given is found again.
func TestTheSameTryTheMomentOneEnds(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	r := g.m.get(startRun)
	commit := gitT(t, g.work, "rev-parse", "HEAD")
	try := func() *envTry {
		t.Helper()
		found, err := g.m.startTry(r, commit)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	serve := func(onResult func() error) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, TryRoute, strings.NewReader(`{"commit":"`+commit+`"}`))
		agentProxy{m: g.m, r: r}.serveTry(resultWriter{httptest.NewRecorder(), onResult}, req)
	}
	one := try()
	serve(func() error { return os.ErrClosed })
	if try() != one {
		t.Fatal("a result nobody was given is lost")
	}
	var two *envTry
	serve(func() error { two = try(); return nil })
	if two == nil || two == one {
		t.Fatal("asked again as its result was read, it is the old try")
	}
	resultOf(t, two)
}

// resultOf waits for a try's result, and returns the moment it can be read.
func resultOf(t *testing.T, try *envTry) TryResult {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		updates, more := try.from(0)
		if n := len(updates); n > 0 && updates[n-1].Result != nil {
			return *updates[n-1].Result
		}
		select {
		case <-more:
		case <-timeout:
			t.Fatal("no result")
		}
	}
}

// A try that cannot start says why, and starts nothing.
func TestTriesThatDoNotStart(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	none := gitT(t, g.work, "rev-parse", "HEAD")
	broken := g.commit(t, map[string]string{EnvironmentFile: "version: 1\nservcies: []\n"})
	good := g.commit(t, map[string]string{EnvironmentFile: "version: 1\n"})
	if err := os.Remove(filepath.Join(g.work, EnvironmentFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../README.md", filepath.Join(g.work, EnvironmentFile)); err != nil {
		t.Fatal(err)
	}
	link := g.commit(t, nil)
	for what, c := range map[string]struct{ commit, result, want string }{
		"no file":      {none, TryRefused, "nothing to try"},
		"a bad file":   {broken, TryFailed, `unknown key "servcies"`},
		"a symlink":    {link, TryRefused, "not a regular file"},
		"no such":      {strings.Repeat("a", 40), TryRefused, "is not in the run's checkout"},
		"not a commit": {gitT(t, g.work, "rev-parse", "HEAD:README.md"), TryRefused, "is not in the run's checkout"},
	} {
		if _, res := g.try(t, c.commit); res.Result != c.result || !strings.Contains(res.Error, c.want) {
			t.Errorf("%s: %+v", what, res)
		}
	}
	g.srv.mu.Lock()
	g.srv.noTry = "a try needs 5.0 GiB memory"
	g.srv.mu.Unlock()
	if _, res := g.try(t, good); res.Result != TryRefused || !strings.Contains(res.Error, "no room now, try again later: a try needs 5.0 GiB memory") {
		t.Errorf("no room: %+v", res)
	}
	if code, _, _ := g.ask(t.Context(), "HEAD"); code != http.StatusBadRequest {
		t.Errorf("a name for a commit: %d", code)
	}
	if n := len(g.srv.tried()); n != 0 || len(g.eng.started) != 1 {
		t.Errorf("%d tries booked, %d containers", n, len(g.eng.started))
	}
}

// The commit in a try is a checkout of it as a clone would have it once landed: its history and tags,
// executable files, and no other commit's files. Packs that are not the commit's are refused.
func TestATrysCloneIsTheCommit(t *testing.T) {
	t.Parallel()
	repo, src := repoWith(t, map[string]string{"old.txt": "old\n", "run.sh*": "#!/bin/sh\necho ran\n", EnvironmentFile: "version: 1\n"})
	gitT(t, src, "tag", "-a", "v1.0", "-m", "one")
	gitT(t, src, "rm", "-q", "old.txt")
	gitT(t, src, "commit", "-q", "-m", "second")
	sha := gitT(t, src, "rev-parse", "HEAD")
	gitT(t, src, "commit", "-q", "--allow-empty", "-m", "later")
	gitT(t, src, "tag", "later")
	// A replacement ref shows another commit in its place, here, and changes nothing of what is tried.
	gitT(t, src, "replace", sha, gitT(t, src, "rev-parse", sha+"~1"))
	c := testConfig(t, repo)
	c.Try, c.Environment = true, true
	packed := filepath.Join(c.IO, TryCommitDir)
	if _, err := writeTryCommit(t.Context(), gateEnv(t), src, "main", sha, "", packed); err != nil {
		t.Fatal(err)
	}
	env, err := c.cleanGitEnv(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(c.Work, 0o700); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(c.Work, "app")
	if err := c.cloneTryCommit(t.Context(), env, repo, to); err != nil {
		t.Fatal(err)
	}
	gitT(t, to, "checkout", "-q", "-B", "work", "origin/main")
	if got := gitT(t, to, "rev-parse", "HEAD"); got != sha {
		t.Errorf("HEAD is %s", got)
	}
	if got := gitT(t, to, "describe"); !strings.HasPrefix(got, "v1.0-1-g") {
		t.Errorf("described as %s", got)
	}
	if tags := gitT(t, to, "tag"); tags != "v1.0" {
		t.Errorf("tags %q", tags)
	}
	if fi, err := os.Stat(filepath.Join(to, "run.sh")); err != nil || fi.Mode()&0o100 == 0 || exists(filepath.Join(to, "old.txt")) {
		t.Errorf("its files: %v", err)
	}
	if s := gitT(t, to, "status", "--porcelain"); s != "" {
		t.Errorf("not clean: %s", s)
	}

	b, _ := os.ReadFile(filepath.Join(packed, tryCommitName))
	if err := os.WriteFile(filepath.Join(packed, tryCommitName), []byte(strings.Replace(string(b), sha, strings.Repeat("b", 40), 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.cloneTryCommit(t.Context(), env, "file:///nowhere/app", filepath.Join(c.Work, "forged")); err == nil || !strings.Contains(err.Error(), "are not commit") {
		t.Errorf("a pack of another commit: %v", err)
	}
}

// A try starts from its packed commit even when its container is told of a saved copy too, which it
// does not look for.
func TestATryWithASavedCopyIsTheCommit(t *testing.T) {
	t.Parallel()
	repo, src := repoWith(t, map[string]string{"a.txt": "one\n"})
	saved := gitT(t, src, "rev-parse", "HEAD")
	gitT(t, src, "commit", "-q", "--allow-empty", "-m", "tried")
	sha := gitT(t, src, "rev-parse", "HEAD")
	made := testConfig(t, repo)
	c, err := ConfigFromEnv(func(k string) string {
		return map[string]string{EnvRunID: made.RunID, EnvRepo: made.Repo, EnvBranch: made.Branch, EnvIO: made.IO, EnvWork: made.Work,
			EnvTry: "on", EnvSavedCopy: saved}[k]
	})
	if err != nil || !c.Try || c.SavedCopy != saved {
		t.Fatalf("try %v, saved copy %q (%v)", c.Try, c.SavedCopy, err)
	}
	if _, err := writeTryCommit(t.Context(), gateEnv(t), src, "main", sha, "", filepath.Join(c.IO, TryCommitDir)); err != nil {
		t.Fatal(err)
	}
	env, err := made.cleanGitEnv(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(c.Work, 0o700); err != nil {
		t.Fatal(err)
	}
	// There is no copy in the work directory, and no such origin: only the packed commit can serve.
	to := filepath.Join(c.Work, "app")
	base, start, err := c.cloneOnto(t.Context(), env, "file:///nowhere/app", to, true, false)
	if err != nil || base != "main" || start != sha {
		t.Fatalf("base %q, start %q (%v)", base, start, err)
	}
	if head := gitT(t, to, "rev-parse", "HEAD"); head != sha {
		t.Errorf("HEAD is %s, want %s", head, sha)
	}
}

// A run's credential renewed during a try ends the token the try had: it gets another.
func TestATrySurvivesARenewedCredential(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	g.begin(t)
	name := filepath.Join(g.dir, tryDirName, "io", GatewayName)
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	g.m.get(startRun).setRoot(rootCredential{Token: "irt_renewed", HardExpiresAt: time.Now().Add(time.Hour)})
	waitFor(t, "new token", func() bool { return exists(name) })
	if tok, err := readGateway(filepath.Dir(name)); err != nil || tok.Token != "igt_setup" {
		t.Errorf("%+v %v", tok, err)
	}
}

// A setup makes its container's status a FIFO, or a link to a device or a file of the host's. The host neither
// waits on it nor reads it, and the try ends when its run does, removed.
func TestATrysStatusThatIsNoFile(t *testing.T) {
	t.Parallel()
	outside := filepath.Join(t.TempDir(), "status")
	if err := os.WriteFile(outside, []byte(`{"phase":"ready"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]string{
		"a FIFO":                     "mkfifo \"$TEST_IO/status\"; mv -f \"$TEST_IO/status\" \"$TEST_IO/" + StatusName + "\"",
		"a link to a device":         "ln -sf /dev/zero \"$TEST_IO/" + StatusName + "\"",
		"a link to the run's record": "ln -sf ../../run.json \"$TEST_IO/" + StatusName + "\"",
		"a link to a host's file":    "ln -sf " + outside + " \"$TEST_IO/" + StatusName + "\"",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, how := range []string{"limit", "removal"} {
				t.Run(how, func(t *testing.T) {
					t.Parallel()
					g := newTryRig(t, map[string]string{})
					if how == "limit" {
						g.srv.mu.Lock()
						g.srv.tryTime = 12 // its setup has begun by then, on a busy host too
						g.srv.mu.Unlock()
					}
					commit := g.commit(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [sh ./spoil]\n", "spoil": spoil + "\ntouch $HOME/began\nsleep 60\n"})
					end := askLater(g, commit)
					waitFor(t, "spoiled status", func() bool { return exists(filepath.Join(g.dir, tryDirName, "work", "home", "began")) })
					if _, err := ReadStatus(filepath.Join(g.dir, tryDirName, "io")); err == nil {
						t.Error("the host read it")
					}
					if how == "removal" {
						time.Sleep(300 * time.Millisecond) // the host has met it by now
						began := time.Now()
						if _, err := g.m.Remove(t.Context(), startRun, false); err != nil {
							t.Fatal(err)
						}
						if took := time.Since(began); took > 30*time.Second {
							t.Errorf("the removal took %s", took)
						}
					}
					if res := <-end; res != nil && res.Result == TryPassed {
						t.Errorf("%+v", res)
					}
					g.assertGone(t)
					if got := g.srv.tried()[0].Result; got != TryFailed && got != TryInterrupted {
						t.Errorf("recorded %q", got)
					}
				})
			}
		})
	}
}

func askLater(g *tryRig, commit string) <-chan *TryResult {
	out := make(chan *TryResult, 1)
	go func() {
		_, _, res := g.ask(context.Background(), commit)
		out <- res
	}()
	return out
}

// Whatever a container puts in place of a result or a checkpoint's file, the host reads files only, of
// its io directory, and no more of one than a result can be.
func TestTheHostReadsOnlyFilesOfAGuests(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	io := filepath.Join(base, "io")
	writeFiles(t, base, map[string]string{"host/" + MetaName: `{"head":"` + strings.Repeat("a", 40) + `"}`, "io/gate/x": ""})
	if err := os.Symlink(filepath.Join(base, "host"), filepath.Join(io, "linked")); err != nil {
		t.Fatal(err)
	}
	big, err := os.Create(filepath.Join(io, StatusName))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(big.Truncate(maxGuestFile+1), big.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMeta(filepath.Join(io, "linked")); err == nil {
		t.Error("read through a linked directory")
	}
	if _, err := ReadStatus(io); err == nil || !strings.Contains(err.Error(), "over 33554432 bytes") {
		t.Errorf("a file with no end: %v", err)
	}
	// Each reader gives its own limit: a result over 4 MiB is refused where another file would not be.
	writeFiles(t, io, map[string]string{"large/" + GateResultName: strings.Repeat(" ", maxAttemptResultBytes+1)})
	if _, err := ReadGateResult(filepath.Join(io, "large")); err == nil || !strings.Contains(err.Error(), "over 4194304 bytes") {
		t.Errorf("a result over its limit: %v", err)
	}
	if b, err := readGuestResult(filepath.Join(io, "large")+"/", GateResultName, maxGuestFile); err != nil || len(b) != maxAttemptResultBytes+1 {
		t.Errorf("%d bytes within the limit given (%v)", len(b), err)
	}
	// A FIFO in the directory's place is not waited for.
	if err := syscall.Mkfifo(filepath.Join(io, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMeta(filepath.Join(io, "fifo")); err == nil {
		t.Error("read from a FIFO in a directory's place")
	}
	for _, name := range []string{GateResultName, LandResultName, VerifyResultName, MetaName, BundleName} {
		if err := syscall.Mkfifo(filepath.Join(io, "gate", name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(io, "gate")
	_, e1 := ReadGateResult(dir)
	_, e2 := ReadLandResult(dir)
	_, e3 := ReadVerifyResult(dir)
	_, e4 := ReadMeta(dir)
	e5 := (&Manager{}).upload(t.Context(), "http://127.0.0.1:0", dir, BundleName, 1)
	for i, err := range []error{e1, e2, e3, e4, e5} {
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("%d: a FIFO: %v", i, err)
		}
	}
}

// A try whose goroutine does not end holds up its run's end for a bounded time, and what it made is removed.
func TestAStuckTryDoesNotHoldUpItsRun(t *testing.T) {
	t.Parallel()
	g := newTryRig(t, map[string]string{})
	g.m.cfg.TryStop = 50 * time.Millisecond
	id := "feed0000-0000-4000-8000-00000000c0de"
	writeFiles(t, filepath.Join(g.dir, tryDirName), map[string]string{tryRecordName: `{"id":"` + id + `"}`, "work/x": ""})
	g.eng.startEngine.mu.Lock()
	g.eng.running["ir-feed00000000-g0"] = true
	g.eng.startEngine.mu.Unlock()
	if _, err := g.nw.Create(t.Context(), id, g.cfg.Policy); err != nil {
		t.Fatal(err)
	}
	r := g.m.get(startRun)
	r.tries.mu.Lock()
	r.tries.cur = &envTry{cancel: func() {}, done: make(chan struct{})} // never closed
	r.tries.mu.Unlock()
	if _, err := g.m.Remove(t.Context(), startRun, false); err != nil {
		t.Fatal(err)
	}
	g.assertGone(t)
	if exists(g.dir) {
		t.Error("the run's directory stays")
	}
}

// However much a setup makes of its container's status, what the server is told is within what it takes.
func TestATrysReportIsBounded(t *testing.T) {
	t.Parallel()
	try := &envTry{more: make(chan struct{})}
	now := time.Now()
	for range 200 {
		for _, p := range []string{PhaseSetup, "forged\x00", PhaseCheck, strings.Repeat("x", 1<<20)} {
			try.began(p, now)
		}
	}
	try.began("", now)
	if len(try.phases) > maxTryPhases || len(try.updates) > maxTryPhases {
		t.Errorf("%d phases, %d lines", len(try.phases), len(try.updates))
	}
	for _, p := range try.phases {
		if !tryPhases[p.Phase] {
			t.Errorf("phase %.20q", p.Phase)
		}
	}
	var got struct {
		Error  string
		Phases []TryPhase
	}
	hs := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _ = json.NewDecoder(r.Body).Decode(&got) }))
	t.Cleanup(hs.Close)
	a := api{server: hs.URL, key: func() (string, error) { return "hk", nil }, client: hs.Client()}
	if err := a.finishTry(t.Context(), &run{st: state{RunID: startRun}}, "x", TryResult{Result: TryError, Error: "\x00" + strings.Repeat("é", 20<<10),
		Phases: make([]TryPhase, 50)}); err != nil {
		t.Fatal(err)
	}
	if len(got.Error) > maxTryError || strings.ContainsRune(got.Error, 0) || len(got.Phases) != maxTryPhases {
		t.Errorf("sent %d bytes and %d phases", len(got.Error), len(got.Phases))
	}
}

// A link is refused wherever it leads, by the name the host reads and by a directory on the way: to the
// run's record beside the io directory, with the run's credential in it, or to another file in io.
func TestTheHostFollowsNoLinkOfAGuests(t *testing.T) {
	t.Parallel()
	const secret = "irt_the-runs-own-credential"
	record := `{"phase":"ready","head":"` + strings.Repeat("a", 40) + `","sha":"` + strings.Repeat("a", 40) + `","outcome":"landed","root":"` + secret + `"}`
	base := t.TempDir()
	io := filepath.Join(base, "io")
	writeFiles(t, base, map[string]string{"run.json": record, "io/real": record, "io/inside/" + MetaName: record, "io/ok/" + MetaName: record})
	read := map[string]func(string) error{
		StatusName: func(string) error { _, err := ReadStatus(io); return err },
		PaseoCredName: func(string) error {
			b, err := readGuest(io, PaseoCredName, maxGuestFile)
			if strings.Contains(string(b), secret) {
				t.Errorf("read %s", b)
			}
			return err
		},
		GateResultName:   func(dir string) error { _, err := ReadGateResult(dir); return err },
		LandResultName:   func(dir string) error { _, err := ReadLandResult(dir); return err },
		VerifyResultName: func(dir string) error { _, err := ReadVerifyResult(dir); return err },
		MetaName:         func(dir string) error { _, err := ReadMeta(dir); return err },
		BundleName: func(dir string) error {
			return (&Manager{}).upload(t.Context(), "http://127.0.0.1:0", dir, BundleName, 1)
		},
	}
	dir := filepath.Join(io, "result")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, f := range read {
		at, up := dir, "../"
		if name == StatusName || name == PaseoCredName {
			at, up = io, ""
		}
		for _, to := range []string{up + "../run.json", up + "real", filepath.Join(base, "run.json")} {
			link := filepath.Join(at, name)
			_ = os.Remove(link)
			if err := os.Symlink(to, link); err != nil {
				t.Fatal(err)
			}
			if err := f(dir); !errors.Is(err, errNotRegular) {
				t.Errorf("%s, a link to %s: %v", name, to, err)
			}
			if _, err := readIO(&run{dir: base}, name); at == io && !errors.Is(err, errNotRegular) {
				t.Errorf("readIO of %s, a link to %s: %v", name, to, err)
			}
		}
	}
	for _, to := range []string{"inside", ".."} {
		link := filepath.Join(io, "linked")
		_ = os.Remove(link)
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadMeta(link); err == nil {
			t.Errorf("read through a directory linked to %s", to)
		}
	}
	if _, err := ReadMeta(filepath.Join(io, "ok")); err != nil {
		t.Errorf("a plain file: %v", err)
	}
}

// The host reads the status while the runner replaces it: it always gets a whole one.
func TestAStatusReplacedAsItIsReadIsRead(t *testing.T) {
	t.Parallel()
	io := t.TempDir()
	write := func() error {
		return writeFileAtomic(filepath.Join(io, StatusName), []byte(`{"phase":"setup"}`), 0o600)
	}
	if err := write(); err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			case <-time.After(time.Millisecond):
				if err := write(); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	for range 2000 {
		if s, err := ReadStatus(io); err != nil || s.Phase != PhaseSetup {
			t.Errorf("%+v (%v)", s, err)
			break
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A file that lists a secret passes its try like any other: the try keeps the setup's token, which
// opens tunnels only, to its end. No token it is given has the secrets route, and nothing asks the
// server for a secret.
func TestATryOfAFileThatListsASecretKeepsTheSetupsToken(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	var mu sync.Mutex
	var paths, routes []string
	rig.cfg.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		paths = append(paths, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/gateway-tokens") {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
			var in struct{ Routes []string }
			if err := json.Unmarshal(b, &in); err != nil {
				return nil, err
			}
			routes = append(routes, strings.Join(in.Routes, ","))
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	rig.restart(t)
	repo, src := repoWith(t, map[string]string{"README.md": "hello\n"})
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err != nil {
		t.Fatal(err)
	}
	g := &tryRig{startRig: rig, eng: eng, work: filepath.Join(rig.dir, "work", "app"), bare: filepath.Join(filepath.Dir(src), "app.git"),
		socket: filepath.Join(rig.dir, "io", AgentSockName)}
	out := filepath.Dir(g.bare)
	copyTo := func(name string) string { return "cp \"$TEST_IO/" + GatewayName + "\" " + filepath.Join(out, name) }
	commit := g.commit(t, map[string]string{EnvironmentFile: "version: 1\nsecrets: [{name: example/maps-key, why: live maps}]\n" +
		"setup:\n  - " + copyTo("in-setup") + "\ncheck: " + copyTo("in-check") + "\n"})
	mu.Lock()
	paths, routes = nil, nil // of the try only, from here
	mu.Unlock()
	if said, res := g.try(t, commit); res.Result != TryPassed || res.Error != "" {
		t.Fatalf("%+v\n%s", res, said)
	}
	g.assertGone(t)
	for _, name := range []string{"in-setup", "in-check"} {
		if b, err := os.ReadFile(filepath.Join(out, name)); err != nil || !strings.Contains(string(b), "igt_setup") {
			t.Errorf("%s: the try's token is %s (%v)", name, b, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(routes, []string{gatewayauth.RouteEgress}) {
		t.Errorf("the try's tokens are for %q, want one for %s", routes, gatewayauth.RouteEgress)
	}
	for _, p := range paths {
		if strings.Contains(p, "secret") || strings.HasSuffix(p, "/credentials") || strings.HasSuffix(p, "/environment") {
			t.Errorf("the try asked %s", p)
		}
	}
}
