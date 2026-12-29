package resources

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseCPU(t *testing.T) {
	t.Parallel()
	c, err := parseCPU("cpu  100 5 50 800 20 1 2 3 9 9\ncpu0 1 2 3\n")
	if err != nil {
		t.Fatal(err)
	}
	// guest times are already in user and nice; idle is idle + iowait; field 8 is steal
	if c != (cpuTicks{total: 981, idle: 820, steal: 3, hasSteal: true}) {
		t.Errorf("cpu = %+v", c)
	}
	// kernels without steal (fewer than 8 numeric fields) leave hasSteal false
	c7, err := parseCPU("cpu  100 5 50 800 20 1 2\n")
	if err != nil {
		t.Fatal(err)
	}
	if c7 != (cpuTicks{total: 978, idle: 820}) {
		t.Errorf("cpu7 = %+v", c7)
	}
	if _, err := parseCPU("intr 1 2"); err == nil {
		t.Error("not a cpu line parsed")
	}
}

func TestCPUPercent(t *testing.T) {
	t.Parallel()
	if p := cpuPercent(cpuTicks{total: 1000, idle: 800}, cpuTicks{total: 1100, idle: 850}); p == nil || *p != 50 {
		t.Errorf("busy = %v", p)
	}
	if p := cpuPercent(cpuTicks{total: 1000, idle: 800}, cpuTicks{total: 900, idle: 700}); p != nil {
		t.Errorf("counters went back: %v", *p)
	}
	// 43 executing + 32 stolen + 25 idle = 100 total => 75% busy, 32% stolen
	prev := cpuTicks{total: 1000, idle: 500, steal: 100, hasSteal: true}
	next := cpuTicks{total: 1100, idle: 525, steal: 132, hasSteal: true}
	if p := cpuPercent(prev, next); p == nil || *p != 75 {
		t.Errorf("busy = %v, want 75", p)
	}
	if s := cpuStealPercent(prev, next); s == nil || *s != 32 {
		t.Errorf("steal = %v, want 32", s)
	}
	// missing steal field returns nil
	if s := cpuStealPercent(cpuTicks{total: 1000, idle: 500}, cpuTicks{total: 1100, idle: 525}); s != nil {
		t.Errorf("steal without field = %v, want nil", *s)
	}
	// steal counter going backwards returns nil
	if s := cpuStealPercent(prev, cpuTicks{total: 1100, idle: 525, steal: 90, hasSteal: true}); s != nil {
		t.Errorf("steal went back = %v, want nil", *s)
	}
}

func TestParseMeminfo(t *testing.T) {
	t.Parallel()
	m, err := parseMeminfo("MemTotal:       20000 kB\nMemFree: 100 kB\nMemAvailable:   5000 kB\nSwapTotal: 8000 kB\nSwapFree: 6000 kB\n")
	if err != nil {
		t.Fatal(err)
	}
	if m != (meminfo{memTotal: 20000 << 10, memAvailable: 5000 << 10, swapTotal: 8000 << 10, swapFree: 6000 << 10}) {
		t.Errorf("meminfo = %+v", m)
	}
	if _, err := parseMeminfo("MemTotal: 1 kB\n"); err == nil {
		t.Error("no MemAvailable parsed")
	}
}

func TestParsePressure(t *testing.T) {
	t.Parallel()
	some, full, total, err := parsePressure("some avg10=1.50 avg60=0.40 avg300=0.10 total=123\nfull avg10=0.25 avg60=0.00 avg300=0.00 total=9\n")
	if err != nil || some != 1.5 || full == nil || *full != 0.25 || total == nil || *total != 123 {
		t.Errorf("pressure = %v %v %v %v", some, full, total, err)
	}
	some, full, total, err = parsePressure("some avg10=3.00 avg60=0 avg300=0 total=0\n") // cpu has no full line on older kernels
	if err != nil || some != 3 || full != nil || total == nil || *total != 0 {
		t.Errorf("cpu pressure = %v %v %v %v", some, full, total, err)
	}
	// a counter that is missing or unreadable is no value, and leaves the 10-second average as read
	for _, line := range []string{
		"some avg10=2.00 avg60=0 avg300=0", "some avg10=2.00", "some avg10=2.00 avg60=0 avg300=0 total=",
		"some avg10=2.00 avg60=0 avg300=0 total=-5", "some avg10=2.00 avg60=0 avg300=0 total=1x",
		"some avg10=2.00 avg60=0 avg300=0 total=18446744073709551616",
		"some avg10=2.00 avg60=0 avg300=0\nfull avg10=0.00 avg60=0 avg300=0 total=7",
	} {
		if some, _, total, err := parsePressure(line + "\n"); err != nil || some != 2 || total != nil {
			t.Errorf("%q = %v, total %v, %v", line, some, total, err)
		}
	}
}

func TestParseVmstatOOMKills(t *testing.T) {
	t.Parallel()
	if n, ok := parseKeyed("nr_free_pages 5\noom_kill 3\n", "oom_kill"); !ok || n != 3 {
		t.Errorf("oom_kill = %d %v", n, ok)
	}
	if _, ok := parseKeyed("nr_free_pages 5\n", "oom_kill"); ok {
		t.Error("missing counter found")
	}
}

func TestCgroupPath(t *testing.T) {
	t.Parallel()
	if p := cgroupPath("0::/system.slice/paseo.service\n"); p != "/system.slice/paseo.service" {
		t.Errorf("path = %q", p)
	}
	if p := cgroupPath("12:memory:/x\n"); p != "" {
		t.Errorf("cgroup v1 path = %q", p)
	}
}

func TestMinuteAggregatesSamples(t *testing.T) {
	t.Parallel()
	m0 := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	f := func(v float64) *float64 { return &v }
	u := func(v uint64) *uint64 { return &v }
	samples := []Sample{
		{At: m0.Add(5 * time.Second), CPUs: 4, CPUPct: f(60), CPUStealPct: f(20), Load: [3]float64{1, 2, 3}, MemTotal: 100, MemAvailable: 60,
			SwapTotal: 50, SwapUsed: 5, DiskTotal: 1000, DiskAvailable: 400, PSIMemSome: f(0.5), OOMKills: u(7),
			PaseoMem: u(30), PaseoMemPeak: u(40), PaseoOOMKills: u(1)},
		{At: m0.Add(10 * time.Second), CPUs: 4, CPUPct: f(90), CPUStealPct: f(44), Load: [3]float64{2, 2, 3}, MemTotal: 100, MemAvailable: 40,
			SwapTotal: 50, SwapUsed: 9, DiskTotal: 1000, DiskAvailable: 390, PSIMemSome: f(2.5), OOMKills: u(9),
			PaseoMem: u(35), PaseoMemPeak: u(45), PaseoOOMKills: u(2)},
	}
	got := aggregate(m0, samples, Sample{OOMKills: u(6), PaseoOOMKills: u(1)})
	want := Minute{Minute: m0, Samples: 2, CPUs: 4, CPUAvgPct: f(75), CPUMaxPct: f(90), CPUStealAvgPct: f(32), CPUStealMaxPct: f(44),
		Load1: 2, Load5: 2, Load15: 3,
		MemTotal: 100, MemAvailableMin: 40, SwapTotal: 50, SwapUsedMax: 9, DiskTotal: 1000, DiskAvailableMin: 390,
		PSIMemSome: f(2.5), OOMKills: u(3), PaseoMemMax: u(35), PaseoMemPeak: u(45), PaseoOOMKills: u(1)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("minute =\n%+v\nwant\n%+v", got, want)
	}
	// with no earlier sample, a counter's change counts from the minute's first sample
	if m := aggregate(m0, samples, Sample{}); m.OOMKills == nil || *m.OOMKills != 2 {
		t.Errorf("first minute's kills = %v", m.OOMKills)
	}
}

// pressureAt is a sample at after into the minute with the kernel's count of stalled time at total.
func pressureAt(after, total time.Duration) Sample {
	us, most := uint64(total.Microseconds()), 50.0
	return Sample{At: m0.Add(after), PSICPUSome: &most, PSICPUTotal: &us}
}

func TestMinuteAveragesCPUPressureFromTheKernelsCounter(t *testing.T) {
	t.Parallel()
	const s = time.Second
	uncounted := func(after time.Duration) Sample { return Sample{At: m0.Add(after), PSICPUSome: new(float64)} }
	before := pressureAt(-5*s, 100*s)
	for _, c := range []struct {
		name    string
		before  Sample
		samples []Sample
		want    float64 // below 0: no value
	}{
		{"a quarter of the minute", before, []Sample{pressureAt(0, 103*s), pressureAt(55*s, 115*s)}, 25},
		{"no stall at all is 0, not unknown", before, []Sample{pressureAt(0, 100*s), pressureAt(55*s, 100*s)}, 0},
		{"stalled throughout", before, []Sample{pressureAt(55*s, 160*s)}, 100},
		{"over 100 by the kernel's own lag", before, []Sample{pressureAt(55*s, 162*s)}, 100},
		{"more stall than time", before, []Sample{pressureAt(55*s, 190*s)}, -1},
		{"no sample before the minute", Sample{}, []Sample{pressureAt(0, 100*s), pressureAt(55*s, 115*s)}, -1},
		{"the sample before has no counter", uncounted(-5 * s), []Sample{pressureAt(0, 100*s), pressureAt(55*s, 115*s)}, -1},
		{"no sample has the counter", before, []Sample{uncounted(0), uncounted(55 * s)}, -1},
		{"one in the middle lacks it", before, []Sample{pressureAt(0, 103*s), uncounted(30 * s), pressureAt(55*s, 115*s)}, 25},
		{"the last lacks it", before, []Sample{pressureAt(0, 103*s), pressureAt(45*s, 110*s), uncounted(50 * s)}, 20},
		{"only the first has it", before, []Sample{pressureAt(0, 103*s), uncounted(55 * s)}, -1},
		{"the counter began again", before, []Sample{pressureAt(0, 1*s), pressureAt(55*s, 10*s)}, -1},
		{"it began again and passed where it was", before, []Sample{pressureAt(0, 101*s), pressureAt(5*s, 1*s), pressureAt(55*s, 110*s)}, -1},
		{"no time passed", pressureAt(0, 100*s), []Sample{pressureAt(0, 100*s)}, -1},
		{"the clock went back", pressureAt(20*s, 100*s), []Sample{pressureAt(10*s, 101*s)}, -1},
		{"the sample before is of long ago", pressureAt(-3600*s, 10*s), []Sample{pressureAt(0, 100*s), pressureAt(55*s, 115*s)}, -1},
		{"sampling stopped early in the minute", before, []Sample{pressureAt(0, 103*s), pressureAt(20*s, 105*s)}, -1},
		{"a send held the last sample back", before, []Sample{pressureAt(75*s, 140*s)}, 50},
		{"a send held it back past the next minute", before, []Sample{pressureAt(200*s, 140*s)}, -1},
	} {
		m := aggregate(m0, c.samples, c.before)
		switch got := m.PSICPUSomeAvg; {
		case c.want < 0 && got != nil:
			t.Errorf("%s: average %v, want no value", c.name, *got)
		case c.want >= 0 && (got == nil || *got != c.want):
			t.Errorf("%s: average %v, want %v", c.name, got, c.want)
		}
		if m.PSICPUSome == nil {
			t.Errorf("%s: the most of the 10-second averages is gone", c.name)
		}
	}
	if m := aggregate(m0, nil, before); m.PSICPUSomeAvg != nil {
		t.Errorf("a minute without samples has average %v", *m.PSICPUSomeAvg)
	}
}

func TestMinuteLeavesOutAnUnknownPressureAverage(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		avg  *float64
		want string
	}{"unknown": {nil, ""}, "no stall": {new(float64), `"psiCpuSomeAvg":0`}} {
		b, err := json.Marshal(Minute{PSICPUSomeAvg: c.avg})
		if err != nil {
			t.Fatal(err)
		}
		if has := strings.Contains(string(b), "psiCpuSomeAvg"); has != (c.want != "") || !strings.Contains(string(b), c.want) {
			t.Errorf("%s: %s", name, b)
		}
	}
	var old Minute
	if err := json.Unmarshal([]byte(`{"minute":"2026-11-08T12:00:00Z","samples":12,"psiCpuSome":31.5}`), &old); err != nil || old.PSICPUSomeAvg != nil || old.PSICPUSome == nil {
		t.Errorf("an older host's minute = %+v, %v", old, err)
	}
}
