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
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	pid := strconv.Itoa(os.Getpid())
	unit := "test-package-" + pid + ".scope"
	bus := exec.CommandContext(ctx, "busctl", "--user", "call", "org.freedesktop.systemd1",
		"/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "StartTransientUnit",
		"ssa(sv)a(sa(sv))", unit, "fail", "3", "PIDs", "au", "1", pid,
		"DelegateControllers", "as", "1", "memory", "CollectMode", "s", "inactive-or-failed", "0")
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
	for _, dir := range []string{"supervisor", "job"} {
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

func limitedPackage(ctx context.Context, cmd *exec.Cmd, mib int64, stderr io.Writer) (int, bool) {
	group, err := packageGroup(ctx, mib)
	if err != nil {
		return 0, false
	}
	defer group.Close()
	// clone3 places the command inside the limit before its first instruction.
	// Probe it separately (some containers block it). Never retry a test.
	attr := &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(group.Fd())}
	probe := exec.CommandContext(ctx, "/bin/true")
	probe.SysProcAttr = attr
	if probe.Start() != nil {
		return 0, false
	}
	if err := probe.Wait(); err != nil {
		fmt.Fprintf(stderr, "cannot run within the package memory limit of %d MiB: %v\n", mib, err)
		return 1, true
	}
	cmd.SysProcAttr = attr
	kill := func() {
		if err := os.WriteFile(filepath.Join(group.Name(), "cgroup.kill"), []byte("1"), 0); err != nil {
			fmt.Fprintf(stderr, "cannot stop package children: %v\n", err)
		}
	}
	code := run(ctx, cmd, stderr, kill)
	kill() // also cover descendants left behind by a failed or interrupted test
	events, err := os.ReadFile(filepath.Join(group.Name(), "memory.events.local"))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1, true
	}
	if packageOOM(string(events)) {
		fmt.Fprintf(stderr, "test exceeded the package memory limit of %d MiB (swap disabled). Run a smaller test selection or set %s if the host has room.\n", mib, packageLimitEnv)
		return 1, true
	}
	return code, true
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
