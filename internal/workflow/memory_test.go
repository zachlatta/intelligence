package workflow

import (
	"strings"
	"testing"
)

func TestSoloAdmissionHasAPhysicalBound(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	c := capacity{limits: DefaultLimits(), m: minute{MemTotal: 20 * g, MemMin: 12 * g}}
	if c.fits(candidate{Memory: 12 * g}, false) == "" {
		t.Fatal("solo bypass admitted an estimate above half the host")
	}
	c.m.MemMin = 3 * g
	if c.fits(candidate{Memory: 4 * g}, false) == "" {
		t.Fatal("solo bypass exceeded the peak ceiling")
	}
	c.m.MemMin = 4*g + g/2
	if got := c.fits(candidate{Memory: g}, false); got != "" {
		t.Fatalf("bounded solo exit lost: %s", got)
	}
	c.runs = []hostRun{{ID: "waiting", Waiting: true, Estimate: 10 * g, Resident: g}}
	if got := c.fits(candidate{Memory: g}, false); got != "" {
		t.Fatalf("waiting run retained unconsumed reservation: %s", got)
	}
}

func TestReadmissionSubtractsItsOwnMeasuredUse(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	c := capacity{limits: DefaultLimits(), m: minute{MemTotal: 20 * g, MemMin: 5 * g}, runs: []hostRun{{ID: "resume", Waiting: true, Estimate: 8 * g, Resident: 8 * g}}}
	if got := c.fits(candidate{ID: "resume", Memory: 8 * g}, false); got != "" {
		t.Fatalf("measured use charged twice on readmission: %s", got)
	}
}

func TestAdmissionPreservesMainOverlappingPeakRule(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	c := capacity{limits: DefaultLimits(), m: minute{MemTotal: 20 * g, MemMin: 14 * g}, runs: []hostRun{
		{ID: "a", Active: true, Estimate: 6 * g, Resident: 2 * g},
		{ID: "b", Active: true, Estimate: 6 * g, Resident: 2 * g},
		{ID: "c", Active: true, Estimate: 6 * g, Resident: 2 * g},
	}}
	if got := c.fits(candidate{Memory: g}, false); got != "" {
		t.Fatalf("reserved every concurrent peak again: %s", got)
	}
}

func TestWaitingRunReleasesItsMeasuredMemory(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	// 19 GiB host with 1.5 GiB free, where two waiting runs hold 10.5 GiB resident memory.
	// Only memory of actually parked agents (ParkedResident) is released; unparked waiting runs
	// (ParkedResident == 0, e.g. park_agents failed/expired or still in-flight) must NOT be subtracted.
	unparked := capacity{
		host:   "host-1",
		limits: DefaultLimits(),
		m:      minute{MemTotal: 19 * g, MemMin: g + g/2},
		runs: []hostRun{
			{ID: "w1", Waiting: true, Estimate: 7 * g, Resident: 7 * g, ParkedResident: 0},
			{ID: "w2", Waiting: true, Estimate: 4 * g, Resident: 3*g + g/2, ParkedResident: 0},
		},
	}
	if got := unparked.fits(candidate{Memory: 4 * g, Repo: "/w/desk"}, false); got == "" {
		t.Fatal("unparked waiting runs falsely released their measured memory")
	}

	parked := capacity{
		host:   "host-1",
		limits: DefaultLimits(),
		m:      minute{MemTotal: 19 * g, MemMin: g + g/2},
		runs: []hostRun{
			{ID: "w1", Waiting: true, Estimate: 7 * g, Resident: 7 * g, ParkedResident: 7 * g},
			{ID: "w2", Waiting: true, Estimate: 4 * g, Resident: 3*g + g/2, ParkedResident: 3*g + g/2},
		},
	}
	if got := parked.fits(candidate{Memory: 4 * g, Repo: "/w/desk"}, false); got != "" {
		t.Fatalf("parked waiting runs still blocked admission: %s", got)
	}
}

func TestBalloonAwareAdmissionUsesCeilingAndRealFreeSafety(t *testing.T) {
	t.Parallel()
	const mib = int64(1 << 20)
	const gib = int64(1 << 30)
	idleTotal := 19794 * mib  // ~19.33 GiB (balloon idled down)
	maxCeiling := 32082 * mib // ~31.33 GiB (observed KVM balloon ceiling)
	stepTotal := 23890 * mib  // ~23.33 GiB (expanded 1 step)

	// Typical idle-balloon scenario: 40.5% of 19.33 GiB used (11.5 GiB free), 1 active heavy run
	// (9.05 GiB est, 1.2 GiB resident), candidate is another 9.05 GiB run.
	c := capacity{
		host:   "host-1",
		limits: DefaultLimits(),
		m:      minute{MemTotal: idleTotal, MemCeiling: maxCeiling, MemMin: 11776 * mib},
		runs: []hostRun{
			{ID: "active-1", Active: true, Estimate: 9267 * mib, Resident: 1229 * mib},
		},
	}
	block, admit := c.fitsDecision(candidate{Memory: 9267 * mib, Repo: "/w/heavy"}, false)
	if block != "" {
		t.Fatalf("balloon-aware host falsely blocked second heavy run: %s", block)
	}
	if !strings.Contains(admit, "balloon ceiling") {
		t.Fatalf("expected balloon ceiling admission reason, got %q", admit)
	}

	// Real free memory safety check: if the guest is still at 19.33 GiB and only has 3.5 GiB free
	// (82% of current MemTotal used), admission MUST block even though ceiling is 31.33 GiB.
	tight := c
	tight.m.MemMin = 3584 * mib
	if block, _ := tight.fitsDecision(candidate{Memory: 4 * gib, Repo: "/w/heavy"}, false); block == "" {
		t.Fatal("admitted run when real free memory was below current MemPct safety margin")
	}

	// Once the balloon expands by 4 GiB to 23.33 GiB (7.5 GiB free, 67.8% used), admission resumes.
	expanded := c
	expanded.m.MemTotal = stepTotal
	expanded.m.MemMin = 7680 * mib
	if block, _ := expanded.fitsDecision(candidate{Memory: 4 * gib, Repo: "/w/heavy"}, false); block != "" {
		t.Fatalf("blocked after balloon expanded: %s", block)
	}

	// Ceiling peak safety check: even with plenty of real free memory, exceeding 95% of ceiling blocks.
	overCeiling := c
	overCeiling.m.MemTotal = maxCeiling
	overCeiling.m.MemMin = 15 * gib // 16.33 GiB used
	overCeiling.runs = []hostRun{{ID: "active-1", Active: true, Estimate: 10 * gib, Resident: 2 * gib}}
	if block, _ := overCeiling.fitsDecision(candidate{Memory: 9 * gib, Repo: "/w/heavy"}, false); block == "" {
		t.Fatal("admitted run whose projected peak exceeded 95% of balloon ceiling")
	}

	// Solo bypass on a ballooning host checks against ceiling/2 (15.67 GiB), not idle MemTotal/2 (9.67 GiB).
	soloCap := capacity{
		host:   "host-1",
		limits: DefaultLimits(),
		m:      minute{MemTotal: idleTotal, MemCeiling: maxCeiling, MemMin: 11776 * mib},
	}
	block, admit = soloCap.fitsDecision(candidate{Memory: 10547 * mib, Repo: "/w/heavy"}, false) // 10.3 GiB
	if block != "" {
		t.Fatalf("solo run blocked by idle MemTotal/2 despite 31.33 GiB ceiling: %s", block)
	}
	if admit == "" {
		t.Fatal("expected non-empty admission reason for solo run")
	}
}

func TestLightRunAdmissionBypassesActivePeakWithOOMSafety(t *testing.T) {
	t.Parallel()
	const mib = int64(1 << 20)
	const gib = int64(1 << 30)
	// Non-ballooning 19.33 GiB host with 10.4 GiB free (46.2% used) and 1 active run holding a
	// 9.4 GiB unconsumed peak (so normal MemPeakPct is ~100% and would block even a 1 GiB finder).
	base := capacity{
		host:   "host-1",
		limits: DefaultLimits(),
		m:      minute{MemTotal: 19794 * mib, MemCeiling: 19794 * mib, MemMin: 10650 * mib},
		runs: []hostRun{
			{ID: "active-1", Active: true, Estimate: 10650 * mib, Resident: 1024 * mib},
		},
	}

	// 1.0 GiB finder run is admitted by the light-run rule.
	block, admit := base.fitsDecision(candidate{Memory: finderMemory}, false)
	if block != "" {
		t.Fatalf("1 GiB light run falsely blocked behind active peak: %s", block)
	}
	if !strings.Contains(admit, "light run") {
		t.Fatalf("expected light run admission reason, got %q", admit)
	}

	// 1.5 GiB (exact threshold) is also admitted.
	if block, admit := base.fitsDecision(candidate{Memory: 1536 * mib, Repo: "/w/light"}, false); block != "" {
		t.Fatalf("1.5 GiB light run falsely blocked: %s", block)
	} else if !strings.Contains(admit, "light run") {
		t.Fatalf("expected light run admission reason for 1.5 GiB, got %q", admit)
	}

	// 1.6 GiB (> 1.5 GiB threshold) is NOT a light run and remains blocked by MemPeakPct.
	if block, _ := base.fitsDecision(candidate{Memory: 1638 * mib, Repo: "/w/medium"}, false); block == "" {
		t.Fatal("1.6 GiB run bypassed MemPeakPct as a light run")
	}

	// Free memory < 6 GiB (even with used < 65% on a 16 GiB host: 5.9 GiB free = 63.1% used) MUST block.
	lowFree := base
	lowFree.m.MemTotal = 16 * gib
	lowFree.m.MemCeiling = 16 * gib
	lowFree.m.MemMin = 6041 * mib // 5.9 GiB
	if block, _ := lowFree.fitsDecision(candidate{Memory: finderMemory}, false); block == "" {
		t.Fatal("light run admitted with < 6 GiB free memory")
	}

	// Used >= 65% (even with >= 6 GiB free on a 20 GiB host: 7.0 GiB free = 65.0% used) MUST block.
	highUsed := base
	highUsed.m.MemTotal = 20 * gib
	highUsed.m.MemCeiling = 20 * gib
	highUsed.m.MemMin = 7 * gib // 13/20 = 65.0%
	if block, _ := highUsed.fitsDecision(candidate{Memory: finderMemory}, false); block == "" {
		t.Fatal("light run admitted at 65% used memory")
	}

	// Burst protection: 4 other starting runs (4 GiB reserved) push effective used from 46.2% to 66.9%
	// (>= 65%), so a 5th light run in the same minute MUST block.
	burst := base
	for i := range 4 {
		burst.runs = append(burst.runs, hostRun{
			ID:        "starting-" + string(rune('a'+i)),
			Active:    true,
			Starting:  true,
			Reserving: true,
			Estimate:  finderMemory,
		})
	}
	if block, _ := burst.fitsDecision(candidate{Memory: finderMemory}, false); block == "" {
		t.Fatal("light run burst bypassed 65% used safety bound")
	}

	// A small memory estimate says nothing of CPU: without its workflow's own measured CPU, or with
	// more of it than a measured-light run uses, a light run still obeys the CPU and load limits.
	busy := base
	busy.m.CPUs = 8
	busy.cores = map[string]workflowCPU{"wf-heavy": {cores: 0.51}, "wf-light": {cores: 0.5}}
	for _, workflow := range []string{"", "wf-unmeasured", "wf-heavy"} {
		k := candidate{Memory: finderMemory, Workflow: workflow}
		busy.m.CPU, busy.m.Load1 = ptrFloat(80), 1
		if block, _ := busy.fitsDecision(k, false); !strings.Contains(block, "CPU 80% now") {
			t.Fatalf("light run of %q bypassed CPU limit: %q", workflow, block)
		}
		busy.m.CPU, busy.m.Load1 = ptrFloat(10), 16
		if block, _ := busy.fitsDecision(k, false); !strings.Contains(block, "load 2.00 per CPU now") {
			t.Fatalf("light run of %q bypassed load limit: %q", workflow, block)
		}
	}
	busy.m.CPU = ptrFloat(97)
	if block, admit := busy.fitsDecision(candidate{Memory: finderMemory, Workflow: "wf-light"}, false); block != "" || !strings.Contains(admit, "measured light") || !strings.Contains(admit, "light run (") {
		t.Fatalf("measured-light run blocked by CPU or load: block %q, admit %q", block, admit)
	}
}

func TestSevenDayQueueReplaySimulation(t *testing.T) {
	t.Parallel()
	const mib = int64(1 << 20)
	const gib = int64(1 << 30)
	idleTotal := 19794 * mib  // 19.33 GiB
	maxCeiling := 32082 * mib // 31.33 GiB

	// Representative events from the 7-day queue analysis:
	// 1-6: false MemPeakPct blocks on an idling balloon guest (38-64% used, 7-12 GiB free)
	// 7-8: genuine safety blocks (high memory pressure / high CPU) that MUST stay blocked.
	cases := []struct {
		name       string
		memTotal   int64
		memCeiling int64
		memFree    int64
		cpuPct     float64
		activeEst  int64
		activeRes  int64
		candEst    int64
		wantAdmit  bool
	}{
		{
			name:     "finder blocked at 64% used 7.0 GiB free behind 8.8 GiB peak",
			memTotal: idleTotal, memCeiling: maxCeiling, memFree: 7168 * mib,
			cpuPct: 15, activeEst: 9144 * mib, activeRes: 1024 * mib, candEst: finderMemory,
			wantAdmit: true,
		},
		{
			name:     "heavy run blocked at 38% used 12 GiB free behind 9.05 GiB peak",
			memTotal: idleTotal, memCeiling: maxCeiling, memFree: 12288 * mib,
			cpuPct: 10, activeEst: 9267 * mib, activeRes: 1229 * mib, candEst: 9267 * mib,
			wantAdmit: true,
		},
		{
			name:     "heavy run blocked at 37% used 12.2 GiB free",
			memTotal: idleTotal, memCeiling: maxCeiling, memFree: 12493 * mib,
			cpuPct: 12, activeEst: 9267 * mib, activeRes: 1536 * mib, candEst: 9267 * mib,
			wantAdmit: true,
		},
		{
			name:     "finder blocked at 46% used 10.4 GiB free behind 9.4 GiB peak",
			memTotal: idleTotal, memCeiling: maxCeiling, memFree: 10650 * mib,
			cpuPct: 8, activeEst: 10650 * mib, activeRes: 1024 * mib, candEst: finderMemory,
			wantAdmit: true,
		},
		{
			name:     "finder blocked at 46% used 10.4 GiB free on non-ballooning host",
			memTotal: idleTotal, memCeiling: idleTotal, memFree: 10650 * mib,
			cpuPct: 8, activeEst: 10650 * mib, activeRes: 1024 * mib, candEst: finderMemory,
			wantAdmit: true,
		},
		{
			name:     "medium run blocked at 46% used 10.4 GiB free on ballooning host",
			memTotal: idleTotal, memCeiling: maxCeiling, memFree: 10650 * mib,
			cpuPct: 10, activeEst: 10650 * mib, activeRes: 1024 * mib, candEst: 2929 * mib,
			wantAdmit: true,
		},
		{
			name:     "genuine memory pressure: 84% of current MemTotal used (3.1 GiB free)",
			memTotal: idleTotal, memCeiling: maxCeiling, memFree: 3174 * mib,
			cpuPct: 20, activeEst: 9267 * mib, activeRes: 6 * gib, candEst: 4 * gib,
			wantAdmit: false,
		},
		{
			name:     "genuine CPU pressure: 80% CPU + 10% per run >= 85%",
			memTotal: idleTotal, memCeiling: maxCeiling, memFree: 12288 * mib,
			cpuPct: 80, activeEst: 4 * gib, activeRes: 2 * gib, candEst: finderMemory,
			wantAdmit: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cpu := tc.cpuPct
			c := capacity{
				host:   "host-1",
				limits: DefaultLimits(),
				m: minute{
					MemTotal:   tc.memTotal,
					MemCeiling: tc.memCeiling,
					MemMin:     tc.memFree,
					CPU:        &cpu,
				},
				runs: []hostRun{
					{ID: "active-1", Active: true, Estimate: tc.activeEst, Resident: tc.activeRes},
				},
			}
			block, admit := c.fitsDecision(candidate{Memory: tc.candEst, Repo: "/w/app"}, false)
			if tc.wantAdmit && block != "" {
				t.Fatalf("expected admit, got block: %s", block)
			}
			if tc.wantAdmit && admit == "" {
				t.Fatal("expected non-empty admission reason")
			}
			if !tc.wantAdmit && block == "" {
				t.Fatalf("expected block, got admit: %s", admit)
			}
		})
	}
}

func TestMemoryReasonSaysWhereTheEstimateCameFrom(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	c := capacity{host: "host-b", limits: DefaultLimits(), m: minute{MemTotal: 16 * g, MemMin: g}}
	got, _ := c.fitsDecision(candidate{Memory: 3 * g / 2, Repo: "/srv/host-b/repos/acme/app", Source: "from host-a history"}, false)
	if !strings.Contains(got, "needs ~1.5 GiB for /srv/host-b/repos/acme/app (from host-a history);") {
		t.Fatalf("reason = %q", got)
	}
	got, _ = c.fitsDecision(candidate{Memory: 3 * g / 2, Repo: "/srv/host-b/repos/acme/app"}, false)
	if !strings.Contains(got, "needs ~1.5 GiB for /srv/host-b/repos/acme/app;") {
		t.Fatalf("reason without a source = %q", got)
	}
}
