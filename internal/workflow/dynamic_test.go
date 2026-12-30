package workflow

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

var dynamicAt = time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)

// calmMinutes are minutes of a host of 48 CPUs and 128 GiB, one per reading of CPU pressure (below 0:
// none), at 20% CPU with a peak of 75%, at which pressure counts, and a load of 0.25 per CPU, with 100 GiB free.
func calmMinutes(pressure ...float64) []recentMinute {
	var ms []recentMinute
	for i, p := range pressure {
		m := recentMinute{At: dynamicAt.Add(time.Duration(i) * time.Minute), MemTotal: 128 * testGiB, MemAvailable: 100 * testGiB,
			CPU: ptrFloat(20), CPUMax: ptrFloat(75), CPUs: 48, Load1: 12}
		if p >= 0 {
			m.CPUPressure, m.Pressure = ptrFloat(p), ptrFloat(0)
		}
		ms = append(ms, m)
	}
	return ms
}

// withCPU sets the CPU use of ms, on average and at its peak (below 0: no reading).
func withCPU(ms []recentMinute, avg, peak float64) []recentMinute {
	reading := func(v float64) *float64 {
		if v < 0 {
			return nil
		}
		return ptrFloat(v)
	}
	for i := range ms {
		ms[i].CPU, ms[i].CPUMax = reading(avg), reading(peak)
	}
	return ms
}

// idleMinutes are calmMinutes whose CPUs are mostly idle, so that their pressure does not count.
func idleMinutes(pressure ...float64) []recentMinute {
	return withCPU(calmMinutes(pressure...), 17, 22)
}

// busyMinutes are calmMinutes whose CPUs are busy, though under the limits of CPU and load.
func busyMinutes(pressure ...float64) []recentMinute {
	return withCPU(calmMinutes(pressure...), 60, 90)
}

// inTurn are ms one after the other, a minute apart.
func inTurn(ms ...[]recentMinute) (all []recentMinute) {
	for _, m := range ms {
		all = append(all, m...)
	}
	for i := range all {
		all[i].At = dynamicAt.Add(time.Duration(i) * time.Minute)
	}
	return all
}

// dynamicHost is a host at the last of ms, with one run long going and the dynamic check on.
func dynamicHost(ov *HostAdmissionOverride, ms []recentMinute) capacity {
	base := DefaultLimits()
	base.DynamicAdmission = true
	limits, flags := applyHostOverride(base, ov)
	last := ms[len(ms)-1]
	c := capacity{host: "host-1", limits: limits, overrides: flags, diskFree: ptrInt64(100 * testGiB), cores: map[string]workflowCPU{"build": {cores: 2.5, mean: 1}, "small-job": {cores: 0.2, mean: 0.1}},
		m:    minute{At: last.At, CPUs: last.CPUs, CPU: last.CPU, Load1: last.Load1, MemTotal: last.MemTotal, MemMin: last.MemAvailable, Complete: true},
		runs: []hostRun{{ID: "going", Workflow: "build", Active: true, Estimate: 3 * testGiB, Resident: testGiB, Cores: 2}}}
	c.judge(ms)
	return c
}

func decide(c capacity, k candidate) string {
	why, _ := c.fitsDecision(k, false)
	return why
}

func TestCPUPressureStopsStartsUntilTheHostIsCalmAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		pressure []float64
		want     string // in why it waits; "" for a start
	}{
		{"calm", []float64{2, 3, 2}, ""},
		{"between the levels, never stopped", []float64{20, 24, 24}, ""},
		{"climbs to the stop level", []float64{2, 3, 25}, "CPU pressure 25% now with the CPUs 20% busy, 75% at their peak (starts stop at 25%, and go on after 2 minutes under 15%)"},
		{"back under the stop level only", []float64{40, 24, 20}, "CPU pressure 20% now"},
		{"one calm minute", []float64{40, 20, 10}, "CPU pressure 10% now"},
		{"calm minutes apart", []float64{40, 10, 16, 10}, "CPU pressure 10% now"},
		{"two calm minutes", []float64{40, 20, 10, 14}, ""},
		{"two calm minutes, then between the levels", []float64{40, 10, 10, 24}, ""},
		{"up and down across the stop level", []float64{26, 24, 26, 24, 26, 24}, "CPU pressure 24% now"},
	} {
		why := decide(dynamicHost(nil, calmMinutes(tc.pressure...)), heavyRun)
		if tc.want == "" && why != "" || !strings.Contains(why, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, why, tc.want)
		}
	}
}

// Load and memory stop and go on at levels of their own too.
func TestLoadAndMemoryAlsoStopStartsUntilTheyFallWell(t *testing.T) {
	t.Parallel()
	load := func(per ...float64) []recentMinute {
		ms := calmMinutes(make([]float64, len(per))...)
		for i, v := range per {
			ms[i].Load1 = v * 48
		}
		return ms
	}
	memory := func(used ...float64) []recentMinute {
		ms := calmMinutes(make([]float64, len(used))...)
		for i, v := range used {
			ms[i].MemAvailable = gib(128 * (1 - v/100))
		}
		return ms
	}
	for _, tc := range []struct {
		name string
		ms   []recentMinute
		want string
	}{
		{"load falls to between the levels", load(1.6, 1.3, 1.3), "load 1.30 per CPU now (starts stop at 1.50, and go on after 2 minutes under 1.20)"},
		{"load falls under the lower", load(1.6, 1.1, 1.1), ""},
		{"memory falls to between the levels", memory(82, 76, 76), "memory 76% used now (starts stop at 80%"},
		{"memory falls under the lower", memory(82, 70, 70), ""},
	} {
		why := decide(dynamicHost(nil, tc.ms), heavyRun)
		if tc.want == "" && why != "" || !strings.Contains(why, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, why, tc.want)
		}
	}
	swap := calmMinutes(1, 1, 1)
	swap[1].SwapUsed, swap[2].SwapUsed = 12*testGiB, 24*testGiB
	if why := decide(dynamicHost(nil, swap), heavyRun); !strings.Contains(why, "swap has grown fast") {
		t.Errorf("swap grows by 12 GiB a minute: %q", why)
	}
}

// Runs that ask within one minute are all judged by the same reading, which shows none of them.
func TestABurstDoesNotPassOnOneReading(t *testing.T) {
	t.Parallel()
	c := dynamicHost(nil, calmMinutes(1, 1, 1))
	burst := func(c *capacity) (n int) {
		for range 60 {
			k := heavyRun
			if decide(*c, k) != "" {
				return n
			}
			c.runs = append(c.runs, hostRun{ID: string(rune('A' + len(c.runs))), Workflow: k.Workflow, Active: true, Starting: true, Reserving: true, Estimate: k.Memory})
			n++
		}
		return n
	}
	// 20% busy, and 2.5 of 48 CPUs each: twelve come to 82.5%, one more would pass 85%.
	if n := burst(&c); n != 12 {
		t.Fatalf("%d runs started on one reading, want 12", n)
	}
	// Later minutes show them, but hardly at work: the mean of their workflow still counts for each, however
	// long ago they started, and its p95 for the four where that adds the most.
	later := c
	later.runs = append([]hostRun(nil), c.runs...)
	later.m.At = c.m.At.Add(2 * time.Hour)
	for i := 1; i < len(later.runs); i++ {
		later.runs[i].Starting, later.runs[i].Reserving, later.runs[i].Cores = false, false, 0.5
	}
	quiet := later
	quiet.runs = append([]hostRun(nil), later.runs...)
	// Up to 85% there is room for 31.2 cores. Twelve quiet ones take 12 x 0.5 and 4 x 1.5 of it, which leaves
	// 19.2, or seven of 2.5; six take 9 and leave 22.2, or eight.
	if n := burst(&quiet); n != 7 {
		t.Errorf("%d more started beside twelve quiet ones, want 7", n)
	}
	ended := later
	ended.runs = append([]hostRun(nil), later.runs[:7]...)
	if n := burst(&ended); n != 8 {
		t.Errorf("%d more started once six of them ended, want 8", n)
	}
}

// quietMinutes are minutes of a host of 24 CPUs at 8%, 12% at its peak, and a load of 0.1 per CPU, its CPU
// pressure as given.
func quietMinutes(pressure ...float64) []recentMinute {
	ms := withCPU(calmMinutes(pressure...), 8, 12)
	for i := range ms {
		ms[i].CPUs, ms[i].Load1 = 24, 2.4
	}
	return ms
}

// quietHost is a host at the last of quietMinutes, with n runs of "build" going that use next to nothing now.
func quietHost(n int, pressure ...float64) capacity {
	c := dynamicHost(nil, quietMinutes(pressure...))
	c.runs = nil
	for i := range n {
		c.runs = append(c.runs, hostRun{ID: fmt.Sprint("quiet-", i), Workflow: "build", Active: true, Estimate: testGiB, Resident: testGiB, Cores: 0.1})
	}
	return c
}

// Quiet runs do not all come to their most at once, so an idle host takes another: neither its CPU limit nor
// its load limit is a cap on how many runs it has.
func TestQuietRunsLeaveAnIdleHostRoom(t *testing.T) {
	t.Parallel()
	for _, n := range []int{8, 10} {
		if why := decide(quietHost(n, 1, 1), heavyRun); why != "" {
			t.Errorf("beside %d quiet runs: %s", n, why)
		}
	}
	load := quietHost(24, 1, 1)
	load.limits.CPUPct = 0
	if why := decide(load, heavyRun); why != "" {
		t.Errorf("with no limit on CPU, 24 quiet runs reach the one on load: %s", why)
	}
	// The host is not idle: what they use counts, and so does what they may yet add.
	busy := quietHost(8, 10, 10)
	busy.m.CPU = ptrFloat(50)
	if why := decide(busy, heavyRun); !strings.Contains(why, "8 runs not yet at what they use and this one (queues at 85%)") {
		t.Errorf("at 50%% CPU: %q", why)
	}
}

func TestRunsThatStartTogetherOnAnIdleHostDoNotAllPass(t *testing.T) {
	t.Parallel()
	c := quietHost(0, 1, 1)
	started := 0
	for i := range 10 {
		if decide(c, heavyRun) == "" {
			started++
			c.runs = append(c.runs, hostRun{ID: fmt.Sprint("new-", i), Workflow: "build", Active: true, Starting: true, Reserving: true, Estimate: testGiB})
		}
	}
	// 8% of 24 CPUs, and 2.5 for each: seven come to 81%, one more would pass 85%.
	if started != 7 {
		t.Errorf("%d of ten started on one reading, want 7", started)
	}
}

// Pressure on a host whose CPUs are idle holds nothing. The same with a busy spell, which the average hides, does.
func TestCPUPressureHoldsAnIdleLookingHostOnlyIfItsCPUsWereBusy(t *testing.T) {
	t.Parallel()
	c := quietHost(8, 1, 25)
	if why := decide(c, heavyRun); why != "" {
		t.Errorf("at 25%% CPU pressure with idle CPUs: %s", why)
	}
	c.judge(withCPU(quietMinutes(1, 25), 8, 75))
	if why := decide(c, heavyRun); !strings.Contains(why, "CPU pressure 25% now with the CPUs 8% busy, 75% at their peak (starts stop at 25%") {
		t.Errorf("at 25%% CPU pressure with a busy spell: %q", why)
	}
}

// Programs in a container at its own CPU limit wait while the host's CPUs are idle: pressure that says nothing
// of the room for another run.
func TestPressureWithIdleCPUsLetsARunStart(t *testing.T) {
	t.Parallel()
	c := dynamicHost(nil, idleMinutes(70, 70, 70))
	if why := decide(c, heavyRun); why != "" {
		t.Errorf("70%% pressure at 17%% CPU: %s", why)
	}
	a := c.check(heavyRun, "", checkAdmitted)
	if !a.DynamicAdmits || a.Basis != basisPressure || a.CPUPressure == nil || *a.CPUPressure != 70 {
		t.Errorf("recorded %+v, want a start, with the pressure as measured", a)
	}
	calm := dynamicHost(nil, idleMinutes(0, 0, 0))
	if want := calm.score(heavyRun); a.Score == nil || *a.Score != want || want == 0 {
		t.Errorf("recorded %+v, want a score of %d, as without pressure", a, want)
	}
	for _, p := range []float64{26, 70} {
		why := decide(dynamicHost(nil, busyMinutes(5, p)), heavyRun)
		if want := fmt.Sprintf("CPU pressure %.0f%% now with the CPUs 60%% busy, 90%% at their peak (starts stop at 25%%", p); !strings.Contains(why, want) {
			t.Errorf("busy CPUs: %q, want %q", why, want)
		}
	}
}

func TestPressureCountsFromALevelOfCPUUse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		avg, peak float64
		counts    bool
	}{
		{0, 0, false},
		{39.9, 60, false},
		{40, 60, true},
		{20, 69.9, false},
		{20, 70, true},
		{39.9, 69.9, false},
		{40, 70, true},
	} {
		why := decide(dynamicHost(nil, withCPU(calmMinutes(5, 70), tc.avg, tc.peak)), heavyRun)
		if tc.counts != strings.Contains(why, "CPU pressure 70% now") || !tc.counts && why != "" {
			t.Errorf("CPU %.1f%%, peak %.1f%%: %q, want it to count: %v", tc.avg, tc.peak, why, tc.counts)
		}
	}
}

// Two calm minutes in a row end a stop, and one whose pressure does not count is calm.
func TestMinutesWithIdleCPUsEndAStopLikeCalmOnes(t *testing.T) {
	t.Parallel()
	const calmNow = "CPU pressure 70% now with the CPUs 17% busy, 22% at their peak, which counts as calm (starts stop at 25%, and go on after 2 minutes under 15%)"
	for _, tc := range []struct {
		name string
		ms   []recentMinute
		want string // in why it waits; "" for a start
	}{
		{"one", inTurn(busyMinutes(70), idleMinutes(70)), calmNow},
		{"two", inTurn(busyMinutes(70), idleMinutes(70, 70)), ""},
		{"two between the levels", inTurn(busyMinutes(70), idleMinutes(20, 20)), ""},
		{"one, and a calm one with busy CPUs", inTurn(busyMinutes(70), idleMinutes(70), busyMinutes(10)), ""},
		{"one between two that count", inTurn(busyMinutes(70), idleMinutes(70), busyMinutes(70)), "CPU pressure 70% now with the CPUs 60% busy"},
		{"one, then between the levels", inTurn(busyMinutes(70), idleMinutes(70), busyMinutes(20)), "CPU pressure 20% now with the CPUs 60% busy"},
		{"two, but not in a row", inTurn(busyMinutes(70), idleMinutes(70), busyMinutes(20), idleMinutes(70)), calmNow},
		{"busy CPUs, one calm minute", busyMinutes(70, 10), "CPU pressure 10% now with the CPUs 60% busy"},
		{"busy CPUs, two calm minutes", busyMinutes(70, 10, 10), ""},
	} {
		why := decide(dynamicHost(nil, tc.ms), heavyRun)
		if tc.want == "" && why != "" || !strings.Contains(why, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, why, tc.want)
		}
		if strings.Contains(why, "pressure 0%") {
			t.Errorf("%s: names a pressure nobody measured: %q", tc.name, why)
		}
	}
}

// Without both readings of its CPU use, a minute's pressure decides alone.
func TestPressureAloneDecidesWithoutAReadingOfCPUUse(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		avg, peak float64
		says      string
	}{
		"no average": {-1, 22, "CPU pressure 70% now with the CPUs 22% busy at their peak (starts stop at 25%"},
		"no peak":    {17, -1, "CPU pressure 70% now with the CPUs 17% busy (starts stop at 25%"},
		"neither":    {-1, -1, "CPU pressure 70% now (starts stop at 25%"},
	} {
		pressed := func() []recentMinute { return withCPU(calmMinutes(70), tc.avg, tc.peak) }
		if why := decide(dynamicHost(nil, inTurn(pressed(), idleMinutes(5))), heavyRun); !strings.Contains(why, "CPU pressure 5% now") {
			t.Errorf("%s: a stop did not begin: %q", name, why)
		}
		if why := decide(dynamicHost(nil, inTurn(busyMinutes(70), pressed(), idleMinutes(5))), heavyRun); !strings.Contains(why, "CPU pressure 5% now") {
			t.Errorf("%s: it counted as calm: %q", name, why)
		}
		// By strained, for without its average the newest minute leaves the decision to the static check.
		c := dynamicHost(nil, pressed())
		if why := c.strained(heavyRun, false); !strings.Contains(why, tc.says) {
			t.Errorf("%s: %q, want %q", name, why, tc.says)
		}
	}
}

func TestAMinuteWithoutPressureIsJudgedAsBefore(t *testing.T) {
	t.Parallel()
	// A host that never reports it: a busy spell is no stop.
	c := dynamicHost(nil, withCPU(calmMinutes(-1, -1), 20, 100))
	if why := decide(c, heavyRun); why != "" || c.basis() != basisNoPressure {
		t.Errorf("judged by %q: %s", c.basis(), why)
	}
	// One that did: the newest minute lacks it, whatever its CPUs did.
	c = dynamicHost(nil, inTurn(busyMinutes(70), idleMinutes(-1)))
	if c.basis() != basisNone || c.decidedBy() != decidedStatic {
		t.Errorf("judged by %q, decided by %q", c.basis(), c.decidedBy())
	}
	// A minute without it in between is not a calm one.
	if why := decide(dynamicHost(nil, inTurn(busyMinutes(70), idleMinutes(-1), busyMinutes(10))), heavyRun); !strings.Contains(why, "CPU pressure 10% now") {
		t.Errorf("a minute without pressure helped to end a stop: %q", why)
	}
}

func TestOtherStopsHoldWhenPressureDoesNotCount(t *testing.T) {
	t.Parallel()
	for want, change := range map[string]func(*recentMinute){
		"memory 82% used now (starts stop at 80%":    func(m *recentMinute) { m.MemAvailable = gib(128 * 0.18) },
		"load 1.60 per CPU now (starts stop at 1.50": func(m *recentMinute) { m.Load1 = 48 * 1.6 },
		"short of memory": func(m *recentMinute) { m.Pressure, m.MemAvailable = ptrFloat(50), gib(128*0.24) },
	} {
		ms := idleMinutes(70, 70, 70)
		for i := range ms {
			change(&ms[i])
		}
		if why := decide(dynamicHost(nil, ms), heavyRun); !strings.Contains(why, want) || strings.Contains(why, "CPU pressure") {
			t.Errorf("%q, want %q alone", why, want)
		}
	}
}

// Runs start one at a time from the resume level only on pressure that counts.
func TestRunsStartTogetherWhenPressureDoesNotCount(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ms   []recentMinute
		want string
	}{
		"between the levels, idle CPUs": {idleMinutes(18, 18), ""},
		"past the stop, idle CPUs":      {idleMinutes(70, 70), ""},
		"between the levels, busy CPUs": {busyMinutes(18, 18), "CPU pressure 18% now with the CPUs 60% busy, 90% at their peak, so runs start one at a time (from 15%), and one has just started"},
	} {
		c := dynamicHost(nil, tc.ms)
		c.runs = append(c.runs, hostRun{ID: "new", Workflow: "build", Active: true, Starting: true, Reserving: true, Estimate: testGiB})
		if why := decide(c, heavyRun); tc.want == "" && why != "" || !strings.Contains(why, tc.want) {
			t.Errorf("%s: %q, want %q", name, why, tc.want)
		}
		c.runs = append(c.runs, hostRun{ID: "light", Workflow: "small-job", Active: true, Starting: true, Reserving: true, Estimate: testGiB / 4})
		if why := decide(c, measuredRun); (why == "") != (tc.want == "") {
			t.Errorf("%s: a second light run: %q", name, why)
		}
	}
}

// A starting run is charged all its workflow is expected to use, one that goes on its workflow's mean, and the
// four whose p95 adds the most over that their p95; each less what it uses now.
func TestWhatTheRunsGoingMayYetAdd(t *testing.T) {
	t.Parallel()
	going := func(using ...float64) (runs []hostRun) {
		for i, v := range using {
			runs = append(runs, hostRun{ID: fmt.Sprint("r", i), Workflow: "build", Active: true, Cores: v})
		}
		return runs
	}
	starting := hostRun{ID: "s", Workflow: "build", Active: true, Starting: true, Cores: 1}
	for name, tc := range map[string]struct {
		runs  []hostRun
		cores float64 // beside the 2.5 of the run that asks
		count int
	}{
		"none":                           {nil, 0, 0},
		"one starting":                   {[]hostRun{starting}, 2.5, 1},
		"up to four, all of it":          {going(0, 1, 2, 2.4), 2.5 + 1.5 + 0.5 + 0.1, 4},
		"past its most":                  {going(9), 0, 0},
		"the rest, the mean":             {going(0, 0, 0, 0, 0, 0.5), 4*2.5 + 1 + 0.5, 6},
		"the largest come first":         {going(2, 0.5, 0, 0, 0, 0), 4*2.5 + 0.5, 5},
		"one starting is none of four":   {append(going(0, 0, 0, 0, 0), starting), 2.5 + 4*2.5 + 1, 6},
		"no history: the host's average": {[]hostRun{{ID: "u", Workflow: "unknown", Active: true, Cores: 1}, {ID: "v", Workflow: "unknown", Active: true, Cores: 3}}, 1, 1},
		"waiting ones are not going":     {[]hostRun{{ID: "w", Workflow: "build", Waiting: true}}, 0, 0},
	} {
		c := quietHost(0, 1)
		c.runs = tc.runs
		p := c.asDynamic().project(heavyRun, false)
		want := (tc.cores + 2.5) / 24
		if math.Abs(p.load-want) > 1e-9 || math.Abs(p.cpu-100*want) > 1e-9 || p.started != tc.count {
			t.Errorf("%s: charged %.3f cores for %d runs, want %.3f for %d", name, p.load*24-2.5, p.started, tc.cores, tc.count)
		}
	}
}

// Measured-light runs pass the CPU and load levels of a busy host, but not all on one reading: there
// one starts at a time. On a calm host they start together until the limits are reached.
func TestABurstOfLightRunsDoesNotPassOnOneReading(t *testing.T) {
	t.Parallel()
	burst := func(c *capacity) (n int, why string) {
		for range 200 {
			k := candidate{ID: "k", Memory: testGiB / 4, Workflow: "small-job"}
			if why = decide(*c, k); why != "" {
				return n, why
			}
			c.runs = append(c.runs, hostRun{ID: fmt.Sprint("light-", n), Workflow: k.Workflow, Active: true, Starting: true, Reserving: true, Estimate: k.Memory})
			n++
		}
		return n, ""
	}
	busy := func(change func(*recentMinute)) []recentMinute {
		ms := calmMinutes(1, 1)
		for i := range ms {
			change(&ms[i])
		}
		return ms
	}
	for name, tc := range map[string]struct {
		ms   []recentMinute
		want int
		why  string
	}{
		"CPU pressure at its stop":    {calmMinutes(60, 60), 1, "CPU pressure 60% now"},
		"CPU pressure between levels": {calmMinutes(18, 18), 1, "CPU pressure 18% now"},
		"load at its stop":            {busy(func(m *recentMinute) { m.Load1 = 48 * 2 }), 1, "load"},
		"CPU past its limit":          {busy(func(m *recentMinute) { m.CPU = ptrFloat(95) }), 1, "limits on CPU"},
		// 20% busy, and 0.2 of 48 CPUs each beside the 0.5 the run going may yet use: up to the limit
		// of 85%.
		"calm": {calmMinutes(1, 1), 153, "limits on CPU"},
	} {
		c := dynamicHost(nil, tc.ms)
		n, why := burst(&c)
		if n != tc.want || !strings.Contains(why, tc.why) || !strings.Contains(why, "measured-light runs start one at a time") {
			t.Errorf("%s: %d started on one reading, want %d; the next waits because %q", name, n, tc.want, why)
		}
		for i := 1; i < len(c.runs); i++ {
			c.runs[i].Starting, c.runs[i].Reserving = false, false
		}
		if why := decide(c, measuredRun); why != "" {
			t.Errorf("%s: a minute shows them, and the next still waits: %s", name, why)
		}
	}
	// Another kind of run that is starting does not hold a light one.
	c := dynamicHost(nil, calmMinutes(60, 60))
	c.runs = append(c.runs, hostRun{ID: "build", Workflow: "build", Active: true, Starting: true, Estimate: testGiB})
	if why := decide(c, measuredRun); why != "" {
		t.Errorf("beside a build that is starting: %s", why)
	}
	// Switched off, nothing holds them, as before.
	c = dynamicHost(nil, calmMinutes(60, 60))
	c.limits.DynamicAdmission = false
	if n, why := burst(&c); n != 200 {
		t.Errorf("switched off, %d started, and the next waits: %s", n, why)
	}
}

// Between the levels one run starts, and the next once a minute shows it.
func TestBetweenTheLevelsRunsStartOneAtATime(t *testing.T) {
	t.Parallel()
	c := dynamicHost(nil, calmMinutes(5, 18))
	if why := decide(c, heavyRun); why != "" {
		t.Fatalf("the first waits: %s", why)
	}
	c.runs = append(c.runs, hostRun{ID: "new", Workflow: "build", Active: true, Starting: true, Reserving: true, Estimate: testGiB})
	if why := decide(c, heavyRun); !strings.Contains(why, "CPU pressure 18% now with the CPUs 20% busy, 75% at their peak, so runs start one at a time (from 15%), and one has just started") {
		t.Errorf("a second beside one no minute shows: %q", why)
	}
	c.runs[1].Starting, c.runs[1].Reserving = false, false
	if why := decide(c, heavyRun); why != "" {
		t.Errorf("a minute shows the one before it and it still waits: %s", why)
	}
}

func TestWhoPassesAStoppedHost(t *testing.T) {
	t.Parallel()
	c := dynamicHost(nil, calmMinutes(60, 60))
	if why := decide(c, measuredRun); why != "" {
		t.Errorf("a measured-light run waits for CPU: %s", why)
	}
	if why := decide(c, finderRun); why == "" {
		t.Error("a finder, whose build may follow, starts")
	}
	c.runs[0].Waiting, c.runs[0].Active = true, false
	if why := decide(c, heavyRun); why != "" {
		t.Errorf("no run is going to end and make room, and it waits for ever: %s", why)
	}
	c.short = true
	c.runs[0].Waiting, c.runs[0].Active = false, true
	if why := decide(c, measuredRun); !strings.Contains(why, "short of memory") {
		t.Errorf("a measured-light run on a host short of memory: %q", why)
	}
}

// A run nobody knows is counted as what the runs going on the host use, not as a tenth of it.
func TestAnUnknownRunIsChargedWhatTheHostsRunsUse(t *testing.T) {
	t.Parallel()
	c := dynamicHost(nil, calmMinutes(1))
	d := c.asDynamic()
	for _, tc := range []struct {
		using float64
		want  float64
	}{{3, 3}, {0.1, minRunCores}, {40, maxRunShare * 48}, {0, 4.8}} {
		d.runs = []hostRun{{ID: "a", Active: true, Cores: tc.using}, {ID: "new", Active: true, Starting: true, Cores: 30}}
		if got := d.expectedCores("unknown"); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("beside a run using %.1f cores: %.2f, want %.2f", tc.using, got, tc.want)
		}
	}
	if got := d.expectedCores("build"); got != 2.5 {
		t.Errorf("a measured workflow = %.2f, want its own 2.5", got)
	}
}

// Without a reading to judge by, the static check's answer stands, whatever the host said before.
func TestWithoutAFreshReadingTheStaticCheckDecides(t *testing.T) {
	t.Parallel()
	pressed := calmMinutes(60, 60, 60)
	for name, change := range map[string]func(*capacity){
		"never measured":              func(c *capacity) { c.open, c.m = true, minute{} },
		"old":                         func(c *capacity) { c.hold = "waiting for a fresh measurement from host-1" },
		"no CPU reading":              func(c *capacity) { c.m.CPU = nil },
		"no CPU count":                func(c *capacity) { c.m.CPUs = 0 },
		"no memory reading":           func(c *capacity) { c.m.MemTotal = 0 },
		"its newest has no pressure":  func(c *capacity) { c.judge(append(pressed[:2:2], calmMinutes(1, 1, -1)[2])) },
		"no pressure, on a full host": func(c *capacity) { c.pressureUnread, c.m.CPU = true, ptrFloat(97) },
	} {
		c := dynamicHost(nil, pressed)
		change(&c)
		if got := c.decidedBy(); got != decidedStatic {
			t.Errorf("%s: decided by the %s check", name, got)
		}
		wantWhy, wantAdmit := c.fitsStatic(heavyRun, false)
		if why, admit := c.fitsDecision(heavyRun, false); why != wantWhy || admit != wantAdmit {
			t.Errorf("%s: %q, %q, want the static check's %q, %q", name, why, admit, wantWhy, wantAdmit)
		}
		a := c.check(heavyRun, "", checkWaited)
		if a.Basis != basisNone || a.Score != nil || a.DynamicAdmits != a.StaticAdmits || a.DynamicReason != a.StaticReason {
			t.Errorf("%s: recorded %+v", name, a)
		}
	}
}

// macOS reports no CPU pressure: its CPU use, and a load of one per CPU, stop starts there.
func TestAHostWithoutPressureIsJudgedByItsCPULoadAndMemory(t *testing.T) {
	t.Parallel()
	mac := func(cpu, load, free float64) []recentMinute {
		ms := calmMinutes(-1, -1, -1)
		for i := range ms {
			ms[i].CPUs, ms[i].CPU, ms[i].Load1 = 8, ptrFloat(cpu), load*8
			ms[i].MemTotal, ms[i].MemAvailable = 16*testGiB, gib(free)
		}
		return ms
	}
	k := candidate{ID: "k", Memory: testGiB, Workflow: "build"}
	for _, tc := range []struct {
		name string
		ms   []recentMinute
		want string
	}{
		{"calm", mac(20, 0.3, 10), ""},
		{"load of one per CPU", mac(40, 1.05, 10), "load 1.05 per CPU now (starts stop at 1.00"},
		{"busy", mac(88, 0.9, 10), "CPU 88% busy now (starts stop at 85%, and go on after 2 minutes under 75%)"},
		{"little memory", mac(20, 0.3, 2), "memory 88% used now (starts stop at 80%"},
	} {
		c := dynamicHost(nil, tc.ms)
		c.runs[0].Resident = 2 * testGiB
		if c.basis() != basisNoPressure || c.decidedBy() != decidedDynamic {
			t.Errorf("%s: judged by %q, decided by %q", tc.name, c.basis(), c.decidedBy())
		}
		why := decide(c, k)
		if tc.want == "" && why != "" || !strings.Contains(why, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, why, tc.want)
		}
	}
	// The same load is no reason on a host whose CPU pressure is low.
	linux := calmMinutes(1, 1)
	linux[0].Load1, linux[1].Load1 = 48*1.05, 48*1.05
	if why := decide(dynamicHost(nil, linux), heavyRun); why != "" {
		t.Errorf("load 1.05 without pressure: %s", why)
	}
	// Its floors and cap, set by hand, hold as before.
	c := dynamicHost(&HostAdmissionOverride{MaxConcurrentRuns: ptrInt(2), ReservedMemoryBytes: ptrInt64(4 * testGiB)}, mac(20, 0.3, 10))
	if why := decide(c, k); why != "" {
		t.Errorf("one of two going: %s", why)
	}
	c.runs = append(c.runs, hostRun{ID: "b", Active: true, Estimate: testGiB, Resident: testGiB})
	if why := decide(c, k); !strings.Contains(why, "concurrency 2 of 2 active runs (host override)") {
		t.Errorf("two of two going: %q", why)
	}
	c = dynamicHost(&HostAdmissionOverride{ReservedMemoryBytes: ptrInt64(4 * testGiB)}, mac(20, 0.3, 4.5))
	if why := decide(c, k); !strings.Contains(why, "host override reserves 4.0 GiB") {
		t.Errorf("into the memory the host keeps: %q", why)
	}
}

// A cap set by hand decides until it is removed, both ways, with the switch on.
func TestAHostsCapWinsOverTheDynamicCheck(t *testing.T) {
	t.Parallel()
	ov := &HostAdmissionOverride{MaxConcurrentRuns: ptrInt(4)}
	pressed, calm := dynamicHost(ov, calmMinutes(60, 60)), dynamicHost(ov, calmMinutes(1, 1))
	for i := range 3 {
		calm.runs = append(calm.runs, hostRun{ID: string(rune('a' + i)), Active: true, Estimate: testGiB, Resident: testGiB})
	}
	if why := decide(pressed, heavyRun); why != "" {
		t.Errorf("one of four going, and the dynamic check holds it: %s", why)
	}
	if why := decide(calm, heavyRun); !strings.Contains(why, "concurrency 4 of 4 active runs (host override)") {
		t.Errorf("four of four going on a calm host: %q", why)
	}
	for name, tc := range map[string]struct {
		c               capacity
		static, dynamic bool
	}{"pressed": {pressed, true, false}, "calm": {calm, false, true}} {
		a := tc.c.check(heavyRun, "", checkWaited)
		if a.DecidedBy != decidedCap || a.StaticAdmits != tc.static || a.DynamicAdmits != tc.dynamic || a.MaxRuns == nil || *a.MaxRuns != 4 {
			t.Errorf("%s: recorded %+v", name, a)
		}
	}
	none := dynamicHost(&HostAdmissionOverride{MaxConcurrentRuns: ptrInt(0)}, calmMinutes(60, 60))
	if none.decidedBy() != decidedDynamic {
		t.Error("a cap of 0, which is none, keeps the dynamic check out")
	}
}

// With the switch off every answer is the static check's, whatever the host's signals say.
func TestSwitchedOffTheStaticCheckDecidesEverything(t *testing.T) {
	t.Parallel()
	for _, cpu := range []float64{10, 70, 84, 97} {
		for _, free := range []float64{100, 30, 20, 4} {
			for _, pressure := range []float64{-1, 1, 20, 80} {
				ms := calmMinutes(pressure, pressure, pressure)
				for i := range ms {
					ms[i].CPU, ms[i].MemAvailable = ptrFloat(cpu), gib(free)
				}
				c := dynamicHost(nil, ms)
				c.limits.DynamicAdmission = false
				c.runs = append(c.runs, hostRun{ID: "new", Workflow: "unknown", Active: true, Starting: true, Reserving: true, Estimate: 6 * testGiB})
				bare := c // as it was before there were signals
				bare.signals, bare.pressure, bare.pressureUnread, bare.swapGrowth, bare.cpuPressure = nil, false, false, 0, nil
				for _, k := range []candidate{heavyRun, scheduledRun, finderRun, measuredRun, {ID: "u", Memory: testGiB, Workflow: "unknown"}} {
					for _, alone := range []bool{false, true} {
						wantWhy, wantAdmit := bare.fitsStatic(k, alone)
						if why, admit := c.fitsDecision(k, alone); why != wantWhy || admit != wantAdmit {
							t.Errorf("CPU %.0f, %.0f GiB free, pressure %.0f: %q, %q, want %q, %q", cpu, free, pressure, why, admit, wantWhy, wantAdmit)
						}
					}
				}
			}
		}
	}
}

func TestTheScoreIsTheTightestOfWhatTheHostReports(t *testing.T) {
	t.Parallel()
	score := func(change func(*recentMinute)) int {
		ms := calmMinutes(1, 1)
		for i := range ms {
			change(&ms[i])
		}
		c := dynamicHost(nil, ms)
		return c.score(heavyRun)
	}
	calm := score(func(*recentMinute) {})
	if calm < 60 || calm > 75 { // 25% CPU of 85
		t.Errorf("a calm host scores %d", calm)
	}
	for name, change := range map[string]func(*recentMinute){
		"CPU":          func(m *recentMinute) { m.CPU = ptrFloat(60) },
		"CPU pressure": func(m *recentMinute) { m.CPUPressure = ptrFloat(20) },
		"load":         func(m *recentMinute) { m.Load1 = 48 * 1.2 },
		"memory":       func(m *recentMinute) { m.MemAvailable = 40 * testGiB },
	} {
		if got := score(change); got >= 40 || got <= 0 {
			t.Errorf("high %s scores %d, a calm host %d", name, got, calm)
		}
	}
	if got := score(func(m *recentMinute) { m.CPUPressure = ptrFloat(30) }); got != 0 {
		t.Errorf("a stopped host scores %d", got)
	}
}
