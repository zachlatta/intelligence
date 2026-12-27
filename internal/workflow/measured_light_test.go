package workflow

import (
	"math"
	"strings"
	"testing"
)

// busyHost is an 8-CPU host far past the default CPU and load limits, with plenty of memory and
// disk, whose "wf-light" workflow is measured light.
func busyHost(ov *HostAdmissionOverride) capacity {
	const g = int64(1 << 30)
	limits, flags := applyHostOverride(DefaultLimits(), ov)
	return capacity{
		host:      "host-1",
		limits:    limits,
		overrides: flags,
		m:         minute{MemTotal: 32 * g, MemMin: 24 * g, CPUs: 8, CPU: ptrFloat(96), Load1: 24},
		diskFree:  ptrInt64(100 * g),
		cores:     map[string]workflowCPU{"wf-light": {cores: 0.3}, "wf-heavy": {cores: 2.4}},
	}
}

func TestMeasuredLightRunSaysWhichDefaultLimitsItPassed(t *testing.T) {
	t.Parallel()
	k := candidate{Memory: 1 << 30, Workflow: "wf-light"}
	for _, tc := range []struct {
		name      string
		cpu, load float64
		want      string // the admission reason's start
	}{
		{"both", 96, 24, "measured light (0.30 cores p95) past default limits on CPU and load; solo ("},
		{"cpu", 96, 1, "measured light (0.30 cores p95) past default limits on CPU; solo ("},
		{"load", 10, 24, "measured light (0.30 cores p95) past default limits on load; solo ("},
		{"neither", 10, 1, "solo ("},
	} {
		c := busyHost(nil)
		c.m.CPU, c.m.Load1 = &tc.cpu, tc.load
		block, admit := c.fitsDecision(k, false)
		if block != "" || !strings.HasPrefix(admit, tc.want) {
			t.Errorf("%s: block %q, admit %q, want %q", tc.name, block, admit, tc.want)
		}
	}
	for _, workflow := range []string{"", "wf-unmeasured", "wf-heavy"} {
		c := busyHost(nil)
		block, admit := c.fitsDecision(candidate{Memory: 1 << 30, Workflow: workflow}, false)
		if admit != "" || !strings.Contains(block, "CPU 96% now") || !strings.Contains(block, "load 3.00 per CPU now") {
			t.Errorf("run of %q: block %q, admit %q", workflow, block, admit)
		}
	}
}

// Everything but the default CPU and load limits holds a measured-light run as it does any other,
// and the reason names only what holds it.
func TestMeasuredLightRunObeysEveryOtherLimit(t *testing.T) {
	t.Parallel()
	const g = int64(1 << 30)
	active := hostRun{ID: "active", Active: true, Estimate: g, Resident: g}
	for _, tc := range []struct {
		name  string
		ov    *HostAdmissionOverride
		setup func(*capacity)
		want  string
	}{
		{"away", nil, func(c *capacity) { c.away = "host-1 is draining" }, "host-1 is draining"},
		{"stale", nil, func(c *capacity) { c.hold = "waiting for a fresh measurement" }, "waiting for a fresh measurement"},
		{"disk", nil, func(c *capacity) { c.diskFree = ptrInt64(g) }, "host-1 is low on disk: 1 GiB free (needs 10 GiB)"},
		{"memory", nil, func(c *capacity) { c.m.MemMin = 5 * g; c.runs = []hostRun{active} }, "host-1 is near capacity: memory 84% used now"},
		{"memory peak", nil, func(c *capacity) {
			c.m.MemMin = 10 * g
			c.runs = []hostRun{{ID: "active", Active: true, Estimate: 12 * g, Resident: g}}
		}, "host-1 is near capacity: memory 69% used now, over 100% should its peak"},
		{"default concurrency", nil, func(c *capacity) { c.limits.MaxConcurrentRuns = 1; c.runs = []hostRun{active} }, "host-1 is near capacity: concurrency 1 of 1 active runs"},
		{"concurrency override", &HostAdmissionOverride{MaxConcurrentRuns: ptrInt(1)}, func(c *capacity) { c.runs = []hostRun{active} }, "host-1 is near capacity: concurrency 1 of 1 active runs (host override)"},
		{"reserved memory override", &HostAdmissionOverride{ReservedMemoryBytes: ptrInt64(24 * g)}, nil, "host-1 is near capacity: memory 24.0 GiB free now"},
		{"reserved CPUs override", &HostAdmissionOverride{ReservedCPUs: ptrFloat(2)}, nil, "host-1 is near capacity: CPU 96% now, about 100% with this one (leaves 0.0 of 8 CPUs free; host override reserves 2.0 CPUs)"},
		{"CPU override", &HostAdmissionOverride{CPUPct: ptrFloat(85)}, nil, "host-1 is near capacity: CPU 96% now, about 100% with this one (queues at 85%, host override)"},
		{"load override", &HostAdmissionOverride{LoadPerCPU: ptrFloat(1.5)}, nil, "host-1 is near capacity: load 3.00 per CPU now, about 3.04 with this one (queues at 1.50, host override"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := busyHost(tc.ov)
			if tc.setup != nil {
				tc.setup(&c)
			}
			block, admit := c.fitsDecision(candidate{ID: "new", Memory: g, Workflow: "wf-light"}, false)
			if admit != "" || !strings.HasPrefix(block, tc.want) {
				t.Fatalf("block %q, admit %q, want %q", block, admit, tc.want)
			}
			if tc.ov == nil && (strings.Contains(block, "CPU") || strings.Contains(block, "load ")) {
				t.Fatalf("reason blames a default limit the run may pass: %q", block)
			}
		})
	}
}

// Each run starting is charged its own workflow's measured CPU as a share of the host's, and one
// without enough history the default.
func TestStartingRunsAreChargedTheirWorkflowsMeasuredCPU(t *testing.T) {
	t.Parallel()
	c := busyHost(nil)
	c.cores["wf-huge"] = workflowCPU{cores: 20}
	c.runs = []hostRun{
		{ID: "a", Active: true, Starting: true, Workflow: "wf-heavy"},
		{ID: "b", Active: true, Starting: true, Workflow: "wf-unmeasured"},
		{ID: "c", Active: true, Workflow: "wf-heavy"}, // the minute shows its load already
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	// 2.4 of 8 cores is 30%; the default is 10% and 0.15; 0.3 of 8 cores is 3.75%
	if p := c.project(candidate{Workflow: "wf-light"}, false); !near(p.cpu, 43.75) || !near(p.load, 0.4875) {
		t.Errorf("charged %.2f%% CPU and %.4f load, want 43.75%% and 0.4875", p.cpu, p.load)
	}
	// Capped, so that an idle host can always start a run however much CPU its workflow uses.
	c.runs = nil
	if p := c.project(candidate{Workflow: "wf-huge"}, false); !near(p.cpu, 30) || !near(p.load, 0.3) {
		t.Errorf("charged %.2f%% CPU and %.4f load, want 30%% and 0.3", p.cpu, p.load)
	}
}
