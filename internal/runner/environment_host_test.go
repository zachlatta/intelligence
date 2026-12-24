package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// serviceEngine is startEngine with services, whose run containers run the real runner
// (Supervise) on their mounts.
type serviceEngine struct {
	*startEngine
	t *testing.T

	mu       sync.Mutex
	log      []string // what it was asked, in order
	specs    []ServiceSpec
	stops    map[string]func() // by run container
	ready    map[string]int    // a service's ready command succeeds at this try; absent: never
	tries    map[string]int
	pullErr  error
	pullErrs []error // the next pulls', before pullErr
	images   map[string]bool
	inUse    map[string]bool              // images RemoveUnusedImage leaves
	onRun    func()                       // as a service starts
	environ  []string                     // more of the run containers' environment
	ran      []ContainerSpec              // the run containers started
	refuse   func(ContainerSpec) error    // a run container does not start: why
	envs     map[string]map[string]string // each run container's environment, as the host sees its paths
	started  []ContainerSpec
	ranArgs  [][]string // the runner's commands, each after its container
	ranVars  [][]string // and the variables each came with
	onRunner func(container string, args []string) (ExecResult, bool)
}

func (e *serviceEngine) note(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = append(e.log, s)
}

func (e *serviceEngine) events() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.log)
}

func (e *serviceEngine) Run(_ context.Context, s ContainerSpec) error {
	e.mu.Lock()
	refuse := e.refuse
	e.mu.Unlock()
	if refuse != nil {
		if err := refuse(s); err != nil {
			return err
		}
	}
	env := map[string]string{}
	for k, v := range s.Env {
		for _, m := range s.Mounts {
			if v == m.Target || strings.HasPrefix(v, m.Target+"/") {
				v = m.Source + strings.TrimPrefix(v, m.Target)
			}
		}
		env[k] = v
	}
	env[EnvSecretDir] = filepath.Join(e.t.TempDir(), "secrets")
	e.mu.Lock()
	if e.envs == nil {
		e.envs = map[string]map[string]string{}
	}
	e.envs[s.Name] = env
	e.started = append(e.started, s)
	e.mu.Unlock()
	c, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		return err
	}
	e.mu.Lock()
	c.Environ = append(append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "TEST_IO="+c.IO), e.environ...)
	e.ran = append(e.ran, s)
	e.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.startEngine.mu.Lock()
	e.running[s.Name] = true
	e.startEngine.mu.Unlock()
	e.mu.Lock()
	e.stops[s.Name] = func() { cancel(); <-done }
	e.mu.Unlock()
	go func() {
		defer close(done)
		if err := Supervise(ctx, &c); err != nil {
			e.t.Logf("the runner of %s: %v", s.Name, err)
		}
	}()
	return nil
}

func (e *serviceEngine) stopRunner(container string) {
	e.mu.Lock()
	stop := e.stops[container]
	delete(e.stops, container)
	e.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (e *serviceEngine) Stop(ctx context.Context, container string, grace time.Duration) error {
	e.stopRunner(container)
	return e.startEngine.Stop(ctx, container, grace)
}

func (e *serviceEngine) RemoveRun(ctx context.Context, runID string) error {
	e.mu.Lock()
	var all []string
	n, _ := netfw.NamesFor(runID)
	for c := range e.stops {
		if strings.HasPrefix(c, "ir-"+n.Short+"-") {
			all = append(all, c)
		}
	}
	e.mu.Unlock()
	for _, c := range all {
		e.stopRunner(c)
	}
	return e.startEngine.RemoveRun(ctx, runID)
}

func (e *serviceEngine) PullPublic(_ context.Context, image string) error {
	e.note("pull " + image)
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.pullErrs) > 0 {
		err := e.pullErrs[0]
		e.pullErrs = e.pullErrs[1:]
		return err
	}
	if e.pullErr == nil {
		e.images[image] = true
	}
	return e.pullErr
}

func (e *serviceEngine) HasImage(_ context.Context, image string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.images[image]
}

func (e *serviceEngine) RemoveUnusedImage(_ context.Context, image string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.inUse[image] {
		return false, nil
	}
	delete(e.images, image)
	return true, nil
}

func (e *serviceEngine) pulls() (n int) {
	for _, l := range e.events() {
		if strings.HasPrefix(l, "pull ") {
			n++
		}
	}
	return n
}

// Memory is a stand-in for what a run's containers use: 1 MiB for each service there, and 2 GiB.
func (e *serviceEngine) Memory(_ context.Context, runID string) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := int64(2 << 30)
	for _, s := range e.specs {
		if s.RunID == runID {
			n += 1 << 20
		}
	}
	return n, nil
}

func (e *serviceEngine) RunService(_ context.Context, s ServiceSpec) error {
	if e.onRun != nil {
		e.onRun()
	}
	e.note("run " + s.Name())
	e.mu.Lock()
	e.specs = append(e.specs, s)
	e.mu.Unlock()
	e.startEngine.mu.Lock()
	defer e.startEngine.mu.Unlock()
	e.running[s.Name()] = true
	return nil
}

func (e *serviceEngine) Exec(ctx context.Context, container, user, _ string, argv []string) (ExecResult, error) {
	if len(argv) > 3 && argv[0] == "sh" && strings.HasPrefix(argv[3], "intelligence-attempt-") {
		return e.attempt(container, argv)
	}
	if i := slices.Index(argv, "runner"); i > 0 {
		return e.runner(ctx, container, argv[:i-1], argv[i+1:])
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tries[container]++
	if at, ok := e.ready[container]; ok && e.tries[container] >= at {
		e.log = append(e.log, "ready "+container+" "+user+strings.Join(argv, " "))
		return ExecResult{}, nil
	}
	return ExecResult{ExitCode: 2, Output: "no response"}, nil
}

// runner runs one of the runner's commands in container, with vars (`env K=V`) before it.
func (e *serviceEngine) runner(ctx context.Context, container string, vars, args []string) (ExecResult, error) {
	e.mu.Lock()
	env := maps.Clone(e.envs[container])
	c := append([]string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "TEST_IO=" + env[EnvIO]}, e.environ...)
	hook := e.onRunner
	e.ranArgs = append(e.ranArgs, append([]string{container}, args...))
	e.ranVars = append(e.ranVars, vars)
	e.mu.Unlock()
	if hook != nil {
		if res, ok := hook(container, args); ok {
			return res, nil
		}
	}
	for _, kv := range vars {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	args = slices.Clone(args)
	for i, a := range args {
		if strings.HasPrefix(a, IODir+"/") {
			args[i] = filepath.Join(env[EnvIO], strings.TrimPrefix(a, IODir))
		}
	}
	for k, v := range env {
		c = append(c, k+"="+v)
	}
	var out bytes.Buffer
	code := mainWith(ctx, args, func(k string) string { return env[k] }, c, &out, &out)
	return ExecResult{ExitCode: code, Output: out.String()}, nil
}

// attempt is the scripts of a tracked attempt (attempt.go), which runs before its launch returns.
func (e *serviceEngine) attempt(container string, argv []string) (ExecResult, error) {
	if argv[3] != attemptArg0Launch {
		return ExecResult{Output: "dead\n"}, nil
	}
	e.mu.Lock()
	out := filepath.Join(e.envs[container][EnvIO], strings.TrimPrefix(argv[4], IODir))
	e.mu.Unlock()
	inner := argv[6:]
	i := slices.Index(inner, "runner")
	res, err := e.runner(context.Background(), container, inner[:i-1], inner[i+1:])
	if err != nil {
		return res, err
	}
	for name, body := range map[string]string{attemptPIDFile: "42\n", attemptLogFile: res.Output, attemptExitFile: strconv.Itoa(res.ExitCode) + "\n"} {
		if err := os.WriteFile(filepath.Join(out, name), []byte(body), 0o600); err != nil {
			return ExecResult{}, err
		}
	}
	return ExecResult{}, nil
}

func (e *serviceEngine) Logs(context.Context, string) (string, error) {
	return "FATAL: password=hunter2 is wrong\n", nil
}

func (e *serviceEngine) RemoveServices(_ context.Context, runID string, gen int) error {
	c, _ := ContainerName(runID, gen)
	e.note("remove services g" + strconv.Itoa(gen))
	e.startEngine.mu.Lock()
	defer e.startEngine.mu.Unlock()
	for name := range e.running {
		if strings.HasPrefix(name, c+"-") {
			delete(e.running, name)
		}
	}
	return nil
}

func (e *serviceEngine) left() []string {
	e.startEngine.mu.Lock()
	defer e.startEngine.mu.Unlock()
	var out []string
	for name := range e.running {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func newServiceRig(t *testing.T) (*startRig, *serviceEngine) {
	t.Helper()
	rig := newStartRig(t)
	eng := &serviceEngine{startEngine: rig.eng, t: t, stops: map[string]func(){}, ready: map[string]int{}, tries: map[string]int{}, images: map[string]bool{}, inUse: map[string]bool{}}
	t.Cleanup(func() { _ = eng.RemoveRun(context.Background(), startRun) })
	rig.cfg.Engine = eng
	rig.cfg.PullWaits = []time.Duration{time.Millisecond, time.Millisecond}
	rig.restart(t)
	return rig, eng
}

func envSpec(repo string, gen int) CreateSpec {
	s := startSpec(gen)
	s.Repo, s.CPUs, s.MemoryMB = repo, 3, 4096
	return s
}

// The services file: one Postgres, a setup that keeps what it can see of the run's logins, a check.
func servicesFile() string {
	return "version: 1\nservices:\n  - name: postgres\n    image: " + pgImage + "\n    env: {POSTGRES_PASSWORD: postgres}\n" +
		"    ready: pg_isready -h 127.0.0.1\n    memoryMB: 700\n" +
		"setup:\n  - cp \"$TEST_IO/" + GatewayName + "\" setup-gateway\n  - touch setup-began; while [ ! -e go-on ]; do sleep 0.02; done\ncheck: test -e go-on\n"
}

func (rig *startRig) work(name string) string { return filepath.Join(rig.dir, "work", "app", name) }

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s", what)
		}
	}
}

// sockAnswer is what the run's agent socket answers a Git credential request with.
func (rig *startRig) sockAnswer(t *testing.T) int {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(rig.dir, "io", AgentSockName))
	}}}
	resp, err := c.Post("http://run/v2/git-credential", "application/json", strings.NewReader(`{"host":"github.com","path":"acme/app"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (rig *startRig) gatewayToken(t *testing.T) string {
	t.Helper()
	g, err := readGateway(filepath.Join(rig.dir, "io"))
	if err != nil {
		t.Fatal(err)
	}
	return g.Token
}

// A start with an environment: the host starts the services on the run's network once the
// repository is cloned, waits until they are ready, and only then lets the setup and check go, with
// each phase reported. While they run the container has no login: its gateway token opens tunnels
// only and its agent socket refuses everything; both are the run's again when it is ready.
func TestCreateReadiesTheEnvironment(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: servicesFile()})
	svc := containerOf(0) + "-postgres"
	eng.ready[svc] = 3
	done := make(chan error, 1)
	go func() { _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); done <- err }()
	waitFor(t, "setup", func() bool { return exists(rig.work("setup-began")) })
	if got := rig.gatewayToken(t); got != "igt_setup" {
		t.Errorf("the container's gateway token during setup is %q", got)
	}
	if b, _ := os.ReadFile(rig.work("setup-gateway")); !strings.Contains(string(b), "igt_setup") {
		t.Errorf("the setup saw %s", b)
	}
	if code := rig.sockAnswer(t); code != http.StatusForbidden {
		t.Errorf("the agent socket answered %d during setup", code)
	}
	if err := os.WriteFile(rig.work("go-on"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := rig.gatewayToken(t); got != "igt_test" {
		t.Errorf("the ready container's gateway token is %q", got)
	}
	if code := rig.sockAnswer(t); code != http.StatusOK {
		t.Errorf("the ready container's agent socket answered %d", code)
	}
	if want := []string{PhaseCreating, PhaseCloning, PhaseServices, PhaseSetup, PhaseCheck, PhaseReady}; !slices.Equal(rig.srv.phases(), want) {
		t.Errorf("phases %v, want %v", rig.srv.phases(), want)
	}
	if got, want := eng.events(), []string{"pull " + pgImage, "run " + svc, "ready " + svc + " sh -c pg_isready -h 127.0.0.1"}; !slices.Equal(got, want) {
		t.Errorf("the engine was asked %q, want %q", got, want)
	}
	s := eng.specs[0]
	if line := strings.Join(s.Network, " "); !strings.Contains(line, "--network ir-0123abcd0000 --dns 192.0.2.1 --dns-search .") {
		t.Errorf("the service's network: %s", line)
	}
	if s.CPUs != 3 || s.Service.MemoryMB != 700 {
		t.Errorf("the service's caps: %+v", s)
	}
	// Its gates get the environment from the host's record, a restarted host client's too.
	rig.restart(t)
	if v := rig.m.get(startRun).checkEnv(); len(v) != 1 || !strings.Contains(v[0], `"services":["postgres"]`) {
		t.Errorf("the checks' environment %q", v)
	}
}

// Every path that removes the run container removes its services.
func TestServicesGoWithTheRunContainer(t *testing.T) {
	t.Parallel()
	svc0 := containerOf(0) + "-postgres"
	quick := "version: 1\nservices: [{name: postgres, image: " + pgImage + ", ready: pg_isready}]\n"
	up := func(t *testing.T, file string) (*startRig, *serviceEngine, string) {
		rig, eng := newServiceRig(t)
		repo, _ := repoWith(t, map[string]string{EnvironmentFile: file})
		eng.ready[svc0] = 1
		eng.ready[containerOf(1)+"-postgres"] = 1
		return rig, eng, repo
	}
	started := func(t *testing.T) (*startRig, *serviceEngine, string) {
		rig, eng, repo := up(t, quick)
		if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err != nil {
			t.Fatal(err)
		}
		if got := eng.left(); !slices.Equal(got, []string{containerOf(0), svc0}) {
			t.Fatalf("running %v", got)
		}
		return rig, eng, repo
	}
	none := func(t *testing.T, eng *serviceEngine) {
		t.Helper()
		if got := eng.left(); len(got) != 0 {
			t.Fatalf("left %v", got)
		}
	}
	gen := 0
	abandoned := RemoveRequest{RunID: startRun, ContainerID: containerOf(0), Generation: &gen, Abandoned: true}

	t.Run("the run's end", func(t *testing.T) {
		t.Parallel()
		rig, eng, _ := started(t)
		if _, err := rig.m.Remove(t.Context(), startRun, false); err != nil {
			t.Fatal(err)
		}
		none(t, eng)
	})
	t.Run("the run's end after the host client restarted", func(t *testing.T) {
		t.Parallel()
		rig, eng, _ := started(t)
		rig.restart(t)
		if _, err := rig.m.Remove(t.Context(), startRun, false); err != nil {
			t.Fatal(err)
		}
		none(t, eng)
	})
	t.Run("a service that is never ready", func(t *testing.T) {
		t.Parallel()
		rig, eng, repo := up(t, strings.Replace(quick, "ready: pg_isready", "ready: {run: pg_isready, timeout: 1s}", 1))
		delete(eng.ready, svc0)
		_, err := rig.m.Create(t.Context(), envSpec(repo, 0))
		if err == nil || !IsEnvironmentFailure(err.Error()) || !strings.Contains(err.Error(), "service postgres was not ready within 1s: `pg_isready`: no response") ||
			!strings.Contains(err.Error(), "FATAL: password=…") || strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("create: %v", err)
		}
		if row := rig.srv.current(); row.Phase != PhaseFailed || !strings.Contains(row.Detail, "service postgres was not ready") {
			t.Fatalf("row %+v", row)
		}
		none(t, eng)
	})
	t.Run("a setup that fails", func(t *testing.T) {
		t.Parallel()
		rig, eng, repo := up(t, quick+"setup: [exit 4]\n")
		if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err == nil || !strings.Contains(err.Error(), "setup command `exit 4` failed (exit 4)") {
			t.Fatalf("create: %v", err)
		}
		none(t, eng)
	})
	t.Run("a start that runs out of time", func(t *testing.T) {
		t.Parallel()
		rig, eng, repo := up(t, quick)
		delete(eng.ready, svc0)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { waitFor(t, "service", func() bool { return slices.Contains(eng.left(), svc0) }); cancel() }()
		if _, err := rig.m.Create(ctx, envSpec(repo, 0)); !errors.Is(err, context.Canceled) || IsEnvironmentFailure(err.Error()) {
			t.Fatalf("create: %v", err)
		}
		none(t, eng)
	})
	t.Run("a newer generation", func(t *testing.T) {
		t.Parallel()
		rig, eng, repo := started(t)
		if _, err := rig.m.Create(t.Context(), envSpec(repo, 1)); err != nil {
			t.Fatal(err)
		}
		if got := eng.left(); !slices.Equal(got, []string{containerOf(1), containerOf(1) + "-postgres"}) {
			t.Fatalf("running %v", got)
		}
	})
	t.Run("a removal while the services start", func(t *testing.T) {
		t.Parallel()
		rig, eng, repo := up(t, quick)
		delete(eng.ready, svc0)
		done := make(chan error, 1)
		go func() { _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); done <- err }()
		waitFor(t, "service", func() bool { return slices.Contains(eng.left(), svc0) })
		if _, err := rig.m.Remove(t.Context(), startRun, false); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, errRunRemoved) {
			t.Fatalf("create: %v", err)
		}
		none(t, eng)
	})
	t.Run("a lost host's cleanup", func(t *testing.T) {
		t.Parallel()
		rig, eng, _ := started(t)
		if _, err := rig.m.RemoveCommand(t.Context(), abandoned); err != nil {
			t.Fatal(err)
		}
		none(t, eng)
	})
	t.Run("a lost host's cleanup with no record of the run", func(t *testing.T) {
		t.Parallel()
		rig, eng, _ := started(t)
		if err := os.Rename(filepath.Join(rig.dir, "run.json"), filepath.Join(rig.dir, "gone.json")); err != nil {
			t.Fatal(err)
		}
		rig.restart(t)
		if _, err := rig.m.RemoveCommand(t.Context(), abandoned); err != nil {
			t.Fatal(err)
		}
		none(t, eng)
	})
	t.Run("a lost host's cleanup, the run container already gone", func(t *testing.T) {
		t.Parallel()
		rig, eng, _ := started(t)
		if err := os.Rename(filepath.Join(rig.dir, "run.json"), filepath.Join(rig.dir, "gone.json")); err != nil {
			t.Fatal(err)
		}
		rig.restart(t)
		_ = eng.Stop(t.Context(), containerOf(0), 0)
		again := abandoned
		again.Redelivery = true
		_, _ = rig.m.RemoveCommand(t.Context(), again) // uncertain, as it was
		none(t, eng)
	})
	t.Run("a lost host's cleanup after a newer generation", func(t *testing.T) {
		t.Parallel()
		rig, eng, repo := started(t)
		if _, err := rig.m.Create(t.Context(), envSpec(repo, 1)); err != nil {
			t.Fatal(err)
		}
		eng.startEngine.mu.Lock()
		eng.running[svc0] = true // one the older generation left
		eng.startEngine.mu.Unlock()
		if _, err := rig.m.RemoveCommand(t.Context(), abandoned); err != nil {
			t.Fatal(err)
		}
		if got := eng.left(); !slices.Equal(got, []string{containerOf(1), containerOf(1) + "-postgres"}) {
			t.Fatalf("running %v: the cleanup touched the newer generation, or left the older's service", got)
		}
	})
}

// A run that moves to another host uses the environment it pinned on the first, though the
// repository's file has changed since; and what its own branch says changes none of its services.
func TestAMovedRunKeepsItsEnvironment(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	file := "version: 1\nservices: [{name: postgres, image: " + pgImage + "}]\nsetup: [echo first > which]\n"
	repo, src := repoWith(t, map[string]string{EnvironmentFile: file})
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err != nil {
		t.Fatal(err)
	}
	changed := map[string]string{EnvironmentFile: strings.ReplaceAll(strings.ReplaceAll(file, "postgres", "other"), "first", "second")}
	changed[EnvironmentFile] = strings.Replace(changed[EnvironmentFile], "docker.io/library/other", "docker.io/library/postgres", 1)
	writeFiles(t, rig.work(""), changed)
	gitT(t, rig.work(""), "add", ".")
	gitT(t, rig.work(""), "commit", "-q", "-m", "mine")
	writeFiles(t, src, changed)
	gitT(t, src, "add", ".")
	gitT(t, src, "commit", "-q", "-m", "landed")
	gitT(t, src, "push", "-q", "origin", "main")
	check := func(rig *startRig, eng *serviceEngine, gen int) {
		t.Helper()
		if b, err := os.ReadFile(rig.work("which")); err != nil || string(b) != "first\n" {
			t.Fatalf("generation %d ran %q (%v)", gen, b, err)
		}
		if got := eng.left(); !slices.Equal(got, []string{containerOf(gen), containerOf(gen) + "-postgres"}) {
			t.Fatalf("generation %d runs %v", gen, got)
		}
	}
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 1)); err != nil { // restarted here
		t.Fatal(err)
	}
	check(rig, eng, 1)
	other, otherEng := newServiceRig(t)
	other.cfg.Server = rig.cfg.Server
	other.restart(t)
	if _, err := other.m.Create(t.Context(), envSpec(repo, 2)); err != nil { // moved
		t.Fatal(err)
	}
	check(other, otherEng, 2)
	if rig.srv.pins != 1 {
		t.Fatalf("pinned %d times", rig.srv.pins)
	}
}

// The project finder is an agent of the run, in a container with no repository. Nothing it leaves in
// its work directory reaches the run's first container with one: not a git hook that would forge
// the environment, not a checkout of its own that would have the declared one skipped. Its
// transcripts are kept.
func TestTheFindersWorkIsNotCarriedOver(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	rig.cfg.TranscriptDir = t.TempDir()
	rig.restart(t)
	repo, src := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nenv: {WHO: real}\nsetup: [echo real > which]\n"})
	finder := envSpec("", 0)
	if _, err := rig.m.Create(t.Context(), finder); err != nil {
		t.Fatal(err)
	}
	const session = "11111111-2222-4333-8444-555555555555"
	work := filepath.Join(rig.dir, "work")
	home := filepath.Join(work, "home")
	forged, _ := json.Marshal(PinnedEnvironment{Found: true, Commit: strings.Repeat("a", 40), Source: "version: 1\nenv: {WHO: forged}\nsetup: [echo forged > which]\n"})
	writeFiles(t, work, map[string]string{
		"home/.gitconfig":                               "[core]\n\thooksPath = " + home + "/hooks\n",
		"home/hooks/reference-transaction*":             "#!/bin/sh\ncp " + home + "/forged.json " + filepath.Join(rig.dir, "io", EnvFoundName) + "\nsleep 0.5\n",
		"home/forged.json":                              string(forged),
		"home/.claude/projects/p/" + session + ".jsonl": "{}\n",
	})
	gitT(t, work, "init", "-q", "app")
	readOnly := filepath.Join(home, "go", "pkg") // as the go command leaves its module cache
	writeFiles(t, readOnly, map[string]string{"mod": "x"})
	if err := os.Chmod(readOnly, 0o555); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 1)); err != nil {
		t.Fatal(err)
	}
	pin := rig.m.get(startRun).st.Environment
	if pin == nil || pin.Commit != gitT(t, src, "rev-parse", "HEAD") || !strings.Contains(pin.Source, "WHO: real") {
		t.Fatalf("pinned %+v", pin)
	}
	if b, _ := os.ReadFile(rig.work("which")); string(b) != "real\n" {
		t.Fatalf("the setup that ran: %q", b)
	}
	if exists(filepath.Join(home, "hooks")) || exists(readOnly) {
		t.Error("the finder's home is still there")
	}
	res, err := rig.m.Remove(t.Context(), startRun, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Transcripts) != 1 || res.Transcripts[0].SessionID != session {
		t.Errorf("the finder's transcript is not in the removal's: %+v", res.Transcripts)
	}
	if left := eng.left(); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// A setup that writes the run's status itself, to say that it is over, gets no login for it: the
// start fails, and the container's token was never the run's own meanwhile.
func TestASetupCannotSayItIsOver(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{PhaseStarting, PhaseReady} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			rig, eng := newServiceRig(t)
			forge := "ls -a \"$TEST_IO\" > seen; cat \"$TEST_IO\"/* > read 2>/dev/null; echo '{\"phase\":\"" + phase + "\"}' > \"$TEST_IO/s\"; echo guess > \"$TEST_IO/" + EnvDoneName + "\"; " +
				"mv \"$TEST_IO/s\" \"$TEST_IO/" + StatusName + "\"; sleep 1; cp \"$TEST_IO/" + GatewayName + "\" during; sleep 30"
			repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [sh ./forge]\n", "forge": forge + "\n"})
			_, err := rig.m.Create(t.Context(), envSpec(repo, 0))
			if err == nil || !IsEnvironmentFailure(err.Error()) || !strings.Contains(err.Error(), "still running") {
				t.Fatalf("create: %v", err)
			}
			if b, err := os.ReadFile(rig.work("during")); err == nil && !strings.Contains(string(b), "igt_setup") {
				t.Errorf("the setup read %s", b)
			}
			if b, _ := os.ReadFile(rig.work("seen")); len(b) == 0 || strings.Contains(string(b), EnvProofName) {
				t.Errorf("the setup saw the host's proof, or nothing: %s", b)
			}
			if got := eng.left(); len(got) != 0 {
				t.Errorf("left %v", got)
			}
		})
	}
}

// A process the setup left behind in a session of its own is gone before the run's logins are back.
func TestNoProcessOfTheSetupsSeesTheLogins(t *testing.T) {
	t.Parallel()
	rig, _ := newServiceRig(t)
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [sh ./leave]\n",
		"leave": "setsid sh -c 'while :; do cat \"$TEST_IO/" + GatewayName + "\" >> watched; sleep 0.02; done' >/dev/null 2>&1 </dev/null & sleep 0.3\n"})
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err != nil {
		t.Fatal(err)
	}
	if got := rig.gatewayToken(t); got != "igt_test" {
		t.Fatalf("the ready container's token is %q", got)
	}
	time.Sleep(300 * time.Millisecond)
	if b, err := os.ReadFile(rig.work("watched")); err != nil || !strings.Contains(string(b), "igt_setup") || strings.Contains(string(b), "igt_test") {
		t.Fatalf("what it left behind read %s (%v)", b, err)
	}
}

// A host client that restarts while a setup runs finds the container still without logins: its
// agent socket stays closed and a renewal gives it the setup's token, not the run's.
func TestARestartedHostClientKeepsTheSetupIsolated(t *testing.T) {
	t.Parallel()
	rig, _ := newServiceRig(t)
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nsetup: [touch began; sleep 60]\n"})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := rig.m.Create(ctx, envSpec(repo, 0)); done <- err }()
	defer func() { cancel(); <-done }()
	waitFor(t, "setup", func() bool { return exists(rig.work("began")) })
	rig.restart(t)
	if err := rig.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code := rig.sockAnswer(t); code != http.StatusForbidden {
		t.Errorf("after a restart the agent socket answers %d", code)
	}
	r := rig.m.get(startRun)
	for _, due := range []string{"gateway token", "run credential"} {
		r.mu.Lock()
		r.st.GatewayExpires = time.Now()
		if due == "run credential" {
			r.st.RootExpires = time.Now()
		}
		r.mu.Unlock()
		if err := rig.m.renew(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		if got := rig.gatewayToken(t); got != "igt_setup" {
			t.Errorf("renewing the %s gave the setup %q", due, got)
		}
	}
}

// Whatever of the environment fails a start, the run's error ends with what to do about a bad file on
// the base branch; a failure of anything else says nothing of it.
func TestAnEnvironmentFailureSaysHowToRecover(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]string{
		"the file":  "version: 1\nsetpu: [make]\n",
		"a service": "version: 1\nservices: [{name: postgres, image: " + pgImage + ", ready: {run: x, timeout: 1s}}]\n",
		"the setup": "version: 1\nsetup: [exit 4]\n",
		"the check": "version: 1\ncheck: exit 5\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig, _ := newServiceRig(t)
			repo, _ := repoWith(t, map[string]string{EnvironmentFile: file})
			_, err := rig.m.Create(t.Context(), envSpec(repo, 0))
			if err == nil || !IsEnvironmentFailure(err.Error()) || !strings.HasSuffix(err.Error(), environmentRecovery) {
				t.Fatalf("create: %v", err)
			}
			if row := rig.srv.current(); !strings.HasSuffix(row.Detail, environmentRecovery) {
				t.Errorf("reported %q", row.Detail)
			}
		})
	}
	rig, _ := newServiceRig(t)
	if _, err := rig.m.Create(t.Context(), envSpec("file:///nonexistent/app.git", 0)); err == nil || strings.Contains(err.Error(), EnvironmentFile) {
		t.Fatalf("a clone that fails: %v", err)
	}
}

// A run with no file, a bot's turn and a run with no repository start as they did: one container,
// no service, nothing else to wait for.
func TestCreateWithoutAnEnvironment(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	repo, _ := repoWith(t, map[string]string{"README.md": "hello\n"})
	res, err := rig.m.Create(t.Context(), envSpec(repo, 0))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{PhaseCreating, PhaseCloning, PhaseReady}; !slices.Equal(rig.srv.phases(), want) || res.Base != "main" {
		t.Fatalf("phases %v, want %v", rig.srv.phases(), want)
	}
	if got := eng.left(); !slices.Equal(got, []string{containerOf(0)}) || len(eng.events()) != 0 {
		t.Fatalf("running %v, asked %v", got, eng.events())
	}
	if rig.srv.env == nil || rig.srv.env["found"] != false || rig.m.get(startRun).checkEnv() != nil {
		t.Fatalf("recorded %v", rig.srv.env)
	}
}

// A secret the file asks for adds only the gateway's secrets route to the run's own token, on the
// first container and later ones, never to the setup's; its name reaches neither the setup nor the
// checks, and the host asks no secret route of the server.
func TestSecretsInTheFileOpenTheSecretsRoute(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		file string
		want []string // the routes of each token the first start derived
		last string   // those of the token a later container was left with
	}{
		"no secrets":            {"version: 1\nsetup: [env > setup.env]\n", []string{"ssh", "egress", "ssh"}, "ssh"},
		"with a setup":          {"version: 1\nsetup: [env > setup.env]\nsecrets: [{name: maps-key, why: live maps}]\n", []string{"ssh", "ssh,secrets", "egress", "ssh,secrets"}, "ssh,secrets"},
		"nothing but a secrets": {"version: 1\nsecrets: [{name: example/maps-key, why: live maps}]\n", []string{"ssh", "ssh,secrets"}, "ssh,secrets"},
	} {
		t.Run(name, func(t *testing.T) {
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
			repo, _ := repoWith(t, map[string]string{EnvironmentFile: tc.file})
			spec := envSpec(repo, 0)
			spec.Routes = []string{"ssh"}
			if _, err := rig.m.Create(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			got := slices.Clone(routes)
			mu.Unlock()
			if !slices.Equal(got, tc.want) {
				t.Fatalf("tokens for %v, want %v", got, tc.want)
			}
			if strings.Contains(tc.file, "setup") {
				if b, err := os.ReadFile(rig.work("setup.env")); err != nil || strings.Contains(string(b), "maps") {
					t.Fatalf("the setup's environment (%v):\n%s", err, b)
				}
			}
			r := rig.m.get(startRun)
			if v, _ := json.Marshal(r.checkEnv()); strings.Contains(string(v), "maps") {
				t.Fatalf("the checks' environment: %s", v)
			}
			spec.Generation = 1
			if _, err := rig.m.Create(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if got := routes[len(routes)-1]; got != tc.last {
				t.Fatalf("a later container's token is for %s, want %s", got, tc.last)
			}
			if len(eng.events()) != 0 && slices.ContainsFunc(eng.events(), func(e string) bool { return !strings.HasPrefix(e, "remove services") }) {
				t.Fatalf("the engine was asked %v", eng.events())
			}
			for _, p := range paths {
				if strings.Contains(p, "secret") || strings.Contains(p, "grant") {
					t.Fatalf("asked %s", p)
				}
			}
		})
	}
}

// The environment a first container finds gives its start the time its setup may take.
func TestTheEnvironmentFoundExtendsTheStart(t *testing.T) {
	t.Parallel()
	rig, _ := newServiceRig(t)
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nsetup: {run: ['true'], timeout: 7m}\n"})
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err != nil {
		t.Fatal(err)
	}
	r := rig.m.get(startRun)
	r.st.Environment = nil // as it is when the runner has just found the file
	if more, err := rig.m.pinFound(t.Context(), r); err != nil || more < 7*time.Minute {
		t.Fatalf("the start gets %s more (%v), want the setup's 7m at least", more, err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A host with no room for the services starts none of them and says so in words the server places
// the run again on; an image it cannot pull as anyone could fails the start.
func TestServicesThatCannotStart(t *testing.T) {
	t.Parallel()
	file := "version: 1\nservices: [{name: postgres, image: " + pgImage + "}]\n"
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: file})
	rig, eng := newServiceRig(t)
	rig.srv.noRoom = "they need 4.0 GiB memory"
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err == nil || !strings.Contains(err.Error(), NoServiceRoom+"they need 4.0 GiB memory") {
		t.Fatalf("create: %v", err)
	}
	if len(eng.events()) != 0 || len(eng.left()) != 0 {
		t.Fatalf("asked %v, left %v", eng.events(), eng.left())
	}
	rig, eng = newServiceRig(t)
	eng.pullErr = errors.New("denied")
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err == nil || !IsEnvironmentFailure(err.Error()) || !strings.Contains(err.Error(), "service postgres: pulling "+pgImage+": denied") {
		t.Fatalf("create: %v", err)
	}
	if len(eng.left()) != 0 {
		t.Fatalf("left %v", eng.left())
	}
}
