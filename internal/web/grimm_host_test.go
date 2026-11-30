package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/probe"
	"github.com/zachlatta/intelligence/internal/resources"
)

func TestGrimmHostResourcesViewAndAssets(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	d := h.(*testServer).d

	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":8}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID, URL string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)

	// The hosts UI's style and slots are served; the single-host widget it replaced is gone.
	if css := get(t, h, "/grimm_hosts.css", nil); css.Code != http.StatusOK || !strings.Contains(css.Body.String(), ".g-hchip") {
		t.Fatalf("grimm_hosts.css: %d", css.Code)
	}
	if js := get(t, h, "/grimm_host.js", nil); js.Code == http.StatusOK && strings.Contains(js.Header().Get("Content-Type"), "javascript") {
		t.Errorf("/grimm_host.js is still served")
	}
	page := get(t, h, created.URL, nil).Body.String()
	for _, want := range []string{`/grimm_hosts.css`, `id="g-mgr-host"`, `id="g-hosts-strip"`, `id="g-host-sheet"`} {
		if !strings.Contains(page, want) {
			t.Errorf("session page missing %s", want)
		}
	}
	for _, gone := range []string{`/grimm_host.js`, `/grimm_host.css`, `id="g-host"`, `id="g-more-host"`} {
		if strings.Contains(page, gone) {
			t.Errorf("session page still has %s", gone)
		}
	}

	// Before any host resource reading, the view still returns a row with has_reading = false.
	q := `SELECT to_jsonb(r) FROM grimm_host_resources r WHERE session_id = '` + created.ID + `'`
	before := sqlQuery(t, h, q)
	if len(before) != 1 {
		t.Fatalf("expected 1 row before reading, got %d", len(before))
	}
	var row map[string]any
	_ = json.Unmarshal(before[0][0], &row)
	if row["host"] != "host-1" || row["has_reading"] != false {
		t.Fatalf("before reading = %+v", row)
	}

	// Add a manager and a worker so session_agents has data to join against agent_minutes.
	for _, stmt := range []string{
		`INSERT INTO grimm_managers (session_id, account_id, epoch, host, agent_id, provider, model, status)
		 SELECT id, account_id, 1, host, 'mgr-1', 'claude', 'claude-opus-5-5', 'live' FROM grimm_sessions WHERE id = $1
		 ON CONFLICT (session_id, epoch) DO UPDATE SET agent_id = EXCLUDED.agent_id, status = EXCLUDED.status`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, host, agent_id, status)
		 SELECT id, account_id, 'nova', 'builder', 'claude', 'claude-opus-5-5', host, 'wk-1', 'running' FROM grimm_sessions WHERE id = $1`,
	} {
		if _, err := d.Owner.Exec(t.Context(), stmt, created.ID); err != nil {
			t.Fatalf("seed agents: %v", err)
		}
	}

	// Open the SSE stream before sending the host resource frame to verify live push.
	srv := serve(t, h)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/grimm/sessions/"+created.ID+"/stream", nil)
	req.AddCookie(h.(*testServer).cookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	events := make(chan [2]string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 4<<20)
		var ev string
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				ev = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				events <- [2]string{ev, v}
			}
		}
		close(events)
	}()

	// Send a host resource report frame over the host stream.
	now := time.Now().UTC().Truncate(time.Minute)
	f64 := func(v float64) *float64 { return &v }
	u64 := func(v uint64) *uint64 { return &v }
	hostRep := resources.Report{
		Minutes: []resources.Minute{{
			Minute:           now,
			Samples:          12,
			CPUs:             16,
			CPUAvgPct:        f64(38.4),
			CPUMaxPct:        f64(71.2),
			Load1:            6.4,
			Load5:            5.2,
			Load15:           4.1,
			MemTotal:         64 << 30,
			MemAvailableMin:  24 << 30,
			SwapTotal:        8 << 30,
			SwapUsedMax:      1 << 30,
			DiskTotal:        500 << 30,
			DiskAvailableMin: 120 << 30,
			PSICPUSome:       f64(2.5),
			PSIMemSome:       f64(1.2),
			PSIMemFull:       f64(0.3),
			PSIIOSome:        f64(4.8),
			PSIIOFull:        f64(0.9),
			OOMKills:         u64(1),
			PaseoMemMax:      u64(12 << 30),
			PaseoMemPeak:     u64(14 << 30),
			PaseoOOMKills:    u64(0),
			DiskReadBps:      f64(45 << 20),
			DiskWriteBps:     f64(22 << 20),
			DiskIOPS:         f64(340),
			DiskBusyAvgPct:   f64(18.5),
			DiskBusyMaxPct:   f64(44.0),
			Filesystems: []resources.Filesystem{
				{Mount: "/", Device: "/dev/nvme0n1p2", Type: "ext4", Total: 500 << 30, Available: 120 << 30},
				{Mount: "/data", Device: "/dev/nvme1n1", Type: "xfs", Total: 1000 << 30, Available: 400 << 30},
			},
		}},
		Agents: []resources.AgentMinute{
			{AgentID: "wk-1", Minute: now, CPUSeconds: f64(48.2), CPUSource: "ebpf", MemMax: 4 << 30, ProcessesMax: 12, Execs: u64(42)},
			{AgentID: "mgr-1", Minute: now, CPUSeconds: f64(9.1), CPUSource: "ebpf", MemMax: 1 << 30, ProcessesMax: 4, Execs: u64(7)},
		},
		OOMs: []probe.OOM{
			{At: now, PID: 4242, Comm: "go-test", AgentID: "wk-1", AnonRSS: 3 << 30},
		},
		Probe: &resources.ProbeStatus{Running: true, Version: "abc1234", Tracked: 42},
	}
	if ack := stream.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &hostRep}); ack.Error != "" {
		t.Fatalf("host frame: %s", ack.Error)
	}

	// Verify SSE pushes a host_resources event promptly.
	gotPush := false
	for !gotPush {
		select {
		case e, open := <-events:
			if !open {
				t.Fatal("stream closed before host_resources event")
			}
			if e[0] == "host_resources" && strings.Contains(e[1], `"host":"host-1"`) {
				gotPush = true
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for host_resources SSE event")
		}
	}

	// Re-query grimm_host_resources via /api/sql and verify all fields.
	after := sqlQuery(t, h, q)
	if len(after) != 1 {
		t.Fatalf("expected 1 row after reading, got %d", len(after))
	}
	var full struct {
		Host         string  `json:"host"`
		HasReading   bool    `json:"has_reading"`
		Fresh        bool    `json:"fresh"`
		CPUs         int     `json:"cpus"`
		CPUAvgPct    float64 `json:"cpu_avg_pct"`
		CPUMaxPct    float64 `json:"cpu_max_pct"`
		Load1        float64 `json:"load1"`
		Load5        float64 `json:"load5"`
		Load15       float64 `json:"load15"`
		Load1PerCPU  float64 `json:"load1_per_cpu"`
		MemTotal     int64   `json:"mem_total"`
		SwapTotal    int64   `json:"swap_total"`
		PaseoMemMax  int64   `json:"paseo_mem_max"`
		DiskBusyAvg  float64 `json:"disk_busy_avg_pct"`
		PSIMemSome   float64 `json:"psi_mem_some"`
		ProbeRunning bool    `json:"probe_running"`
		Filesystems  []struct {
			Mount    string  `json:"mount"`
			UsedFrac float64 `json:"used_frac"`
		} `json:"filesystems"`
		RecentOOMs []struct {
			Comm string `json:"comm"`
		} `json:"recent_ooms"`
		SessionAgents []struct {
			Name       string  `json:"name"`
			Role       string  `json:"role"`
			MemMax     int64   `json:"mem_max"`
			CPUSeconds float64 `json:"cpu_seconds"`
		} `json:"session_agents"`
	}
	if err := json.Unmarshal(after[0][0], &full); err != nil {
		t.Fatalf("unmarshal view row: %v\n%s", err, after[0][0])
	}
	if !full.HasReading || !full.Fresh || full.CPUs != 16 || full.CPUAvgPct < 38 || full.PaseoMemMax != 12<<30 || !full.ProbeRunning {
		t.Fatalf("unexpected view fields: %+v", full)
	}
	if len(full.Filesystems) != 2 {
		t.Fatalf("filesystems = %+v, want 2", full.Filesystems)
	}
	if len(full.RecentOOMs) != 1 || full.RecentOOMs[0].Comm != "go-test" {
		t.Fatalf("recent_ooms = %+v", full.RecentOOMs)
	}
	if len(full.SessionAgents) != 2 || full.SessionAgents[0].Name != "nova" {
		t.Fatalf("session_agents = %+v, want nova first", full.SessionAgents)
	}
}

func sqlQuery(t *testing.T, h http.Handler, query string) [][]json.RawMessage {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"query": query})
	rec := call(t, h, "POST", "/api/sql", string(b), sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/sql: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Rows [][]json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode sql: %v", err)
	}
	return out.Rows
}

// The badge, chips and sheet render the stream's hosts payload (ts/grimm/hosts.ts).
func TestGrimmHostsBadgeChipsAndSheet(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_hosts.test.ts", "")
}
