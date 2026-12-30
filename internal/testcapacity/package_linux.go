package testcapacity

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Ask the user manager to put this supervisor in a fresh, delegated
// scope. Joining by PID preserves argv, stdio, signals and lease FDs.
// systemd collects the scope and its subgroups once they are empty.
func packageScope(ctx context.Context) (string, error) {
	return ownScope(ctx, "package", "DelegateControllers", "as", "1", "memory")
}

// suiteWeight is a full suite's CPU weight beside the user's other units, which have 100. Its browser tests
// wait on a clock: on a busy host, next to every other agent's work, whole runs of it failed on that alone.
const suiteWeight = "1000"

// suitePriority puts this process and what it starts in a scope with suiteWeight. A host without a user
// manager, or one that delegates no CPU control, runs the suite as before.
func suitePriority(ctx context.Context) error {
	_, err := ownScope(ctx, "suite", "CPUWeight", "t", suiteWeight)
	return err
}

// ownScope moves this process to a new scope test-<kind>-<pid> with one property, in busctl's notation, and
// returns its directory.
func ownScope(ctx context.Context, kind string, property ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	pid := strconv.Itoa(os.Getpid())
	unit := "test-" + kind + "-" + pid + ".scope"
	args := append([]string{"--user", "call", "org.freedesktop.systemd1",
		"/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "StartTransientUnit",
		"ssa(sv)a(sa(sv))", unit, "fail", "3", "PIDs", "au", "1", pid}, property...)
	bus := exec.CommandContext(ctx, "busctl", append(args, "CollectMode", "s", "inactive-or-failed", "0")...)
	// Non-login shells may lack the runtime directory even with a live manager.
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		bus.Env = append(os.Environ(), fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", os.Getuid()))
	}
	if err := bus.Run(); err != nil {
		return "", err
	}
	// StartTransientUnit queues a job. Never write to the caller's cgroup.
	for {
		b, err := os.ReadFile("/proc/self/cgroup")
		if err != nil {
			return "", err
		}
		path, v2 := strings.CutPrefix(strings.TrimSpace(string(b)), "0::/")
		if v2 && filepath.Base(path) == unit {
			return filepath.Join("/sys/fs/cgroup", path), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// A cgroup with the memory controller enabled for children cannot have
// processes of its own. Keep the supervisor in a sibling so it survives
// an OOM and can read the job's counters even after the last child exits.
func packageGroup(ctx context.Context, mib int64) (*os.File, error) {
	scope, err := packageScope(ctx)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{"supervisor", "job", "cleanup"} {
		if err := os.Mkdir(filepath.Join(scope, dir), 0755); err != nil {
			return nil, err
		}
	}
	for _, setting := range []struct{ file, value string }{
		{"supervisor/cgroup.procs", "0"},
		{"cgroup.subtree_control", "+memory"},
		{"job/memory.max", strconv.FormatInt(mib<<20, 10)},
		{"job/memory.swap.max", "0"},
		{"job/memory.oom.group", "1"},
		{"job/cgroup.kill", "1"}, // check support while the group is empty
	} {
		if err := os.WriteFile(filepath.Join(scope, setting.file), []byte(setting.value), 0); err != nil {
			return nil, err
		}
	}
	return os.Open(filepath.Join(scope, "job"))
}

// Only the disposable worker changes cgroups. Even a late failure (for
// example clone3 blocked by a container) leaves the original launcher in
// place. Retry only on an explicit setup refusal, never on a test exit code.
func limitedPackage(ctx context.Context, cmd *exec.Cmd, mib int64, stderr io.Writer) int {
	self, err := os.Executable()
	if err != nil {
		return run(ctx, cmd, stderr, nil)
	}
	r, w, err := os.Pipe()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer r.Close()
	worker := exec.Command(self, append([]string{"--package-worker", strconv.FormatInt(mib, 10)}, cmd.Args...)...)
	worker.Env = cmd.Env
	worker.Stdin, worker.Stdout, worker.Stderr = cmd.Stdin, cmd.Stdout, cmd.Stderr
	worker.ExtraFiles = append([]*os.File{w}, cmd.ExtraFiles...)
	code := run(ctx, worker, stderr, nil)
	w.Close()
	var reply [1]byte
	if n, _ := r.Read(reply[:]); n == 1 && reply[0] == 'F' {
		return run(ctx, cmd, stderr, nil)
	}
	return code
}

var makePackageRoot = os.MkdirTemp

func packageWorker(ctx context.Context, args []string, stderr io.Writer) int {
	mib, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil || len(args) < 2 || mib <= 0 {
		return 2
	}
	reply := os.NewFile(3, "setup result")
	refuse := func() int {
		_, _ = reply.WriteString("F")
		reply.Close()
		return 1
	}
	group, err := packageGroup(ctx, mib)
	if err != nil {
		return refuse()
	}
	defer group.Close()
	// clone3 places the command inside the limit before its first instruction.
	// Probe it separately (some containers block it). Never retry a test.
	attr := &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(group.Fd())}
	probe := exec.CommandContext(ctx, "/bin/true")
	probe.SysProcAttr = attr
	if probe.Start() != nil {
		return refuse()
	}
	if err := probe.Wait(); err != nil {
		fmt.Fprintf(stderr, "cannot run within the package memory limit of %d MiB: %v\n", mib, err)
		return 1
	}
	reply.Close()
	// Acquire gives a package exactly these two descriptors. The job
	// receives them at the same positions as on the ordinary launch path.
	cmd := exec.Command(args[1], args[2:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{os.NewFile(4, "slot"), os.NewFile(5, "ticket")}
	// Only local Postgres needs a private root. Pass an empty value on
	// failure, overriding any inherited path without losing the job limit.
	root, _ := makePackageRoot("", "test-package-")
	cleanup := filepath.Join(filepath.Dir(group.Name()), "cleanup")
	cmd.Env = append(os.Environ(), "INTELLIGENCE_TEST_PG_ROOT="+root, "INTELLIGENCE_TEST_PG_CLEANUP="+cleanup)
	cmd.SysProcAttr = attr
	kill := func() {
		if err := os.WriteFile(filepath.Join(group.Name(), "cgroup.kill"), []byte("1"), 0); err != nil {
			fmt.Fprintf(stderr, "cannot stop package children: %v\n", err)
		}
	}
	code := run(ctx, cmd, stderr, kill)
	kill() // also cover descendants left behind by a failed or interrupted test
	// First let all job writers die. No new Docker owner can join cleanup
	// after that. Wait for docker stop, including on a second interrupt.
	for _, dir := range []string{group.Name(), cleanup} {
		for {
			b, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
			if err != nil {
				fmt.Fprintln(stderr, err)
				code = 1
				break
			}
			if strings.Contains(string(b), "populated 0") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if root != "" {
		if err := os.RemoveAll(root); err != nil {
			fmt.Fprintln(stderr, err)
			code = 1
		}
	}
	events, err := os.ReadFile(filepath.Join(group.Name(), "memory.events.local"))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if packageOOM(string(events)) {
		fmt.Fprintf(stderr, "test exceeded the package memory limit of %d MiB (swap disabled). Run a smaller test selection or set %s if the host has room.\n", mib, packageLimitEnv)
		return 1
	}
	return code
}

// A global OOM victim gets an oom_kill too. Only an allocation that
// failed at this group's own limit increments its local oom counter.
func packageOOM(events string) bool {
	var oom, killed bool
	for line := range strings.SplitSeq(events, "\n") {
		key, value, _ := strings.Cut(line, " ")
		n, _ := strconv.ParseUint(value, 10, 64)
		switch key {
		case "oom":
			oom = n > 0
		case "oom_kill":
			killed = n > 0
		}
	}
	return oom && killed
}
