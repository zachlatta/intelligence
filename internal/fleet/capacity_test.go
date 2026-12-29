package fleet

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/capacity"
)

func gpuHostCapacity() capacity.Report {
	return capacity.Report{Arch: "amd64", CPUs: 32, MemTotal: 128 << 30, DiskOf: "docker", DiskTotal: 2 << 40, DiskFree: 1 << 40,
		GPUs: []capacity.GPU{
			{Index: 0, UUID: "GPU-aaaa", Model: "NVIDIA GeForce RTX 4090", VRAMBytes: 24 << 30},
			{Index: 1, UUID: "GPU-bbbb", Model: "NVIDIA GeForce RTX 4090", VRAMBytes: 24 << 30, MIG: true}},
		DockerVersion: "27.3.1", Runtimes: []string{"nvidia", "runc"}, Pool: "gpu", Labels: map[string]string{"gpu": "rtx4090"},
		Slots: 3, SystemReserved: capacity.DefaultReserved}
}

func TestRecordCapacityKeepsTheHostsCapacityAndGPUs(t *testing.T) {
	t.Parallel()
	r := New(dbtestOwner(t))
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := r.p.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ('gpubox', now()), ('other', now())`); err != nil {
		t.Fatal(err)
	}
	// a host never heard from: V1 defaults, nothing measured
	var runtime, lifecycle, pool, labels string
	var capAt *time.Time
	if err := r.p.QueryRow(ctx, `SELECT runtime, lifecycle, pool, labels::text, capacity_at FROM hosts WHERE name = 'other'`).
		Scan(&runtime, &lifecycle, &pool, &labels, &capAt); err != nil {
		t.Fatal(err)
	}
	if runtime != "paseo" || lifecycle != "ready" || pool != "default" || labels != "{}" || capAt != nil {
		t.Errorf("defaults: runtime %q lifecycle %q pool %q labels %s capacity_at %v", runtime, lifecycle, pool, labels, capAt)
	}

	if err := r.RecordCapacity(ctx, "gpubox", gpuHostCapacity(), now); err != nil {
		t.Fatal(err)
	}
	var (
		arch, diskOf, docker, reserved, gpuErr string
		cpus, slots                            int
		mem, diskTotal, diskFree               int64
		runtimes                               []string
	)
	if err := r.p.QueryRow(ctx, `SELECT arch, cpus, mem_total, disk_of, disk_total, disk_free, docker_version, runtimes, pool,
		labels::text, run_slots, system_reserved::text, gpu_error, capacity_at FROM hosts WHERE name = 'gpubox'`).
		Scan(&arch, &cpus, &mem, &diskOf, &diskTotal, &diskFree, &docker, &runtimes, &pool, &labels, &slots, &reserved, &gpuErr, &capAt); err != nil {
		t.Fatal(err)
	}
	if arch != "amd64" || cpus != 32 || mem != 128<<30 || diskOf != "docker" || diskTotal != 2<<40 || diskFree != 1<<40 ||
		docker != "27.3.1" || strings.Join(runtimes, ",") != "nvidia,runc" || pool != "gpu" || labels != `{"gpu": "rtx4090"}` ||
		slots != 3 || gpuErr != "" || capAt == nil || !capAt.Equal(now) {
		t.Errorf("gpubox: %s %d %d %s %d %d %s %v %s %s %d %q %v", arch, cpus, mem, diskOf, diskTotal, diskFree, docker, runtimes, pool, labels, slots, gpuErr, capAt)
	}
	var res capacity.Reserved
	if err := json.Unmarshal([]byte(reserved), &res); err != nil || res != capacity.DefaultReserved {
		t.Errorf("system_reserved %s", reserved)
	}
	gpus := func() string {
		t.Helper()
		var s string
		if err := r.p.QueryRow(ctx, `SELECT coalesce(string_agg(idx || ':' || uuid || ':' || model || ':' || vram_bytes || ':' || mig, ' ' ORDER BY idx), '')
			FROM host_gpus WHERE host = 'gpubox'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if g := gpus(); g != "0:GPU-aaaa:NVIDIA GeForce RTX 4090:25769803776:false 1:GPU-bbbb:NVIDIA GeForce RTX 4090:25769803776:true" {
		t.Errorf("host_gpus = %q", g)
	}

	// the next report replaces the GPUs; a GPU that is gone is gone, and a host without HOST_POOL is in the default pool
	next := gpuHostCapacity()
	next.GPUs, next.Pool, next.Labels, next.Slots = next.GPUs[:1], "", nil, 0
	next.GPUError = ""
	if err := r.RecordCapacity(ctx, "gpubox", next, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var nullSlots *int
	if err := r.p.QueryRow(ctx, `SELECT pool, labels::text, run_slots FROM hosts WHERE name = 'gpubox'`).Scan(&pool, &labels, &nullSlots); err != nil {
		t.Fatal(err)
	}
	if g := gpus(); g != "0:GPU-aaaa:NVIDIA GeForce RTX 4090:25769803776:false" || pool != "default" || labels != "{}" || nullSlots != nil {
		t.Errorf("after: gpus %q pool %q labels %s slots %v", g, pool, labels, nullSlots)
	}

	// a host the server does not know, and a report it should not store, are refused
	if err := r.RecordCapacity(ctx, "nobody", gpuHostCapacity(), now); err == nil {
		t.Error("capacity for an unknown host stored")
	}
	bad := gpuHostCapacity()
	bad.Labels = map[string]string{"Bad Key": "x"}
	if err := r.RecordCapacity(ctx, "gpubox", bad, now); err == nil {
		t.Error("bad labels stored")
	}
}

func TestEnrollingHostIsReadyOnceItsCapacityArrives(t *testing.T) {
	t.Parallel()
	r := New(dbtestOwner(t))
	if _, err := r.p.Exec(ctx, `INSERT INTO hosts (name, last_seen, lifecycle) VALUES ('new', now(), 'enrolling'), ('gone', now(), 'retired')`); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"new", "gone"} {
		if err := r.RecordCapacity(ctx, h, capacity.Report{CPUs: 2, SystemReserved: capacity.DefaultReserved}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := r.p.Query(ctx, `SELECT name || '=' || lifecycle FROM hosts ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if strings.Join(got, " ") != "gone=retired new=ready" {
		t.Errorf("lifecycles %v", got)
	}
}

// hosts.draining, which V1's queue and devbox reconciler read and write, and lifecycle say the
// same thing whichever one is set.
func TestDrainingAndLifecycleStayInStep(t *testing.T) {
	t.Parallel()
	r := New(dbtestOwner(t))
	state := func(h string) string {
		t.Helper()
		var lifecycle string
		var draining bool
		if err := r.p.QueryRow(ctx, `SELECT lifecycle, draining FROM hosts WHERE name = $1`, h).Scan(&lifecycle, &draining); err != nil {
			t.Fatal(err)
		}
		if draining {
			return lifecycle + "+draining"
		}
		return lifecycle
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := r.p.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO hosts (name, last_seen) VALUES ('h', now())`)
	exec(`INSERT INTO hosts (name, last_seen, draining) VALUES ('born-draining', now(), true)`)
	if s := state("born-draining"); s != "draining+draining" {
		t.Errorf("inserted draining: %s", s)
	}
	for _, step := range []struct{ sql, want string }{
		{`UPDATE hosts SET draining = true WHERE name = 'h'`, "draining+draining"},
		{`UPDATE hosts SET lifecycle = 'drained' WHERE name = 'h'`, "drained+draining"},
		{`UPDATE hosts SET draining = false WHERE name = 'h'`, "ready"},
		{`UPDATE hosts SET lifecycle = 'draining' WHERE name = 'h'`, "draining+draining"},
		{`UPDATE hosts SET lifecycle = 'ready' WHERE name = 'h'`, "ready"},
		{`UPDATE hosts SET lifecycle = 'lost' WHERE name = 'h'`, "lost"},
		// the devbox reconciler re-provisioning a name: ON CONFLICT ... SET draining = false
		{`INSERT INTO hosts (name, last_seen, draining) VALUES ('h', now(), false) ON CONFLICT (name) DO UPDATE SET draining = false`, "lost"},
		{`UPDATE hosts SET draining = true WHERE name = 'h'`, "draining+draining"},
	} {
		exec(step.sql)
		if s := state("h"); s != step.want {
			t.Errorf("%s: %s, want %s", step.sql, s, step.want)
		}
	}
	if _, err := r.p.Exec(ctx, `UPDATE hosts SET lifecycle = 'sleeping' WHERE name = 'h'`); err == nil {
		t.Error("an unknown lifecycle was stored")
	}
	if _, err := r.p.Exec(ctx, `UPDATE hosts SET runtime = 'vm' WHERE name = 'h'`); err == nil {
		t.Error("an unknown runtime was stored")
	}
}

func TestHostCapacityViewSaysWhatIsFree(t *testing.T) {
	t.Parallel()
	r := New(dbtestOwner(t))
	now := time.Now().UTC().Truncate(time.Minute)
	if _, err := r.p.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ('gpubox', now()), ('quiet', now())`); err != nil {
		t.Fatal(err)
	}
	if err := r.RecordCapacity(ctx, "gpubox", gpuHostCapacity(), now); err != nil {
		t.Fatal(err)
	}
	if err := r.RecordHost(ctx, "gpubox", hostReport(now.Add(-time.Minute)), now); err != nil { // 5 GiB available, 20% busy of 24 CPUs
		t.Fatal(err)
	}
	if _, err := r.p.Exec(ctx, `INSERT INTO host_admission_overrides (host, max_concurrent_runs, reserved_memory_bytes, reserved_cpus)
		VALUES ('gpubox', 2, 1073741824, 2)`); err != nil {
		t.Fatal(err)
	}
	var (
		allocCPUs, freeCPUs                    float64
		allocMem, freeMem, allocDisk, freeDisk int64
		slots, slotsFree, active, gpus         int
		vram                                   int64
		pool, runtime, lifecycle               string
	)
	if err := r.p.QueryRow(ctx, `SELECT pool, runtime, lifecycle, allocatable_cpus, allocatable_mem, allocatable_disk,
		cpus_free, mem_free, disk_free, slots, slots_free, active_runs, gpus, gpu_vram_bytes
		FROM host_capacity WHERE host = 'gpubox'`).Scan(&pool, &runtime, &lifecycle, &allocCPUs, &allocMem, &allocDisk,
		&freeCPUs, &freeMem, &freeDisk, &slots, &slotsFree, &active, &gpus, &vram); err != nil {
		t.Fatal(err)
	}
	// 32 CPUs less 1 for the system and 2 held by the override; 128 GiB less 2 and 1
	if pool != "gpu" || runtime != "paseo" || lifecycle != "ready" || allocCPUs != 29 || allocMem != 125<<30 ||
		allocDisk != (2<<40)-(20<<30) || freeDisk != (1<<40)-(20<<30) || gpus != 2 || vram != 48<<30 {
		t.Errorf("gpubox: pool %s runtime %s lifecycle %s alloc %g cpus %d mem %d disk; free disk %d; gpus %d vram %d",
			pool, runtime, lifecycle, allocCPUs, allocMem, allocDisk, freeDisk, gpus, vram)
	}
	// the newest minute: 5 GiB available, less the 2 GiB and 1 GiB reserves; 20% of its 24 CPUs busy (4.8 CPUs)
	if freeMem != 2<<30 || freeCPUs < 24.19 || freeCPUs > 24.21 {
		t.Errorf("free mem %d cpus %g", freeMem, freeCPUs)
	}
	// the host's own 3 slots and the override's 2: the smaller; no runs yet
	if slots != 2 || slotsFree != 2 || active != 0 {
		t.Errorf("slots %d free %d active %d", slots, slotsFree, active)
	}
	// a host with no capacity frame yet has a row, with nothing known
	var known bool
	if err := r.p.QueryRow(ctx, `SELECT capacity_at IS NOT NULL OR allocatable_cpus IS NOT NULL OR slots IS NOT NULL FROM host_capacity WHERE host = 'quiet'`).
		Scan(&known); err != nil {
		t.Fatal(err)
	}
	if known {
		t.Error("quiet host has capacity")
	}
}

func TestRecordCapacitySyncsRunnerRuntime(t *testing.T) {
	t.Parallel()
	r := New(dbtestOwner(t))
	now := time.Now().UTC().Truncate(time.Microsecond)

	if _, err := r.p.Exec(ctx, `INSERT INTO hosts (name, last_seen, runtime) VALUES
		('dual-box', $1, 'paseo'), ('container-box', $1, 'container'), ('legacy-box', $1, 'paseo')`, now); err != nil {
		t.Fatal(err)
	}

	baseRep := capacity.Report{Arch: "amd64", CPUs: 16, MemTotal: 32 << 30, DiskOf: "docker", DiskTotal: 500 << 30, DiskFree: 250 << 30,
		DockerVersion: "29.10.2", Runtimes: []string{"runc"}, SystemReserved: capacity.DefaultReserved}

	// nil Runner (older host client) leaves hosts.runtime untouched.
	if err := r.RecordCapacity(ctx, "legacy-box", baseRep, now); err != nil {
		t.Fatal(err)
	}
	// Runner=true upgrades paseo -> both, and preserves container -> container.
	on := true
	onRep := baseRep
	onRep.Runner = &on
	if err := r.RecordCapacity(ctx, "dual-box", onRep, now); err != nil {
		t.Fatal(err)
	}
	if err := r.RecordCapacity(ctx, "container-box", onRep, now); err != nil {
		t.Fatal(err)
	}

	readRuntime := func(host string) string {
		var rt string
		if err := r.p.QueryRow(ctx, `SELECT runtime FROM hosts WHERE name = $1`, host).Scan(&rt); err != nil {
			t.Fatal(err)
		}
		return rt
	}
	if got := readRuntime("legacy-box"); got != "paseo" {
		t.Fatalf("legacy-box runtime = %q, want paseo", got)
	}
	if got := readRuntime("dual-box"); got != "both" {
		t.Fatalf("dual-box runtime = %q, want both", got)
	}
	if got := readRuntime("container-box"); got != "container" {
		t.Fatalf("container-box runtime = %q, want container", got)
	}

	// Runner=false drops both -> paseo cleanly.
	off := false
	offRep := baseRep
	offRep.Runner = &off
	if err := r.RecordCapacity(ctx, "dual-box", offRep, now); err != nil {
		t.Fatal(err)
	}
	if got := readRuntime("dual-box"); got != "paseo" {
		t.Fatalf("dual-box runtime after Runner=false = %q, want paseo", got)
	}

	// SetRuntime explicitly sets paseo / container / both and rejects invalid values.
	if err := r.SetRuntime(ctx, "dual-box", "both"); err != nil {
		t.Fatalf("SetRuntime both: %v", err)
	}
	if got := readRuntime("dual-box"); got != "both" {
		t.Fatalf("dual-box runtime after SetRuntime = %q, want both", got)
	}
	if err := r.SetRuntime(ctx, "dual-box", "vm"); err == nil {
		t.Fatal("expected SetRuntime to reject invalid runtime")
	}
}
