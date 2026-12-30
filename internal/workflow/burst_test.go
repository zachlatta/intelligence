package workflow

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const testGiB = int64(1 << 30)

// checkedLimits are the default ones with the checks of heavy starts on.
func checkedLimits() Limits {
	l := DefaultLimits()
	l.HeavyStartChecks = true
	return l
}

func gib(v float64) int64 { return int64(v * float64(testGiB)) }

// starts runs k through the queue's decision on c and says why it waits, if it does.
func starts(c capacity, k candidate) string {
	c.host = "host-1"
	return c.fits(k, false)
}

var (
	heavyRun     = candidate{ID: "k", Memory: 3 * testGiB, Workflow: "build"}
	scheduledRun = candidate{ID: "k", Memory: 3 * testGiB, Workflow: "build", Scheduled: true}
	finderRun    = candidate{ID: "k", Memory: finderMemory, Workflow: "build"}
	measuredRun  = candidate{ID: "k", Memory: 3 * testGiB, Workflow: "small-job"}
	notHeavy     = map[string]candidate{"scheduled": scheduledRun, "light": finderRun, "measured light": measuredRun}
	jobCores     = map[string]workflowCPU{"small-job": {cores: 0.2}}
)

func TestTheTwoLargestPeaksCountUntilTheirRunsEnd(t *testing.T) {
	t.Parallel()
	// 24 GiB with 14 used. Long started, each of the three may still grow by 4 GiB.
	c := capacity{limits: checkedLimits(), cores: jobCores, m: minute{MemTotal: 24 * testGiB, MemMin: 10 * testGiB}}
	for _, id := range []string{"a", "b", "c"} {
		c.runs = append(c.runs, hostRun{ID: id, Active: true, Estimate: 5 * testGiB, Resident: testGiB})
	}
	if why := starts(c, heavyRun); !strings.Contains(why, "should its peak meet the 2 largest to come of the runs going") {
		t.Errorf("14 GiB used, 3 for its peak and 8 for two more, of 24: %q", why)
	}
	for name, k := range notHeavy {
		if why := starts(c, k); why != "" {
			t.Errorf("a %s run waits for the second peak: %s", name, why)
		}
	}
	c.runs = c.runs[:1] // the others ended
	if why := starts(c, heavyRun); why != "" {
		t.Errorf("one peak to come and it still waits: %s", why)
	}
	c.runs = append(c.runs, hostRun{ID: "b", Active: true, Estimate: 5 * testGiB, Resident: testGiB, InTestLine: true},
		hostRun{ID: "c", Waiting: true, Estimate: 5 * testGiB, Resident: testGiB})
	c.m.MemMin = 12 * testGiB
	c.runs[0].InTestLine = true
	if why := starts(c, heavyRun); why != "" {
		t.Errorf("two runs in the line for the one full-suite lock, and one waiting on another run, kept room for a peak each: %s", why)
	}
}

func TestHeavyRunsStartOneAtATime(t *testing.T) {
	t.Parallel()
	c := capacity{limits: checkedLimits(), cores: jobCores, m: minute{MemTotal: 32 * testGiB, MemMin: 24 * testGiB}, runs: []hostRun{
		{ID: "long", Active: true, Estimate: 14 * testGiB, Resident: testGiB},
		{ID: "new", Active: true, Starting: true, Reserving: true, Estimate: 3 * testGiB},
	}}
	if why := starts(c, heavyRun); !strings.Contains(why, "heavy runs start one at a time") {
		t.Errorf("a second heavy run beside one no minute shows: %q", why)
	}
	for name, k := range notHeavy {
		if why := starts(c, k); why != "" {
			t.Errorf("a %s run waits for a heavy one to show: %s", name, why)
		}
	}
	shown := c
	shown.runs = []hostRun{c.runs[0], {ID: "new", Active: true, Estimate: 3 * testGiB, Resident: testGiB / 2}}
	if why := starts(shown, heavyRun); why != "" {
		t.Errorf("a minute shows the one before it and it still waits: %s", why)
	}
	finder := c
	finder.runs = []hostRun{c.runs[0], {ID: "finder", Active: true, Starting: true, Reserving: true, Estimate: finderMemory}}
	if why := starts(finder, heavyRun); why != "" {
		t.Errorf("waits for a finder to show: %s", why)
	}
	roomy := c
	roomy.m = minute{MemTotal: 100 * testGiB, MemMin: 90 * testGiB}
	if why := starts(roomy, heavyRun); why != "" {
		t.Errorf("every peak fits at once on this host, and it still waits: %s", why)
	}
}

// memoryMinutes are minutes of a 24 GiB host, one per reading of programs waiting for memory (%)
// and of swap in use (GiB).
func memoryMinutes(pressure, swap []float64) []recentMinute {
	at := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	var ms []recentMinute
	for i := range max(len(pressure), len(swap)) {
		m := recentMinute{At: at.Add(time.Duration(i) * time.Minute), MemTotal: 24 * testGiB, SwapUsed: 8 * testGiB}
		if i < len(pressure) {
			m.Pressure = &pressure[i]
		}
		if i < len(swap) {
			m.SwapUsed = gib(swap[i])
		}
		ms = append(ms, m)
	}
	return ms
}

func TestShortOfMemoryTakesMoreThanOneMinuteAndEndsAfterFiveClear(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		pressure, swap []float64
		want           bool
	}{
		{"nothing measured", nil, nil, false},
		{"much old swap, none of it moving", make([]float64, 6), []float64{20, 20, 20, 20, 20, 20}, false},
		{"one minute's spike", []float64{0, 1, 40, 0, 0}, nil, false},
		{"spikes six minutes apart", []float64{40, 0, 0, 0, 0, 0, 40}, nil, false},
		{"two within five minutes", []float64{0, 12, 0, 0, 12}, nil, true},
		{"four minutes clear", []float64{12, 12, 0, 0, 0, 0}, nil, true},
		{"five minutes clear", []float64{12, 12, 0, 0, 0, 0, 0}, nil, false},
		{"one more spike before that keeps it", []float64{12, 12, 0, 0, 0, 12, 0, 0, 0, 0}, nil, true},
		{"swap growing fast", nil, []float64{8, 9, 10.1, 11, 12}, true},
		{"swap growing slowly", nil, []float64{8, 8.2, 8.4, 8.6, 8.8, 9, 9.2, 9.4}, false},
		{"swap shrinking", nil, []float64{20, 16, 12, 8}, false},
	} {
		if got := checkedLimits().shortOfMemory(memoryMinutes(tc.pressure, tc.swap)); got != tc.want {
			t.Errorf("%s: short of memory = %v, want %v", tc.name, got, tc.want)
		}
	}
	for free, want := range map[int64]bool{2: true, 6: true, 7: false, 16: false} { // of 24 GiB
		ms := memoryMinutes([]float64{40, 40}, nil)
		for i := range ms {
			ms[i].MemAvailable = free * testGiB
		}
		if got := checkedLimits().shortOfMemory(ms); got != want {
			t.Errorf("programs wait with %d GiB free: short of memory = %v, want %v", free, got, want)
		}
	}
}

func TestOnlyHeavyRunsWaitWhileTheHostIsShortOfMemory(t *testing.T) {
	t.Parallel()
	c := capacity{limits: checkedLimits(), cores: jobCores, short: true, m: minute{MemTotal: 64 * testGiB, MemMin: 50 * testGiB},
		runs: []hostRun{{ID: "a", Active: true, Estimate: 3 * testGiB, Resident: testGiB}}}
	if why := starts(c, heavyRun); !strings.Contains(why, "short of memory") {
		t.Errorf("heavy run = %q", why)
	}
	for name, k := range notHeavy {
		if why := starts(c, k); why != "" {
			t.Errorf("a %s run waits: %s", name, why)
		}
	}
	c.runs = nil
	if why := starts(c, heavyRun); why != "" {
		t.Errorf("no run is going to free any memory, and it waits for ever: %s", why)
	}
}

// By default the checks hold nobody: the queue logs whom they would have held, and why.
func TestTheChecksOfHeavyStartsAreOffByDefault(t *testing.T) {
	t.Parallel()
	c := capacity{host: "host-1", limits: DefaultLimits(), cores: jobCores, m: minute{MemTotal: 24 * testGiB, MemMin: 10 * testGiB}}
	for _, id := range []string{"a", "b", "c"} {
		c.runs = append(c.runs, hostRun{ID: id, Active: true, Estimate: 5 * testGiB, Resident: testGiB})
	}
	starting, short := c, c
	starting.m = minute{MemTotal: 32 * testGiB, MemMin: 24 * testGiB}
	starting.runs = []hostRun{{ID: "long", Active: true, Estimate: 14 * testGiB, Resident: testGiB},
		{ID: "new", Active: true, Starting: true, Reserving: true, Estimate: 3 * testGiB}}
	short.short = true
	for why, c := range map[string]capacity{"the 2 largest to come": c, "heavy runs start one at a time": starting, "short of memory": short} {
		var logged []string
		e := Engine{Logf: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }}
		if held := starts(c, heavyRun); held != "" {
			t.Errorf("off, a heavy run waits: %s", held)
		}
		e.logUnheld(&c, heavyRun)
		if len(logged) != 1 || !strings.Contains(logged[0], "run=k decision=would_hold") || !strings.Contains(logged[0], why) {
			t.Errorf("logged %q, want that it would have been held: %s", logged, why)
		}
		c.limits = checkedLimits()
		if held := starts(c, heavyRun); !strings.Contains(held, why) {
			t.Errorf("on, a heavy run waits because %q, want %q", held, why)
		}
		e.logUnheld(&c, heavyRun)
		c.limits = DefaultLimits()
		for _, k := range notHeavy {
			e.logUnheld(&c, k)
		}
		if len(logged) != 1 {
			t.Errorf("logged for a run that was held or is not heavy: %q", logged[1:])
		}
	}
}

// A run that only the checks of heavy starts keep waiting never holds a light or a scheduled one.
func TestAHeavyRunsOwnChecksHoldOnlyHeavyRuns(t *testing.T) {
	t.Parallel()
	c := capacity{host: "host-1", limits: checkedLimits(), cores: jobCores, m: minute{MemTotal: 32 * testGiB, MemMin: 24 * testGiB}, runs: []hostRun{
		{ID: "long", Active: true, Estimate: 14 * testGiB, Resident: testGiB, Created: time.Unix(1, 0)},
		{ID: "later", Active: true, Starting: true, Reserving: true, Estimate: 3 * testGiB, Created: time.Unix(9, 0)},
	}}
	head := candidate{ID: "head", Memory: 3 * testGiB, Created: time.Unix(5, 0)}
	if c.fits(head, false) == "" || c.fits(head, true) != "" {
		t.Fatal("want a head that only a run started after it keeps waiting")
	}
	if !c.holdsFor(head, heavyRun) {
		t.Error("later heavy runs may keep it waiting for ever")
	}
	for name, k := range notHeavy {
		if c.holdsFor(head, k) {
			t.Errorf("a %s run waits behind it", name)
		}
	}
	// By the limits every run is held to, it holds them all, as before.
	c.runs[1] = hostRun{ID: "later", Active: true, Estimate: 14 * testGiB, Resident: 10 * testGiB, Created: time.Unix(9, 0)}
	c.runs[0].Estimate = 5 * testGiB
	c.m.MemMin = 8 * testGiB
	if why := c.fits(head, true); why != "" {
		t.Fatalf("not only the later run keeps the head waiting: %s", why)
	}
	if !c.holdsEvery(head) || !c.holdsFor(head, finderRun) {
		t.Error("a head with no room does not hold the queue")
	}
}

// replayRun is one run of a replay: when it comes, what it is estimated at, and what it uses.
type replayRun struct {
	name      string
	comes     int // minute; below 0 it was going before the replay
	estimate  float64
	scheduled bool
	uses      func(age int) (gib float64, over bool)

	started int // the minute it started, or notStarted
}

const notStarted = 1 << 20

// build is a run that plans and edits for a while, and then builds and tests again and again, a few
// minutes at its peak each time.
func build(peak float64, plan, minutes int) func(int) (float64, bool) {
	return func(age int) (float64, bool) {
		switch {
		case age >= minutes:
			return 0, true
		case age < 3:
			return 0.4, false
		case age >= plan && (age-plan)%25 < 6:
			return peak, false
		}
		return 1.2, false
	}
}

// quiet is a run that stays far below its estimate: most of them, most of the time.
func quiet(gib float64, minutes int) func(int) (float64, bool) {
	return func(age int) (float64, bool) { return gib, age >= minutes }
}

type replayMinute struct {
	going, admitted, heavyAdmitted, queued int
	free                                   float64 // GiB; what runs want beyond the host's memory shows below 0
	short                                  bool
}

// replay runs a host of 26 GiB, 5 of them used by other things, for minutes under l: each minute
// it starts what the queue would start, in its order, by the decision the queue makes. Below 3 GiB
// free, programs wait for memory, and swap takes what does not fit.
func replay(l Limits, minutes int, runs []replayRun) ([]replayMinute, []replayRun) {
	const total, other = 26.0, 5.0
	at := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	runs = slices.Clone(runs)
	for i := range runs {
		runs[i].started = notStarted
		if runs[i].comes < 0 {
			runs[i].started = runs[i].comes
		}
	}
	use := func(r replayRun, m int) (float64, bool) {
		if r.started == notStarted || m <= r.started {
			return 0, r.started == notStarted
		}
		return r.uses(m - r.started)
	}
	var out []replayMinute
	var memory []recentMinute
	swap := 6.0
	for m := range minutes {
		used := other
		for _, r := range runs {
			u, _ := use(r, m)
			used += u
		}
		now := replayMinute{free: total - used}
		pressure := 0.0
		if now.free < 3 {
			pressure = 15
		}
		swap = max(swap, 6-min(now.free, 0))
		memory = append(memory, recentMinute{At: at.Add(time.Duration(m) * time.Minute), Pressure: &pressure, SwapUsed: gib(swap), MemTotal: gib(total)})
		c := capacity{host: "host-1", limits: l, short: l.shortOfMemory(memory), m: minute{MemTotal: gib(total), MemMin: gib(max(now.free, 0))}}
		now.short = c.short

		var queue []int
		for i, r := range runs {
			if r.started == notStarted && r.comes <= m {
				queue = append(queue, i)
			}
		}
		slices.SortStableFunc(queue, func(a, b int) int {
			if runs[a].scheduled != runs[b].scheduled {
				if runs[a].scheduled {
					return -1
				}
				return 1
			}
			return runs[a].comes - runs[b].comes
		})
		ask := func(i int) candidate {
			return candidate{ID: runs[i].name, Created: at.Add(time.Duration(runs[i].comes) * time.Minute), Memory: gib(runs[i].estimate), Scheduled: runs[i].scheduled}
		}
		for again := true; again; {
			again = false
			c.runs = nil
			for _, r := range runs {
				if u, over := use(r, m); !over {
					c.runs = append(c.runs, hostRun{ID: r.name, Created: at.Add(time.Duration(r.comes) * time.Minute), Active: true,
						Starting: r.started >= m-1, Reserving: r.started >= m-1, Estimate: gib(r.estimate), Resident: gib(u)})
				}
			}
			var holding *candidate
			for n, i := range queue {
				k := ask(i)
				if holding != nil && c.holdsFor(*holding, k) {
					continue
				}
				if c.fits(k, false) == "" {
					runs[i].started = m
					queue = slices.Delete(queue, n, n+1)
					now.admitted++
					if c.heavy(k) {
						now.heavyAdmitted++
					}
					again = true
					break
				}
				if holding == nil && c.fits(k, true) == "" {
					holding = &k
				}
			}
		}
		now.going, now.queued = len(c.runs), len(queue)
		out = append(out, now)
	}
	return out, runs
}

type replayTotals struct {
	lowest, going     float64
	most, short, last int
	heavyAtOnce       int
}

func totals(ms []replayMinute, runs []replayRun) replayTotals {
	t := replayTotals{lowest: ms[0].free}
	for _, m := range ms {
		t.lowest, t.most, t.heavyAtOnce = min(t.lowest, m.free), max(t.most, m.going), max(t.heavyAtOnce, m.heavyAdmitted)
		t.going += float64(m.going) / float64(len(ms))
		if m.short {
			t.short++
		}
	}
	for _, r := range runs {
		t.last = max(t.last, r.started)
	}
	return t
}

func logReplay(t *testing.T, what string, before, after []replayMinute) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n        old rules                    | new rules\nminute  started going queued   free | started going queued   free", what)
	for m := range before {
		o, n := before[m], after[m]
		if m%5 == 0 || o.admitted > 0 || n.admitted > 0 {
			fmt.Fprintf(&b, "\n%6d  %7d %5d %6d %6.1f | %7d %5d %6d %6.1f", m, o.admitted, o.going, o.queued, o.free, n.admitted, n.going, n.queued, n.free)
		}
	}
	t.Log(b.String())
}

// Five runs are going, and a small one is scheduled every half hour. Then ten come within half an
// hour while the host looks free, and build and test at about the same time once they have all begun.
func burstHour() []replayRun {
	runs := []replayRun{
		{name: "going-a", comes: -30, estimate: 3, uses: quiet(1, 150)},
		{name: "going-b", comes: -30, estimate: 3, uses: quiet(1, 170)},
		{name: "going-c", comes: -30, estimate: 3, uses: quiet(1.4, 130)},
		{name: "going-d", comes: -20, estimate: 3, uses: build(3, 40, 110)},
		{name: "going-e", comes: -10, estimate: 3, uses: build(3, 45, 120)},
	}
	for i, comes := range []int{4, 4, 5, 6, 7, 9, 12, 14, 22, 26} {
		runs = append(runs, replayRun{name: fmt.Sprintf("burst-%d", i), comes: comes, estimate: 3, uses: build(3, 20+4*(i%5), 80)})
	}
	for i := range 6 {
		runs = append(runs, replayRun{name: fmt.Sprintf("job-%d", i), comes: 5 + 30*i, estimate: 1.2, scheduled: true, uses: quiet(0.4, 8)})
	}
	return runs
}

func TestReplayOfABurstHourKeepsMemoryFree(t *testing.T) {
	t.Parallel()
	const minutes = 480
	before, oldRuns := replay(DefaultLimits(), minutes, burstHour())
	after, newRuns := replay(checkedLimits(), minutes, burstHour())
	logReplay(t, "a burst hour", before[:110], after[:110])
	o, n := totals(before, oldRuns), totals(after, newRuns)
	t.Logf("old: %+v\nnew: %+v", o, n)
	if o.lowest > 0 {
		t.Errorf("the replay's old rules never ran the host out of memory (%.1f GiB free): it shows nothing", o.lowest)
	}
	if n.lowest < 2 {
		t.Errorf("lowest free memory = %.1f GiB, want at least 2", n.lowest)
	}
	if o.heavyAtOnce < 2 || n.heavyAtOnce != 1 {
		t.Errorf("most heavy runs started in one minute: old %d, new %d; want several, then 1", o.heavyAtOnce, n.heavyAtOnce)
	}
	if n.last == notStarted {
		t.Error("a run never started")
	}
	for i, r := range newRuns {
		if !r.scheduled {
			continue
		}
		t.Logf("%s came at %d and started at %d by the old rules, %d by the new", r.name, r.comes, oldRuns[i].started, r.started)
		for _, d := range newRuns {
			if !d.scheduled && d.started >= r.comes && d.started < r.started {
				t.Errorf("%s started at %d while %s, scheduled, waited", d.name, d.started, r.name)
			}
		}
	}
}

// Many runs going, all but one or two of them far below their estimates, and one more every eight
// minutes: a calm hour. Counting every run's whole peak would start almost none of them.
func calmHour() []replayRun {
	var runs []replayRun
	for i := range 14 {
		runs = append(runs, replayRun{name: fmt.Sprintf("going-%d", i), comes: -20, estimate: 3, uses: quiet(0.35, 80+10*i)})
	}
	for i := range 8 {
		runs = append(runs, replayRun{name: fmt.Sprintf("next-%d", i), comes: 5 + 8*i, estimate: 3, uses: quiet(0.6, 45)})
	}
	return runs
}

func TestReplayOfACalmHourHoldsNoRunBack(t *testing.T) {
	t.Parallel()
	before, oldRuns := replay(DefaultLimits(), 75, calmHour())
	after, newRuns := replay(checkedLimits(), 75, calmHour())
	logReplay(t, "a calm hour", before, after)
	t.Logf("old: %+v\nnew: %+v", totals(before, oldRuns), totals(after, newRuns))
	for i, r := range newRuns {
		if strings.HasPrefix(r.name, "next-") && (r.started != oldRuns[i].started || r.started != r.comes) {
			t.Errorf("%s came at minute %d: started at %d by the old rules, %d by the new", r.name, r.comes, oldRuns[i].started, r.started)
		}
	}
	every := checkedLimits()
	every.HeavyMemPeaks = 100
	_, whole := replay(every, 75, calmHour())
	if !slices.ContainsFunc(whole, func(r replayRun) bool { return r.started == notStarted }) {
		t.Error("counting every whole peak holds no run back here either: the replay shows nothing")
	}
}
