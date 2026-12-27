package workflow

// The dynamic check: whether a host has room, by what the host says of itself (README, The run queue,
// Room by what the host reports). It replaces two guesses of the static check (fitsStatic): a fixed
// charge for a run whose CPU nobody knows, and a cap on runs set by hand. Three things take their place:
//
//   - The host's readings (signals): CPU pressure, load and memory. One that reaches its stop level
//     stops starts until the host has been under its lower resume level for resumeMinutes.
//   - What each run going is expected to use and does not use now (dueCores), so that runs that come
//     together do not all pass on the one reading that shows none of them, nor on a quiet one later.
//   - Between the two levels, starts go one at a time.
//
// The state of the levels is read from host_minutes each time, so a restart forgets nothing. While
// Limits.DynamicAdmission is off, the default, it decides nothing: admission_checks records what it
// would say.

import (
	"fmt"
	"math"
)

const (
	// resumeMinutes is how many minutes in a row under its resume level end a signal's stop.
	resumeMinutes = 2
	// minRunCores is the least a run whose workflow has no CPU history is expected to use.
	minRunCores = 1
	// noPressureLoad is the load per CPU that stops starts on a host that reports no CPU pressure
	// (macOS): past one, programs wait for a processor, which is what pressure would have said.
	noPressureLoad = 1.0
)

// signal is one reading of a host and its levels.
type signal struct {
	words        string // the reading in words, with a verb for its number
	stop, resume float64
	read         func(recentMinute) *float64 // nil: no reading
	memory       bool                        // it holds every run; one of CPU lets measured-light runs pass, unless own
	own          bool                        // its level is an override of the host's
	load         bool                        // load per CPU, to which runs that just started add
}

// reading is a signal at the host's newest minute.
type reading struct {
	signal
	now    float64
	closed bool
}

func share(part, whole float64) *float64 {
	if whole <= 0 {
		return nil
	}
	v := 100 * part / whole
	return &v
}

// levels are the signals of c's host. A limit that is off (0) is no signal.
func (c *capacity) levels() []signal {
	l, f := c.limits, c.overrides
	load := l.LoadPerCPU
	all := []signal{
		{words: "CPU pressure %.0f%%", stop: l.CPUPressureStop, resume: l.CPUPressureResume, read: func(m recentMinute) *float64 { return m.CPUPressure }},
		{words: "memory %.0f%% used", stop: l.MemPct, resume: l.MemPct - 5, memory: true, read: func(m recentMinute) *float64 {
			if m.MemAvailable <= 0 && m.Pressure == nil {
				return nil
			}
			return share(float64(m.MemTotal-m.MemAvailable), float64(m.MemTotal))
		}},
	}
	if !c.pressure {
		if load > 0 {
			load = min(load, noPressureLoad)
		}
		all = append(all, signal{words: "CPU %.0f%% busy", stop: l.CPUPct, resume: l.CPUPct - 10, own: f.cpuPct, read: func(m recentMinute) *float64 { return m.CPU }})
	}
	all = append(all, signal{words: "load %.2f per CPU", stop: load, resume: 0.8 * load, own: f.loadPerCPU, load: true, read: func(m recentMinute) *float64 {
		if m.CPUs <= 0 {
			return nil
		}
		v := m.Load1 / float64(m.CPUs)
		return &v
	}})
	on := all[:0]
	for _, s := range all {
		if s.stop > 0 {
			on = append(on, s)
		}
	}
	return on
}

// at is s at the last of ms, oldest first: closed from a minute at its stop level until
// resumeMinutes in a row are under its resume level. A minute without a reading changes nothing. ok
// is false when none has one.
func (s signal) at(ms []recentMinute) (r reading, ok bool) {
	r.signal = s
	under := 0
	for _, m := range ms {
		v := s.read(m)
		if v == nil {
			continue
		}
		r.now, ok = *v, true
		switch {
		case *v >= s.stop:
			r.closed, under = true, 0
		case *v < s.resume:
			if under++; under >= resumeMinutes {
				r.closed = false
			}
		default:
			under = 0
		}
	}
	return r, ok
}

// judge reads the state of c's host from its last minutes, oldest first, the last its newest.
func (c *capacity) judge(ms []recentMinute) {
	c.short = c.limits.shortOfMemory(ms)
	c.swapGrowth = swapGrowth(ms)
	c.pressure, c.pressureUnread, c.cpuPressure, c.signals = false, false, nil, nil
	for _, m := range ms {
		c.pressure = c.pressure || m.CPUPressure != nil
	}
	if len(ms) > 0 {
		c.cpuPressure = ms[len(ms)-1].CPUPressure
		c.pressureUnread = c.pressure && c.cpuPressure == nil
	}
	for _, s := range c.levels() {
		if r, ok := s.at(ms); ok {
			c.signals = append(c.signals, r)
		}
	}
}

// By what the dynamic check judges a host (admission_checks.basis).
const (
	basisPressure   = "pressure"    // its CPU pressure and the rest
	basisNoPressure = "no pressure" // a host that reports none (macOS): CPU use and a lower load instead
	basisNone       = "none"        // no fresh reading: the static check's answer stands
)

func (c *capacity) basis() string {
	switch {
	case c.away != "", c.hold != "", c.open, c.m.MemTotal <= 0, c.m.CPUs <= 0, c.m.CPU == nil, c.pressureUnread:
		return basisNone
	case c.pressure:
		return basisPressure
	}
	return basisNoPressure
}

// Which check decided (admission_checks.decided_by).
const (
	decidedStatic   = "static"
	decidedDynamic  = "dynamic"
	decidedCap      = "host cap" // the switch is on, but the host has a cap on runs set by hand, which wins
	decidedPriority = "priority" // started by hand or of immediate priority: only the host's own floors and cap hold it
)

// capped says whether someone set a cap on the host's runs by hand (max_concurrent_runs).
func (c *capacity) capped() bool {
	return c.overrides.maxConcurrentRuns && c.limits.MaxConcurrentRuns > 0
}

// decidedBy is the check that decides for a run that waits for room. A cap set by hand wins over the
// dynamic check: until it is removed, the host's runs start exactly as before.
func (c *capacity) decidedBy() string {
	switch {
	case !c.limits.DynamicAdmission || c.basis() == basisNone:
		return decidedStatic
	case c.capped():
		return decidedCap
	}
	return decidedDynamic
}

// asDynamic is c with the dynamic check's charges, and without a cap set by hand: what the check
// says is what it would do in the cap's place.
func (c *capacity) asDynamic() *capacity {
	d := *c
	d.dynamic = true
	if d.capped() {
		d.limits.MaxConcurrentRuns = 0
	}
	return &d
}

// fitsDynamic is the dynamic check. The static check's limits still hold, on what the host would
// come to with its starting runs at what they are measured to use; then the host's own signals.
// Without a reading to judge by, it says what the static check says.
func (c *capacity) fitsDynamic(k candidate, alone bool) (blockReason, admitReason string) {
	if c.basis() == basisNone {
		return c.fitsStatic(k, alone)
	}
	d := c.asDynamic()
	block, admit := d.fitsStatic(k, alone)
	switch why := d.strained(k, alone); {
	case why == "" && block == "":
		return "", fmt.Sprintf("%s; room score %d of 100", admit, d.score(k))
	case why == "":
		return block, ""
	case block == "":
		return c.host + " is near capacity: " + why, ""
	default:
		return block + "; " + why, ""
	}
}

// strained says which of the host's signals keeps k waiting, or "". With no run going none does:
// waiting would free nothing. With alone, only runs before k count as starting (see fits).
func (c *capacity) strained(k candidate, alone bool) string {
	if c.project(k, alone).active == 0 {
		return ""
	}
	if c.short {
		return fmt.Sprintf("short of memory (programs have been waiting for it, or swap has grown fast), so no run starts until %d minutes pass without that", pressureClear)
	}
	light := c.light(k.Workflow)
	starting := false
	for _, r := range c.runs {
		starting = starting || r.ID != k.ID && r.Starting && !(alone && k.ID != "" && !r.before(k))
	}
	easing := ""
	for _, s := range c.signals {
		now := fmt.Sprintf(s.words, s.now)
		if light && !s.memory && !s.own {
			if (s.closed || s.now >= s.resume) && c.lightStarting(k, alone) {
				return now + " now, so " + lightInTurn
			}
			continue
		}
		if s.closed {
			return fmt.Sprintf("%s now (starts stop at %s, and go on after %d minutes under %s)", now, s.level(s.stop), resumeMinutes, s.level(s.resume))
		}
		if starting && easing == "" && !s.memory && s.now >= s.resume {
			easing = fmt.Sprintf("%s now, so runs start one at a time (from %s), and one has just started", now, s.level(s.resume))
		}
	}
	return easing
}

// light says whether workflow is measured light.
func (c *capacity) light(workflow string) bool {
	cores, measured := c.cores[workflow]
	return measured && cores <= lightCores
}

// lightInTurn is why a measured-light run waits on a busy host, where it may pass the levels and
// limits of CPU and load: many at once would all pass on the one reading that shows none of them.
const lightInTurn = "measured-light runs start one at a time, and one has just started"

// lightStarting says whether a measured-light run other than k has started that no minute shows yet.
// With alone, only runs before k count (see fits).
func (c *capacity) lightStarting(k candidate, alone bool) bool {
	for _, r := range c.runs {
		if r.ID != k.ID && r.Starting && c.light(r.Workflow) && !(alone && k.ID != "" && !r.before(k)) {
			return true
		}
	}
	return false
}

func (s signal) level(v float64) string {
	if s.load {
		return fmt.Sprintf("%.2f", v)
	}
	return fmt.Sprintf("%.0f%%", v)
}

// expectedCores is what a run of workflow is expected to use: what its workflow is measured to
// (workflow_cpu_estimate); without that history, what the runs going on this host use on average now,
// at least minRunCores; and with none of those to go by, the static check's guess.
func (c *capacity) expectedCores(workflow string) float64 {
	cpus := float64(c.m.CPUs)
	if cores, ok := c.cores[workflow]; ok {
		return min(cores, maxRunShare*cpus)
	}
	sum, n := 0.0, 0
	for _, r := range c.runs {
		if r.Active && !r.Starting && r.Cores > 0 {
			sum += r.Cores
			n++
		}
	}
	if n == 0 {
		return defaultRunCPUPct * cpus / 100
	}
	return min(max(sum/float64(n), minRunCores), maxRunShare*cpus)
}

// dueCores is what r, which is going, may yet add to the newest minute: all it is expected to use
// while no minute can show it, and then what it does not use now, until it ends. As with memory
// (hostRun.Estimate), a run that is quiet now builds and tests later, whatever its age: runs whose
// charge faded with time would let others in, and then all be at work at once.
func (c *capacity) dueCores(r hostRun) float64 {
	if !c.dynamic || !r.Active {
		return 0
	}
	want := c.expectedCores(r.Workflow)
	if r.Starting {
		return want
	}
	return max(want-r.Cores, 0)
}

// score is the room left on the host with k on it, from 100 (idle) to 0 (at a limit or a stop level),
// by whichever of its memory, swap, CPU, CPU pressure and load is the tightest. Only for a host the
// check can judge (basis).
func (c *capacity) score(k candidate) int {
	d := c
	if !c.dynamic {
		d = c.asDynamic()
	}
	if d.short {
		return 0
	}
	l, m, p := d.limits, d.m, d.project(k, false)
	worst := 0.0
	of := func(v, stop float64) {
		if stop > 0 {
			worst = max(worst, v/stop)
		}
	}
	total, ceiling := float64(m.MemTotal), float64(max(m.MemCeiling, m.MemTotal))
	used := max(p.used, 0) + p.starts
	of(100*used/total, l.MemPct)
	of(100*(used+p.peak())/ceiling, l.MemPeakPct)
	of(used+p.peak(), total-float64(l.ReservedMemoryBytes))
	of(d.swapGrowth, l.SwapGrowthPct)
	cpu := *m.CPU + p.cpu
	of(cpu, l.CPUPct)
	of(cpu, 100-100*l.ReservedCPUs/float64(m.CPUs))
	for _, s := range d.signals {
		if s.closed {
			return 0
		}
		if s.load {
			of(s.now+p.load, s.stop)
		} else {
			of(s.now, s.stop)
		}
	}
	return int(math.Round(100 * max(1-worst, 0)))
}
