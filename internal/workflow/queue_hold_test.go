package workflow

import (
	"testing"
	"time"
)

// Whether holding helps is judged with the CPU, too, that the runs going use: they may be all that
// keeps the run waiting, or another program may.
func TestHoldingHelpsWhenTheRunsGoingUseTheRoom(t *testing.T) {
	t.Parallel()
	k := candidate{ID: "waits", Created: time.Now(), Memory: 4 << 30}
	host := func(cpu, runCores float64) *capacity {
		return &capacity{host: "host-1", limits: DefaultLimits(),
			m:    minute{CPUs: 8, CPU: &cpu, Load1: 1, MemTotal: 32 << 30, MemMin: 24 << 30},
			runs: []hostRun{{ID: "going", Created: k.Created.Add(-time.Hour), Active: true, Estimate: 2 << 30, Resident: 2 << 30, Cores: runCores}}}
	}
	for _, c := range []struct {
		name          string
		cpu, runCores float64
		helps         bool
	}{
		{"the run going uses the CPU", 90, 6, true},
		{"another program uses the CPU", 90, 0.5, false},
	} {
		h := host(c.cpu, c.runCores)
		if h.fits(k, false) == "" || h.fits(k, true) == "" {
			t.Fatalf("%s: the run has room, or only later runs keep it waiting", c.name)
		}
		if got := h.holdHelps(k); got != c.helps {
			t.Errorf("%s: holding helps = %v, want %v", c.name, got, c.helps)
		}
		if *h.m.CPU != c.cpu || len(h.runs) != 1 {
			t.Errorf("%s: judging it changed the host", c.name)
		}
	}
}

// With the dynamic check on, what stops a host's starts counts only while runs are going, so holding
// helps a run that waits for its signals; it does not when another program has the memory.
func TestHoldingIsJudgedByTheDynamicCheckWhereItDecides(t *testing.T) {
	t.Parallel()
	pressed := dynamicHost(nil, calmMinutes(2, 3, 40))
	if pressed.decidedBy() != decidedDynamic || pressed.fits(heavyRun, false) == "" {
		t.Fatal("the dynamic check does not hold the run")
	}
	if !pressed.holdHelps(heavyRun) {
		t.Error("holding does not help a run that waits for the CPU pressure of the runs going")
	}
	full := calmMinutes(2, 3, 2)
	for i := range full {
		full[i].MemAvailable = 10 * testGiB
	}
	other := dynamicHost(nil, full)
	if other.fits(heavyRun, false) == "" {
		t.Fatal("the run fits on a full host")
	}
	if other.holdHelps(heavyRun) {
		t.Error("holding helps a run though another program has the memory")
	}
}

// A run that only the checks of heavy starts keep waiting holds no run that never waits at them,
// however long it has waited.
func TestALongWaitAtTheChecksOfHeavyStartsHoldsOnlyHeavyRuns(t *testing.T) {
	t.Parallel()
	now := time.Now()
	c := capacity{host: "host-1", limits: checkedLimits(), cores: jobCores, short: true,
		m:    minute{MemTotal: 64 * testGiB, MemMin: 50 * testGiB},
		runs: []hostRun{{ID: "going", Active: true, Estimate: testGiB, Resident: testGiB}}}
	if c.fits(heavyRun, false) == "" || c.holdsEvery(heavyRun) {
		t.Fatal("the run does not wait at the checks of heavy starts alone")
	}
	waits := run{ID: heavyRun.ID, Title: "waits", EstimatedMemory: heavyRun.Memory, WorkflowID: heavyRun.Workflow, ResumeQueuedAt: &now}
	rank := queueRank{Tier: tierNormal, Since: now.Add(-time.Hour)}
	hold := overdueHold{at: 0, queue: []run{waits}, ranks: []queueRank{rank}, heavy: true}
	later := queueRank{Tier: tierNormal, Since: now}
	scheduled, heavy := scheduledRun, heavyRun
	scheduled.ID, heavy.ID = "scheduled", "heavy"
	if hold.holds(&c, later, scheduled, true) {
		t.Error("it holds a scheduled run in the order of new runs")
	}
	if !hold.holds(&c, later, heavy, true) {
		t.Error("it does not hold another heavy run")
	}
	hold.heavy = false
	if !hold.holds(&c, later, scheduled, true) {
		t.Error("one that waits for room does not hold every ordinary run")
	}
}
