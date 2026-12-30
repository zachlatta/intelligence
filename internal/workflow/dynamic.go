package workflow

// The dynamic check: whether a host has room, by what the host says of itself (README, The run queue,
// Room by what the host reports). It replaces two guesses of the static check (fitsStatic): a fixed
// charge for a run whose CPU nobody knows, and a cap on runs set by hand. Three things take their place:
//
//   - The host's readings (signals): CPU pressure, load and memory. One that reaches its stop level
//     stops starts until the host has been under its lower resume level for resumeMinutes. CPU pressure
//     counts only in a minute in which the host's CPUs were busy (pressureCounts).
//   - What the runs going may yet add (dueCores): all of it for those that no reading shows yet, so that
//     runs that come together do not all pass on one, and later their mean, and for a few their p95.
//   - Between the two levels, starts go one at a time.
//
// The state of the levels is read from host_minutes each time, so a restart forgets nothing. While
// Limits.DynamicAdmission is off, the default, it decides nothing: admission_checks records what it
// would say.

import (
	"cmp"
	"fmt"
	"math"
	"slices"
)

const (
	// resumeMinutes is how many minutes in a row under its resume level end a signal's stop.
	resumeMinutes = 2
	// cpuPeaks is how many of the runs going are counted at all they are expected to use; the rest count
	// at their workflow's mean (dueCores). One test suite runs at a time on a host, so few are at their
	// most together. Replayed on several days' readings, three let more starts through before the host got
	// busy and held as many on a calm one, and five held more on a calm one.
	cpuPeaks = 4
	// minRunCores is the least a run whose workflow has no CPU history is expected to use.
	minRunCores = 1
	// noPressureLoad is the load per CPU that stops starts on a host that reports no CPU pressure
	// (macOS): past one, programs wait for a processor, which is what pressure would have said.
	noPressureLoad = 1.0
	// pressureCPUPct is the average CPU use of a minute, and pressureCPUPeakPct the busiest reading in it,
	// from either of which on its CPU pressure counts.
	pressureCPUPct     = 40
	pressureCPUPeakPct = 70
)

// signal is one reading of a host and its levels.
type signal struct {
	words        string                    // the reading in words, with a verb for its number
	says         func(recentMinute) string // instead of words, where they say more than the number that decides
	stop, resume float64
	read         func(recentMinute) *float64 // nil: no reading
	memory       bool                        // it holds every run; one of CPU lets measured-light runs pass, unless own
	own          bool                        // its level is an override of the host's
	load         bool                        // load per CPU, to which runs that just started add
}

// reading is a signal at the host's newest minute that has it.
type reading struct {
	signal
	now    float64 // what decides
	newest recentMinute
	closed bool
}

func (r reading) text() string {
	if r.says != nil {
		return r.says(r.newest)
	}
	return fmt.Sprintf(r.words, r.now) + " now"
}

// pressureCounts says whether m's CPU pressure tells of the room on its host: its CPUs were busy, on average or
// for a while. Programs also wait for a processor in a container at its own CPU limit, or pinned to a few CPUs,
// while the rest of the host is idle. Without both readings of the CPU use, pressure counts.
func (m recentMinute) pressureCounts() bool {
	return m.CPU == nil || m.CPUMax == nil || *m.CPU >= pressureCPUPct || *m.CPUMax >= pressureCPUPeakPct
}

// countedPressure is the CPU pressure that decides: m's own, or none at all (0) in a minute in which it does not
// count, which is so a calm one. nil: no reading.
func countedPressure(m recentMinute) *float64 {
	if m.CPUPressure == nil || m.pressureCounts() {
		return m.CPUPressure
	}
	calm := 0.0
	return &calm
}

// sayPressure is m's CPU pressure as measured, beside the CPU use by which it counts or does not.
func sayPressure(m recentMinute) string {
	if m.CPUPressure == nil {
		return "CPU pressure not read"
	}
	text := fmt.Sprintf("CPU pressure %.0f%% now", *m.CPUPressure)
	switch {
	case m.CPU != nil && m.CPUMax != nil:
		text += fmt.Sprintf(" with the CPUs %.0f%% busy, %.0f%% at their peak", *m.CPU, *m.CPUMax)
	case m.CPU != nil:
		text += fmt.Sprintf(" with the CPUs %.0f%% busy", *m.CPU)
	case m.CPUMax != nil:
		text += fmt.Sprintf(" with the CPUs %.0f%% busy at their peak", *m.CPUMax)
	}
	if !m.pressureCounts() {
		text += ", which counts as calm"
	}
	return text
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
		{says: sayPressure, stop: l.CPUPressureStop, resume: l.CPUPressureResume, read: countedPressure},
		{words: "memory %.0f%% used", stop: l.MemPct, resume: l.MemPct - 5, memory: true, read: func(m recentMinute) *float64 {
			if m.MemAvailable <= 0 && m.Pressure == nil {
				return nil
			}
			return share(float64(max(0, m.MemTotal-m.MemAvailable-m.BuildMem)), float64(m.MemTotal))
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
		r.now, r.newest, ok = *v, m, true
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
	c.roomLately = 0
	for _, m := range ms[max(len(ms)-roomMinutes, 0):] {
		c.roomLately = max(c.roomLately, m.MemAvailable)
	}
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
// come to with what its runs may yet add (dueCores); then the host's own signals.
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
	return c.signalled(k, alone)
}

// signalled is strained, whether or not a run is going.
func (c *capacity) signalled(k candidate, alone bool) string {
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
		now := s.text()
		if light && !s.memory && !s.own {
			if (s.closed || s.now >= s.resume) && c.lightStarting(k, alone) {
				return now + ", so " + lightInTurn
			}
			continue
		}
		if s.closed {
			return fmt.Sprintf("%s (starts stop at %s, and go on after %d minutes under %s)", now, s.level(s.stop), resumeMinutes, s.level(s.resume))
		}
		if starting && easing == "" && !s.memory && s.now >= s.resume {
			easing = fmt.Sprintf("%s, so runs start one at a time (from %s), and one has just started", now, s.level(s.resume))
		}
	}
	return easing
}

// light says whether workflow is measured light.
func (c *capacity) light(workflow string) bool {
	cpu, measured := c.cores[workflow]
	return measured && cpu.cores <= lightCores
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
	if cpu, ok := c.cores[workflow]; ok {
		return min(cpu.cores, maxRunShare*cpus)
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

// usualCores is what a run of workflow uses on average, as far as its history says: else expectedCores.
func (c *capacity) usualCores(workflow string) float64 {
	most := c.expectedCores(workflow)
	if cpu, ok := c.cores[workflow]; ok {
		return min(cpu.mean, most)
	}
	return most
}

// dueCores is what runs, which are going, may yet add to the newest minute, and how many of them may
// add any. One that no minute can show yet adds all it is expected to use. The others may be quiet now
// and build and test later, whatever their age, but not all at once: each adds its workflow's mean less
// what it uses now, and only the cpuPeaks whose p95 adds the most over that charge add their p95 less
// what they use now. Charging every run its p95 made the limit on CPU a cap on runs, on a host that
// was idle.
func (c *capacity) dueCores(runs []hostRun) (cores float64, n int) {
	type due struct{ usual, more float64 } // more: what its most adds to usual
	var going []due
	for _, r := range runs {
		most := c.expectedCores(r.Workflow)
		if r.Starting {
			cores += most
			n++
			continue
		}
		usual := max(c.usualCores(r.Workflow)-r.Cores, 0)
		going = append(going, due{usual, max(most-r.Cores, 0) - usual})
	}
	slices.SortFunc(going, func(a, b due) int { return cmp.Compare(b.more, a.more) })
	for i, d := range going {
		add := d.usual
		if i < cpuPeaks {
			add += d.more
		}
		if add > 0 {
			cores += add
			n++
		}
	}
	return cores, n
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
