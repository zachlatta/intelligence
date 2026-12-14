package resources

import (
	"reflect"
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
	some, full, err := parsePressure("some avg10=1.50 avg60=0.40 avg300=0.10 total=123\nfull avg10=0.25 avg60=0.00 avg300=0.00 total=9\n")
	if err != nil || some != 1.5 || full == nil || *full != 0.25 {
		t.Errorf("pressure = %v %v %v", some, full, err)
	}
	some, full, err = parsePressure("some avg10=3.00 avg60=0 avg300=0 total=1\n") // cpu has no full line on older kernels
	if err != nil || some != 3 || full != nil {
		t.Errorf("cpu pressure = %v %v %v", some, full, err)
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
