package runner

import (
	"os"
	"path/filepath"
	"testing"
)

// A container's CPU time comes from its init process's cgroup: cpu.stat's usage_usec on cgroup
// v2, cpuacct.usage (nanoseconds) on v1.
func TestCgroupCPUUsage(t *testing.T) {
	t.Parallel()
	write := func(root, rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	v2 := t.TempDir()
	write(v2, "proc/42/cgroup", "0::/system.slice/docker-abc.scope\n")
	write(v2, "sys/fs/cgroup/system.slice/docker-abc.scope/cpu.stat", "usage_usec 123456789\nuser_usec 100\nsystem_usec 23\n")
	if got, err := cgroupCPUUsage(v2, 42); err != nil || got != 123456789 {
		t.Fatalf("v2: %d %v", got, err)
	}

	v1 := t.TempDir()
	write(v1, "proc/7/cgroup", "12:pids:/docker/def\n4:cpu,cpuacct:/docker/def\n1:name=systemd:/docker/def\n")
	write(v1, "sys/fs/cgroup/cpu,cpuacct/docker/def/cpuacct.usage", "5000000123\n")
	if got, err := cgroupCPUUsage(v1, 7); err != nil || got != 5000000 {
		t.Fatalf("v1: %d %v", got, err)
	}

	bad := t.TempDir()
	write(bad, "proc/9/cgroup", "0::/x\n")
	write(bad, "sys/fs/cgroup/x/cpu.stat", "user_usec 1\n")
	if _, err := cgroupCPUUsage(bad, 9); err == nil {
		t.Fatal("cpu.stat without usage_usec read as a usage")
	}
	if _, err := cgroupCPUUsage(bad, 10); err == nil {
		t.Fatal("a missing process read as a usage")
	}
	// A cgroup path cannot climb out of the cgroup filesystem.
	write(bad, "proc/11/cgroup", "0::/../../../etc\n")
	write(bad, "etc/cpu.stat", "usage_usec 5\n")
	if _, err := cgroupCPUUsage(bad, 11); err == nil {
		t.Fatal("a cgroup path outside /sys/fs/cgroup was read")
	}
}

// A container's memory is what the kernel cannot take back of it: no file cache or reclaimable slab.
func TestCgroupMemory(t *testing.T) {
	t.Parallel()
	for what, c := range map[string]struct {
		cgroup, dir, stat string
		want              int64 // -1 for an error
	}{
		"v2": {"0::/docker/abc\n", "docker/abc", "anon 1000\nfile 900000\nkernel 5000\nkernel_stack 10\npagetables 20\npercpu 1\nsock 2\nshmem 300\nfile_mapped 7\n" +
			"slab_reclaimable 4000\nslab_unreclaimable 40\nslab 4040\n", 1373},
		"v1":              {"9:memory:/docker/abc\n1:name=systemd:/docker/abc\n", "memory/docker/abc", "cache 900000\nrss 1\ntotal_cache 900000\ntotal_rss 1000\ntotal_shmem 300\n", 1300},
		"no reading":      {"0::/docker/abc\n", "docker/abc", "file 1\n", -1},
		"another's files": {"0::/../../../etc\n", "x", "anon 1\n", -1},
	} {
		root := t.TempDir()
		writeFiles(t, root, map[string]string{"proc/42/cgroup": c.cgroup, "sys/fs/cgroup/" + c.dir + "/memory.stat": c.stat})
		got, err := cgroupMemory(root, 42)
		if (err != nil) != (c.want < 0) || (err == nil && got != c.want) {
			t.Errorf("%s: %d %v, want %d", what, got, err, c.want)
		}
		// Beside one that has ended, and one Docker has no process of any more.
		if got, err := cgroupsMemory(root, []string{"43", "42", "0"}); (err != nil) != (c.want < 0) || (err == nil && got != c.want) {
			t.Errorf("%s, of several: %d %v, want %d", what, got, err, c.want)
		}
	}
}
