package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Labels every run container carries, so a host can find its run's containers without any state.
const (
	LabelRun        = "intelligence.run"
	LabelGeneration = "intelligence.generation"
	LabelExpires    = "intelligence.expires_at"
)

// Mount is a host directory or file mounted into a container.
type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
}

// ContainerSpec is one run container, as the Manager starts it.
type ContainerSpec struct {
	Name      string
	Image     string
	User      string // uid:gid
	Labels    map[string]string
	Env       map[string]string // non-secret only: they show in docker inspect
	Mounts    []Mount
	Tmpfs     []string // target:options
	Network   []string // netfw.ContainerArgs
	Hosts     []string // /etc/hosts entries, name:addr (--add-host): the gateway's names, which a run network cannot resolve
	CPUs      float64
	CPUShares int // its weight when the host's CPUs are short; 0: Docker's own, 1024
	MemoryMB  int
	PidsLimit int
	Cmd       []string

	// Entrypoint replaces the image's (--entrypoint) when set. A run container's is the runner
	// binary: the image's intelligence-runtime-env refuses the gateway URL without a token, and the
	// runner hands the token to each agent through it instead (Config.RuntimeEnv).
	Entrypoint string
}

// DockerRunArgs are the `docker run` arguments for s: detached, hardened (no
// capabilities, no new privileges, init, read-only root) and capped.
func DockerRunArgs(s ContainerSpec) []string {
	args := []string{"run", "-d", "--name", s.Name, "--init", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--read-only", "--restart", "no"}
	if s.User != "" {
		args = append(args, "--user", s.User)
	}
	if s.PidsLimit > 0 {
		args = append(args, "--pids-limit", strconv.Itoa(s.PidsLimit))
	}
	if s.CPUs > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(s.CPUs, 'f', -1, 64))
	}
	if s.CPUShares > 0 {
		args = append(args, "--cpu-shares", strconv.Itoa(s.CPUShares))
	}
	if s.MemoryMB > 0 {
		m := strconv.Itoa(s.MemoryMB) + "m"
		args = append(args, "--memory", m, "--memory-swap", m, "--oom-score-adj", "500")
	}
	for _, k := range sortedKeys(s.Labels) {
		args = append(args, "--label", k+"="+s.Labels[k])
	}
	for _, t := range s.Tmpfs {
		args = append(args, "--tmpfs", t)
	}
	for _, m := range s.Mounts {
		v := "type=bind,source=" + m.Source + ",target=" + m.Target
		if m.ReadOnly {
			v += ",readonly"
		}
		args = append(args, "--mount", v)
	}
	for _, k := range sortedKeys(s.Env) {
		args = append(args, "-e", k+"="+s.Env[k])
	}
	for _, h := range s.Hosts {
		args = append(args, "--add-host", h)
	}
	if s.Entrypoint != "" {
		args = append(args, "--entrypoint", s.Entrypoint)
	}
	args = append(args, s.Network...)
	args = append(args, s.Image)
	return append(args, s.Cmd...)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// ExecResult is what a command run in a container did.
type ExecResult struct {
	ExitCode int    `json:"exitCode"`
	Output   string `json:"output"` // stdout and stderr, at most maxExecOutput bytes (the tail)
}

const maxExecOutput = 64 << 10

// Engine starts, execs in and removes containers. Docker is the real one; tests use a fake.
type Engine interface {
	Run(ctx context.Context, s ContainerSpec) error
	// Exec runs argv in container as user, from dir; an exit status is a result, not an error.
	Exec(ctx context.Context, container, user, dir string, argv []string) (ExecResult, error)
	// Stop sends SIGTERM and waits up to grace before SIGKILL; a missing container is no error.
	Stop(ctx context.Context, container string, grace time.Duration) error
	// RemoveRun removes every container labelled with runID, running or not: the run container and
	// its services.
	RemoveRun(ctx context.Context, runID string) error
	// Running reports whether container is running.
	Running(ctx context.Context, container string) (bool, error)
}

// ContainerRemover removes a single named container without touching other containers of the
// same run. Scoped removals use it so a delayed cleanup can never remove a replacement.
type ContainerRemover interface {
	RemoveContainer(ctx context.Context, container string) error
}

// Docker is Engine on the docker CLI.
type Docker struct {
	Command string // default "docker"
}

func (d Docker) cmd(ctx context.Context, args ...string) ([]byte, error) {
	name := d.Command
	if name == "" {
		name = "docker"
	}
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("docker %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// UpdateLimits also repairs a container adopted after a restart. Avoid disturbing
// a running container that already has the booked limits.
func (d Docker) UpdateLimits(ctx context.Context, name string, cpus float64, memoryMB int) error {
	out, err := d.cmd(ctx, "inspect", "--format", "{{.HostConfig.NanoCpus}} {{.HostConfig.Memory}} {{.HostConfig.MemorySwap}}", name)
	if err != nil {
		return err
	}
	var nano, memory, swap int64
	if _, err := fmt.Fscan(bytes.NewReader(out), &nano, &memory, &swap); err != nil {
		return err
	}
	if nano >= int64(cpus*1e9) && memory >= int64(memoryMB)<<20 && memory == swap {
		return nil
	}
	mb := strconv.Itoa(memoryMB) + "m"
	_, err = d.cmd(ctx, "update", "--cpus", strconv.FormatFloat(cpus, 'f', -1, 64), "--memory", mb, "--memory-swap", mb, name)
	return err
}

func (d Docker) Run(ctx context.Context, s ContainerSpec) error {
	_, err := d.cmd(ctx, DockerRunArgs(s)...)
	return err
}

func (d Docker) Exec(ctx context.Context, container, user, dir string, argv []string) (ExecResult, error) {
	args := []string{"exec"}
	if user != "" {
		args = append(args, "--user", user)
	}
	if dir != "" {
		args = append(args, "--workdir", dir)
	}
	args = append(append(args, container), argv...)
	name := d.Command
	if name == "" {
		name = "docker"
	}
	out, err := outputEnd(exec.CommandContext(ctx, name, args...))
	res := ExecResult{Output: out}
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitCode()
		// docker exec's own failures (no such container) exit 1 too, with its message.
		return res, nil
	case err != nil:
		return res, err
	}
	return res, nil
}

// outputEnd runs cmd and returns the last maxExecOutput bytes of what it prints, holding no more
// of it than that however much it is: a container prints what it likes.
func outputEnd(cmd *exec.Cmd) (string, error) {
	out := &tailBuffer{max: maxExecOutput}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	return string(out.b), err
}

func (d Docker) Stop(ctx context.Context, container string, grace time.Duration) error {
	_, err := d.cmd(ctx, "stop", "--time", strconv.Itoa(int(grace/time.Second)), container)
	if err != nil && strings.Contains(err.Error(), "No such container") {
		return nil
	}
	return err
}

func (d Docker) RemoveRun(ctx context.Context, runID string) error {
	return d.removeLabelled(ctx, LabelRun+"="+runID)
}

// removeLabelled removes every container that has all of labels, running or not, with its anonymous
// volumes (a service's data).
func (d Docker) removeLabelled(ctx context.Context, labels ...string) error {
	args := []string{"ps", "-aq"}
	for _, l := range labels {
		args = append(args, "--filter", "label="+l)
	}
	out, err := d.cmd(ctx, args...)
	if err != nil {
		return err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil
	}
	_, err = d.cmd(ctx, append([]string{"rm", "-f", "-v"}, ids...)...)
	return err
}

func (d Docker) RemoveContainer(ctx context.Context, container string) error {
	_, err := d.cmd(ctx, "rm", "-f", container)
	if err != nil && strings.Contains(err.Error(), "No such container") {
		return nil
	}
	return err
}

// Logs is the end of container's output, stdout and stderr together.
func (d Docker) Logs(ctx context.Context, container string) (string, error) {
	name := d.Command
	if name == "" {
		name = "docker"
	}
	return outputEnd(exec.CommandContext(ctx, name, "logs", "--tail", "20", container))
}

func (d Docker) Running(ctx context.Context, container string) (bool, error) {
	out, err := d.cmd(ctx, "inspect", "--format", "{{.State.Running}}", container)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such") {
			return false, nil
		}
		return false, err
	}
	return strings.TrimSpace(string(out)) == "true", nil
}
