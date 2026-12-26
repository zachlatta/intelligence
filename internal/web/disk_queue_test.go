package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/capacity"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func sendCapacity(t *testing.T, b *rawHost, rep capacity.Report) {
	t.Helper()
	if ack := b.call(hostclient.Frame{Type: hostclient.CapacityFrame, Capacity: &rep}); ack.Error != "" {
		t.Fatalf("capacity frame: %s", ack.Error)
	}
}

func TestWorkflowQueueHoldsWhenHostLowOnDisk(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })

	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	const g = uint64(1 << 30)
	// Healthy CPU (15%) and memory (12 of 16 GiB free), but capacity DiskFree is 1.8 GiB (< 10 GiB default floor).
	hostMinuteWithSize(t, b, clock.Now(), 8, 15, 16*g, 12*g)
	sendCapacity(t, b, capacity.Report{
		Arch:           "amd64",
		CPUs:           8,
		MemTotal:       16 * g,
		DiskOf:         "home",
		DiskTotal:      100 * g,
		DiskFree:       18 * g / 10,
		SystemReserved: capacity.DefaultReserved,
	})

	runID := startRun(t, h, wf, "Low disk run")
	if s := runField(t, h, runID, "status"); s != "queued" {
		t.Fatalf("run status = %v, want queued", s)
	}
	wantReason := "host-1 is low on disk: 1.8 GiB free (needs 10 GiB)"
	if got := runField(t, h, runID, "queue_reason"); got != wantReason {
		t.Fatalf("queue_reason = %q, want %q", got, wantReason)
	}

	// The queue reason must appear in workflow_run_events (kind = 'queued').
	code, res := sqlPost(t, h, q(`SELECT text FROM workflow_run_events WHERE run_id = '`+runID+`' AND kind = 'queued' ORDER BY id DESC LIMIT 1`))
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("queued event query = %d %+v", code, res)
	}
	if text, _ := res.Rows[0][0].(string); !strings.Contains(text, wantReason) {
		t.Fatalf("queued event text = %q, want %q", text, wantReason)
	}

	// The Hosts page shows the same reason for host-1.
	page := get(t, h, "/hosts", nil).Body.String()
	if !strings.Contains(page, wantReason) {
		t.Fatalf("/hosts missing low-disk reason %q", wantReason)
	}

	// Once a fresh capacity report is above the 10 GiB floor, the run dequeues and /hosts clears the warning.
	clock.t = clock.t.Add(30 * time.Second)
	hostMinuteWithSize(t, b, clock.Now(), 8, 15, 16*g, 12*g)
	sendCapacity(t, b, capacity.Report{
		Arch:           "amd64",
		CPUs:           8,
		MemTotal:       16 * g,
		DiskOf:         "home",
		DiskTotal:      100 * g,
		DiskFree:       25 * g,
		SystemReserved: capacity.DefaultReserved,
	})

	if s := runField(t, h, runID, "status"); s == "queued" {
		t.Fatalf("run should dequeue after disk recovers, still queued: %v", runField(t, h, runID, "queue_reason"))
	}
	page = get(t, h, "/hosts", nil).Body.String()
	if strings.Contains(page, "is low on disk:") {
		t.Fatalf("/hosts should not show low-disk warning after disk recovers")
	}
}

func TestWorkflowQueueDiskFloorUsesFreshestRootOrCapacityAndSupportsOverrideAndReplacement(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })

	b1 := sendReport(t, h, hostReport("host-1", "/w/app"))
	b2 := sendReport(t, h, hostReport("host-2", "/w/app"))

	const g = uint64(1 << 30)
	cpu := 15.0
	// host-1 reports healthy capacity earlier, then a fresher root filesystem minute with 2.5 GiB free.
	sendCapacity(t, b1, capacity.Report{
		Arch:           "amd64",
		CPUs:           8,
		MemTotal:       16 * g,
		DiskOf:         "docker",
		DiskTotal:      100 * g,
		DiskFree:       50 * g,
		SystemReserved: capacity.DefaultReserved,
	})
	clock.t = clock.t.Add(30 * time.Second)
	rep := resources.Report{Minutes: []resources.Minute{{
		Minute:          clock.Now(),
		Samples:         12,
		CPUs:            8,
		CPUAvgPct:       &cpu,
		CPUMaxPct:       &cpu,
		Load1:           1,
		MemTotal:        16 * g,
		MemAvailableMin: 12 * g,
		Filesystems: []resources.Filesystem{{
			Mount:     "/",
			Device:    "/dev/nvme0n1p1",
			Type:      "ext4",
			Total:     100 * g,
			Available: 25 * g / 10,
		}},
	}}}
	if ack := b1.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	hostMinuteWithSize(t, b2, clock.Now(), 8, 15, 16*g, 12*g)
	sendCapacity(t, b2, capacity.Report{
		Arch:           "amd64",
		CPUs:           8,
		MemTotal:       16 * g,
		DiskOf:         "home",
		DiskTotal:      100 * g,
		DiskFree:       80 * g,
		SystemReserved: capacity.DefaultReserved,
	})

	// A run placed with host="auto" avoids low-disk host-1 and lands on host-2.
	wf1 := fixedWorkflow(t, h)
	code, autoRun := startRunOn(t, h, wf1, "Auto host avoids low disk", "auto")
	if code != http.StatusCreated {
		t.Fatalf("startRunOn auto = %d %s", code, autoRun)
	}
	if got := runField(t, h, autoRun, "host"); got != "host-2" {
		t.Fatalf("auto run host = %v, want host-2", got)
	}
	if s := runField(t, h, autoRun, "status"); s == "queued" {
		t.Fatalf("auto run on host-2 should start, got queued: %v", runField(t, h, autoRun, "queue_reason"))
	}

	// A named-host run on host-1 queues with the root filesystem free space.
	run1 := startNamed(t, h, wf1, "Named host low root", "host-1")
	if s := runField(t, h, run1, "status"); s != "queued" {
		t.Fatalf("run1 status = %v, want queued", s)
	}
	wantReason := "host-1 is low on disk: 2.5 GiB free (needs 10 GiB)"
	if got := runField(t, h, run1, "queue_reason"); got != wantReason {
		t.Fatalf("run1 queue_reason = %q, want %q", got, wantReason)
	}

	// Per-host override minDiskFreeBytes=0 disables the disk floor on host-1 and immediately dequeues run1.
	if rec := call(t, h, http.MethodPut, "/api/hosts/host-1/admission", `{"minDiskFreeBytes":0}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT minDiskFreeBytes=0 = %d %s", rec.Code, rec.Body)
	}
	if s := runField(t, h, run1, "status"); s == "queued" {
		t.Fatalf("run1 should dequeue when minDiskFreeBytes=0 override is set, still queued: %v", runField(t, h, run1, "queue_reason"))
	}
}

func TestImmediateAndStartNowHoldWhenHostLowOnDisk(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })

	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")

	immDef := workflow.Starting
	immDef.Priority = workflow.PriorityImmediate
	immDef.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wfImm := createWorkflow(t, h, immDef)

	const g = uint64(1 << 30)
	hostMinuteWithSize(t, b, clock.Now(), 8, 15, 16*g, 12*g)
	sendCapacity(t, b, capacity.Report{
		Arch:           "amd64",
		CPUs:           8,
		MemTotal:       16 * g,
		DiskOf:         "home",
		DiskTotal:      100 * g,
		DiskFree:       18 * g / 10,
		SystemReserved: capacity.DefaultReserved,
	})

	wantReason := "host-1 is low on disk: 1.8 GiB free (needs 10 GiB)"

	// Immediate-priority run stays queued on low disk even without any per-host override.
	immID := startRun(t, h, wfImm, "Immediate on low-disk host")
	if s := runField(t, h, immID, "status"); s != "queued" {
		t.Fatalf("immediate run status = %v, want queued", s)
	}
	if got := runField(t, h, immID, "queue_reason"); got != wantReason {
		t.Fatalf("immediate run queue_reason = %q, want %q", got, wantReason)
	}

	// Start now returns 409 Conflict with the disk reason.
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+immID+"/start", `{}`, sameOriginFetch)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), wantReason) {
		t.Fatalf("StartNow on low-disk host = %d %q, want 409 containing %q", rec.Code, rec.Body.String(), wantReason)
	}

	// A queued run already marked started_by_hand also stays queued during startNext while disk is low.
	ownerExec(t, d, "UPDATE workflow_runs SET started_by_hand = true WHERE id = $1", immID)
	clock.t = clock.t.Add(30 * time.Second)
	hostMinuteWithSize(t, b, clock.Now(), 8, 15, 16*g, 12*g)
	if s := runField(t, h, immID, "status"); s != "queued" {
		t.Fatalf("started_by_hand run should remain queued on low disk, got %v", s)
	}

	// Once a fresh report is above the floor, the run dequeues.
	clock.t = clock.t.Add(30 * time.Second)
	sendCapacity(t, b, capacity.Report{
		Arch:           "amd64",
		CPUs:           8,
		MemTotal:       16 * g,
		DiskOf:         "home",
		DiskTotal:      100 * g,
		DiskFree:       25 * g,
		SystemReserved: capacity.DefaultReserved,
	})
	if s := runField(t, h, immID, "status"); s == "queued" {
		t.Fatalf("immediate/started_by_hand run should dequeue once disk recovers, still queued: %v", runField(t, h, immID, "queue_reason"))
	}
}

func TestCaptureLowDiskQueueDemo(t *testing.T) {
	t.Parallel()
	out := os.Getenv("LOW_DISK_DEMO_OUT")
	chrome := os.Getenv("DEMO_CHROME")
	if out == "" || chrome == "" {
		t.Skip("LOW_DISK_DEMO_OUT or DEMO_CHROME not set")
	}
	h, _ := dbServer(t)
	b1 := sendReport(t, h, hostclient.Report{Name: "build-box", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true, Version: "1.0"}})
	b2 := sendReport(t, h, hostclient.Report{Name: "worker-box", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true, Version: "1.0"}})

	const g = uint64(1 << 30)
	now := time.Now().UTC().Truncate(time.Minute)
	cpu1, cpu2 := 18.0, 22.0
	rep1 := resources.Report{Minutes: []resources.Minute{{
		Minute: now, Samples: 12, CPUs: 8, CPUAvgPct: &cpu1, CPUMaxPct: &cpu1, Load1: 0.9,
		MemTotal: 32 * g, MemAvailableMin: 21 * g, DiskTotal: 200 * g, DiskAvailableMin: 18 * g / 10,
		Filesystems: []resources.Filesystem{{Mount: "/", Device: "/dev/nvme0n1p1", Type: "ext4", Total: 200 * g, Available: 18 * g / 10}},
	}}}
	if ack := b1.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep1}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rep2 := resources.Report{Minutes: []resources.Minute{{
		Minute: now, Samples: 12, CPUs: 16, CPUAvgPct: &cpu2, CPUMaxPct: &cpu2, Load1: 1.4,
		MemTotal: 64 * g, MemAvailableMin: 48 * g, DiskTotal: 500 * g, DiskAvailableMin: 310 * g,
		Filesystems: []resources.Filesystem{{Mount: "/", Device: "/dev/nvme0n1p1", Type: "ext4", Total: 500 * g, Available: 310 * g}},
	}}}
	if ack := b2.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep2}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(h.(*testServer).cookie)
		h.ServeHTTP(w, r)
	}))
	defer ts.Close()

	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--hide-scrollbars",
		"--window-size=960,540", "--screenshot="+out, ts.URL+"/hosts")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("chrome screenshot failed: %v\n%s", err, b)
	}
}
