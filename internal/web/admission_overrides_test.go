package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func hostMinuteWithSize(t *testing.T, b *rawHost, minute time.Time, cpus int, cpu float64, memTotal, memAvail uint64) {
	t.Helper()
	rep := resources.Report{Minutes: []resources.Minute{{
		Minute:          minute,
		Samples:         12,
		CPUs:            cpus,
		CPUAvgPct:       &cpu,
		CPUMaxPct:       &cpu,
		Load1:           1,
		MemTotal:        memTotal,
		MemAvailableMin: memAvail,
	}}}
	if ack := b.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

func TestHostAdmissionOverrideAPIAndHostsPage(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())

	// Initially /hosts shows global defaults and no override badge.
	page := get(t, h, "/hosts", nil).Body.String()
	if !strings.Contains(page, "Admission limits: global defaults") {
		t.Fatalf("/hosts should show global defaults when no override exists")
	}

	// Set an override via browser session JSON API.
	body := `{"maxConcurrentRuns":2,"cpuPct":70,"memPct":75,"memPeakPct":90,"loadPerCpu":1.0,"reservedMemoryBytes":4294967296,"reservedCpus":2,"note":"Reserve headroom for browser"}`
	if rec := call(t, h, http.MethodPut, "/api/hosts/host-1/admission", body, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT /api/hosts/host-1/admission = %d %s", rec.Code, rec.Body)
	}

	// Readable via read-only SQL.
	code, r := sqlPost(t, h, q(`SELECT max_concurrent_runs, cpu_pct, mem_pct, mem_peak_pct, load_per_cpu, reserved_memory_bytes, reserved_cpus, note FROM host_admission_overrides WHERE host = 'host-1'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("host_admission_overrides SQL = %d %+v", code, r)
	}
	if r.Rows[0][0] != float64(2) || r.Rows[0][5] != float64(4294967296) || r.Rows[0][6] != float64(2) || r.Rows[0][7] != "Reserve headroom for browser" {
		t.Fatalf("unexpected override row: %+v", r.Rows[0])
	}

	// Shown on /hosts page and in /api/hosts JSON.
	page = get(t, h, "/hosts", nil).Body.String()
	for _, want := range []string{"admission override", "max 2 runs", "CPU 70%", "reserve 4.0 GiB RAM", "reserve 2.0 CPUs", "Reserve headroom for browser"} {
		if !strings.Contains(page, want) {
			t.Errorf("/hosts missing %q", want)
		}
	}
	apiRes := get(t, h, "/api/hosts", nil)
	var hosts []map[string]any
	if err := json.Unmarshal(apiRes.Body.Bytes(), &hosts); err != nil || len(hosts) != 1 {
		t.Fatalf("GET /api/hosts = %d %v", apiRes.Code, err)
	}
	if hosts[0]["admissionOverride"] == nil {
		t.Fatalf("/api/hosts missing admissionOverride: %+v", hosts[0])
	}

	// Validation & auth checks.
	ownerExec(t, d, "INSERT INTO hosts (name, last_seen) VALUES ('other-host', now())")
	if rec := call(t, h, http.MethodPut, "/api/hosts/other-host/admission", body, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Errorf("other account's host = %d, want 404", rec.Code)
	}
	for _, bad := range []string{
		`{"maxConcurrentRuns":-1}`,
		`{"cpuPct":101}`,
		`{"memPct":-5}`,
		`{"reservedMemoryBytes":-1}`,
		`{"reservedCpus":-1}`,
		`{"unknownField":1}`,
	} {
		if rec := call(t, h, http.MethodPut, "/api/hosts/host-1/admission", bad, sameOriginFetch); rec.Code != http.StatusBadRequest {
			t.Errorf("bad body %s = %d, want 400", bad, rec.Code)
		}
	}
	if rec := call(t, h, http.MethodPut, "/api/hosts/host-1/admission", body, map[string]string{
		"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site",
	}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site PUT = %d, want 403", rec.Code)
	}

	// Clear override via DELETE; /hosts returns to global defaults.
	if rec := call(t, h, http.MethodDelete, "/api/hosts/host-1/admission", "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/hosts/host-1/admission = %d %s", rec.Code, rec.Body)
	}
	code, r = sqlPost(t, h, q(`SELECT count(*) FROM host_admission_overrides WHERE host = 'host-1'`))
	if code != http.StatusOK || r.Rows[0][0] != float64(0) {
		t.Fatalf("override not cleared: %d %+v", code, r)
	}
	page = get(t, h, "/hosts", nil).Body.String()
	if !strings.Contains(page, "Admission limits: global defaults") {
		t.Errorf("/hosts should return to global defaults after DELETE")
	}
}

func TestHostAdmissionOverridePrecedenceAndReservedFloorEndToEnd(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })

	// Enroll two hosts: host-1 (with conservative override) and host-2 (global defaults).
	sendReport(t, h, wfReport())
	rep2 := wfReport()
	rep2.Name = "host-2"
	sendReport(t, h, rep2)

	b1 := openStream(t, h, "host-1")
	b2 := openStream(t, h, "host-2")

	wf1 := fixedWorkflow(t, h)
	def2 := workflow.Starting
	def2.Host = "host-2"
	def2.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf2 := createWorkflow(t, h, def2)

	// Set reserved memory floor of 4 GiB and maxConcurrentRuns=1 on host-1.
	ovBody := `{"maxConcurrentRuns":1,"reservedMemoryBytes":4294967296,"reservedCpus":2,"note":"Keep headroom free"}`
	if rec := call(t, h, http.MethodPut, "/api/hosts/host-1/admission", ovBody, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT admission override = %d %s", rec.Code, rec.Body)
	}

	// Both hosts report 16 GiB RAM with 6 GiB free (62.5% used; a 4 GiB run reaches 87.5% peak,
	// under global 80%/95% limits, but leaves only 2 GiB free at peak — below host-1's 4 GiB floor).
	const g = uint64(1 << 30)
	now := clock.Now()
	hostMinuteWithSize(t, b1, now.Add(-time.Minute), 8, 20, 16*g, 6*g)
	hostMinuteWithSize(t, b2, now.Add(-time.Minute), 8, 20, 16*g, 6*g)

	// host-1 queues because 6 GiB free minus 4 GiB peak = 2.0 GiB < 4.0 GiB reserved floor.
	run1 := startNamed(t, h, wf1, "Run on overridden host", "host-1")
	if s := runField(t, h, run1, "status"); s != "queued" {
		t.Fatalf("host-1 run status = %v, want queued (reserved floor)", s)
	}
	reason1 := runField(t, h, run1, "queue_reason").(string)
	if !strings.Contains(reason1, "4.0 GiB") || !strings.Contains(reason1, "host override") {
		t.Fatalf("host-1 queue_reason = %q, want reserved floor + host override", reason1)
	}

	// host-2 has no override, so the exact same 6 GiB free admits immediately!
	run2 := startRun(t, h, wf2, "Run on default host")
	if s := runField(t, h, run2, "status"); s == "queued" {
		t.Fatalf("host-2 (no override) should admit, but queued with: %v", runField(t, h, run2, "queue_reason"))
	}

	// Clearing host-1's override immediately dequeues run1 without a redeploy!
	if rec := call(t, h, http.MethodDelete, "/api/hosts/host-1/admission", "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE admission override = %d %s", rec.Code, rec.Body)
	}
	if s := runField(t, h, run1, "status"); s == "queued" {
		t.Fatalf("clearing override should admit run1, still queued: %v", runField(t, h, run1, "queue_reason"))
	}

	// Re-apply maxConcurrentRuns=1 on host-1 (with plenty of RAM/CPU) -> 2nd run queues on concurrency override.
	hostMinuteWithSize(t, b1, now, 8, 10, 32*g, 24*g)
	if rec := call(t, h, http.MethodPut, "/api/hosts/host-1/admission", `{"maxConcurrentRuns":1}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT maxConcurrentRuns=1 = %d %s", rec.Code, rec.Body)
	}
	run1b := startNamed(t, h, wf1, "Second run hits maxConcurrentRuns", "host-1")
	if s := runField(t, h, run1b, "status"); s != "queued" {
		t.Fatalf("2nd run on host-1 with maxConcurrentRuns=1 status = %v, want queued", s)
	}
	reason1b := runField(t, h, run1b, "queue_reason").(string)
	if !strings.Contains(reason1b, "concurrency 1 of 1") || !strings.Contains(reason1b, "host override") {
		t.Fatalf("2nd run queue_reason = %q, want concurrency override", reason1b)
	}
}

func TestImmediateAndStartedByHandRespectHardOverrides(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })

	sendReport(t, h, wfReport())
	rep2 := wfReport()
	rep2.Name = "host-2"
	sendReport(t, h, rep2)
	b1 := openStream(t, h, "host-1")
	b2 := openStream(t, h, "host-2")

	// Immediate workflows on host-1 (hard overrides) and host-2 (no overrides).
	immDef1 := workflow.Starting
	immDef1.Priority = workflow.PriorityImmediate
	immDef1.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wfImm1 := createWorkflow(t, h, immDef1)

	immDef2 := immDef1
	immDef2.Host = "host-2"
	wfImm2 := createWorkflow(t, h, immDef2)

	// Set hard overrides on host-1: 4 GiB reserved RAM, 2 reserved CPUs, max 1 concurrent run.
	ovBody := `{"maxConcurrentRuns":1,"reservedMemoryBytes":4294967296,"reservedCpus":2}`
	if rec := call(t, h, http.MethodPut, "/api/hosts/host-1/admission", ovBody, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT admission override = %d %s", rec.Code, rec.Body)
	}

	// Both hosts report 16 GiB RAM, 6 GiB free (4 GiB peak leaves 2 GiB < 4 GiB floor) and 92% CPU.
	const g = uint64(1 << 30)
	now := clock.Now()
	hostMinuteWithSize(t, b1, now.Add(-time.Minute), 8, 92, 16*g, 6*g)
	hostMinuteWithSize(t, b2, now.Add(-time.Minute), 8, 92, 16*g, 6*g)

	// host-1 immediate run MUST queue on hard overrides (reserved RAM + reserved CPUs).
	imm1 := startNamed(t, h, wfImm1, "Immediate on guarded host", "host-1")
	if s := runField(t, h, imm1, "status"); s != "queued" {
		t.Fatalf("immediate run on guarded host status = %v, want queued", s)
	}
	reason := runField(t, h, imm1, "queue_reason").(string)
	if !strings.Contains(reason, "4.0 GiB") || !strings.Contains(reason, "2.0 CPUs") || !strings.Contains(reason, "host override") {
		t.Fatalf("immediate run queue_reason = %q, want reserved RAM + CPU host override", reason)
	}

	// StartNow (started-by-hand) on host-1 MUST also be refused (409) while hard overrides hold.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+imm1+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("StartNow breaching hard overrides = %d %s, want 409", rec.Code, rec.Body)
	}

	// Even if a queued run is already marked started_by_hand, startNext must hold it while
	// hard overrides are violated (sending a fresh busy minute triggers startNext).
	ownerExec(t, d, "UPDATE workflow_runs SET started_by_hand = true WHERE id = $1", imm1)
	hostMinuteWithSize(t, b1, now, 8, 92, 16*g, 6*g)
	if s := runField(t, h, imm1, "status"); s != "queued" {
		t.Fatalf("started_by_hand run should remain queued while hard overrides hold, got %v", s)
	}

	// host-2 has NO overrides: immediate run bypasses the 92% CPU / memory load immediately!
	imm2 := startRun(t, h, wfImm2, "Immediate on default host")
	if s := runField(t, h, imm2, "status"); s == "queued" {
		t.Fatalf("immediate run on default host should bypass load, but queued: %v", runField(t, h, imm2, "queue_reason"))
	}

	// Once host-1 has headroom (20% CPU, 12 GiB free), imm1 dequeues and starts; a 2nd immediate
	// run then queues on max_concurrent_runs=1!
	clock.Add(time.Minute)
	hostMinuteWithSize(t, b1, clock.Now(), 8, 20, 16*g, 12*g)
	if s := runField(t, h, imm1, "status"); s == "queued" {
		t.Fatalf("imm1 should dequeue once headroom returns, still queued: %v", runField(t, h, imm1, "queue_reason"))
	}
	imm1b := startNamed(t, h, wfImm1, "Second immediate hits maxConcurrentRuns", "host-1")
	if s := runField(t, h, imm1b, "status"); s != "queued" {
		t.Fatalf("2nd immediate run with maxConcurrentRuns=1 status = %v, want queued", s)
	}
	if r := runField(t, h, imm1b, "queue_reason").(string); !strings.Contains(r, "concurrency 1 of 1") || !strings.Contains(r, "host override") {
		t.Fatalf("2nd immediate run queue_reason = %q, want concurrency host override", r)
	}
}

func TestRealAdmissionDecisionsEmitLogs(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	var mu sync.Mutex
	var logs []string
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = clock.Now
		c.QueueInterval = time.Hour
		c.AdmissionLogf = func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		}
	})

	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")
	wfNorm := fixedWorkflow(t, h)
	immDef := workflow.Starting
	immDef.Priority = workflow.PriorityImmediate
	immDef.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wfImm := createWorkflow(t, h, immDef)

	// 1) Immediate creation admitted on default host -> logs decision=admit overrides=none.
	const g = uint64(1 << 30)
	now := clock.Now()
	hostMinuteWithSize(t, b, now.Add(-time.Minute), 8, 20, 32*g, 24*g)
	_ = startRun(t, h, wfImm, "Immediate admit")
	startedOrchestrator(t, b, "orch-immediate") // the next heavy run waits while this one starts

	// 2) Set override (reserved 4 GiB) and tight memory -> normal run queues (decision=queue),
	//    another busy minute holds it in startNext (decision=hold), and clearing the override
	//    dequeues it in startNext (decision=dequeue).
	if rec := call(t, h, http.MethodPut, "/api/hosts/host-1/admission", `{"reservedMemoryBytes":4294967296}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT override = %d %s", rec.Code, rec.Body)
	}
	hostMinuteWithSize(t, b, now, 8, 20, 32*g, 10*g)
	queued := startRun(t, h, wfNorm, "Queued by reserved floor")
	clock.Add(time.Minute)
	hostMinuteWithSize(t, b, clock.Now(), 8, 20, 32*g, 10*g) // triggers startNext -> decision=hold
	if rec := call(t, h, http.MethodDelete, "/api/hosts/host-1/admission", "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE override = %d %s", rec.Code, rec.Body)
	} // triggers startNext -> decision=dequeue

	mu.Lock()
	snapshot := append([]string(nil), logs...)
	mu.Unlock()

	has := func(subs ...string) bool {
		for _, line := range snapshot {
			ok := true
			for _, s := range subs {
				if !strings.Contains(line, s) {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
		return false
	}
	if !has("workflow admission:", "host=host-1", "decision=admit", "overrides=none", "immediate priority") {
		t.Errorf("missing immediate admit log in:\n%s", strings.Join(snapshot, "\n"))
	}
	if !has("workflow admission:", "host=host-1", "decision=queue", "overrides=reserve_mem=4.0GiB", "4.0 GiB") {
		t.Errorf("missing queue log with override summary in:\n%s", strings.Join(snapshot, "\n"))
	}
	if !has("workflow admission:", "host=host-1", "run="+queued, "decision=hold", "overrides=reserve_mem=4.0GiB") {
		t.Errorf("missing hold log for queued run in:\n%s", strings.Join(snapshot, "\n"))
	}
	if !has("workflow admission:", "host=host-1", "run="+queued, "decision=dequeue", "overrides=none") {
		t.Errorf("missing dequeue log for queued run in:\n%s", strings.Join(snapshot, "\n"))
	}
}

// Captures a What's New screenshot from a local throwaway instance when ADMISSION_OVERRIDES_DEMO_OUT is set.
func TestCaptureAdmissionOverridesDemo(t *testing.T) {
	t.Parallel()
	out := os.Getenv("ADMISSION_OVERRIDES_DEMO_OUT")
	if out == "" {
		t.Skip("ADMISSION_OVERRIDES_DEMO_OUT not set")
	}
	h, _ := dbServer(t)
	rep1 := hostclient.Report{Name: "build-box", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true, Version: "1.0"}}
	sendReport(t, h, rep1)
	rep2 := hostclient.Report{Name: "overflow-box", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true, Version: "1.0"}}
	sendReport(t, h, rep2)
	b1 := openStream(t, h, "build-box")
	b2 := openStream(t, h, "overflow-box")
	const g = uint64(1 << 30)
	now := time.Now().UTC().Truncate(time.Minute)
	hostMinuteWithSize(t, b1, now, 8, 34, 32*g, 18*g)
	hostMinuteWithSize(t, b2, now, 8, 22, 16*g, 9*g)

	ovBody := `{"maxConcurrentRuns":2,"cpuPct":70,"memPct":75,"memPeakPct":90,"loadPerCpu":1.0,"reservedMemoryBytes":4294967296,"reservedCpus":2,"note":"Reserve headroom for browser automation"}`
	if rec := call(t, h, http.MethodPut, "/api/hosts/overflow-box/admission", ovBody, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT admission override = %d %s", rec.Code, rec.Body)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(h.(*testServer).cookie)
		h.ServeHTTP(w, r)
	}))
	defer ts.Close()

	chrome := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	cmd := exec.Command(chrome, "--headless=new", "--disable-gpu", "--hide-scrollbars",
		"--window-size=920,520", "--screenshot="+out, ts.URL+"/hosts")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("chrome screenshot failed: %v\n%s", err, b)
	}
}
