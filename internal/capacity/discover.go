package capacity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/resources"
)

// Settings are what the host's environment says about how it is placed.
type Settings struct {
	Pool   string            // HOST_POOL; default "default"
	Labels map[string]string // HOST_LABELS: key=value,key=value
	Slots  int               // HOST_RUN_SLOTS: runs at once; 0 (default) sets no limit of its own
}

// SettingsFromEnv refuses what a server would refuse, so a bad host.env stops the host at start
// rather than at its first frame.
func SettingsFromEnv(getenv func(string) string) (Settings, error) {
	s := Settings{Pool: strings.TrimSpace(getenv("HOST_POOL"))}
	if s.Pool == "" {
		s.Pool = DefaultPool
	} else if !namePattern.MatchString(s.Pool) {
		return s, fmt.Errorf("HOST_POOL %q: want lowercase letters, digits and . _ - /", s.Pool)
	}
	for _, kv := range strings.Split(getenv("HOST_LABELS"), ",") {
		if kv = strings.TrimSpace(kv); kv == "" {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok {
			return s, fmt.Errorf("HOST_LABELS: %q: want key=value", kv)
		}
		if err := checkLabel(k, v); err != nil {
			return s, fmt.Errorf("HOST_LABELS: %w", err)
		}
		if _, dup := s.Labels[k]; dup {
			return s, fmt.Errorf("HOST_LABELS: %q twice", k)
		}
		if s.Labels == nil {
			s.Labels = map[string]string{}
		}
		s.Labels[k] = v
	}
	if len(s.Labels) > maxLabels {
		return s, fmt.Errorf("HOST_LABELS: %d labels, at most %d", len(s.Labels), maxLabels)
	}
	if v := strings.TrimSpace(getenv("HOST_RUN_SLOTS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return s, fmt.Errorf("HOST_RUN_SLOTS %q: want a number of runs (0 for no limit)", v)
		}
		s.Slots = n
	}
	return s, nil
}

// RunFunc runs a command and returns its standard output (and, on failure, its error output).
type RunFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// Discoverer runs docker and nvidia-smi, each bounded by Timeout, so a hung daemon cannot stall
// the host's stream.
type Discoverer struct {
	Home     string        // the filesystem measured without a usable Docker
	Arch     string        // runtime.GOARCH
	CPUs     int           // runtime.NumCPU()
	MemTotal func() uint64 // nil: unknown
	Run      RunFunc       // default: exec, bounded by Timeout
	Settings Settings
	Runner   *bool         // whether HOST_RUNNER=on is active (nil: unspecified)
	Timeout  time.Duration // each command; default 10s
}

// Discover reads the host now. What it cannot read it leaves empty: a host without Docker or
// NVIDIA tools reports no engine and no GPUs.
func (d Discoverer) Discover(ctx context.Context) Report {
	r := Report{Arch: d.Arch, CPUs: d.CPUs, Pool: d.Settings.Pool, Labels: d.Settings.Labels, Slots: d.Settings.Slots,
		SystemReserved: DefaultReserved, Runner: d.Runner}
	if d.MemTotal != nil {
		r.MemTotal = d.MemTotal()
	}
	diskPath := d.Home
	r.DiskOf = "home"
	if out, err := d.run(ctx, "docker", "info", "--format", "{{json .}}"); err == nil {
		if info, err := parseDockerInfo(string(out)); err == nil && info.version != "" {
			r.DockerVersion, r.Runtimes = info.version, info.runtimes
			if info.root != "" {
				if total, _ := resources.DiskSpace(info.root); total > 0 {
					diskPath, r.DiskOf = info.root, "docker"
				}
			}
		}
	}
	r.DiskTotal, r.DiskFree = resources.DiskSpace(diskPath)
	if r.DiskTotal == 0 {
		r.DiskOf = ""
	}
	out, err := d.run(ctx, "nvidia-smi", "--query-gpu=index,uuid,name,memory.total,mig.mode.current", "--format=csv,noheader,nounits")
	switch {
	case errors.Is(err, exec.ErrNotFound):
		// no NVIDIA tools: no GPUs to report
	case err != nil:
		r.GPUError = truncate(firstLine(out, err), maxGPUError)
	default:
		if r.GPUs, err = parseNvidiaSMI(string(out)); err != nil {
			r.GPUs, r.GPUError = nil, truncate(err.Error(), maxGPUError)
		}
	}
	return r
}

func (d Discoverer) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if d.Run != nil {
		return d.Run(ctx, name, args...)
	}
	return execCommand(ctx, name, args...)
}

// execCommand runs a command; on failure its output is the command's error output.
func execCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if stderr.Len() > 0 {
			return stderr.Bytes(), err
		}
		return stdout.Bytes(), err
	}
	return stdout.Bytes(), nil
}

// firstLine is a failed command's first line of output, or its error.
func firstLine(out []byte, err error) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if line = strings.TrimSpace(line); line != "" {
		return line
	}
	return err.Error()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// parseNvidiaSMI reads nvidia-smi --query-gpu=index,uuid,name,memory.total,mig.mode.current
// --format=csv,noheader,nounits: one GPU a line, its memory in MiB.
func parseNvidiaSMI(out string) ([]GPU, error) {
	var gpus []GPU
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) != 5 {
			return nil, fmt.Errorf("nvidia-smi: %q: want 5 fields", line)
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		idx, err := strconv.Atoi(f[0])
		if err != nil || idx < 0 {
			return nil, fmt.Errorf("nvidia-smi: %q: bad index", line)
		}
		if f[1] == "" {
			return nil, fmt.Errorf("nvidia-smi: %q: no uuid", line)
		}
		mib, err := strconv.ParseUint(f[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("nvidia-smi: %q: bad memory.total", line)
		}
		if len(f[1]) > maxText {
			return nil, fmt.Errorf("nvidia-smi: %q: uuid over %d bytes", line, maxText)
		}
		gpus = append(gpus, GPU{Index: idx, UUID: f[1], Model: truncate(f[2], maxModel), VRAMBytes: mib << 20, MIG: strings.EqualFold(f[4], "enabled")})
	}
	if len(gpus) > maxGPUs {
		return nil, fmt.Errorf("nvidia-smi: %d GPUs, at most %d", len(gpus), maxGPUs)
	}
	sortGPUs(gpus)
	return gpus, nil
}

type dockerInfo struct {
	version, root string
	runtimes      []string
}

// parseDockerInfo reads docker info --format '{{json .}}'.
func parseDockerInfo(out string) (dockerInfo, error) {
	var raw struct {
		ServerVersion string
		DockerRootDir string
		Runtimes      map[string]json.RawMessage
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return dockerInfo{}, fmt.Errorf("docker info: %w", err)
	}
	info := dockerInfo{version: raw.ServerVersion, root: raw.DockerRootDir}
	for name := range raw.Runtimes {
		if namePattern.MatchString(name) { // a name a server would refuse is left out, not the report
			info.runtimes = append(info.runtimes, name)
		}
	}
	sort.Strings(info.runtimes)
	if len(info.runtimes) > maxRuntimes {
		info.runtimes = info.runtimes[:maxRuntimes]
	}
	return info, nil
}
