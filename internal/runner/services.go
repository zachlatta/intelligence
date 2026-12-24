package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// The services of a run's environment (environment.go): the containers the host starts on the run's
// network beside the run container, reachable there by name. Nothing in one is trusted: it gets the
// network's fence and DNS contract (netfw.ContainerArgs), caps, and nothing of the host's or the
// run's. Every one carries the run's label, so each path that removes the run's containers
// (Engine.RemoveRun) removes them too; a removal scoped to one container generation removes that
// generation's (ServiceEngine.RemoveServices).

// LabelService names the service a container of a run is; the run container has none.
const LabelService = "intelligence.service"

// ServiceCapabilities are the only capabilities a service container keeps. The official Postgres
// image's entrypoint starts as root, gives its data directory to the postgres user and becomes it,
// and fails with any one of these missing.
var ServiceCapabilities = []string{"CHOWN", "SETGID", "SETUID"}

const (
	servicePidsLimit   = 2048 // a Postgres takes a process a connection
	defaultServiceCPUs = 2.0  // for a run with no CPU limit of its own
)

// ServiceSpec is one service container, as the Manager starts it.
type ServiceSpec struct {
	RunID      string
	Generation int
	Service    Service
	Network    []string // netfw.ContainerArgs
	CPUs       float64  // the run's own limit; 0 takes a default
}

// Name is the service's container: the run container's name, then the service's.
func (s ServiceSpec) Name() string {
	c, _ := ContainerName(s.RunID, s.Generation)
	return c + "-" + s.Service.Name
}

// ServiceEngine is an Engine that runs services too.
type ServiceEngine interface {
	// PullPublic gets image from its registry as anyone could, with no login of the host's: a
	// repository's file must not name a private image the host happens to be able to read.
	PullPublic(ctx context.Context, image string) error
	// HasImage reports whether the host has image already.
	HasImage(ctx context.Context, image string) bool
	RunService(ctx context.Context, s ServiceSpec) error
	// RemoveServices removes the services of one generation of runID and no other container.
	RemoveServices(ctx context.Context, runID string, generation int) error
}

// DockerServiceArgs are the `docker run` arguments for s.
func DockerServiceArgs(s ServiceSpec) []string {
	cpus := s.CPUs
	if cpus <= 0 {
		cpus = defaultServiceCPUs
	}
	mem := strconv.Itoa(s.Service.MemoryMB) + "m"
	args := []string{"run", "-d", "--name", s.Name(), "--hostname", s.Service.Name, "--cap-drop", "ALL"}
	for _, c := range ServiceCapabilities {
		args = append(args, "--cap-add", c)
	}
	args = append(args, "--security-opt", "no-new-privileges", "--restart", "no", "--pull", "never",
		"--pids-limit", strconv.Itoa(servicePidsLimit), "--cpus", strconv.FormatFloat(cpus, 'f', -1, 64),
		"--memory", mem, "--memory-swap", mem, "--oom-score-adj", "500",
		"--log-driver", "local", "--log-opt", "max-size=10m",
		"--label", LabelRun+"="+s.RunID, "--label", LabelGeneration+"="+strconv.Itoa(s.Generation), "--label", LabelService+"="+s.Service.Name)
	for _, k := range sortedKeys(s.Service.Env) {
		args = append(args, "-e", k+"="+s.Service.Env[k])
	}
	args = append(args, s.Network...)
	args = append(args, "--network-alias", s.Service.Name, s.Service.Image)
	return append(args, s.Service.Command...)
}

// PullPublic pulls with an empty Docker configuration, so with no registry login.
func (d Docker) PullPublic(ctx context.Context, image string) error {
	dir, err := os.MkdirTemp("", "intelligence-pull-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	args := []string{"--config", dir}
	// The configuration also says which daemon a non-default context uses.
	if out, err := d.cmd(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"); err == nil {
		if h := strings.TrimSpace(string(out)); h != "" {
			args = append(args, "--host", h)
		}
	}
	_, err = d.cmd(ctx, append(args, "pull", "--quiet", image)...)
	return err
}

func (d Docker) HasImage(ctx context.Context, image string) bool {
	_, err := d.cmd(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	return err == nil
}

func (d Docker) RunService(ctx context.Context, s ServiceSpec) error {
	_, err := d.cmd(ctx, DockerServiceArgs(s)...)
	return err
}

func (d Docker) RemoveServices(ctx context.Context, runID string, generation int) error {
	return d.removeLabelled(ctx, LabelRun+"="+runID, LabelGeneration+"="+strconv.Itoa(generation), LabelService)
}

// startServices starts the run's services and waits until each is ready. It holds the run's start
// lock only while it makes the containers: a removal or a newer generation that took the run in the
// meantime is seen there, and one that comes later removes what was made.
func (m *Manager) startServices(ctx context.Context, r *run, e Environment, cpus float64) error {
	if len(e.Services) == 0 {
		return nil
	}
	eng, ok := m.cfg.Engine.(ServiceEngine)
	if !ok {
		return errors.New("this host's container engine cannot run services")
	}
	netArgs, err := netfw.ContainerArgs(r.st.RunID)
	if err != nil {
		return err
	}
	for _, s := range e.Services {
		if err := m.pullService(ctx, eng, s.Image); err != nil {
			return fmt.Errorf("service %s: pulling %s: %w", s.Name, s.Image, err)
		}
	}
	specs := make([]ServiceSpec, 0, len(e.Services))
	for _, s := range e.Services {
		specs = append(specs, ServiceSpec{RunID: r.st.RunID, Generation: r.st.Generation, Service: s, Network: netArgs, CPUs: cpus})
	}
	if err := m.runServices(ctx, r, eng, specs); err != nil {
		return err
	}
	started := time.Now()
	for _, s := range specs {
		if err := m.waitService(ctx, r, s, started); err != nil {
			return err
		}
	}
	return nil
}

// pullService gets a service's image, unless this host client has pulled it as anyone could before
// and still has it: registries limit how often an address may ask.
func (m *Manager) pullService(ctx context.Context, eng ServiceEngine, image string) error {
	m.mu.Lock()
	public := m.public[image]
	m.mu.Unlock()
	if public && eng.HasImage(ctx, image) {
		return nil
	}
	if err := eng.PullPublic(ctx, image); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.public == nil {
		m.public = map[string]bool{}
	}
	m.public[image] = true
	return nil
}

func (m *Manager) runServices(ctx context.Context, r *run, eng ServiceEngine, specs []ServiceSpec) error {
	defer m.lockRun(r.st.RunID)()
	if err := m.stillStarting(r); err != nil {
		return err
	}
	for _, s := range specs {
		if err := eng.RunService(ctx, s); err != nil {
			return fmt.Errorf("service %s: %w", s.Service.Name, err)
		}
	}
	return nil
}

// stillStarting is why r's start should stop: its run was removed, or a newer generation of it
// began on this host.
func (m *Manager) stillStarting(r *run) error {
	if r.removed.Load() {
		return errRunRemoved
	}
	if n, ok := m.superseded(r); ok {
		return fmt.Errorf("the run container was replaced by a newer generation (%d) on this host", n)
	}
	return nil
}

// readyTry bounds one try of a ready command, and readyEvery is the wait between tries.
const (
	readyTry   = 10 * time.Second
	readyEvery = 250 * time.Millisecond
)

// waitService waits until s's ready command succeeds in it (or, with none, until it runs), within
// its timeout from started.
func (m *Manager) waitService(ctx context.Context, r *run, s ServiceSpec, started time.Time) error {
	name, container := s.Service.Name, s.Name()
	limit := DefaultReadyTimeout
	if s.Service.Ready != nil {
		limit = time.Duration(s.Service.Ready.TimeoutSeconds) * time.Second
	}
	last := ""
	for {
		if err := m.stillStarting(r); err != nil {
			return err
		}
		running, err := m.cfg.Engine.Running(ctx, container)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && !running {
			return fmt.Errorf("service %s stopped before it was ready%s", name, m.serviceLogs(ctx, container))
		}
		if err == nil && s.Service.Ready == nil {
			return nil
		}
		if err == nil {
			tctx, cancel := context.WithTimeout(ctx, readyTry)
			res, eerr := m.cfg.Engine.Exec(tctx, container, "", "", []string{"sh", "-c", s.Service.Ready.Run})
			cancel()
			if eerr == nil && res.ExitCode == 0 {
				return nil
			}
			last = res.Output
		}
		if time.Since(started) > limit {
			why := ""
			if t := outputTail(last); t != "" {
				why = ": " + t
			}
			return fmt.Errorf("service %s was not ready within %s: `%s`%s%s", name, seconds(int(limit/time.Second)),
				readyRun(s.Service), why, m.serviceLogs(ctx, container))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readyEvery):
		}
	}
}

func readyRun(s Service) string {
	if s.Ready == nil {
		return "running"
	}
	return s.Ready.Run
}

// serviceLogs is the end of a service's own output, redacted, for the start's error.
func (m *Manager) serviceLogs(ctx context.Context, container string) string {
	l, ok := m.cfg.Engine.(interface {
		Logs(ctx context.Context, container string) (string, error)
	})
	if !ok {
		return ""
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	out, err := l.Logs(lctx, container)
	if t := outputTail(out); err == nil && t != "" {
		return "\nits last output:\n" + t
	}
	return ""
}
