package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/probe"
	"github.com/zachlatta/intelligence/internal/resources"
)

func seedHost(t *testing.T, d dbtest.DB) {
	t.Helper()
	sendReport(t, newServer(t, d, d.Owner, "v"), sampleReport)
	now := time.Now().UTC().Truncate(time.Minute)
	f := func(v float64) *float64 { return &v }
	u := func(v uint64) *uint64 { return &v }
	reg := fleet.New(d.Owner)
	for i := 30; i >= 1; i-- {
		m := now.Add(-time.Duration(i) * time.Minute)
		rep := resources.Report{
			Minutes: []resources.Minute{{Minute: m, Samples: 12, CPUs: 24, CPUAvgPct: f(float64(i)), CPUMaxPct: f(90), Load1: 2, Load5: 1.5, Load15: 1,
				MemTotal: 20 << 30, MemAvailableMin: 8 << 30, DiskTotal: 100 << 30, DiskAvailableMin: 25 << 30,
				PSIMemSome: f(0.5), OOMKills: u(0), PaseoMemMax: u(11 << 30),
				DiskReadBps: f(12 << 20), DiskWriteBps: f(3 << 20), DiskIOPS: f(250), DiskReadBpsMax: f(40 << 20), DiskWriteBpsMax: f(8 << 20),
				DiskBusyAvgPct: f(62), DiskBusyMaxPct: f(97),
				Filesystems: []resources.Filesystem{{Mount: "/", Device: "/dev/sda1", Type: "ext4", Total: 100 << 30, Available: 25 << 30},
					{Mount: "/srv/data", Device: "/dev/sdb1", Type: "xfs", Total: 2000 << 30, Available: 1500 << 30}}}},
			Agents: []resources.AgentMinute{{AgentID: agentA1, Minute: m, CPUSeconds: f(6), CPUSource: "ebpf", MemMax: 3 << 30, ProcessesMax: 4, Execs: u(10)}},
			Probe:  &resources.ProbeStatus{Running: true, Version: "v", Tracked: 99},
		}
		if i == 1 {
			rep.OOMs = []probe.OOM{{At: m, PID: 42, Comm: "node", AgentID: agentA1, AnonRSS: 9 << 30}}
		}
		if err := reg.RecordHost(t.Context(), "host-1", rep, m); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIndexShowsEachHostsResourcesAndAgentsMemory(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedHost(t, d)
	body := get(t, h, "/hosts", nil).Body.String()
	for _, want := range []string{`href="/resources#host-1"`, "CPU 1%", "load 2.0", "RAM 12.0/20.0 GB", "disk 75% (25.0 GB free)",
		"disk busy 62%", "3.0 GB"} {
		if !strings.Contains(body, want) {
			t.Errorf("index misses %q", want)
		}
	}
}

func TestResourcesPageChartsEachHostAndRanksAgents(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedHost(t, d)
	rec := get(t, h, "/resources", nil)
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"<title>Host monitoring · Intelligence</title>", "<h1>Host monitoring</h1>", `id="host-1"`, "<polyline", "Fix the", "3m 0s", "300 commands", "OOM kills", "node", "9.0 GB",
		"eBPF probe v", "Paseo",
		// load, disk I/O and every filesystem
		"<h3>Load</h3>", "load 2.0 · 1.5 · 1.0", "0.08 per CPU", "<h3>Disk I/O</h3>", "<h3>Disk throughput, MB/s</h3>", ">12</text>", "read 12.0 MB/s",
		"write 3.0 MB/s", "250 IOPS", "disk busy 62%", "<h3>Filesystems</h3>", "/srv/data", "xfs", "500.0 GB", "1500.0 GB", "25%", `class="chart-grid"`, "<thead>"} {
		if !strings.Contains(body, want) {
			t.Errorf("resources page misses %q", want)
		}
	}
	if rec := get(t, h, "/resources?hours=0", nil); rec.Code != 400 {
		t.Errorf("hours=0: %d", rec.Code)
	}
}

// With no ?hours=, the page shows the last hour, like /resources?hours=1.
func TestResourcesPageDefaultsToOneHour(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = func() time.Time { return t0 } })
	sendReport(t, h, sampleReport)
	f := func(v float64) *float64 { return &v }
	reg := fleet.New(d.Owner)
	record := func(at time.Time, agentID, comm string) {
		rep := resources.Report{
			Minutes: []resources.Minute{{Minute: at, Samples: 12, CPUs: 24, CPUAvgPct: f(20), MemTotal: 20 << 30, MemAvailableMin: 8 << 30}},
			Agents:  []resources.AgentMinute{{AgentID: agentID, Minute: at, CPUSeconds: f(6), CPUSource: "ebpf", MemMax: 3 << 30}},
			OOMs:    []probe.OOM{{At: at, PID: 42, Comm: comm, AgentID: agentID, AnonRSS: 9 << 30}},
		}
		if err := reg.RecordHost(t.Context(), "host-1", rep, at); err != nil {
			t.Fatal(err)
		}
	}
	record(t0.Add(-2*time.Hour), sampleReport.Paseo.Agents[1].ID, "older-oom")
	record(t0.Add(-10*time.Minute), agentA1, "recent-oom")

	var bodies [3]string
	cases := []struct {
		path    string
		on      string
		wantOld bool
	}{
		{"/resources", "1", false},
		{"/resources?hours=1", "1", false},
		{"/resources?hours=24", "24", true},
	}
	for i, tc := range cases {
		rec := get(t, h, tc.path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", tc.path, rec.Code)
		}
		body := rec.Body.String()
		bodies[i] = body
		for _, hrs := range []string{"1", "6", "24", "168", "720"} {
			sel := strings.Contains(body, `<a href="/resources?hours=`+hrs+`" class="on">`)
			if sel != (hrs == tc.on) {
				t.Errorf("%s: hours=%s selected = %v, want %v", tc.path, hrs, sel, hrs == tc.on)
			}
		}
		for _, want := range []string{"Fix the", "recent-oom"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s misses recent %q", tc.path, want)
			}
		}
		for _, old := range []string{"Write notes", "older-oom"} {
			if got := strings.Contains(body, old); got != tc.wantOld {
				t.Errorf("%s: contains %q = %v, want %v", tc.path, old, got, tc.wantOld)
			}
		}
	}
	if bodies[0] != bodies[1] {
		t.Errorf("/resources differs from /resources?hours=1")
	}
}

func TestHostResourcesAPI(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedHost(t, d)
	if body := get(t, h, "/api/hosts/resources", nil).Body.String(); !strings.Contains(body, `"host-1"`) || !strings.Contains(body, `"cpus":24`) {
		t.Errorf("api = %s", body)
	}
}

// The resources page was /hosts, before the home page's hosts took the name.
func TestHostsPageMovedToResources(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rec := get(t, h, "/hosts?hours=6", nil)
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/resources?hours=6" {
		t.Fatalf("status %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestResourcesPageHidesEBPFBannerWhenProbeUnsupported(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, sampleReport)
	now := time.Now().UTC().Truncate(time.Minute)
	f := func(v float64) *float64 { return &v }
	reg := fleet.New(d.Owner)

	// Seed a stale "probe not configured" row first (as older macOS clients sent), then send
	// an Unsupported report to verify RecordHost clears host_probes and /resources hides the banner.
	stale := resources.Report{
		Minutes: []resources.Minute{{Minute: now.Add(-time.Minute), Samples: 12, CPUs: 10, CPUAvgPct: f(15), MemTotal: 32 << 30, MemAvailableMin: 16 << 30}},
		Probe:   &resources.ProbeStatus{Running: false, Error: "probe not configured"},
	}
	if err := reg.RecordHost(t.Context(), "host-1", stale, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	rep := resources.Report{
		Minutes: []resources.Minute{{Minute: now, Samples: 12, CPUs: 10, CPUAvgPct: f(20), MemTotal: 32 << 30, MemAvailableMin: 16 << 30}},
		Agents:  []resources.AgentMinute{{AgentID: agentA1, Minute: now, CPUSeconds: f(12.5), CPUSource: "proc", MemMax: 2 << 30, ProcessesMax: 3}},
		Probe:   &resources.ProbeStatus{Unsupported: true},
	}
	if err := reg.RecordHost(t.Context(), "host-1", rep, now); err != nil {
		t.Fatal(err)
	}

	var probeRows int
	if err := d.Owner.QueryRow(t.Context(), "SELECT count(*) FROM host_probes WHERE host = 'host-1'").Scan(&probeRows); err != nil {
		t.Fatal(err)
	}
	if probeRows != 0 {
		t.Fatalf("host_probes rows = %d, want 0 after Unsupported report", probeRows)
	}

	body := get(t, h, "/resources", nil).Body.String()
	for _, forbidden := range []string{"eBPF probe not running", "probe not configured"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("resources page should not contain %q", forbidden)
		}
	}
	for _, want := range []string{"Fix the", "12.5s", "2.0 GB"} {
		if !strings.Contains(body, want) {
			t.Errorf("resources page missing sampled agent detail %q", want)
		}
	}
}

func TestResourcesPageOrdersPreferredHostsFirst(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Minute)
	f := func(v float64) *float64 { return &v }
	reg := fleet.New(d.Owner)

	// Seed hosts out of preferred order, including other hosts alphabetically before and after them.
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.HostMonitoringOrder = []string{"host-a", "host-b", "host-c"}
	})
	hosts := []string{"alpha", "host-c", "host-a", "host-b", "zeta"}
	for _, name := range hosts {
		rep := sampleReport
		rep.Name = name
		sendReport(t, h, rep)
		res := resources.Report{
			Minutes: []resources.Minute{{Minute: now, Samples: 12, CPUs: 8, CPUAvgPct: f(15), MemTotal: 16 << 30, MemAvailableMin: 8 << 30}},
		}
		if err := reg.RecordHost(t.Context(), name, res, now); err != nil {
			t.Fatal(err)
		}
	}

	assertOrder := func(srv http.Handler, wantOrder []string) {
		t.Helper()
		for _, path := range []string{"/resources", "/resources?hours=1", "/resources?hours=24"} {
			rec := get(t, srv, path, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status %d", path, rec.Code)
			}
			body := rec.Body.String()
			prev := -1
			for _, host := range wantOrder {
				marker := `<section class="card" id="` + host + `">`
				idx := strings.Index(body, marker)
				if idx < 0 {
					t.Fatalf("%s: missing card for %q", path, host)
				}
				if idx <= prev {
					t.Errorf("%s: host %q at %d appeared out of order (prev %d); want %v", path, host, idx, prev, wantOrder)
				}
				prev = idx
			}
		}
	}

	assertOrder(h, []string{"host-a", "host-b", "host-c", "alpha", "zeta"})

	// Without HostMonitoringOrder, hosts keep their default alphabetical order.
	hDefault := newServer(t, d, d.Owner, "v")
	assertOrder(hDefault, []string{"alpha", "host-a", "host-b", "host-c", "zeta"})
}

func TestOrderHostMonitoring(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		in        []string
		preferred []string
		want      []string
	}{
		{
			name:      "all preferred plus others",
			in:        []string{"alpha", "host-c", "host-a", "host-b", "zeta"},
			preferred: []string{"host-a", "host-b", "host-c"},
			want:      []string{"host-a", "host-b", "host-c", "alpha", "zeta"},
		},
		{
			name:      "preserves non-preferred order",
			in:        []string{"zeta", "host-c", "beta", "host-a", "alpha"},
			preferred: []string{"host-a", "host-b", "host-c"},
			want:      []string{"host-a", "host-c", "zeta", "beta", "alpha"},
		},
		{
			name:      "duplicate preferred keeps first occurrence",
			in:        []string{"host-c", "host-b", "host-a"},
			preferred: []string{"host-a", "host-b", "host-a", "host-c"},
			want:      []string{"host-a", "host-b", "host-c"},
		},
		{
			name:      "unset preferred preserves input order",
			in:        []string{"host-b", "host-a"},
			preferred: nil,
			want:      []string{"host-b", "host-a"},
		},
		{
			name:      "empty",
			in:        nil,
			preferred: []string{"host-a"},
			want:      nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := orderHostMonitoring(tc.in, tc.preferred)
			if !slices.Equal(got, tc.want) {
				t.Errorf("orderHostMonitoring(%v, %v) = %v, want %v", tc.in, tc.preferred, got, tc.want)
			}
		})
	}
}

func TestHostMonitoringShowsExecutingVsSteal(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, sampleReport)
	now := time.Now().UTC().Truncate(time.Minute)
	f := func(v float64) *float64 { return &v }
	reg := fleet.New(d.Owner)
	for i := 5; i >= 1; i-- {
		m := now.Add(-time.Duration(i) * time.Minute)
		rep := resources.Report{
			Minutes: []resources.Minute{{
				Minute:           m,
				Samples:          12,
				CPUs:             16,
				CPUAvgPct:        f(75),
				CPUMaxPct:        f(90),
				CPUStealAvgPct:   f(32),
				CPUStealMaxPct:   f(44),
				Load1:            4,
				Load5:            3,
				Load15:           2,
				MemTotal:         32 << 30,
				MemAvailableMin:  16 << 30,
				DiskTotal:        100 << 30,
				DiskAvailableMin: 50 << 30,
			}},
		}
		if err := reg.RecordHost(t.Context(), "host-1", rep, m); err != nil {
			t.Fatal(err)
		}
	}

	// SQL views expose steal and executing CPU.
	var curSteal, curStealMax, curExec float64
	if err := d.Owner.QueryRow(t.Context(),
		`SELECT cpu_steal_avg_pct, cpu_steal_max_pct, cpu_exec_avg_pct FROM host_current WHERE host = 'host-1'`).
		Scan(&curSteal, &curStealMax, &curExec); err != nil {
		t.Fatalf("host_current: %v", err)
	}
	if curSteal != 32 || curStealMax != 44 || curExec != 43 {
		t.Errorf("host_current steal/max/exec = %v/%v/%v, want 32/44/43", curSteal, curStealMax, curExec)
	}
	var daySteal, dayStealMax, dayExec float64
	if err := d.Owner.QueryRow(t.Context(),
		`SELECT cpu_steal_avg_pct, cpu_steal_max_pct, cpu_exec_avg_pct FROM host_days WHERE host = 'host-1' ORDER BY day DESC LIMIT 1`).
		Scan(&daySteal, &dayStealMax, &dayExec); err != nil {
		t.Fatalf("host_days: %v", err)
	}
	if daySteal != 32 || dayStealMax != 44 || dayExec != 43 {
		t.Errorf("host_days steal/max/exec = %v/%v/%v, want 32/44/43", daySteal, dayStealMax, dayExec)
	}

	// API includes steal and executing fields.
	api := get(t, h, "/api/hosts/resources", nil).Body.String()
	for _, want := range []string{`"cpuStealAvgPct":32`, `"cpuStealMaxPct":44`, `"cpuExecAvgPct":43`} {
		if !strings.Contains(api, want) {
			t.Errorf("/api/hosts/resources misses %q: %s", want, api)
		}
	}

	// /hosts summary line shows executing vs steal.
	hostsBody := get(t, h, "/hosts", nil).Body.String()
	if !strings.Contains(hostsBody, "CPU 75% (43% executing, 32% steal)") {
		t.Errorf("/hosts misses executing/steal summary")
	}

	// /resources shows summary, badge, and chart series + legend for executing and steal.
	resBody := get(t, h, "/resources", nil).Body.String()
	for _, want := range []string{
		"CPU 75% (43% executing, 32% steal)",
		"CPU 43% executing · 32% steal",
		"<title>CPU executing</title>",
		"<title>CPU steal</title>",
		">executing</span>",
		">steal</span>",
	} {
		if !strings.Contains(resBody, want) {
			t.Errorf("/resources misses %q", want)
		}
	}
}
