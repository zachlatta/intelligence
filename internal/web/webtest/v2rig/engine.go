package v2rig

import (
	"bytes"
	"context"
	"io"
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

	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

const E2EDaemonToken = "tok_ccccccccccccccccccccccccccccccccccccccccccc"

func runtimeEntrypointPath(t *testing.T) string {
	t.Helper()
	root, err := webtest.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "deploy", "runtime", "rootfs", "usr", "local", "bin", "intelligence-runtime-env")
}

// FakeEngine runs each container in-process: runner.Supervise on mounted host directories and
// runner.Main for exec invocations. Killing one ends its runner without the last checkpoint.
type FakeEngine struct {
	T      *testing.T
	Daemon *paseotest.Daemon

	Mu             sync.Mutex
	Specs          map[string]runner.ContainerSpec
	Stops          map[string]context.CancelFunc
	Dones          map[string]chan struct{}
	Runs           map[string]string
	CPU            int64
	Lands          atomic.Int32
	Gates          atomic.Int32
	Verifies       atomic.Int32
	nextPID        atomic.Int32
	attempts       map[string]*fakeAttempt
	OnAttemptStart func(kind string)
	AgentEnv       map[string][]string
	tmpfsMu        sync.Mutex
	tmpfs          map[string]string
	Gateway        bool
	Environ        []string
}

func NewFakeEngine(t *testing.T, daemon *paseotest.Daemon) *FakeEngine {
	return &FakeEngine{
		T:      t,
		Daemon: daemon,
		Specs:  map[string]runner.ContainerSpec{},
		Stops:  map[string]context.CancelFunc{},
		Dones:  map[string]chan struct{}{},
		Runs:   map[string]string{},
	}
}

func (f *FakeEngine) TmpfsRoot(container string) string {
	f.tmpfsMu.Lock()
	defer f.tmpfsMu.Unlock()
	return f.tmpfs[container]
}

func (f *FakeEngine) HostEnv(s runner.ContainerSpec) map[string]string {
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
	for k, v := range s.Env {
		for _, m := range mounts {
			if v == m.Target || strings.HasPrefix(v, m.Target+"/") {
				env[k] = m.Source + strings.TrimPrefix(v, m.Target)
				break
			}
		}
	}
	return env
}

func (f *FakeEngine) Run(_ context.Context, s runner.ContainerSpec) error {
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
	f.T.Cleanup(func() { _ = os.RemoveAll(root) })
	env := f.HostEnv(s)
	if slices.Contains(s.Cmd, "bot-gate") {
		f.Mu.Lock()
		f.Specs[s.Name], f.Runs[s.Name] = s, s.Labels[runner.LabelRun]
		f.Mu.Unlock()
		return nil
	}
	if s.Entrypoint == "" {
		cmd := exec.Command("sh", runtimeEntrypointPath(f.T), "true")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.T.TempDir()}
		for k, v := range s.Env {
			if k != "HOME" {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			f.T.Logf("container %s exited at the image's entrypoint: %v: %s", s.Name, err, out)
			f.Mu.Lock()
			f.Specs[s.Name], f.Runs[s.Name] = s, s.Labels[runner.LabelRun]
			f.Mu.Unlock()
			return nil
		}
	}
	c, err := runner.ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		return err
	}
	c.Environ = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	f.Mu.Lock()
	gw := f.Gateway
	c.Environ = append(c.Environ, f.Environ...)
	f.Mu.Unlock()
	if gw {
		for _, k := range []string{"INTELLIGENCE_GATEWAY_URL", "INTELLIGENCE_GATEWAY_PROXY"} {
			if v := s.Env[k]; v != "" {
				c.Environ = append(c.Environ, k+"="+v)
			}
		}
	}
	u, _ := url.Parse(f.Daemon.URL())
	c.StartPaseo = func(_ context.Context, home string, agentEnv []string) error {
		f.Mu.Lock()
		if f.AgentEnv == nil {
			f.AgentEnv = map[string][]string{}
		}
		f.AgentEnv[s.Name] = agentEnv
		f.Mu.Unlock()
		if err := os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"listen":"`+u.Host+`"}`), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(home, "local-credential"), []byte(E2EDaemonToken), 0o600)
	}
	c.StopPaseo = func(context.Context, string, []string) error { return nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	f.Mu.Lock()
	f.Specs[s.Name], f.Stops[s.Name], f.Dones[s.Name], f.Runs[s.Name] = s, cancel, done, s.Labels[runner.LabelRun]
	f.Mu.Unlock()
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

func (f *FakeEngine) execRunnerDirect(ctx context.Context, s runner.ContainerSpec, argv []string) (runner.ExecResult, error) {
	env := f.HostEnv(s)
	env["HOME"] = env[runner.EnvWork] + "/home"
	argv = slices.Clone(argv)
	if i := slices.Index(argv, runner.RunnerBinary); i >= 0 {
		argv[i] = "intelligence"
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
			f.Lands.Add(1)
		case "gate":
			f.Gates.Add(1)
		case "verify":
			f.Verifies.Add(1)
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

func (f *FakeEngine) Exec(ctx context.Context, container, _, _ string, argv []string) (runner.ExecResult, error) {
	f.Mu.Lock()
	s, ok := f.Specs[container]
	f.Mu.Unlock()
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
			f.Mu.Lock()
			_, alive := f.attempts[key]
			f.Mu.Unlock()
			if alive {
				return runner.ExecResult{ExitCode: 0, Output: "alive\n"}, nil
			}
			return runner.ExecResult{ExitCode: 0, Output: "dead\n"}, nil
		case "intelligence-attempt-signal":
			if len(argv) < 7 {
				return runner.ExecResult{}, nil
			}
			key := container + "|" + argv[4] + "|" + argv[5]
			f.Mu.Lock()
			att := f.attempts[key]
			f.Mu.Unlock()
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
			f.Mu.Lock()
			if f.attempts == nil {
				f.attempts = map[string]*fakeAttempt{}
			}
			f.attempts[key] = &fakeAttempt{container: container, cancel: acancel, done: done}
			hook := f.OnAttemptStart
			f.Mu.Unlock()
			go func() {
				defer close(done)
				defer func() {
					acancel()
					f.Mu.Lock()
					delete(f.attempts, key)
					f.Mu.Unlock()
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

func (f *FakeEngine) EnsureImage(context.Context, string) error { return nil }

func (f *FakeEngine) ExecStreams(ctx context.Context, container, _, _ string, argv []string, stdout, stderr io.Writer) (int, error) {
	f.Mu.Lock()
	s, ok := f.Specs[container]
	f.Mu.Unlock()
	if !ok {
		return 1, nil
	}
	env := f.HostEnv(s)
	code := runner.Main(ctx, argv[2:], func(k string) string { return env[k] }, stdout, stderr)
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	return code, nil
}

func (f *FakeEngine) StopNow(container string, wait bool) {
	f.Mu.Lock()
	cancel, done := f.Stops[container], f.Dones[container]
	delete(f.Stops, container)
	var atts []*fakeAttempt
	for _, a := range f.attempts {
		if a.container == container {
			atts = append(atts, a)
		}
	}
	f.Mu.Unlock()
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
	f.tmpfsMu.Lock()
	root := f.tmpfs[container]
	f.tmpfsMu.Unlock()
	if root != "" {
		_ = os.RemoveAll(root)
	}
}

func (f *FakeEngine) Stop(_ context.Context, container string, _ time.Duration) error {
	f.StopNow(container, true)
	return nil
}

func (f *FakeEngine) RemoveRun(_ context.Context, runID string) error {
	f.Mu.Lock()
	var names []string
	for name, r := range f.Runs {
		if r == runID {
			names = append(names, name)
		}
	}
	f.Mu.Unlock()
	for _, n := range names {
		f.StopNow(n, true)
		f.Mu.Lock()
		delete(f.Specs, n)
		delete(f.Runs, n)
		f.Mu.Unlock()
	}
	return nil
}

func (f *FakeEngine) RemoveContainer(_ context.Context, container string) error {
	f.StopNow(container, true)
	f.Mu.Lock()
	delete(f.Specs, container)
	delete(f.Runs, container)
	f.Mu.Unlock()
	return nil
}

func (f *FakeEngine) UpdateLimits(_ context.Context, container string, cpus float64, memoryMB int) error {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	s := f.Specs[container]
	s.CPUs, s.MemoryMB = cpus, memoryMB
	f.Specs[container] = s
	return nil
}

func (f *FakeEngine) Running(_ context.Context, container string) (bool, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	_, ok := f.Stops[container]
	return ok, nil
}

func (f *FakeEngine) Usage(_ context.Context, container string) (runner.Usage, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	_, ok := f.Stops[container]
	f.CPU += 1_000_000
	return runner.Usage{Running: ok, CPUUsageUsec: f.CPU}, nil
}

type FakeNetwork struct {
	Mu      sync.Mutex
	Created map[string]int
	Removed map[string]int
}

func NewFakeNetwork() *FakeNetwork {
	return &FakeNetwork{Created: map[string]int{}, Removed: map[string]int{}}
}

func (n *FakeNetwork) Create(_ context.Context, runID string, _ netfw.Policy) (netfw.Network, error) {
	n.Mu.Lock()
	defer n.Mu.Unlock()
	n.Created[runID]++
	return netfw.Network{RunID: runID}, nil
}

func (n *FakeNetwork) Remove(_ context.Context, runID string) error {
	n.Mu.Lock()
	defer n.Mu.Unlock()
	n.Removed[runID]++
	return nil
}

func E2EGit(t *testing.T, dir string, args ...string) string {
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

type SlowCloneEngine struct{ *FakeEngine }

func (e SlowCloneEngine) Run(_ context.Context, s runner.ContainerSpec) error {
	done := make(chan struct{})
	close(done)
	e.Mu.Lock()
	e.Specs[s.Name], e.Runs[s.Name], e.Stops[s.Name], e.Dones[s.Name] = s, s.Labels[runner.LabelRun], func() {}, done
	e.Mu.Unlock()
	return os.WriteFile(filepath.Join(e.HostEnv(s)[runner.EnvIO], runner.StatusName), []byte(`{"phase":"cloning"}`), 0o600)
}
