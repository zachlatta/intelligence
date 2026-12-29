package web

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gitcredential"
	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// fakeEngine runs each "container" in-process: the runner's Supervise on the host directories its
// spec mounts, and `intelligence runner checkpoint` as runner.Main. Killing one ends its runner
// without the last checkpoint, as a lost container would.
type fakeEngine struct {
	t      *testing.T
	daemon *paseotest.Daemon

	mu    sync.Mutex
	specs map[string]runner.ContainerSpec
	stops map[string]context.CancelFunc
	dones map[string]chan struct{}
	runs  map[string]string // container → run id
	cpu   int64
	// lands counts the `runner land` execs: a land delivered again must not run again.
	lands atomic.Int32
	// gates counts the `runner gate` execs: a gate rejoined after restart must not run twice.
	gates atomic.Int32
	// verifies counts the `runner verify` execs.
	verifies atomic.Int32
	// attempts tracks in-flight detached container attempts launched via intelligence-attempt-launch.
	nextPID  atomic.Int32
	attempts map[string]*fakeAttempt // container+"|"+pid+"|"+marker -> attempt
	// onAttemptStart is an optional test hook called before running a tracked attempt.
	onAttemptStart func(kind string)
	// agentEnv is the environment each container's runner started its Paseo daemon, and so every
	// agent, with: how an agent's pdw reaches PDW (through the runner's relay).
	agentEnv map[string][]string // container → environment
	// tmpfs is each container's stand-in for its tmpfs mounts (its /tmp): a directory of its own,
	// made when it starts and removed when it stops, as Docker's tmpfs goes with the container.
	// tmpfsMu guards tmpfs alone: hostEnv reads it, and callers may hold mu.
	tmpfsMu sync.Mutex
	tmpfs   map[string]string // container → host directory
	// gateway: the runner sees the container's gateway settings (INTELLIGENCE_GATEWAY_URL and
	// _PROXY), so it serves its relay in front of a real gateway (newPDWRig); off, they stay out
	// of its environment and the relay never starts.
	gateway bool
	// environ is added to every container's environment (a test's PATH or CA file).
	environ []string
}

func (f *fakeEngine) hostEnv(s runner.ContainerSpec) map[string]string {
	env := map[string]string{}
	for k, v := range s.Env {
		env[k] = v
	}
	mounts := append([]runner.Mount(nil), s.Mounts...)
	f.tmpfsMu.Lock()
	if root := f.tmpfs[s.Name]; root != "" {
		for _, t := range s.Tmpfs {
			target, _, _ := strings.Cut(t, ":")
			mounts = append(mounts, runner.Mount{Source: filepath.Join(root, strings.TrimPrefix(target, "/")), Target: target})
		}
	}
	f.tmpfsMu.Unlock()
	for k, v := range s.Env { // each value once, from the container's path: a host path may be in /tmp too
		for _, m := range mounts {
			if v == m.Target || strings.HasPrefix(v, m.Target+"/") {
				env[k] = m.Source + strings.TrimPrefix(v, m.Target)
				break
			}
		}
	}
	return env
}

// runtimeEntrypoint is the runtime image's ENTRYPOINT (Dockerfile.runner), which a container runs
// first unless its spec replaces it.
const runtimeEntrypoint = "../../deploy/runtime/rootfs/usr/local/bin/intelligence-runtime-env"

func (f *fakeEngine) Run(_ context.Context, s runner.ContainerSpec) error {
	root, err := os.MkdirTemp("", "tmpfs")
	if err != nil {
		return err
	}
	for _, t := range s.Tmpfs {
		target, _, _ := strings.Cut(t, ":")
		if err := os.MkdirAll(filepath.Join(root, strings.TrimPrefix(target, "/")), 0o777); err != nil {
			return err
		}
	}
	f.tmpfsMu.Lock()
	if f.tmpfs == nil {
		f.tmpfs = map[string]string{}
	}
	f.tmpfs[s.Name] = root
	f.tmpfsMu.Unlock()
	f.t.Cleanup(func() { _ = os.RemoveAll(root) })
	env := f.hostEnv(s)
	if slices.Contains(s.Cmd, "bot-gate") { // a routine gate's container runs nothing but its gate (ExecStreams)
		f.mu.Lock()
		f.specs[s.Name], f.runs[s.Name] = s, s.Labels[runner.LabelRun]
		f.mu.Unlock()
		return nil
	}
	if s.Entrypoint == "" {
		// The image's entrypoint runs before the command, with the container's environment; a
		// failure there ends the container before its runner starts.
		cmd := exec.Command("sh", runtimeEntrypoint, "true")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.t.TempDir()}
		for k, v := range s.Env {
			if k != "HOME" {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			f.t.Logf("container %s exited at the image's entrypoint: %v: %s", s.Name, err, out)
			f.mu.Lock()
			f.specs[s.Name], f.runs[s.Name] = s, s.Labels[runner.LabelRun]
			f.mu.Unlock()
			return nil
		}
	}
	c, err := runner.ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		return err
	}
	c.Environ = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	f.mu.Lock()
	gw := f.gateway
	c.Environ = append(c.Environ, f.environ...)
	f.mu.Unlock()
	if gw {
		for _, k := range []string{"INTELLIGENCE_GATEWAY_URL", "INTELLIGENCE_GATEWAY_PROXY"} {
			if v := s.Env[k]; v != "" {
				c.Environ = append(c.Environ, k+"="+v)
			}
		}
	}
	u, _ := url.Parse(f.daemon.URL())
	c.StartPaseo = func(_ context.Context, home string, agentEnv []string) error {
		f.mu.Lock()
		if f.agentEnv == nil {
			f.agentEnv = map[string][]string{}
		}
		f.agentEnv[s.Name] = agentEnv
		f.mu.Unlock()
		if err := os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"listen":"`+u.Host+`"}`), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(home, "local-credential"), []byte(e2eDaemonToken), 0o600)
	}
	c.StopPaseo = func(context.Context, string, []string) error { return nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	f.mu.Lock()
	f.specs[s.Name], f.stops[s.Name], f.dones[s.Name], f.runs[s.Name] = s, cancel, done, s.Labels[runner.LabelRun]
	f.mu.Unlock()
	go func() {
		defer close(done)
		_ = runner.Supervise(ctx, &c)
	}()
	return nil
}

type fakeAttempt struct {
	container string
	cancel    context.CancelFunc
	done      chan struct{}
}

func (f *fakeEngine) execRunnerDirect(ctx context.Context, s runner.ContainerSpec, argv []string) (runner.ExecResult, error) {
	env := f.hostEnv(s)
	env["HOME"] = env[runner.EnvWork] + "/home"
	// `env K=V ... intelligence runner ...`, as the host passes a gate its reviewed commits, a land its deadline, or check env vars.
	argv = slices.Clone(argv)
	if i := slices.Index(argv, runner.RunnerBinary); i >= 0 {
		argv[i] = "intelligence" // by its path, where a setup ran before
	}
	if argv[0] == "env" && slices.Contains(argv, "intelligence") {
		for argv = argv[1:]; argv[0] != "intelligence"; argv = argv[1:] {
			k, v, _ := strings.Cut(argv[0], "=")
			env[k] = v
		}
	}
	if len(argv) < 2 || argv[0] != "intelligence" || argv[1] != "runner" {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = env[runner.EnvWork]
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			return runner.ExecResult{}, err
		}
		return runner.ExecResult{ExitCode: code, Output: string(out)}, nil
	}
	if len(argv) > 2 {
		switch argv[2] {
		case "land":
			f.lands.Add(1)
		case "gate":
			f.gates.Add(1)
		case "verify":
			f.verifies.Add(1)
		}
	}
	args := append([]string(nil), argv[2:]...)
	for i, a := range args {
		for _, m := range s.Mounts {
			if a == m.Target || strings.HasPrefix(a, m.Target+"/") {
				args[i] = m.Source + strings.TrimPrefix(a, m.Target)
			}
		}
	}
	var out, errb bytes.Buffer
	code := runner.Main(ctx, args, func(k string) string { return env[k] }, &out, &errb)
	return runner.ExecResult{ExitCode: code, Output: out.String() + errb.String()}, nil
}

func (f *fakeEngine) Exec(ctx context.Context, container, _, _ string, argv []string) (runner.ExecResult, error) {
	f.mu.Lock()
	s, ok := f.specs[container]
	f.mu.Unlock()
	if !ok {
		return runner.ExecResult{ExitCode: 1, Output: "No such container"}, nil
	}
	if len(argv) >= 4 && argv[0] == "sh" && argv[1] == "-c" {
		switch argv[3] {
		case "intelligence-attempt-alive":
			if len(argv) < 6 {
				return runner.ExecResult{ExitCode: 1}, nil
			}
			key := container + "|" + argv[4] + "|" + argv[5]
			f.mu.Lock()
			_, alive := f.attempts[key]
			f.mu.Unlock()
			if alive {
				return runner.ExecResult{ExitCode: 0, Output: "alive\n"}, nil
			}
			return runner.ExecResult{ExitCode: 0, Output: "dead\n"}, nil
		case "intelligence-attempt-signal":
			if len(argv) < 7 {
				return runner.ExecResult{}, nil
			}
			key := container + "|" + argv[4] + "|" + argv[5]
			f.mu.Lock()
			att := f.attempts[key]
			f.mu.Unlock()
			if att != nil {
				att.cancel()
			}
			return runner.ExecResult{}, nil
		case "intelligence-attempt-launch":
			if len(argv) < 7 {
				return runner.ExecResult{ExitCode: 2, Output: "bad launch argv"}, nil
			}
			outDir := argv[4]
			for _, m := range s.Mounts {
				if outDir == m.Target || strings.HasPrefix(outDir, m.Target+"/") {
					outDir = m.Source + strings.TrimPrefix(outDir, m.Target)
					break
				}
			}
			marker := argv[5]
			inner := append([]string(nil), argv[6:]...)
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				return runner.ExecResult{ExitCode: 1, Output: err.Error()}, nil
			}
			pid := int(f.nextPID.Add(1)) + 1000
			pidStr := strconv.Itoa(pid)
			if err := os.WriteFile(filepath.Join(outDir, "pid"), []byte(pidStr+"\n"), 0o600); err != nil {
				return runner.ExecResult{ExitCode: 1, Output: err.Error()}, nil
			}
			actx, acancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			key := container + "|" + pidStr + "|" + marker
			f.mu.Lock()
			if f.attempts == nil {
				f.attempts = map[string]*fakeAttempt{}
			}
			f.attempts[key] = &fakeAttempt{container: container, cancel: acancel, done: done}
			hook := f.onAttemptStart
			f.mu.Unlock()
			go func() {
				defer close(done)
				defer func() {
					acancel()
					f.mu.Lock()
					delete(f.attempts, key)
					f.mu.Unlock()
				}()
				if hook != nil {
					kind := ""
					if parts := strings.SplitN(marker, ":", 3); len(parts) == 3 {
						kind = parts[1]
					}
					hook(kind)
				}
				res, err := f.execRunnerDirect(actx, s, inner)
				code := res.ExitCode
				output := res.Output
				if err != nil {
					code = 1
					output += "\n" + err.Error()
				}
				_ = os.WriteFile(filepath.Join(outDir, "output.log"), []byte(output), 0o600)
				tmp := filepath.Join(outDir, "exit.tmp")
				_ = os.WriteFile(tmp, []byte(strconv.Itoa(code)+"\n"), 0o600)
				_ = os.Rename(tmp, filepath.Join(outDir, "exit"))
			}()
			return runner.ExecResult{}, nil
		}
	}
	return f.execRunnerDirect(ctx, s, argv)
}

func (f *fakeEngine) EnsureImage(context.Context, string) error { return nil }

func (f *fakeEngine) ExecStreams(ctx context.Context, container, _, _ string, argv []string, stdout, stderr io.Writer) (int, error) {
	f.mu.Lock()
	s, ok := f.specs[container]
	f.mu.Unlock()
	if !ok {
		return 1, nil
	}
	env := f.hostEnv(s)
	code := runner.Main(ctx, argv[2:], func(k string) string { return env[k] }, stdout, stderr)
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	return code, nil
}

func (f *fakeEngine) stop(container string, wait bool) {
	f.mu.Lock()
	cancel, done := f.stops[container], f.dones[container]
	delete(f.stops, container)
	var atts []*fakeAttempt
	for _, a := range f.attempts {
		if a.container == container {
			atts = append(atts, a)
		}
	}
	f.mu.Unlock()
	for _, a := range atts {
		a.cancel()
		if wait {
			<-a.done
		}
	}
	if cancel != nil {
		cancel()
		if wait {
			<-done
		}
	}
	// a stopped container's tmpfs is gone
	f.tmpfsMu.Lock()
	root := f.tmpfs[container]
	f.tmpfsMu.Unlock()
	if root != "" {
		_ = os.RemoveAll(root)
	}
}

func (f *fakeEngine) Stop(_ context.Context, container string, _ time.Duration) error {
	f.stop(container, true)
	return nil
}

func (f *fakeEngine) RemoveRun(_ context.Context, runID string) error {
	f.mu.Lock()
	var names []string
	for name, r := range f.runs {
		if r == runID {
			names = append(names, name)
		}
	}
	f.mu.Unlock()
	for _, n := range names {
		f.stop(n, true)
		f.mu.Lock()
		delete(f.specs, n)
		delete(f.runs, n)
		f.mu.Unlock()
	}
	return nil
}

func (f *fakeEngine) RemoveContainer(_ context.Context, container string) error {
	f.stop(container, true)
	f.mu.Lock()
	delete(f.specs, container)
	delete(f.runs, container)
	f.mu.Unlock()
	return nil
}

func (f *fakeEngine) UpdateLimits(_ context.Context, container string, cpus float64, memoryMB int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.specs[container]
	s.CPUs, s.MemoryMB = cpus, memoryMB
	f.specs[container] = s
	return nil
}

func (f *fakeEngine) Running(_ context.Context, container string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.stops[container]
	return ok, nil
}

// Usage is a running container's cgroup CPU time: a second more each time it is read.
func (f *fakeEngine) Usage(_ context.Context, container string) (runner.Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.stops[container]
	f.cpu += 1_000_000
	return runner.Usage{Running: ok, CPUUsageUsec: f.cpu}, nil
}

type fakeNetwork struct {
	mu      sync.Mutex
	created map[string]int
	removed map[string]int
}

func (n *fakeNetwork) Create(_ context.Context, runID string, _ netfw.Policy) (netfw.Network, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.created[runID]++
	return netfw.Network{RunID: runID}, nil
}

func (n *fakeNetwork) Remove(_ context.Context, runID string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.removed[runID]++
	return nil
}

const e2eDaemonToken = "tok_ccccccccccccccccccccccccccccccccccccccccccc"

func e2eGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "GIT_TEMPLATE_DIR="+gittest.Template(t), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// The V2 run container lifecycle against a real server: a host creates a run's container (network,
// run credential, gateway token, agent socket, Paseo over its socket), checkpoints it at a move to
// object storage, loses it mid-step with its volume, and recreates it at the next generation from
// the checkpoint; removing it collects the last work and revokes its credentials.
func TestRunContainerLifecycle(t *testing.T) {
	t.Parallel()
	s3 := newFakeS3(t)
	gc := &fakeGitCreds{err: &secretbroker.DeniedError{Reason: "github.com/acme/other is not granted to this run"}}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.RunCheckpoints = s3.store(); c.GitCredentials = gc })
	publishTestImage(t, d, testImageDigest)
	acct := h.fixture.acct
	key := keyOf(t, h, "host-a")
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	var wf, runID string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, acct.ID, wf).Scan(&runID); err != nil {
		t.Fatal(err)
	}

	// The run's repository.
	root := t.TempDir()
	src, bare := filepath.Join(root, "src"), filepath.Join(root, "app.git")
	e2eGit(t, root, "init", "-q", "-b", "main", src)
	_ = os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644)
	e2eGit(t, src, "add", ".")
	e2eGit(t, src, "commit", "-q", "-m", "first")
	e2eGit(t, root, "clone", "-q", "--bare", src, bare)
	repo := (&url.URL{Scheme: "file", Path: bare}).String()

	eng := &fakeEngine{t: t, daemon: paseotest.New(t, e2eDaemonToken), specs: map[string]runner.ContainerSpec{},
		stops: map[string]context.CancelFunc{}, dones: map[string]chan struct{}{}, runs: map[string]string{}}
	nw := &fakeNetwork{created: map[string]int{}, removed: map[string]int{}}
	state, err := os.MkdirTemp("", "ir")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	m, err := runner.NewManager(runner.HostConfig{StateDir: state, Server: srv.URL, Key: func() (string, error) { return key, nil },
		Client: s3.srv.Client(), Engine: eng, Network: nw, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		GatewayURL: "https://gateway.invalid:8443", GatewayProxy: "gateway.invalid:3128", GitName: "Run", GitEmail: "run@example.com", ReadyTimeout: 30 * time.Second,
		Heartbeat: time.Hour, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	spec := runner.CreateSpec{RunID: runID, Generation: 0, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
		Repo: repo, Branch: "wf-task-1", Providers: []string{"claude"}, CPUs: 2, MemoryMB: 4096}
	ctx := t.Context()
	res, err := m.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	base := e2eGit(t, bare, "rev-parse", "main")
	if res.Head != base || res.Base != "main" || res.Container != "ir-"+strings.ReplaceAll(runID, "-", "")[:12]+"-g0" {
		t.Fatalf("created %+v", res)
	}
	phase := func() (string, int, string) {
		var p, restored string
		var g int
		if err := d.Owner.QueryRow(ctx, `SELECT phase, generation, restored FROM run_containers WHERE run_id = $1`, runID).Scan(&p, &g, &restored); err != nil {
			t.Fatal(err)
		}
		return p, g, restored
	}
	if p, g, _ := phase(); p != "ready" || g != 0 {
		t.Fatalf("phase %s gen %d", p, g)
	}
	// The host samples the container's CPU for the stall watchdog.
	if err := m.SampleUsage(ctx, runID); err != nil {
		t.Fatal(err)
	}
	var sampled, running bool
	if err := d.Owner.QueryRow(ctx, `SELECT cpu_sampled_at IS NOT NULL, running FROM run_containers WHERE run_id = $1`, runID).Scan(&sampled, &running); err != nil || !sampled || !running {
		t.Fatalf("no CPU sample: %v %v %v", sampled, running, err)
	}
	// The host reports which session each agent of the run's daemon holds, archived agents
	// included; an agent with no session yet is left out.
	withSession := func(a map[string]any, session string) map[string]any {
		a["persistence"] = map[string]any{"sessionId": session, "metadata": map[string]any{"never": "copied"}}
		return a
	}
	archived := withSession(paseotest.Agent("sub-1", "ws", "closed"), "55555555-5555-4555-8555-555555555555")
	archived["archivedAt"] = "2026-11-08T12:00:00.000Z"
	eng.daemon.SetAgents(withSession(paseotest.Agent("orch-1", "ws", "running"), "66666666-6666-4666-8666-666666666666"),
		archived, paseotest.Agent("new-1", "ws", "running"))
	if err := m.ReportAgentSessions(ctx, runID); err != nil {
		t.Fatal(err)
	}
	var sessions string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(agent_id || ' ' || parent_id || ' ' || provider || ' ' || session_id || ' g' || generation, ',' ORDER BY agent_id)
		FROM run_agent_sessions WHERE run_id = $1`, runID).Scan(&sessions); err != nil ||
		sessions != "orch-1 parent-1 claude 66666666-6666-4666-8666-666666666666 g0,sub-1 parent-1 claude 55555555-5555-4555-8555-555555555555 g0" {
		t.Fatalf("run_agent_sessions %q (%v)", sessions, err)
	}
	eng.daemon.SetAgents()
	// The container got a hardened spec, its own network and the gateway token, never the root.
	s := eng.specs[res.Container]
	args := strings.Join(runner.DockerRunArgs(s), " ")
	for _, want := range []string{"--cap-drop ALL", "--read-only", "--network ir-", "--memory 4096m", "intelligence.run=" + runID, "runner"} {
		if !strings.Contains(args, want) {
			t.Fatalf("docker run args lack %q: %s", want, args)
		}
	}
	// /tmp stays noexec (Docker's default for --tmpfs); Go builds and runs binaries on the work
	// volume instead, so make preflight and make test work in the container.
	if got := s.Env["GOTMPDIR"]; got != filepath.Join(runner.WorkDir, runner.GoTmpDir) {
		t.Fatalf("GOTMPDIR is %q, want the work volume's %s", got, runner.GoTmpDir)
	}
	for _, tmp := range s.Tmpfs {
		_, opts, _ := strings.Cut(tmp, ":")
		if slices.Contains(strings.Split(opts, ","), "exec") {
			t.Fatalf("a tmpfs allows exec: %s", tmp)
		}
	}
	runDir := filepath.Join(state, strings.ReplaceAll(runID, "-", "")[:12])
	gw, _ := os.ReadFile(filepath.Join(runDir, "io", runner.GatewayName))
	if !strings.Contains(string(gw), `"igt_`) || strings.Contains(args, "irt_") || strings.Contains(args, "igt_") {
		t.Fatal("the gateway token is not in io, or a token is in the container's spec")
	}
	if nw.created[runID] != 1 {
		t.Fatal("no run network")
	}
	// Paseo, multiplexed over the run's socket.
	pc, err := m.Paseo(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc.DaemonStatus(ctx); err != nil {
		t.Fatalf("the run's daemon over its socket: %v", err)
	}
	// git-credential through the agent socket reaches the broker with the run's credential.
	sock := filepath.Join(runDir, "io", runner.AgentSockName)
	var gout, gerr bytes.Buffer
	code := gitcredential.Run(ctx, []string{"get"}, func(k string) string {
		return map[string]string{"INTELLIGENCE_AGENT_SOCK": sock}[k]
	}, strings.NewReader("protocol=https\nhost=github.com\npath=acme/other.git\n\n"), &gout, &gerr, nil)
	if code != 1 || !strings.Contains(gerr.String(), "not granted") || !strings.Contains(gout.String(), "quit=1") {
		t.Fatalf("git-credential: %d %q %q", code, gout.String(), gerr.String())
	}
	if len(gc.reqs) != 1 || !strings.HasPrefix(gc.reqs[0].RunToken, "irt_") || gc.reqs[0].ContainerID != res.Container || gc.reqs[0].Host != "host-a" {
		t.Fatalf("broker request %+v", len(gc.reqs))
	}

	// The agent commits, the run moves on: a checkpoint.
	work := filepath.Join(runDir, "work", "app")
	_ = os.WriteFile(filepath.Join(work, "feature.go"), []byte("package app\n"), 0o644)
	e2eGit(t, work, "add", "feature.go")
	e2eGit(t, work, "commit", "-q", "-m", "feature")
	_ = os.WriteFile(filepath.Join(work, "wip.txt"), []byte("half done\n"), 0o644)
	checkpointed := e2eGit(t, work, "rev-parse", "HEAD")
	step := 1
	cp, err := m.Checkpoint(ctx, runID, "next", &step)
	if err != nil {
		t.Fatal(err)
	}
	if cp.CheckpointID == "" || cp.Head != checkpointed || cp.Files != 2 || s3.count() != 2 {
		t.Fatalf("checkpoint %+v, %d objects", cp, s3.count())
	}
	// Work after the checkpoint is what a lost container loses.
	_ = os.WriteFile(filepath.Join(work, "lost.txt"), []byte("x\n"), 0o644)
	e2eGit(t, work, "add", "lost.txt")
	e2eGit(t, work, "commit", "-q", "-m", "lost")

	// Killed mid-step, with its volume: the host loses the container and its directory.
	eng.stop(res.Container, true)
	if err := os.RemoveAll(filepath.Join(runDir, "work")); err != nil {
		t.Fatal(err)
	}
	spec.Generation = 1
	res2, err := m.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Head != checkpointed || res2.Restored != checkpointed {
		t.Fatalf("recreated at %s (restored %s), want the checkpoint's %s", res2.Head, res2.Restored, checkpointed)
	}
	if b, err := os.ReadFile(filepath.Join(work, "wip.txt")); err != nil || string(b) != "half done\n" {
		t.Fatal("the uncommitted work was not restored")
	}
	if p, g, restored := phase(); p != "ready" || g != 1 || restored != checkpointed {
		t.Fatalf("after recreate: %s gen %d restored %s", p, g, restored)
	}
	// The old generation's credential is gone.
	var live int
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL`, runID).Scan(&live)
	if live != 1 {
		t.Fatalf("%d live run credentials", live)
	}

	// A late create of an older generation is refused before it touches the live container.
	stale := spec
	stale.Generation = 0
	if _, err := m.Create(ctx, stale); err == nil || !strings.Contains(err.Error(), "newer container generation") {
		t.Fatalf("a stale generation: %v", err)
	}
	if ok, _ := eng.Running(ctx, res2.Container); !ok {
		t.Fatal("a stale create stopped the live container")
	}

	// Exec runs in the container's work directory.
	if out, err := m.Exec(ctx, runID, []string{"git", "-C", "app", "rev-parse", "HEAD"}); err != nil || strings.TrimSpace(out.Output) != checkpointed {
		t.Fatalf("exec: %+v %v", out, err)
	}

	// Removal collects the last work, revokes the credential and its gateway tokens and cleans up.
	_ = os.WriteFile(filepath.Join(work, "final.txt"), []byte("final\n"), 0o644)
	rm, err := m.Remove(ctx, runID, true)
	if err != nil {
		t.Fatal(err)
	}
	if rm.Checkpoint == nil || rm.Checkpoint.CheckpointID == "" || rm.CheckpointError != "" {
		t.Fatalf("remove %+v", rm)
	}
	var reasons []string
	rows, _ := d.Owner.Query(ctx, `SELECT revoke_reason FROM run_credentials WHERE run_id = $1 AND generation = 1`, runID)
	for rows.Next() {
		var r string
		_ = rows.Scan(&r)
		reasons = append(reasons, r)
	}
	rows.Close()
	if strings.Join(reasons, ",") != "container_exit" {
		t.Fatalf("generation 1's credential: %v", reasons)
	}
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials dc JOIN run_credentials rc ON rc.id = dc.run_credential_id
		WHERE rc.run_id = $1 AND dc.revoked_at IS NULL`, runID).Scan(&live)
	if live != 0 {
		t.Fatalf("%d gateway tokens still live", live)
	}
	if p, _, _ := phase(); p != "removed" {
		t.Fatalf("phase %s", p)
	}
	if _, err := os.Stat(runDir); !os.IsNotExist(err) || nw.removed[runID] == 0 {
		t.Fatal("the run's directory or network is left")
	}
	var reasonsCP []string
	rows, _ = d.Owner.Query(ctx, `SELECT DISTINCT reason FROM run_artifacts WHERE run_id = $1 AND uploaded_at IS NOT NULL ORDER BY 1`, runID)
	for rows.Next() {
		var r string
		_ = rows.Scan(&r)
		reasonsCP = append(reasonsCP, r)
	}
	rows.Close()
	if strings.Join(reasonsCP, ",") != "collect,next" {
		t.Fatalf("checkpoint reasons %v", reasonsCP)
	}
}

// slowCloneEngine's containers report cloning and stay there, as a slow private clone does.
type slowCloneEngine struct{ *fakeEngine }

func (e slowCloneEngine) Run(_ context.Context, s runner.ContainerSpec) error {
	done := make(chan struct{})
	close(done) // nothing runs in it: stopping it waits for nothing
	e.mu.Lock()
	e.specs[s.Name], e.runs[s.Name], e.stops[s.Name], e.dones[s.Name] = s, s.Labels[runner.LabelRun], func() {}, done
	e.mu.Unlock()
	return os.WriteFile(filepath.Join(e.hostEnv(s)[runner.EnvIO], runner.StatusName), []byte(`{"phase":"cloning"}`), 0o600)
}

// A V2 start whose host command runs out of time mid-clone is recorded as failed, not left
// cloning, though its command's context had ended; the run's removal afterwards, with the manager
// no longer holding the run, records it removed. Its credential is revoked and its network gone.
func TestRunContainerStartOutOfTimeIsRecordedFailedThenRemoved(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(*Config) {})
	publishTestImage(t, d, testImageDigest)
	acct := h.fixture.acct
	key := keyOf(t, h, "host-a")
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	var wf, runID string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[]}'::jsonb, now())`, wf, acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, acct.ID, wf).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	eng := &fakeEngine{t: t, specs: map[string]runner.ContainerSpec{}, stops: map[string]context.CancelFunc{}, dones: map[string]chan struct{}{}, runs: map[string]string{}}
	nw := &fakeNetwork{created: map[string]int{}, removed: map[string]int{}}
	state, err := os.MkdirTemp("", "ir")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	m, err := runner.NewManager(runner.HostConfig{StateDir: state, Server: srv.URL, Key: func() (string, error) { return key, nil },
		Engine: slowCloneEngine{eng}, Network: nw, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		Heartbeat: time.Hour, StopGrace: time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	spec := runner.CreateSpec{RunID: runID, Generation: 0, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
		Repo: "https://github.com/acme/app", Branch: "wf-task-1", Providers: []string{"claude"}, NoRestore: true}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond) // the host command's deadline, on a short clock
	defer cancel()
	if _, err := m.Create(ctx, spec); err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("create: %v", err)
	}
	row := func() (string, string, bool) {
		var phase, detail string
		var removed bool
		if err := d.Owner.QueryRow(t.Context(), `SELECT phase, detail, removed_at IS NOT NULL FROM run_containers WHERE run_id = $1`, runID).Scan(&phase, &detail, &removed); err != nil {
			t.Fatal(err)
		}
		return phase, detail, removed
	}
	if phase, detail, removed := row(); phase != "failed" || !strings.Contains(detail, "deadline exceeded") || removed {
		t.Fatalf("after the failed start: %s %q removed=%v", phase, detail, removed)
	}
	var live int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL`, runID).Scan(&live); err != nil || live != 0 {
		t.Fatalf("%d live run credentials (%v)", live, err)
	}
	if nw.removed[runID] != 1 || len(eng.runs) != 0 {
		t.Fatalf("network removed %d, containers left %v", nw.removed[runID], eng.runs)
	}
	if _, err := m.Remove(t.Context(), runID, true); err != nil {
		t.Fatal(err)
	}
	if phase, _, removed := row(); phase != "removed" || !removed {
		t.Fatalf("after removal: %s removed=%v", phase, removed)
	}
}
