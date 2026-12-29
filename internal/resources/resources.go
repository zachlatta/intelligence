// Package resources measures a host: the host itself every few seconds (CPU, load, memory, swap,
// disk, pressure, OOM kills, the Paseo daemon's cgroup), each Paseo agent's processes (their
// memory and CPU), and, with the root probe (internal/probe), each agent's exact CPU and the
// processes the kernel killed for memory. The host sends a summary of each minute to the server.
package resources

import (
	"cmp"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

// Sample is one reading of the host. A nil pointer is a value this host does not have (macOS has
// no pressure or cgroups) or could not read; so is a zero CPUs, Load, MemTotal or SwapTotal, and a
// zero MemAvailable without a pressure reading (Linux, which has one, can truly have none available).
type Sample struct {
	At            time.Time
	CPUs          int
	CPUPct        *float64 // busy since the sample before (executing + hypervisor steal)
	CPUStealPct   *float64 // time stolen by the hypervisor since the sample before (Linux only)
	Load          [3]float64
	MemTotal      uint64
	MemAvailable  uint64
	SwapTotal     uint64
	SwapUsed      uint64
	DiskTotal     uint64 // the home filesystem
	DiskAvailable uint64
	DiskReadBps   *float64     // the physical disks since the sample before: bytes read and written a second,
	DiskWriteBps  *float64     // reads and writes a second,
	DiskIOPS      *float64     // and the busiest disk's % of the time with I/O in flight (Linux only)
	DiskBusyPct   *float64     //
	Filesystems   []Filesystem // each local filesystem's space, read once a minute (nil between)
	PSICPUSome    *float64     // pressure: % of the last 10s some tasks waited for CPU
	PSICPUTotal   *uint64      // the kernel's count of that time since boot, in microseconds
	PSIMemSome    *float64
	PSIMemFull    *float64
	PSIIOSome     *float64
	PSIIOFull     *float64
	OOMKills      *uint64 // the kernel's count of OOM kills since boot
	PaseoMem      *uint64 // the Paseo daemon's cgroup: memory now, its peak, its OOM kills
	PaseoMemPeak  *uint64
	PaseoOOMKills *uint64
}

// Minute is a minute of samples: averages, extremes, and the change in the kernel's counters. A
// value no sample could read is left out. Clients before 2026-12-25 send 0 for it.
type Minute struct {
	Minute           time.Time    `json:"minute"`
	Samples          int          `json:"samples"`
	CPUs             int          `json:"cpus,omitempty"`
	CPUAvgPct        *float64     `json:"cpuAvgPct,omitempty"`
	CPUMaxPct        *float64     `json:"cpuMaxPct,omitempty"`
	CPUStealAvgPct   *float64     `json:"cpuStealAvgPct,omitempty"`
	CPUStealMaxPct   *float64     `json:"cpuStealMaxPct,omitempty"`
	Load1            float64      `json:"load1,omitempty"`
	Load5            float64      `json:"load5,omitempty"`
	Load15           float64      `json:"load15,omitempty"`
	MemTotal         uint64       `json:"memTotal,omitempty"`
	MemAvailableMin  uint64       `json:"memAvailableMin,omitempty"`
	SwapTotal        uint64       `json:"swapTotal,omitempty"`
	SwapUsedMax      uint64       `json:"swapUsedMax,omitempty"`
	DiskTotal        uint64       `json:"diskTotal"`
	DiskAvailableMin uint64       `json:"diskAvailableMin"`
	DiskReadBps      *float64     `json:"diskReadBps,omitempty"` // averages of the minute's samples
	DiskWriteBps     *float64     `json:"diskWriteBps,omitempty"`
	DiskIOPS         *float64     `json:"diskIops,omitempty"`
	DiskReadBpsMax   *float64     `json:"diskReadBpsMax,omitempty"`
	DiskWriteBpsMax  *float64     `json:"diskWriteBpsMax,omitempty"`
	DiskBusyAvgPct   *float64     `json:"diskBusyAvgPct,omitempty"`
	DiskBusyMaxPct   *float64     `json:"diskBusyMaxPct,omitempty"`
	Filesystems      []Filesystem `json:"filesystems,omitempty"`   // the minute's newest reading
	PSICPUSome       *float64     `json:"psiCpuSome,omitempty"`    // the most of the minute's 10-second averages
	PSICPUSomeAvg    *float64     `json:"psiCpuSomeAvg,omitempty"` // over the whole minute (averagePressure)
	PSIMemSome       *float64     `json:"psiMemSome,omitempty"`
	PSIMemFull       *float64     `json:"psiMemFull,omitempty"`
	PSIIOSome        *float64     `json:"psiIoSome,omitempty"`
	PSIIOFull        *float64     `json:"psiIoFull,omitempty"`
	OOMKills         *uint64      `json:"oomKills,omitempty"` // during the minute
	PaseoMemMax      *uint64      `json:"paseoMemMax,omitempty"`
	PaseoMemPeak     *uint64      `json:"paseoMemPeak,omitempty"`
	PaseoOOMKills    *uint64      `json:"paseoOomKills,omitempty"` // during the minute
}

// aggregate summarizes the samples of the minute starting at m; before is the last sample of an
// earlier minute (zero when there is none), for the counters' change.
func aggregate(m time.Time, samples []Sample, before Sample) Minute {
	out := Minute{Minute: m, Samples: len(samples)}
	if len(samples) == 0 {
		return out
	}
	var cpu, cpuSteal, read, write, iops, busy mean
	out.MemAvailableMin, out.DiskAvailableMin = math.MaxUint64, math.MaxUint64
	for _, s := range samples {
		out.CPUs = cmp.Or(s.CPUs, out.CPUs)
		cpu.add(s.CPUPct)
		out.CPUMaxPct = maxF(out.CPUMaxPct, s.CPUPct)
		cpuSteal.add(s.CPUStealPct)
		out.CPUStealMaxPct = maxF(out.CPUStealMaxPct, s.CPUStealPct)
		if s.Load != [3]float64{} {
			out.Load1, out.Load5, out.Load15 = s.Load[0], s.Load[1], s.Load[2]
		}
		out.MemTotal, out.SwapTotal, out.DiskTotal = cmp.Or(s.MemTotal, out.MemTotal), cmp.Or(s.SwapTotal, out.SwapTotal), s.DiskTotal
		if s.MemAvailable > 0 || s.MemTotal > 0 && s.PSIMemSome != nil {
			out.MemAvailableMin = min(out.MemAvailableMin, s.MemAvailable)
		}
		out.DiskAvailableMin = min(out.DiskAvailableMin, s.DiskAvailable)
		out.SwapUsedMax = max(out.SwapUsedMax, s.SwapUsed)
		out.PSICPUSome = maxF(out.PSICPUSome, s.PSICPUSome)
		out.PSIMemSome = maxF(out.PSIMemSome, s.PSIMemSome)
		out.PSIMemFull = maxF(out.PSIMemFull, s.PSIMemFull)
		out.PSIIOSome = maxF(out.PSIIOSome, s.PSIIOSome)
		out.PSIIOFull = maxF(out.PSIIOFull, s.PSIIOFull)
		out.PaseoMemMax = maxU(out.PaseoMemMax, s.PaseoMem)
		out.PaseoMemPeak = maxU(out.PaseoMemPeak, s.PaseoMemPeak)
		read.add(s.DiskReadBps)
		write.add(s.DiskWriteBps)
		iops.add(s.DiskIOPS)
		busy.add(s.DiskBusyPct)
		out.DiskReadBpsMax = maxF(out.DiskReadBpsMax, s.DiskReadBps)
		out.DiskWriteBpsMax = maxF(out.DiskWriteBpsMax, s.DiskWriteBps)
		out.DiskBusyMaxPct = maxF(out.DiskBusyMaxPct, s.DiskBusyPct)
		if s.Filesystems != nil {
			out.Filesystems = s.Filesystems
		}
	}
	if out.MemAvailableMin == math.MaxUint64 {
		out.MemAvailableMin = 0 // no sample could read it
	}
	out.CPUAvgPct, out.CPUStealAvgPct = cpu.avg(), cpuSteal.avg()
	out.DiskReadBps, out.DiskWriteBps, out.DiskIOPS, out.DiskBusyAvgPct = read.avg(), write.avg(), iops.avg(), busy.avg()
	out.PSICPUSomeAvg = averagePressure(m, before, samples)
	last := samples[len(samples)-1]
	out.OOMKills = counterChange(before.OOMKills, samples[0].OOMKills, last.OOMKills)
	out.PaseoOOMKills = counterChange(before.PaseoOOMKills, samples[0].PaseoOOMKills, last.PaseoOOMKills)
	return out
}

const (
	// pressureSlack is how far from the minute's start and end the readings of the kernel's counter may
	// be and still give the minute's average: samples come every few seconds, later after a slow send.
	pressureSlack = 30 * time.Second
	// pressureMaxPct is the most the counter's change may come to and count as 100%. The kernel brings
	// the counter up to date every two seconds, so two readings may be off by that much.
	pressureMaxPct = 110
)

// averagePressure is the share of the minute starting at m, in %, in which some tasks waited for a CPU:
// how much the kernel's counter rose from before, the last sample of the minute before, to the minute's
// last reading of it, over the time between the two. It is nil, never 0, when that is not known: no
// counter, no reading near the minute's start or end, or a counter that began again.
func averagePressure(m time.Time, before Sample, samples []Sample) *float64 {
	near := func(at, to time.Time) bool { return at.Sub(to).Abs() <= pressureSlack }
	if before.PSICPUTotal == nil || !near(before.At, m) {
		return nil
	}
	last := before
	for _, s := range samples {
		if s.PSICPUTotal == nil {
			continue
		}
		if *s.PSICPUTotal < *last.PSICPUTotal {
			return nil
		}
		last = s
	}
	elapsed := last.At.Sub(before.At)
	if elapsed <= 0 || !near(last.At, m.Add(time.Minute)) {
		return nil
	}
	pct := 100 * float64(*last.PSICPUTotal-*before.PSICPUTotal) / (elapsed.Seconds() * 1e6)
	if pct > pressureMaxPct {
		return nil
	}
	pct = min(pct, 100)
	return &pct
}

// mean averages the values that are known.
type mean struct {
	sum float64
	n   int
}

func (m *mean) add(v *float64) {
	if v != nil {
		m.sum += *v
		m.n++
	}
}

func (m *mean) avg() *float64 {
	if m.n == 0 {
		return nil
	}
	v := m.sum / float64(m.n)
	return &v
}

// counterChange is how much a counter rose to last: from before, or else from first.
func counterChange(before, first, last *uint64) *uint64 {
	from := before
	if from == nil {
		from = first
	}
	if from == nil || last == nil || *last < *from {
		return nil // unknown, or reset (a reboot, a restarted service)
	}
	d := *last - *from
	return &d
}

func maxF(a, b *float64) *float64 {
	if b == nil || (a != nil && *a >= *b) {
		return a
	}
	v := *b
	return &v
}

func maxU(a, b *uint64) *uint64 {
	if b == nil || (a != nil && *a >= *b) {
		return a
	}
	v := *b
	return &v
}

var errFormat = errors.New("unexpected format")

type cpuTicks struct {
	total, idle, steal uint64
	hasSteal           bool
}

// parseCPU reads the first line of /proc/stat.
func parseCPU(text string) (cpuTicks, error) {
	line, _, _ := strings.Cut(text, "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return cpuTicks{}, errFormat
	}
	var c cpuTicks
	// guest and guest_nice (fields 9 and 10) are already counted in user and nice
	for i := 1; i < len(f) && i <= 8; i++ {
		n, err := strconv.ParseUint(f[i], 10, 64)
		if err != nil {
			return cpuTicks{}, errFormat
		}
		c.total += n
		switch i {
		case 4, 5: // idle, iowait
			c.idle += n
		case 8: // steal
			c.steal = n
			c.hasSteal = true
		}
	}
	return c, nil
}

func cpuPercent(prev, next cpuTicks) *float64 {
	if next.total <= prev.total || next.idle < prev.idle || next.idle-prev.idle > next.total-prev.total {
		return nil
	}
	p := 100 * float64((next.total-prev.total)-(next.idle-prev.idle)) / float64(next.total-prev.total)
	return &p
}

func cpuStealPercent(prev, next cpuTicks) *float64 {
	if !prev.hasSteal || !next.hasSteal || next.total <= prev.total || next.steal < prev.steal {
		return nil
	}
	dt := next.total - prev.total
	ds := next.steal - prev.steal
	if ds > dt {
		return nil
	}
	if next.idle >= prev.idle && next.idle-prev.idle <= dt && ds > dt-(next.idle-prev.idle) {
		return nil
	}
	p := 100 * float64(ds) / float64(dt)
	return &p
}

type meminfo struct{ memTotal, memAvailable, swapTotal, swapFree uint64 }

func parseMeminfo(text string) (meminfo, error) {
	var m meminfo
	seen := 0
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[2] != "kB" {
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			return m, errFormat
		}
		switch f[0] {
		case "MemTotal:":
			m.memTotal, seen = n<<10, seen|1
		case "MemAvailable:":
			m.memAvailable, seen = n<<10, seen|2
		case "SwapTotal:":
			m.swapTotal = n << 10
		case "SwapFree:":
			m.swapFree = n << 10
		}
	}
	if seen != 3 || m.memAvailable > m.memTotal || m.swapFree > m.swapTotal {
		return m, errFormat
	}
	return m, nil
}

// parsePressure reads a /proc/pressure file: the "some" and "full" 10-second averages, and the "some"
// line's count of microseconds since boot (nil when it is missing or no number).
func parsePressure(text string) (some float64, full *float64, total *uint64, err error) {
	found := false
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !strings.HasPrefix(f[1], "avg10=") {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimPrefix(f[1], "avg10="), 64)
		if err != nil {
			return 0, nil, nil, errFormat
		}
		switch f[0] {
		case "some":
			some, found = v, true
			for _, field := range f[2:] {
				if text, ok := strings.CutPrefix(field, "total="); ok {
					if n, err := strconv.ParseUint(text, 10, 64); err == nil {
						total = &n
					}
				}
			}
		case "full":
			full = &v
		}
	}
	if !found {
		return 0, nil, nil, errFormat
	}
	return some, full, total, nil
}

// parseKeyed finds "key value" in a file of such lines (/proc/vmstat, memory.events).
func parseKeyed(text, key string) (uint64, bool) {
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, " ")
		if ok && k == key {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// cgroupPath is a process's cgroup v2 path, from /proc/<pid>/cgroup.
func cgroupPath(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok {
			return strings.TrimSpace(p)
		}
	}
	return ""
}
