package testcapacity

import (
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
	probe := exec.Command("systemd-run", "--user", "--scope", "--quiet", "--collect", "-p", "Delegate=memory", "--expand-environment=no", "sh", "-ec", `
        d=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)
        test -w "$d/cgroup.subtree_control"
        test -f "$d/cgroup.kill"
        test -f "$d/memory.swap.max"
        grep -qw memory "$d/cgroup.controllers"`)
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		probe.Env = append(os.Environ(), fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", os.Getuid()))
	}
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("no delegated user scopes: %v %s", err, out)
	}
}

// One child fits. Two together exceed the limit, even with no Go heap
// pressure. At most three fixed allocations including the independent job.
func TestPackageMemoryLimit(t *testing.T) {
	requireDelegation(t)
	h := newHost(t)
	run := func(name, script string) *proc {
		return h.start(name, []string{"--package", "sh", "-c", script, "sh", os.Args[0]}, helperEnv+"="+asCommand,
			"INTELLIGENCE_TEST_PACKAGE_MIB=256", "TEST_CAPACITY_ALLOCATE="+name, "TEST_CAPACITY_LOG="+h.logs, "GORACE=atexit_sleep_ms=0")
	}
	const child = `TEST_CAPACITY_HELPER= "$1" -test.run=^TestPackageAllocation$`
	sibling := run("sibling", child)
	defer h.end("sibling", 0)
	h.wantLog("start sibling")
	over := run("over", child+" & "+child+" & wait")
	over.wantExit(1)
	over.wantSaid("exceeded the package memory limit", "256 MiB", "INTELLIGENCE_TEST_PACKAGE_MIB")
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
	// Fault in anonymous pages without race detector shadow allocations.
	b, err := syscall.Mmap(-1, 0, 144<<20, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON|syscall.MAP_POPULATE)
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
	} else {
		time.Sleep(2 * time.Second)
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
