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

// cgroupCPUUsage is pid's cgroup's CPU time in microseconds, reading root's /proc and
// /sys/fs/cgroup: cpu.stat's usage_usec on the unified hierarchy (v2), else cpuacct.usage (v1).
func cgroupCPUUsage(root string, pid int) (int64, error) {
	f, err := os.Open(filepath.Join(root, "proc", strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return 0, err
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
	var v2, v1 string
	s := bufio.NewScanner(f)
	for s.Scan() {
		// hierarchy-id:controllers:path
		parts := strings.SplitN(s.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			if v2, err = inside(parts[2]); err != nil {
				return 0, err
			}
			continue
		}
		if slices.Contains(strings.Split(parts[1], ","), "cpuacct") {
			if v1, err = inside(filepath.Join(parts[1], parts[2])); err != nil {
				return 0, err
			}
		}
	}
	if err := s.Err(); err != nil {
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
