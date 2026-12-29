package resources

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/probe"
)

var m0 = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

func TestCollectorSummarizesAMinuteWithTheProbesCPU(t *testing.T) {
	t.Parallel()
	c := &Collector{}
	f := func(v float64) *float64 { return &v }
	c.addSample(Sample{At: m0.Add(5 * time.Second), CPUPct: f(10), MemTotal: 100, MemAvailable: 50})
	c.addWalk(m0.Add(5*time.Second), map[string]AgentProcs{"a1": {Processes: 2, Mem: 100, CPUTicks: 50}})
	c.addWalk(m0.Add(20*time.Second), map[string]AgentProcs{"a1": {Processes: 3, Mem: 300, CPUTicks: 20}, "a2": {Processes: 1, Mem: 10}})
	// the first snapshot of an epoch only sets where counting starts
	r := c.finish(m0, &probe.Snapshot{Epoch: "e1", Agents: map[string]probe.Counters{"a1": {CPUNanos: 10e9, Execs: 5}}}, nil)
	if len(r.Minutes) != 1 || r.Minutes[0].Samples != 1 || r.Minutes[0].MemAvailableMin != 50 {
		t.Errorf("minutes = %+v", r.Minutes)
	}
	agents := map[string]AgentMinute{}
	for _, a := range r.Agents {
		agents[a.AgentID] = a
	}
	if a := agents["a1"]; a.MemMax != 300 || a.ProcessesMax != 3 || a.CPUSeconds != nil || a.CPUSource != "" {
		t.Errorf("a1 = %+v: no CPU until the probe has a minute", a)
	}
	if r.Probe == nil || !r.Probe.Running {
		t.Errorf("probe = %+v", r.Probe)
	}
	// next minute: the probe's counters rose; a3 ran only between walks, and the probe saw it
	c.addWalk(m0.Add(65*time.Second), map[string]AgentProcs{"a1": {Processes: 1, Mem: 50, CPUTicks: 99}})
	r = c.finish(m0.Add(time.Minute), &probe.Snapshot{Epoch: "e1", Seq: 1, Agents: map[string]probe.Counters{
		"a1": {CPUNanos: 13e9, Execs: 9}, "a3": {CPUNanos: 2e9, Execs: 40}},
		OOMs: []probe.OOM{{Seq: 1, PID: 7, Comm: "node", AgentID: "a1", AnonRSS: 1 << 30}}}, nil)
	agents = map[string]AgentMinute{}
	for _, a := range r.Agents {
		agents[a.AgentID] = a
	}
	if a := agents["a1"]; a.CPUSeconds == nil || *a.CPUSeconds != 3 || a.CPUSource != "ebpf" || a.Execs == nil || *a.Execs != 4 || a.MemMax != 50 {
		t.Errorf("a1 = %+v", a)
	}
	if a := agents["a3"]; a.CPUSeconds == nil || *a.CPUSeconds != 2 || *a.Execs != 40 || a.ProcessesMax != 0 {
		t.Errorf("a3 = %+v", a)
	}
	if len(r.OOMs) != 1 || r.OOMs[0].Comm != "node" || c.oomSeq != 1 {
		t.Errorf("ooms = %+v", r.OOMs)
	}
	// a new epoch restarts counting
	r = c.finish(m0.Add(2*time.Minute), &probe.Snapshot{Epoch: "e2", Agents: map[string]probe.Counters{"a1": {CPUNanos: 1e9}}}, nil)
	for _, a := range r.Agents {
		if a.CPUSeconds != nil {
			t.Errorf("CPU across epochs: %+v", a)
		}
	}
}

func TestCollectorWithoutTheProbeUsesProcTicks(t *testing.T) {
	t.Parallel()
	c := &Collector{}
	c.addWalk(m0.Add(5*time.Second), map[string]AgentProcs{"a1": {Processes: 1, Mem: 1, CPUTicks: 150}})
	r := c.finish(m0, nil, errors.New("dial unix: no such file"))
	if len(r.Agents) != 1 || r.Agents[0].CPUSeconds == nil || *r.Agents[0].CPUSeconds != 1.5 || r.Agents[0].CPUSource != "proc" || r.Agents[0].Execs != nil {
		t.Errorf("agents = %+v", r.Agents)
	}
	if r.Probe == nil || r.Probe.Running || r.Probe.Error == "" || r.Probe.Unsupported {
		t.Errorf("probe = %+v", r.Probe)
	}
}

func TestCollectorWhenProbeUnsupportedMarksUnsupported(t *testing.T) {
	t.Parallel()
	c := &Collector{ProbeUnsupported: true}
	c.addWalk(m0.Add(5*time.Second), map[string]AgentProcs{"a1": {Processes: 2, Mem: 4096, CPUTicks: 250}})
	r := c.finish(m0, nil, nil)
	if len(r.Agents) != 1 || r.Agents[0].CPUSeconds == nil || *r.Agents[0].CPUSeconds != 2.5 || r.Agents[0].CPUSource != "proc" || r.Agents[0].MemMax != 4096 || r.Agents[0].ProcessesMax != 2 {
		t.Errorf("agents = %+v", r.Agents)
	}
	if r.Probe == nil || r.Probe.Running || !r.Probe.Unsupported || r.Probe.Error != "" {
		t.Errorf("probe = %+v, want Unsupported=true, Running=false, Error=\"\"", r.Probe)
	}
}

func TestPendingReportsMergeAndAreBounded(t *testing.T) {
	t.Parallel()
	var p pending
	for i := range maxPendingMinutes + 10 {
		p.add(Report{Minutes: []Minute{{Minute: m0.Add(time.Duration(i) * time.Minute)}}, Agents: []AgentMinute{{AgentID: "a"}}})
	}
	r := p.report()
	if len(r.Minutes) != maxPendingMinutes || !r.Minutes[0].Minute.Equal(m0.Add(10*time.Minute)) {
		t.Errorf("kept %d minutes from %v", len(r.Minutes), r.Minutes[0].Minute)
	}
}

func TestCollectorAveragesPressureAcrossMinutesAndAfterAReset(t *testing.T) {
	t.Parallel()
	const s = time.Second
	proc := fakeProc(t)
	c := &Collector{Reader: &Reader{Proc: proc, Home: t.TempDir()}}
	minute := func(n int, totals ...int) *float64 {
		t.Helper()
		start := m0.Add(time.Duration(n) * time.Minute)
		for i, total := range totals { // the last at 55 s
			write(t, proc, "pressure/cpu", "some avg10=90.00 avg60=0 avg300=0 total="+itoa(total)+"\n")
			c.addSample(c.Reader.Sample(start.Add(55*s - time.Duration(len(totals)-1-i)*5*s)))
		}
		return c.finish(start, nil, nil).Minutes[0].PSICPUSomeAvg
	}
	is := func(name string, got *float64, want float64) {
		t.Helper()
		if got == nil || *got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	if got := minute(0, 5_000_000, 9_000_000); got != nil {
		t.Errorf("the first minute, with no sample before it: %v", *got)
	}
	is("30 s of the 60 since the last sample", minute(1, 20_000_000, 39_000_000), 50)
	is("no stall", minute(2, 39_000_000, 39_000_000), 0)
	if got := minute(3, 1_000_000, 2_000_000); got != nil {
		t.Errorf("the counter began again: %v", *got)
	}
	is("the minute after", minute(4, 3_000_000, 8_000_000), 10)
	if got := minute(6, 9_000_000, 10_000_000); got != nil {
		t.Errorf("after a minute without samples: %v", *got)
	}
}

func TestCollectorTimesSamplesByTheSteadyClock(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	c := &Collector{Reader: &Reader{Proc: fakeProc(t), Home: t.TempDir()}, SampleEvery: time.Millisecond,
		Send: func(context.Context, Report) error { return nil }}
	c.Run(ctx)
	last := c.before
	if len(c.samples) > 0 {
		last = c.samples[len(c.samples)-1]
	}
	// The wall clock may be set while a minute goes by. Only a time that kept its monotonic reading
	// prints one.
	if !strings.Contains(last.At.String(), " m=") {
		t.Errorf("sample at %v has no monotonic reading", last.At)
	}
}
