package scheduler

import (
	"strings"
	"testing"
	"time"
)

func TestQueuedSizeWaitsForDocker(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("small", hostSpec{mem: 8 * gib})
	f.host("large", hostSpec{mem: 32 * gib})
	run := f.enqueue("run", Request{Mem: 16 * gib, OCIRuntime: "runc"}, 0)

	f.exec(`UPDATE hosts SET docker_version = '', runtimes = '{}' WHERE name = 'large'`)
	f.pass()
	if got := f.runRow(run); got != "queued||default" {
		t.Fatalf("while Docker is unavailable: %s", got)
	}
	f.exec(`UPDATE hosts SET docker_version = '27.3.1', runtimes = '{runc}' WHERE name = 'large'`)
	f.pass()
	if got := f.runRow(run); got != "starting|large|default" {
		t.Fatalf("after Docker returns: %s", got)
	}
}

func TestQueuedSizeWaitsForGPUReading(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("small", hostSpec{mem: 8 * gib})
	f.host("large", hostSpec{mem: 32 * gib})
	const addGPU = `INSERT INTO host_gpus (host, uuid, idx, vram_bytes, seen_at) VALUES ($1, 'GPU-a', 0, $2, $3)`
	f.exec(addGPU, "small", 8*gib, f.now)
	f.exec(addGPU, "large", 8*gib, f.now)
	run := f.enqueue("run", Request{Mem: 16 * gib, GPUs: 1}, 0)

	// A failed reading replaces the host's previous GPU list with an empty one.
	f.exec(`UPDATE hosts SET gpu_error = 'reading failed' WHERE name = 'large'`)
	f.exec(`DELETE FROM host_gpus WHERE host = 'large'`)
	f.pass()
	if got := f.runRow(run); got != "queued||default" {
		t.Fatalf("while the GPU reading is missing: %s", got)
	}
	f.exec(`UPDATE hosts SET gpu_error = '' WHERE name = 'large'`)
	f.exec(addGPU, "large", 8*gib, f.now)
	f.pass()
	if got := f.runRow(run); got != "starting|large|default" {
		t.Fatalf("after the GPU reading returns: %s", got)
	}
}

func TestImpossibleSizeExcludesMismatchedHosts(t *testing.T) {
	t.Parallel()
	req := Request{Mem: 16 * gib, Arch: "amd64", Labels: map[string]string{"zone": "a"}}
	hosts := []*host{
		{name: "small", hasCapacity: true, docker: "27", arch: req.Arch, labels: req.Labels, allocMem: 8 * gib},
		{name: "other-arch", hasCapacity: true, docker: "27", arch: "arm64", labels: req.Labels, allocMem: 32 * gib},
		{name: "other-zone", hasCapacity: true, docker: "27", arch: req.Arch, allocMem: 32 * gib},
	}
	if err := impossibleSize(hosts, req); err == nil || !strings.Contains(err.Error(), "small") {
		t.Fatalf("only the small host matches: %v", err)
	}
}

func TestQueuedSizeRecheckedWhenMeasurementStarts(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("best", hostSpec{mem: 22 * gib})
	f.enqueue("busy", Request{Mem: 4 * gib}, time.Minute)
	f.pass()
	run := f.enqueue("large", Request{Mem: 19*gib + gib/2}, 0)
	f.pass()
	if status := f.str(`SELECT status FROM workflow_runs WHERE id = $1`, run); status != "queued" {
		t.Fatalf("busy, unmeasured host: %s", status)
	}
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('best', $1, 6, 16, 10, 1, $2, $2)`, f.now, 22*gib)
	next := f.enqueue("small", Request{Mem: gib}, 0)
	f.pass()
	got := f.str(`SELECT concat_ws('/', status, error, finished_at IS NOT NULL) FROM workflow_runs WHERE id = $1`, run)
	for _, want := range []string{"failed/", ErrNoEligibleHost.Error(), "19.5 GiB", "best", "19.0 GiB", "/t"} {
		if !strings.Contains(got, want) {
			t.Fatalf("after measurement: %s, want %s", got, want)
		}
	}
	if f.placedOn(next) != "best" {
		t.Fatal("an impossible request blocked a smaller one")
	}
}
