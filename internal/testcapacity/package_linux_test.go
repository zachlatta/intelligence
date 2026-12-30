package testcapacity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Probe independently of the code under test, so a regression that always
// falls back cannot turn the real limit test into a skip.
func requireDelegation(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("busctl"); err != nil {
		t.Skip("no busctl")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	probe := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDelegationProbe$")
	probe.Env = append(os.Environ(), "TEST_CAPACITY_PROBE=1", "GORACE=atexit_sleep_ms=0", "LC_ALL=C")
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		probe.Env = append(probe.Env, fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", os.Getuid()))
	}
	if out, err := probe.CombinedOutput(); err != nil {
		if probe.ProcessState != nil && probe.ProcessState.ExitCode() == 77 {
			t.Skipf("no delegated user scopes: %s", out)
		}
		t.Fatalf("unexpected delegation probe error: %v %s", err, out)
	}
}

// A disposable test process asks the manager directly. Use no systemd-run
// options and actually try CLONE_INTO_CGROUP (seccomp may forbid it).
func TestDelegationProbe(t *testing.T) {
	if os.Getenv("TEST_CAPACITY_PROBE") != "1" {
		return
	}
	unsupported := func(reason any) {
		fmt.Fprintln(os.Stderr, reason)
		os.Exit(77)
	}
	check := func(err error) {
		if err == nil {
			return
		}
		for _, unsupportedErr := range []error{syscall.EPERM, syscall.EACCES, syscall.ENOENT, syscall.ENOSYS, syscall.ENODEV, syscall.EOPNOTSUPP, syscall.EROFS} {
			if errors.Is(err, unsupportedErr) {
				unsupported(err)
			}
		}
		t.Fatal(err)
	}
	pid := fmt.Sprint(os.Getpid())
	unit := "test-probe-" + pid + ".scope"
	out, err := exec.Command("busctl", "--user", "call", "org.freedesktop.systemd1",
		"/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "StartTransientUnit",
		"ssa(sv)a(sa(sv))", unit, "fail", "3", "PIDs", "au", "1", pid,
		"DelegateControllers", "as", "1", "memory", "CollectMode", "s", "inactive-or-failed", "0").CombinedOutput()
	if err != nil {
		for _, s := range []string{"Failed to connect to", "Permission denied", "Access denied", "Unknown property", "not supported"} {
			if strings.Contains(string(out), s) {
				unsupported(string(out))
			}
		}
		t.Fatalf("busctl: %v %s", err, out)
	}
	var dir string
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		b, err := os.ReadFile("/proc/self/cgroup")
		check(err)
		path, v2 := strings.CutPrefix(strings.TrimSpace(string(b)), "0::/")
		if !v2 {
			unsupported("no unified hierarchy")
		}
		if filepath.Base(path) == unit {
			dir = filepath.Join("/sys/fs/cgroup", path)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("user manager did not move probe")
		}
	}
	check(os.Mkdir(dir+"/parent", 0755))
	check(os.Mkdir(dir+"/child", 0755))
	check(os.WriteFile(dir+"/parent/cgroup.procs", []byte("0"), 0))
	check(os.WriteFile(dir+"/cgroup.subtree_control", []byte("+memory"), 0))
	check(os.WriteFile(dir+"/child/memory.max", []byte("268435456"), 0))
	check(os.WriteFile(dir+"/child/memory.swap.max", []byte("0"), 0))
	check(os.WriteFile(dir+"/child/memory.oom.group", []byte("1"), 0))
	check(os.WriteFile(dir+"/child/cgroup.kill", []byte("1"), 0))
	child, err := os.Open(dir + "/child")
	check(err)
	defer child.Close()
	cmd := exec.Command("/bin/true")
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(child.Fd())}
	check(cmd.Start())
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

// One child fits. Two together exceed the limit, even with no Go heap
// pressure. At most three fixed allocations including the independent job.
func TestPackageMemoryLimit(t *testing.T) {
	requireDelegation(t)
	h := newHost(t)
	run := func(name, script, logDir string) *proc {
		return h.start(name, []string{"--package", "sh", "-c", script, "sh", os.Args[0]}, helperEnv+"="+asCommand,
			"INTELLIGENCE_TEST_PACKAGE_MIB=256", "TEST_CAPACITY_ALLOCATE="+name, "TEST_CAPACITY_LOG="+logDir, "GORACE=atexit_sleep_ms=0")
	}
	const child = `TEST_CAPACITY_HELPER= "$1" -test.run=^TestPackageAllocation$`
	sibling := run("sibling", child, h.logs)
	defer h.end("sibling", 0)
	h.wantLog("start sibling")
	over := run("over", "cat /proc/self/cgroup; "+child+" & "+child+" & wait", t.TempDir())
	over.wantExit(1)
	over.wantSaid("exceeded the package memory limit", "256 MiB", "INTELLIGENCE_TEST_PACKAGE_MIB")
	t.Log(over.said())
	sibling.wantSaid("268435456")
	h.end("sibling", 0)
	sibling.wantExit(0)
	h.wantLog("start sibling, end sibling")
	eventually(t, func() bool {
		line, err := readLine(h.locks)
		return err == nil && len(line) == 0
	}, func() string { return "job leaked a lease" })
}

func TestPackageAllocation(t *testing.T) {
	name := os.Getenv("TEST_CAPACITY_ALLOCATE")
	if name == "" {
		return
	}
	// Fault in anonymous pages to charge them to the test's cgroup.
	mib := 144
	if name == "postgres" {
		mib = 288 // one bounded child under the same 256 MiB cap
	}
	b, err := syscall.Mmap(-1, 0, mib<<20, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON|syscall.MAP_POPULATE)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Munmap(b)
	if name == "sibling" {
		cg, _ := os.ReadFile("/proc/self/cgroup")
		max, _ := os.ReadFile(filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(strings.TrimSpace(string(cg)), "0::"), "memory.max"))
		fmt.Println(string(max))
		if suite(os.Getenv("TEST_CAPACITY_LOG"), name) != 0 {
			t.Fatal("sibling timed out")
		}
	} else if name == "over" {
		// Hold the first mapping until the second exists, even on a busy
		// host. Only a broken limit lets both children reach this point.
		dir := os.Getenv("TEST_CAPACITY_LOG")
		if _, err := os.MkdirTemp(dir, "ready-"); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool {
			entries, err := os.ReadDir(dir)
			return err == nil && len(entries) == 2
		}, func() string { return "second allocation never arrived" })
	}
}

func TestPackageOOM(t *testing.T) {
	for _, tc := range []struct {
		events string
		want   bool
	}{
		{"max 3\noom 1\noom_kill 2\noom_group_kill 1\n", true},
		{"max 3\noom 0\noom_kill 1\n", false}, // host OOM
		{"max 3\noom 1\noom_kill 0\n", false}, // allocation refused, no kill
		{"max 3\noom 0\noom_kill 0\n", false}, // successful reclaim
	} {
		if packageOOM(tc.events) != tc.want {
			t.Errorf("packageOOM(%q), want %t", tc.events, tc.want)
		}
	}
}

func TestPackageInterrupt(t *testing.T) {
	requireDelegation(t)
	h := newHost(t)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		p := h.start(sig.String(), []string{"--package", "sh", "-c", `
            trap 'exit 42' TERM
            sleep 15 &
            cat /proc/self/cgroup
            test -e /proc/self/fd/3 && echo ready
            wait
        `}, helperEnv+"="+asCommand)
		p.wantSaid("ready")
		_, path, ok := strings.Cut(p.said(), "0::")
		path, _, _ = strings.Cut(path, "\n")
		if !ok || !strings.HasSuffix(path, "/job") {
			t.Fatalf("missing cgroup: %s", p.said())
		}
		if err := p.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		p.wantExit(42)
		eventually(t, func() bool {
			b, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", path, "cgroup.events"))
			return os.IsNotExist(err) || strings.Contains(string(b), "populated 0")
		}, func() string { return "child survived interrupt" })
	}
}

// A full suite goes before the user's other work for the CPU, and its database's script knows it is one. One
// package's tests stay as they are.
func TestASuiteGoesFirstForTheCPU(t *testing.T) {
	requireDelegation(t)
	if b, err := os.ReadFile(fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%[1]d.service/app.slice/cgroup.subtree_control", os.Getuid())); err != nil || !strings.Contains(string(b), "cpu") {
		t.Skip("the user manager controls no CPU here")
	}
	h := newHost(t)
	show := `echo "suite=$INTELLIGENCE_TEST_SUITE weight=$(cat "/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)/cpu.weight")"`
	s := h.start("suite", []string{"sh", "-c", show}, helperEnv+"="+asCommand)
	s.wantSaid("suite=1 weight=" + suiteWeight)
	<-s.done
	one := h.start("package", []string{"--package", "sh", "-c", `echo "suite=[$INTELLIGENCE_TEST_SUITE]"`}, helperEnv+"="+asCommand, "INTELLIGENCE_TEST_SUITE=")
	one.wantSaid("suite=[]")
	<-one.done
}
