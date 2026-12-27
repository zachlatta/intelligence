package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Interrupt Create immediately before the engine would change the limits. A crash leaves its
// container, mounts and state in place, unlike returning an error (which tears them down).
type interruptResize struct {
	Engine
}

func (interruptResize) UpdateLimits(context.Context, string, float64, int) error {
	panic("host stopped before update")
}

func stopBeforeResize(t *testing.T, m *Manager, spec CreateSpec) {
	t.Helper()
	defer func() {
		if v := recover(); v != nil && v != "host stopped before update" {
			t.Fatalf("did not reach the update: %v", v)
		}
		m.Close()
	}()
	m.cfg.Engine = interruptResize{m.cfg.Engine}
	_, err := m.Create(t.Context(), spec)
	t.Fatalf("the host did not stop: %v", err)
}

type limitEngine struct {
	*serviceEngine
	updates []EnvResources
}

func (e *limitEngine) UpdateLimits(_ context.Context, _ string, cpus float64, mb int) error {
	e.updates = append(e.updates, EnvResources{CPUs: cpus, MemoryMB: mb})
	return nil
}

func TestBookedLimitsSurviveAHostRestart(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	want := EnvResources{CPUs: 5, MemoryMB: 6144}
	rig.srv.booked = want
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nresources: {cpus: 5, memoryMB: 6144}\nsetup: [touch ready]\n"})
	spec := envSpec(repo, 0)
	stopBeforeResize(t, rig.m, spec)
	if exists(filepath.Join(rig.dir, "io", EnvPinnedName)) || exists(rig.work("ready")) {
		t.Fatal("setup released before the update")
	}
	e := &limitEngine{serviceEngine: eng}
	rig.cfg.Engine = e
	rig.restart(t)
	if err := rig.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(e.updates) != 1 || e.updates[0] != want || rig.m.get(startRun).env.cpus != want.CPUs {
		t.Fatalf("adoption: %+v", e.updates)
	}
	if _, err := rig.m.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if got := e.ran[len(e.ran)-1]; got.CPUs != want.CPUs || got.MemoryMB != want.MemoryMB || !exists(rig.work("ready")) ||
		len(e.updates) != 1 || rig.srv.pins != 1 || rig.m.get(startRun).env.cpus != want.CPUs {
		t.Fatalf("replay: %g/%d, updates %+v, pins %d", got.CPUs, got.MemoryMB, e.updates, rig.srv.pins)
	}
}

func TestRefusedPlacementReplayKeepsTheRequeueSignal(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	rig.srv.env = map[string]any{"pinned": true, "found": true, "commit": strings.Repeat("a", 40), "source": "version: 1\n", "no_room": "disk full"}
	if _, err := rig.m.Create(t.Context(), startSpec(0)); err == nil || !strings.HasPrefix(err.Error(), NoServiceRoom) || len(eng.ran) != 0 {
		t.Fatalf("replayed a refusal: %v", err)
	}
}

func TestInPlaceLimitsReachServicesAndIgnoreBranchEdits(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	e := &limitEngine{serviceEngine: eng}
	rig.cfg.Engine = e
	rig.restart(t)
	rig.srv.booked = EnvResources{CPUs: 5, MemoryMB: 4096}
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nresources: {cpus: 5}\nservices: [{name: db, image: " + pgImage + "}]\n"})
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err != nil {
		t.Fatal(err)
	}
	if len(e.ran) != 1 || len(e.updates) != 1 || e.updates[0] != rig.srv.booked || len(e.specs) != 1 || e.specs[0].CPUs != 5 {
		t.Fatalf("updates %+v, services %+v", e.updates, e.specs)
	}
	writeFiles(t, rig.work(""), map[string]string{EnvironmentFile: "version: 1\nresources: {cpus: 10}\n"})
	gitT(t, rig.work(""), "add", ".")
	gitT(t, rig.work(""), "commit", "-q", "-m", "larger")
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 1)); err != nil {
		t.Fatal(err)
	}
	if len(e.ran) != 2 || e.ran[1].CPUs != 5 || len(e.updates) != 1 || rig.srv.pins != 1 {
		t.Fatal("a branch edit changed the running size")
	}
}

func dockerResourceRun(t *testing.T) (*dockerRig, CreateSpec, string) {
	t.Helper()
	runs := []string{randomRunID(t)}
	rig := newDockerRig(t, &runs)
	if dockerT(t, "info", "--format", "{{.CgroupVersion}}") != "2" {
		t.Skip("needs cgroup v2")
	}
	rig.server.booked = EnvResources{CPUs: 1, MemoryMB: 1024}
	file := "version: 1\nresources: {cpus: 1, memoryMB: 1024}\nsetup: [cat /sys/fs/cgroup/cpu.max /sys/fs/cgroup/memory.max > limits]\n"
	_, src := repoWith(t, map[string]string{EnvironmentFile: file})
	spec := startSpec(0)
	spec.RunID, spec.Repo, spec.CPUs, spec.MemoryMB, spec.NoRestore = runs[0], "file:///work/app.git", 0.5, 512, true
	dir, err := rig.m.runDir(spec.RunID)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	gitT(t, work, "clone", "-q", "--bare", filepath.Join(filepath.Dir(src), "app.git"), "app.git")
	return rig, spec, filepath.Join(work, "app", "limits")
}

func checkSetupLimits(t *testing.T, path, container string) {
	t.Helper()
	got, err := os.ReadFile(path)
	t.Logf("first setup command read cpu.max and memory.max: %q", got)
	if err != nil || string(got) != "100000 100000\n1073741824\n" {
		t.Fatalf("first setup command saw %q: %v", got, err)
	}
	swap := dockerT(t, "inspect", "--format", "{{.HostConfig.MemorySwap}}", container)
	t.Logf("memory plus swap: %s", swap)
	if swap != "1073741824" {
		t.Fatalf("memory plus swap: %s", swap)
	}
}

type countedDocker struct {
	runImageEngine
	starts []ContainerSpec
}

func (d *countedDocker) Run(ctx context.Context, s ContainerSpec) error {
	d.starts = append(d.starts, s)
	return d.runImageEngine.Run(ctx, s)
}

func TestEnvironmentLimitsOnDocker(t *testing.T) {
	rig, spec, path := dockerResourceRun(t)
	d := &countedDocker{runImageEngine: runImageEngine{image: rig.runImage}}
	rig.m.cfg.Engine = d
	res, err := rig.m.Create(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.starts) != 1 || d.starts[0].CPUs != 0.5 || d.starts[0].MemoryMB != 512 {
		t.Fatal("expected one workflow-sized container")
	}
	checkSetupLimits(t, path, res.Container)
}

func TestEnvironmentRestartBeforeUpdateOnDocker(t *testing.T) {
	rig, spec, path := dockerResourceRun(t)
	cfg := rig.m.cfg
	stopBeforeResize(t, rig.m, spec)
	name, _ := ContainerName(spec.RunID, spec.Generation)
	limits := func() string {
		return dockerT(t, "exec", name, "cat", "/sys/fs/cgroup/cpu.max", "/sys/fs/cgroup/memory.max")
	}
	before := limits()
	t.Logf("before adoption, cpu.max and memory.max: %q", before)
	if before != "50000 100000\n536870912" || exists(path) {
		t.Fatalf("before adoption: %q", before)
	}
	d := &countedDocker{runImageEngine: runImageEngine{image: rig.runImage}}
	cfg.Engine = d
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	defer func() {
		if _, err := m.Remove(context.Background(), spec.RunID, false); err != nil {
			t.Error(err)
		}
	}()
	if err := m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	after := limits()
	t.Logf("after adoption, cpu.max and memory.max: %q", after)
	if after != "100000 100000\n1073741824" || len(d.starts) != 0 {
		t.Fatalf("adopted container: %q", after)
	}
	res, err := m.Create(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.starts) != 1 || d.starts[0].CPUs != 1 || d.starts[0].MemoryMB != 1024 || rig.server.pins != 1 {
		t.Fatal("replay did not start directly at the booked size")
	}
	checkSetupLimits(t, path, res.Container)
}
