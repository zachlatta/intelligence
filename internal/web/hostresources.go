package web

import (
	"cmp"
	_ "embed"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
)

//go:embed hostresources.html
var hostResourcesHTML string

var hostFuncs = template.FuncMap{
	"gb":           gb,
	"hostLine":     hostLine,
	"cpuBreakdown": cpuBreakdown,
	"dur":          dur,
	"agentMem": func(h *fleet.HostNow, id string) string {
		if h == nil || h.AgentMem[id] == 0 {
			return ""
		}
		return gb(h.AgentMem[id])
	},
	"ago":    ago,
	"mbps":   mbps,
	"whole":  func(v float64) string { return fmt.Sprintf("%.0f", v) },
	"perCPU": perCPU,
	"pct":    func(f float64) string { return fmt.Sprintf("%.0f%%", 100*f) },
	"fsUsed": func(f fleet.FilesystemRow) string { return gb(f.Total - f.Available) },
	"list":   func(xs ...int) []int { return xs },
	"div":    func(a, b int) int { return a / b },
}

var hostResourcesTmpl = template.Must(template.New("hostresources").Funcs(localFuncs).Funcs(hostFuncs).Parse(hostResourcesHTML + layoutHTML))

func gb(b int64) string { return fmt.Sprintf("%.1f GB", float64(b)/(1<<30)) }

func dur(secs float64) string {
	if secs < 60 {
		return fmt.Sprintf("%.1fs", secs)
	}
	return humanDuration(time.Duration(secs * float64(time.Second)))
}

// mbps is bytes a second in MB/s, one decimal.
func mbps(b float64) string { return fmt.Sprintf("%.1f MB/s", b/(1<<20)) }

// perCPU is a minute's 1-minute load per CPU, as text ("" without CPUs).
func perCPU(m *fleet.HostMinute) string {
	if m == nil || m.CPUs <= 0 || !m.HasLoad() {
		return ""
	}
	return fmt.Sprintf("%.2f per CPU", m.Load1/float64(m.CPUs))
}

// cpuBreakdown is a minute's executing vs hypervisor steal CPU, as text ("" without steal data).
func cpuBreakdown(m *fleet.HostMinute) string {
	if m == nil || m.CPUAvgPct == nil || m.CPUStealAvgPct == nil {
		return ""
	}
	return fmt.Sprintf("CPU %.0f%% executing · %.0f%% steal", max(0, *m.CPUAvgPct-*m.CPUStealAvgPct), *m.CPUStealAvgPct)
}

// hostLine is a host's newest minute in a line: CPU, load, memory, disk, pressure. CPU, load or
// memory the host could not read says "no reading".
func hostLine(h *fleet.HostNow) template.HTML {
	if h == nil || h.Minute == nil {
		return ""
	}
	m := h.Minute
	var parts []string
	if m.CPUAvgPct != nil {
		if m.CPUStealAvgPct != nil && *m.CPUStealAvgPct >= 0.5 {
			parts = append(parts, fmt.Sprintf("CPU %.0f%% (%.0f%% executing, %.0f%% steal)",
				*m.CPUAvgPct, max(0, *m.CPUAvgPct-*m.CPUStealAvgPct), *m.CPUStealAvgPct))
		} else {
			parts = append(parts, fmt.Sprintf("CPU %.0f%%", *m.CPUAvgPct))
		}
	} else {
		parts = append(parts, "CPU no reading")
	}
	if m.HasLoad() {
		parts = append(parts, fmt.Sprintf("load %.1f", m.Load1))
	} else {
		parts = append(parts, "load no reading")
	}
	if !m.HasMemory() {
		parts = append(parts, "RAM no reading")
	} else {
		parts = append(parts, fmt.Sprintf("RAM %.1f/%s", float64(m.MemTotal-m.MemAvailableMin)/(1<<30), gb(m.MemTotal)))
	}
	if m.DiskTotal > 0 {
		parts = append(parts, fmt.Sprintf("disk %.0f%% (%s free)", 100*h.DiskUsedFrac, gb(m.DiskAvailableMin)))
	}
	if m.DiskBusyAvgPct != nil && *m.DiskBusyAvgPct >= 50 {
		parts = append(parts, fmt.Sprintf("disk busy %.0f%%", *m.DiskBusyAvgPct))
	}
	if m.PSIMemSome != nil && *m.PSIMemSome >= 1 {
		parts = append(parts, fmt.Sprintf("memory pressure %.0f%%", *m.PSIMemSome))
	}
	s := template.HTML(template.HTMLEscapeString(strings.Join(parts, " · ")))
	if !h.Fresh {
		s += " · as of " + localTime(m.Minute, "short")
	}
	return s
}

type chartLegend struct {
	Color template.CSS
	Label string
}

type hostCard struct {
	Host string
	// Archivable: the host has a status row to archive (not only resource minutes left behind)
	Archivable                 bool
	Now                        *fleet.HostNow
	CPU, Mem, Load, Busy, Rate template.HTML
	CPULegend                  []chartLegend
	Agents                     []fleet.AgentTotal
	OOMs                       []fleet.OOMKill
}

// orderHostMonitoring returns a copy of hosts with any preferred hosts first, in their configured
// order (keeping the first occurrence of duplicates), and the rest after them in the order given.
func orderHostMonitoring(hosts, preferred []string) []string {
	out := slices.Clone(hosts)
	if len(preferred) == 0 {
		return out
	}
	priority := make(map[string]int, len(preferred))
	for _, name := range preferred {
		if name == "" {
			continue
		}
		if _, exists := priority[name]; !exists {
			priority[name] = len(priority)
		}
	}
	rank := func(name string) int {
		if r, ok := priority[name]; ok {
			return r
		}
		return len(priority)
	}
	slices.SortStableFunc(out, func(a, b string) int {
		return cmp.Compare(rank(a), rank(b))
	})
	return out
}

// hostResourcesPage charts each host over the last ?hours= (default 1) and ranks its agents.
// Archived hosts get no chart: they are listed at the end, each with Unarchive.
func hostResourcesPage(cfg Config, reg *fleet.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hours := 1
		if v := r.URL.Query().Get("hours"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 24*90 {
				http.Error(w, "bad hours: want 1 to 2160", http.StatusBadRequest)
				return
			}
			hours = n
		}
		now := cfg.Now()
		from := now.Add(-time.Duration(hours) * time.Hour)
		res, err := reg.HostResources(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		ooms, err := reg.OOMKills(r.Context(), from)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		hosts, err := reg.ListWithoutEntryCounts(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// archived hosts are listed apart, under Archived hosts, with no charts
		names := map[string]bool{}
		var order []string
		var archived []fleet.Host
		for _, b := range hosts {
			names[b.Report.Name] = true
			if b.Archived {
				archived = append(archived, b)
				continue
			}
			order = append(order, b.Report.Name)
		}
		var extra []string
		for name := range res {
			if !names[name] {
				extra = append(extra, name)
			}
		}
		slices.Sort(extra)
		order = orderHostMonitoring(append(order, extra...), cfg.HostMonitoringOrder)
		var cards []hostCard
		for _, host := range order {
			h := res[host]
			if h == nil {
				continue
			}
			c := hostCard{Host: host, Archivable: names[host], Now: h}
			hist, err := reg.HostHistory(r.Context(), host, from)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			var cpuAvg, cpuMax, cpuExec, cpuSteal, mem, paseo fleet.Series
			cpuAvg.Window, cpuMax.Window = "CPU average", "CPU peak"
			cpuExec.Window, cpuSteal.Window = "CPU executing", "CPU steal"
			mem.Window, paseo.Window = "memory used", "Paseo's memory"
			for _, m := range hist {
				if m.CPUAvgPct != nil {
					cpuAvg.Points = append(cpuAvg.Points, fleet.Point{At: m.Minute, Used: *m.CPUAvgPct})
					if m.CPUStealAvgPct != nil {
						cpuExec.Points = append(cpuExec.Points, fleet.Point{At: m.Minute, Used: max(0, *m.CPUAvgPct-*m.CPUStealAvgPct)})
					}
				}
				if m.CPUMaxPct != nil {
					cpuMax.Points = append(cpuMax.Points, fleet.Point{At: m.Minute, Used: *m.CPUMaxPct})
				}
				if m.CPUStealAvgPct != nil {
					cpuSteal.Points = append(cpuSteal.Points, fleet.Point{At: m.Minute, Used: *m.CPUStealAvgPct})
				}
				if m.HasMemory() {
					mem.Points = append(mem.Points, fleet.Point{At: m.Minute, Used: 100 * float64(m.MemTotal-m.MemAvailableMin) / float64(m.MemTotal)})
					if m.PaseoMemMax != nil {
						paseo.Points = append(paseo.Points, fleet.Point{At: m.Minute, Used: 100 * float64(*m.PaseoMemMax) / float64(m.MemTotal)})
					}
				}
			}
			if len(hist) > 0 {
				cpuSeries := nonEmpty(cpuAvg, cpuMax, cpuExec, cpuSteal)
				c.CPU = usageChart(cpuSeries, from, now)
				c.CPULegend = cpuChartLegend(cpuSeries)
				c.Mem = usageChart(nonEmpty(mem, paseo), from, now)
				c.Load, c.Busy, c.Rate = loadAndDiskCharts(hist, from, now)
			}
			if c.Agents, err = reg.TopAgents(r.Context(), host, from); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			for _, k := range ooms {
				if k.Host == host {
					c.OOMs = append(c.OOMs, k)
				}
			}
			cards = append(cards, c)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = hostResourcesTmpl.Execute(w, map[string]any{"Version": cfg.Version, "Short": short(cfg.Version), "Now": now,
			"Hours": hours, "Cards": cards, "Archived": archived})
	}
}

// loadAndDiskCharts charts a host's minutes: its load (the top line is its CPU count, where it
// saturates), its busiest disk's busy time, and its disks' throughput. A chart with nothing to
// show is empty.
func loadAndDiskCharts(hist []fleet.HostMinute, from, now time.Time) (load, busy, rate template.HTML) {
	var l1, l15, busyAvg, busyMax, read, write fleet.Series
	l1.Window, l15.Window, busyAvg.Window, busyMax.Window = "1-minute load", "15-minute load", "disk busy, average", "disk busy, peak"
	read.Window, write.Window = "read", "written"
	loadTop, rateTop := 1.0, 1.0
	for _, m := range hist {
		if m.CPUs > 0 && m.HasLoad() {
			l1.Points = append(l1.Points, fleet.Point{At: m.Minute, Used: m.Load1})
			l15.Points = append(l15.Points, fleet.Point{At: m.Minute, Used: m.Load15})
			loadTop = max(loadTop, float64(m.CPUs), m.Load1, m.Load15)
		}
		if m.DiskBusyAvgPct != nil {
			busyAvg.Points = append(busyAvg.Points, fleet.Point{At: m.Minute, Used: *m.DiskBusyAvgPct})
		}
		if m.DiskBusyMaxPct != nil {
			busyMax.Points = append(busyMax.Points, fleet.Point{At: m.Minute, Used: *m.DiskBusyMaxPct})
		}
		if m.DiskReadBps != nil && m.DiskWriteBps != nil {
			r, w := *m.DiskReadBps/(1<<20), *m.DiskWriteBps/(1<<20)
			read.Points = append(read.Points, fleet.Point{At: m.Minute, Used: r})
			write.Points = append(write.Points, fleet.Point{At: m.Minute, Used: w})
			rateTop = max(rateTop, r, w)
		}
	}
	fromLabel := labelAt(from, "day")
	if s := nonEmpty(l1, l15); len(s) > 0 {
		load = valueChart(s, from, now, loadTop, func(v float64) string { return fmt.Sprintf("%.1f", v) }, fromLabel, labelText("now"))
	}
	if s := nonEmpty(busyAvg, busyMax); len(s) > 0 {
		busy = usageChart(s, from, now)
	}
	if s := nonEmpty(read, write); len(s) > 0 {
		rate = valueChart(s, from, now, rateTop, func(v float64) string { return fmt.Sprintf("%.0f", v) }, fromLabel, labelText("now"))
	}
	return load, busy, rate
}

func cpuChartLegend(series []fleet.Series) []chartLegend {
	labels := map[string]string{
		"CPU average":   "average",
		"CPU peak":      "peak",
		"CPU executing": "executing",
		"CPU steal":     "steal",
	}
	out := make([]chartLegend, 0, len(series))
	for i, s := range series {
		label := labels[s.Window]
		if label == "" {
			label = s.Window
		}
		out = append(out, chartLegend{
			Color: template.CSS(chartColors[i%len(chartColors)]),
			Label: label,
		})
	}
	return out
}

func nonEmpty(ss ...fleet.Series) []fleet.Series {
	var out []fleet.Series
	for _, s := range ss {
		if len(s.Points) > 0 {
			out = append(out, s)
		}
	}
	return out
}

func hostResourcesAPI(reg *fleet.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		res, err := reg.HostResources(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, res)
	}
}
