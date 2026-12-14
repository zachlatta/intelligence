package workflow

import (
	"fmt"
	"strings"
	"testing"
)

func ptrInt(v int) *int           { return &v }
func ptrInt64(v int64) *int64     { return &v }
func ptrFloat(v float64) *float64 { return &v }

func TestApplyHostOverridePrecedence(t *testing.T) {
	t.Parallel()
	base := DefaultLimits() // CPU 85, Mem 80, MemPeak 95, Load 1.5, MaxConcurrent 0, ReservedMem 0, ReservedCPUs 0

	// Nil override leaves global limits unchanged and marks nothing overridden.
	got, ov := applyHostOverride(base, nil)
	if got != base {
		t.Fatalf("nil override mutated limits: got %+v, want %+v", got, base)
	}
	if ov.any() {
		t.Fatalf("nil override reported active overrides: %+v", ov)
	}

	// Partial override: only non-nil fields override global defaults; nil fields inherit base.
	partial := &HostAdmissionOverride{
		MaxConcurrentRuns:   ptrInt(2),
		CPUPct:              ptrFloat(70),
		ReservedMemoryBytes: ptrInt64(4 << 30),
		ReservedCPUs:        ptrFloat(2),
	}
	got, ov = applyHostOverride(base, partial)
	if got.MaxConcurrentRuns != 2 || got.CPUPct != 70 || got.ReservedMemoryBytes != 4<<30 || got.ReservedCPUs != 2 {
		t.Fatalf("partial override did not apply: %+v", got)
	}
	if got.MemPct != base.MemPct || got.MemPeakPct != base.MemPeakPct || got.LoadPerCPU != base.LoadPerCPU || got.MemPeaks != base.MemPeaks {
		t.Fatalf("partial override clobbered inherited fields: %+v", got)
	}
	if !ov.maxConcurrentRuns || !ov.cpuPct || !ov.reservedMemory || !ov.reservedCPUs || ov.memPct || ov.memPeakPct || ov.loadPerCPU {
		t.Fatalf("override flags mismatch: %+v", ov)
	}

	// Explicit zero in an override turns that global limit off (precedence over global default).
	zeroOff := &HostAdmissionOverride{
		CPUPct:     ptrFloat(0),
		LoadPerCPU: ptrFloat(0),
	}
	got, ov = applyHostOverride(base, zeroOff)
	if got.CPUPct != 0 || got.LoadPerCPU != 0 {
		t.Fatalf("zero override did not disable global limit: %+v", got)
	}
	if got.MemPct != base.MemPct {
		t.Fatalf("zero override clobbered MemPct: %+v", got)
	}
	if !ov.cpuPct || !ov.loadPerCPU {
		t.Fatalf("zero override should still be marked overridden: %+v", ov)
	}
}

func TestReservedMemoryFloorBlocksSteadyPeakAndSolo(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	base := DefaultLimits()
	limits, ov := applyHostOverride(base, &HostAdmissionOverride{
		ReservedMemoryBytes: ptrInt64(4 * g),
	})

	// 16 GiB host, 3.5 GiB free (78% used, below 80% MemPct). Solo run of 1 GiB would pass
	// default percentage limits and solo bypass, but must be blocked by the 4 GiB reserved floor.
	c := capacity{
		host:      "overflow-1",
		limits:    limits,
		overrides: ov,
		m:         minute{MemTotal: 16 * g, MemMin: 3*g + g/2, CPUs: 8},
	}
	reason := c.fits(candidate{Memory: g, Repo: "/w/app"}, false)
	if reason == "" {
		t.Fatal("reserved memory floor failed to block solo run when free memory < floor")
	}
	if !strings.Contains(reason, "4.0 GiB") || !strings.Contains(reason, "host override") {
		t.Fatalf("queue reason should name reserved floor and host override, got: %q", reason)
	}

	// 16 GiB host, 6 GiB free (62.5% used). A 3 GiB run leaves 5 GiB steady free (>= 4 GiB),
	// but only 3 GiB at peak (< 4 GiB) -> must block!
	c.m.MemMin = 6 * g
	reason = c.fits(candidate{Memory: 3 * g, Repo: "/w/app"}, false)
	if reason == "" {
		t.Fatal("reserved memory floor failed to block run whose peak breaches floor")
	}
	if !strings.Contains(reason, "4.0 GiB") || !strings.Contains(reason, "host override") {
		t.Fatalf("peak floor reason should name reserved floor and host override, got: %q", reason)
	}

	// 16 GiB host, 8 GiB free. A 3 GiB run leaves 5 GiB at peak (>= 4 GiB) -> admitted!
	c.m.MemMin = 8 * g
	if reason := c.fits(candidate{Memory: 3 * g, Repo: "/w/app"}, false); reason != "" {
		t.Fatalf("run leaving >= 4 GiB free should be admitted, got: %q", reason)
	}
}

func TestReservedCPUsAndMaxConcurrentRunsOverride(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	base := DefaultLimits()
	limits, ov := applyHostOverride(base, &HostAdmissionOverride{
		MaxConcurrentRuns: ptrInt(2),
		ReservedCPUs:      ptrFloat(2),
	})

	// 8 CPUs, 66% busy now + 10% for this run = 76% projected busy => 1.92 CPUs free < 2.0 reserved.
	// Note 76% < 85% default CPUPct, so only the reserved-CPU floor blocks it.
	cpuBusy := 66.0
	c := capacity{
		host:      "overflow-1",
		limits:    limits,
		overrides: ov,
		cpuRun:    10,
		m:         minute{MemTotal: 32 * g, MemMin: 24 * g, CPUs: 8, CPU: &cpuBusy},
	}
	reason := c.fits(candidate{Memory: g, Repo: "/w/app"}, false)
	if reason == "" {
		t.Fatal("reserved CPUs floor failed to block run leaving < 2 CPUs free")
	}
	if !strings.Contains(reason, "2.0 CPUs") || !strings.Contains(reason, "host override") {
		t.Fatalf("reserved CPUs reason should name reserved CPUs and host override, got: %q", reason)
	}

	// Lower CPU so CPU fits, but 2 active runs already running -> MaxConcurrentRuns=2 blocks.
	cpuLow := 20.0
	c.m.CPU = &cpuLow
	c.runs = []hostRun{
		{ID: "r1", Active: true, Estimate: g, Resident: g},
		{ID: "r2", Active: true, Estimate: g, Resident: g},
	}
	reason = c.fits(candidate{ID: "r3", Memory: g, Repo: "/w/app"}, false)
	if reason == "" {
		t.Fatal("max concurrent runs override failed to block 3rd run")
	}
	if !strings.Contains(reason, "2 of 2") || !strings.Contains(reason, "host override") {
		t.Fatalf("concurrency reason should name limit and host override, got: %q", reason)
	}

	// Waiting runs do not count toward MaxConcurrentRuns.
	c.runs[1].Active = false
	c.runs[1].Waiting = true
	if reason := c.fits(candidate{ID: "r3", Memory: g, Repo: "/w/app"}, false); reason != "" {
		t.Fatalf("waiting run should not count toward max concurrent runs, got: %q", reason)
	}

	// MaxConcurrentRuns still blocks even when telemetry is open (no host_minutes yet).
	openCap := capacity{
		host:      "overflow-1",
		limits:    limits,
		overrides: ov,
		open:      true,
		runs: []hostRun{
			{ID: "r1", Active: true},
			{ID: "r2", Active: true},
		},
	}
	if reason := openCap.fits(candidate{ID: "r3"}, false); reason == "" {
		t.Fatal("max concurrent runs should still block when host telemetry is open")
	}
}

func TestOverrideQueueReasonMentionsHostOverride(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	base := DefaultLimits()
	limits, ov := applyHostOverride(base, &HostAdmissionOverride{
		CPUPct:     ptrFloat(70),
		LoadPerCPU: ptrFloat(1.0),
	})
	cpuBusy := 65.0
	c := capacity{
		host:      "overflow-1",
		limits:    limits,
		overrides: ov,
		cpuRun:    10,
		loadRun:   0.15,
		m:         minute{MemTotal: 32 * g, MemMin: 24 * g, CPUs: 8, CPU: &cpuBusy, Load1: 7.5},
	}
	reason := c.fits(candidate{Memory: g, Repo: "/w/app"}, false)
	if !strings.Contains(reason, "queues at 70%, host override") {
		t.Fatalf("CPU override missing from queue reason: %q", reason)
	}
	if !strings.Contains(reason, "queues at 1.00, host override") {
		t.Fatalf("load override missing from queue reason: %q", reason)
	}
}

func TestAdmissionDecisionLoggingFormat(t *testing.T) {
	t.Parallel()
	var logs []string
	e := &Engine{
		Logf: func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		},
	}
	e.logAdmission("overflow-1", "run-123", "queue", "overflow-1 is near capacity: ...", HostAdmissionOverride{
		MaxConcurrentRuns:   ptrInt(2),
		ReservedMemoryBytes: ptrInt64(4 << 30),
	}.LogSummary())
	if len(logs) != 1 {
		t.Fatalf("got %d logs, want 1", len(logs))
	}
	if !strings.Contains(logs[0], "host=overflow-1") || !strings.Contains(logs[0], "run=run-123") || !strings.Contains(logs[0], "decision=queue") || !strings.Contains(logs[0], "max_runs=2") {
		t.Fatalf("unexpected admission log: %q", logs[0])
	}
}

func TestFitsHardEnforcesGuardrailsOnlyWhenOverridden(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	base := DefaultLimits()

	// Without per-host hard guardrails, fitsHard allows immediate/by-hand runs even when normal
	// CPU/memory/load limits are exceeded.
	cpuHigh := 95.0
	noOverride := capacity{
		host:      "default-1",
		limits:    base,
		overrides: overrideFlags{summary: "none"},
		cpuRun:    10,
		m:         minute{MemTotal: 16 * g, MemMin: g, CPUs: 8, CPU: &cpuHigh},
	}
	if got := noOverride.fitsHard(candidate{Memory: 4 * g, Repo: "/w/app"}); got != "" {
		t.Fatalf("host without hard overrides should keep immediate bypass, got: %q", got)
	}

	// With hard overrides (reserved_memory_bytes, reserved_cpus, max_concurrent_runs), fitsHard
	// blocks immediate/by-hand runs that would breach any of them.
	limits, ov := applyHostOverride(base, &HostAdmissionOverride{
		MaxConcurrentRuns:   ptrInt(1),
		ReservedMemoryBytes: ptrInt64(4 * g),
		ReservedCPUs:        ptrFloat(2),
	})
	cpuBusy := 66.0
	guarded := capacity{
		host:      "overflow-1",
		limits:    limits,
		overrides: ov,
		cpuRun:    10,
		m:         minute{MemTotal: 16 * g, MemMin: 6 * g, CPUs: 8, CPU: &cpuBusy},
		runs:      []hostRun{{ID: "r1", Active: true, Estimate: g, Resident: g}},
	}
	got := guarded.fitsHard(candidate{ID: "r2", Memory: 4 * g, Repo: "/w/app"})
	for _, want := range []string{"concurrency 1 of 1", "2.0 CPUs", "4.0 GiB", "host override"} {
		if !strings.Contains(got, want) {
			t.Fatalf("fitsHard missing %q in %q", want, got)
		}
	}

	// Once headroom and concurrency are within guardrails, fitsHard allows immediate/by-hand even
	// if soft percentage thresholds (e.g. cpu_pct=50) would have queued a normal run.
	softAndHard, ovSoft := applyHostOverride(base, &HostAdmissionOverride{
		CPUPct:              ptrFloat(50),
		ReservedMemoryBytes: ptrInt64(4 * g),
		ReservedCPUs:        ptrFloat(2),
	})
	cpuMid := 55.0 // above 50% cpu_pct, but 8*(1-0.65)=2.8 >= 2.0 reserved CPUs
	guardedOK := capacity{
		host:      "overflow-1",
		limits:    softAndHard,
		overrides: ovSoft,
		cpuRun:    10,
		m:         minute{MemTotal: 16 * g, MemMin: 9 * g, CPUs: 8, CPU: &cpuMid},
	}
	if got := guardedOK.fitsHard(candidate{Memory: 4 * g, Repo: "/w/app"}); got != "" {
		t.Fatalf("fitsHard should admit when hard guardrails are satisfied, got: %q", got)
	}
}

func TestDiskFreeFloorAndOverride(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	base := DefaultLimits() // 10 GiB default

	low := 18 * g / 10 // 1.8 GiB
	if got := DiskFreeReason("host-1", base, nil, &low); got != "host-1 is low on disk: 1.8 GiB free (needs 10 GiB)" {
		t.Fatalf("DiskFreeReason = %q", got)
	}
	ok := 10 * g
	if got := DiskFreeReason("host-1", base, nil, &ok); got != "" {
		t.Fatalf("DiskFreeReason at floor = %q, want empty", got)
	}
	if got := DiskFreeReason("host-1", base, nil, nil); got != "" {
		t.Fatalf("DiskFreeReason unmeasured = %q, want empty", got)
	}
	// Per-host override = 0 turns it off; higher override mentions host override.
	if got := DiskFreeReason("host-1", base, &HostAdmissionOverride{MinDiskFreeBytes: ptrInt64(0)}, &low); got != "" {
		t.Fatalf("DiskFreeReason with 0 override = %q, want empty", got)
	}
	if got := DiskFreeReason("host-1", base, &HostAdmissionOverride{MinDiskFreeBytes: ptrInt64(20 * g)}, &ok); got != "host-1 is low on disk: 10 GiB free (needs 20 GiB, host override)" {
		t.Fatalf("DiskFreeReason with 20 GiB override = %q", got)
	}

	// fitsHard enforces the disk floor even without any per-host override.
	lowCap := capacity{
		host:      "host-1",
		limits:    base,
		overrides: overrideFlags{summary: "none"},
		diskFree:  &low,
	}
	if got := lowCap.fitsHard(candidate{Memory: g}); got != "host-1 is low on disk: 1.8 GiB free (needs 10 GiB)" {
		t.Fatalf("fitsHard with low disk and no override = %q", got)
	}
	lowCap.diskFree = &ok
	if got := lowCap.fitsHard(candidate{Memory: g}); got != "" {
		t.Fatalf("fitsHard at disk floor = %q, want empty", got)
	}
}
