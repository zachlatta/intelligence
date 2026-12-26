package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Usage is a run container's cgroup CPU time, for the server's stall watchdog (README, Run
// container liveness): a container that keeps a CPU busy is working even when it makes no calls.
type Usage struct {
	Running      bool
	CPUUsageUsec int64 // cgroup CPU time in microseconds; 0 when not running
}

// UsageReader is an Engine that can sample its containers' CPU. The Manager samples every
// Heartbeat when its Engine is one.
type UsageReader interface {
	Usage(ctx context.Context, container string) (Usage, error)
}

// Usage reads the container's cgroup from its init process on the host: no exec into the
// container, so the container cannot shape its own sample.
func (d Docker) Usage(ctx context.Context, container string) (Usage, error) {
	out, err := d.cmd(ctx, "inspect", "--format", "{{.State.Running}} {{.State.Pid}}", container)
	if err != nil {
		if strings.Contains(err.Error(), "No such") {
			return Usage{}, nil
		}
		return Usage{}, err
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return Usage{}, fmt.Errorf("docker inspect %s: unexpected %q", container, out)
	}
	pid, err := strconv.Atoi(f[1])
	if f[0] != "true" || err != nil || pid <= 0 {
		return Usage{}, nil
	}
	usec, err := cgroupCPUUsage("/", pid)
	if err != nil {
		return Usage{}, err
	}
	return Usage{Running: true, CPUUsageUsec: usec}, nil
}

// MemoryReader is an Engine that can say what memory a run's containers use.
type MemoryReader interface {
	Memory(ctx context.Context, runID string) (int64, error)
}

// Memory is the bytes that runID's running containers, its services included, hold and the kernel cannot take
// back: what the host has less of for them. It too reads their cgroups on the host.
func (d Docker) Memory(ctx context.Context, runID string) (int64, error) {
	out, err := d.cmd(ctx, "ps", "-q", "--filter", "label="+LabelRun+"="+runID)
	if err != nil {
		return 0, err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return 0, nil
	}
	if out, err = d.cmd(ctx, append([]string{"inspect", "--format", "{{.State.Pid}}"}, ids...)...); err != nil {
		return 0, err
	}
	return cgroupsMemory("/", strings.Fields(string(out)))
}

// cgroupsMemory is the cgroupMemory of containers with the init processes pids together. One that ended
// meanwhile holds nothing.
func cgroupsMemory(root string, pids []string) (sum int64, err error) {
	for _, f := range pids {
		pid, err := strconv.Atoi(f)
		if err != nil {
			return 0, fmt.Errorf("docker inspect: unexpected %q", f)
		}
		if pid <= 0 {
			continue
		}
		n, err := cgroupMemory(root, pid)
		if err != nil {
			if _, gone := os.Stat(filepath.Join(root, "proc", f)); errors.Is(gone, os.ErrNotExist) {
				continue
			}
			return 0, err
		}
		sum += n
	}
	return sum, nil
}

// cgroupMemory is what pid's cgroup holds and cannot be taken back: no file cache, and no slab the kernel can
// free.
func cgroupMemory(root string, pid int) (int64, error) {
	v2, v1, err := cgroupDirs(root, pid, "memory")
	if err != nil {
		return 0, err
	}
	dir, fields := v2, []string{"anon", "shmem", "kernel_stack", "pagetables", "percpu", "sock", "slab_unreclaimable"}
	if v1 != "" {
		dir, fields = v1, []string{"total_rss", "total_shmem"}
	}
	if dir == "" {
		return 0, errors.New("no memory cgroup for the process")
	}
	b, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
	if err != nil {
		return 0, err
	}
	var sum int64
	found := false
	for line := range strings.SplitSeq(string(b), "\n") {
		name, v, _ := strings.Cut(line, " ")
		if !slices.Contains(fields, name) {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("memory.stat: %w", err)
		}
		sum += n
		found = found || name == fields[0]
	}
	if !found {
		return 0, fmt.Errorf("memory.stat has no %s", fields[0])
	}
	return sum, nil
}

// cgroupDirs are pid's cgroup's directories below root's /sys/fs/cgroup, by root's /proc: on the unified
// hierarchy (v2), and on the one that has controller (v1). Either is "" when it has none.
func cgroupDirs(root string, pid int, controller string) (v2, v1 string, err error) {
	f, err := os.Open(filepath.Join(root, "proc", strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", "", err
	}
	defer func() { _ = f.Close() }()
	fs := filepath.Join(root, "sys", "fs", "cgroup")
	inside := func(p string) (string, error) {
		full := filepath.Join(fs, p)
		if full != fs && !strings.HasPrefix(full, fs+string(filepath.Separator)) {
			return "", fmt.Errorf("cgroup path %q leaves the cgroup filesystem", p)
		}
		return full, nil
	}
	s := bufio.NewScanner(f)
	for s.Scan() {
		// hierarchy-id:controllers:path
		parts := strings.SplitN(s.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			if v2, err = inside(parts[2]); err != nil {
				return "", "", err
			}
			continue
		}
		if slices.Contains(strings.Split(parts[1], ","), controller) {
			if v1, err = inside(filepath.Join(parts[1], parts[2])); err != nil {
				return "", "", err
			}
		}
	}
	return v2, v1, s.Err()
}

// cgroupCPUUsage is pid's cgroup's CPU time in microseconds, reading root's /proc and
// /sys/fs/cgroup: cpu.stat's usage_usec on the unified hierarchy (v2), else cpuacct.usage (v1).
func cgroupCPUUsage(root string, pid int) (int64, error) {
	v2, v1, err := cgroupDirs(root, pid, "cpuacct")
	if err != nil {
		return 0, err
	}
	// A hybrid host's unified hierarchy may lack the cpu controller: then v1's cpuacct.
	var v2err error
	if v2 != "" {
		usec, err := cpuStatUsage(filepath.Join(v2, "cpu.stat"))
		if err == nil {
			return usec, nil
		}
		v2err = err
	}
	if v1 == "" {
		if v2err != nil {
			return 0, v2err
		}
		return 0, errors.New("no cpu cgroup for the process")
	}
	b, err := os.ReadFile(filepath.Join(v1, "cpuacct.usage"))
	if err != nil {
		return 0, err
	}
	ns, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("cpuacct.usage: %w", err)
	}
	return ns / 1000, nil
}

// cpuStatUsage is a cgroup v2 cpu.stat's usage_usec.
func cpuStatUsage(path string) (int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
			return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	return 0, fmt.Errorf("%s has no usage_usec", path)
}
