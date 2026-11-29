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
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestGrimmHostsAdmissionState(t *testing.T) {
	t.Parallel()
	limits := workflow.DefaultLimits() // CPU 85, Mem 80, MemPeak 95, Load 1.5
	f := func(v float64) *float64 { return &v }

	cases := []struct {
		name      string
		in        grimmHostSummary
		wantState string
		wantFlags []string
	}{
		{
			name: "ok_healthy",
			in: grimmHostSummary{
				Available:    true,
				Availability: "available",
				HasReading:   true,
				Fresh:        true,
				CPUAvgPct:    f(40),
				MemUsedPct:   f(50),
				Load1PerCPU:  f(0.5),
			},
			wantState: "ok",
		},
		{
			name: "ok_no_reading_yet",
			in: grimmHostSummary{
				Available:    true,
				Availability: "available",
				HasReading:   false,
				Fresh:        false,
			},
			wantState: "ok",
		},
		{
			name: "near_cpu_mem_load_psi_oom",
			in: grimmHostSummary{
				Available:      true,
				Availability:   "available",
				HasReading:     true,
				Fresh:          true,
				CPUAvgPct:      f(71),  // >= 0.82 * 85 (69.7)
				MemUsedPct:     f(72),  // >= 0.875 * 80 (70)
				Load1PerCPU:    f(1.2), // >= 0.75 * 1.5 (1.125)
				PSIMemSome:     f(6.0), // >= 5
				OOMKillsMinute: 1,      // > 0
			},
			wantState: "near",
			wantFlags: []string{"cpu", "mem", "load", "psi", "oom"},
		},
		{
			name: "full_queued",
			in: grimmHostSummary{
				Available:    true,
				Availability: "available",
				HasReading:   true,
				Fresh:        true,
				CPUAvgPct:    f(20),
				MemUsedPct:   f(30),
				QueuedRuns:   2,
			},
			wantState: "full",
			wantFlags: []string{"queued"},
		},
		{
			name: "full_cpu_and_mem",
			in: grimmHostSummary{
				Available:    true,
				Availability: "available",
				HasReading:   true,
				Fresh:        true,
				CPUAvgPct:    f(86),
				MemUsedPct:   f(82),
				Load1PerCPU:  f(1.6),
			},
			wantState: "full",
			wantFlags: []string{"cpu", "mem", "load"},
		},
		{
			name: "unavailable_offline",
			in: grimmHostSummary{
				Available:    false,
				Availability: "offline",
				HasReading:   false,
			},
			wantState: "unavailable",
			wantFlags: []string{"offline"},
		},
		{
			name: "unavailable_away_and_stale",
			in: grimmHostSummary{
				Available:    false,
				Availability: "away",
				HasReading:   true,
				Fresh:        false,
			},
			wantState: "unavailable",
			wantFlags: []string{"away", "stale"},
		},
		{
			name: "unavailable_available_but_stale",
			in: grimmHostSummary{
				Available:    true,
				Availability: "available",
				HasReading:   true,
				Fresh:        false,
			},
			wantState: "unavailable",
			wantFlags: []string{"stale"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, flags := computeHostAdmission(tc.in, limits)
			if state != tc.wantState {
				t.Errorf("state = %q, want %q (flags=%v)", state, tc.wantState, flags)
			}
			if len(flags) != len(tc.wantFlags) {
				t.Fatalf("flags = %v, want %v", flags, tc.wantFlags)
			}
			for i := range flags {
				if flags[i] != tc.wantFlags[i] {
					t.Errorf("flags[%d] = %q, want %q", i, flags[i], tc.wantFlags[i])
				}
			}
		})
	}
}

func TestGrimmHostsListDetailAndIsolation(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	streamA := grimmRig(t, h) // enrolls and connects "host-1"
	d := h.(*testServer).d

	// Enroll a second, third, and fourth host under the same account:
	// - host-worker: used by a live worker
	// - host-run: used by an active linked workflow run (and has a queued run)
	// - host-prop: targeted by a pending linked workflow proposal
	// - host-done: used only by a succeeded workflow run (must NOT appear)
	// - host-archived: used only by an archived worker (must NOT appear)
	streamWorker := openStream(t, h, "host-worker")
	streamRun := openStream(t, h, "host-run")
	_ = openStream(t, h, "host-prop")
	_ = openStream(t, h, "host-done")
	_ = openStream(t, h, "host-archived")

	// Create a Grimm session on host-1.
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":8}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, streamA, streamA.command(), `{"workspaceId":"w-app"}`)

	// Create a workflow so we can link proposals and runs.
	wfID := createWorkflow(t, h, workflow.Starting)

	// Seed manager, live worker on host-worker, archived worker on host-archived,
	// active linked run on host-run, queued run on host-run, succeeded run on host-done,
	// and pending proposal targeting host-prop.
	var acctID int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM grimm_sessions WHERE id = $1`, created.ID).Scan(&acctID); err != nil {
		t.Fatalf("account_id: %v", err)
	}

	// Manager + workers
	for _, stmt := range []string{
		`INSERT INTO grimm_managers (session_id, account_id, epoch, host, agent_id, provider, model, status)
		 VALUES ($1, $2, 1, 'host-1', 'mgr-a', 'claude', 'claude-opus-5-5', 'live')
		 ON CONFLICT (session_id, epoch) DO UPDATE SET agent_id = EXCLUDED.agent_id, status = EXCLUDED.status`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, host, agent_id, status)
		 VALUES ($1, $2, 'wk-live', 'builder', 'claude', 'claude-opus-5-5', 'host-worker', 'ag-wk-1', 'running')`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, host, agent_id, status)
		 VALUES ($1, $2, 'wk-old', 'builder', 'claude', 'claude-opus-5-5', 'host-archived', 'ag-wk-old', 'archived')`,
	} {
		if _, err := d.Owner.Exec(t.Context(), stmt, created.ID, acctID); err != nil {
			t.Fatalf("seed manager/workers: %v", err)
		}
	}

	// Send resource readings BEFORE inserting the queued run on host-run so the live queue worker
	// sees host-run over the 80% memory admission limit and keeps the queued run queued.
	now := time.Now().UTC().Truncate(time.Minute)
	f64 := func(v float64) *float64 { return &v }
	u64 := func(v uint64) *uint64 { return &v }
	if ack := streamA.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{
		Minutes: []resources.Minute{{
			Minute: now, Samples: 12, CPUs: 8, CPUAvgPct: f64(35.0), CPUMaxPct: f64(50.0),
			Load1: 2.0, Load5: 1.8, Load15: 1.5, MemTotal: 32 << 30, MemAvailableMin: 16 << 30,
			DiskTotal: 200 << 30, DiskAvailableMin: 100 << 30,
		}},
		Agents: []resources.AgentMinute{
			{AgentID: "mgr-a", Minute: now, CPUSeconds: f64(12.5), CPUSource: "ebpf", MemMax: 2 << 30, ProcessesMax: 3},
		},
	}}); ack.Error != "" {
		t.Fatalf("host-1 report: %s", ack.Error)
	}
	if ack := streamRun.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{
		Minutes: []resources.Minute{{
			Minute: now, Samples: 12, CPUs: 16, CPUAvgPct: f64(45.0), CPUMaxPct: f64(60.0),
			Load1: 6.4, Load5: 5.0, Load15: 4.0, MemTotal: 64 << 30, MemAvailableMin: 10 << 30, // ~84.4% used
			DiskTotal: 500 << 30, DiskAvailableMin: 100 << 30,
			PSICPUSome: f64(1.0), PSIMemSome: f64(2.5), PSIIOSome: f64(0.5),
			OOMKills: u64(1),
			Filesystems: []resources.Filesystem{
				{Mount: "/", Device: "/dev/nvme0n1", Type: "ext4", Total: 500 << 30, Available: 100 << 30},
			},
		}},
		OOMs: []probe.OOM{
			{At: now, PID: 1234, Comm: "go-test", AgentID: "ag-run-1", AnonRSS: 4 << 30},
		},
	}}); ack.Error != "" {
		t.Fatalf("host-run report: %s", ack.Error)
	}
	if ack := streamWorker.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{
		Minutes: []resources.Minute{{
			Minute: now, Samples: 12, CPUs: 8, CPUAvgPct: f64(72.0), CPUMaxPct: f64(80.0), // near CPU (>= 69.7)
			Load1: 3.0, Load5: 2.5, Load15: 2.0, MemTotal: 32 << 30, MemAvailableMin: 16 << 30,
		}},
		Agents: []resources.AgentMinute{
			{AgentID: "ag-wk-1", Minute: now, CPUSeconds: f64(40.0), CPUSource: "ebpf", MemMax: 3 << 30, ProcessesMax: 8},
		},
	}}); ack.Error != "" {
		t.Fatalf("host-worker report: %s", ack.Error)
	}

	// Active linked run on host-run + queued run on host-run (from another source, host-wide)
	var activeRunID, queuedRunID, doneRunID string
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		 VALUES ($1, $2, 1, 'host-run', 'Active linked run', 'do work', 'running', now(), now()) RETURNING id::text`,
		acctID, wfID).Scan(&activeRunID); err != nil {
		t.Fatalf("insert active run: %v", err)
	}
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, queue_reason, created_at, updated_at)
		 VALUES ($1, $2, 1, 'host-run', 'Queued host run', 'wait work', 'queued', 'host-run is near capacity: memory 84% used', now(), now()) RETURNING id::text`,
		acctID, wfID).Scan(&queuedRunID); err != nil {
		t.Fatalf("insert queued run: %v", err)
	}
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		 VALUES ($1, $2, 1, 'host-done', 'Done run', 'old work', 'succeeded', now(), now()) RETURNING id::text`,
		acctID, wfID).Scan(&doneRunID); err != nil {
		t.Fatalf("insert done run: %v", err)
	}

	// Proposals linking activeRunID, doneRunID, and a pending proposal targeting host-prop.
	var propActive, propDone, propPending string
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, started_run_id, host, created_at, expires_at)
		 VALUES ($1, 'host:host-1', 'run', $2, 'run active', 'do work', 'applied', $3, 'host-run', now(), now() + interval '7 days') RETURNING id::text`,
		acctID, wfID, activeRunID).Scan(&propActive); err != nil {
		t.Fatalf("insert propActive: %v", err)
	}
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, started_run_id, host, created_at, expires_at)
		 VALUES ($1, 'host:host-1', 'run', $2, 'run done', 'old work', 'applied', $3, 'host-done', now(), now() + interval '7 days') RETURNING id::text`,
		acctID, wfID, doneRunID).Scan(&propDone); err != nil {
		t.Fatalf("insert propDone: %v", err)
	}
	// Pending proposal with matching before_state so workflow_proposal_status.effective_status = 'pending'.
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, host, before_state, created_at, expires_at)
		 SELECT $1, 'host:host-1', 'run', w.id, 'pending prop', 'next work', 'pending', 'host-prop',
		        jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition),
		        now(), now() + interval '7 days'
		 FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		 WHERE w.id = $2
		 RETURNING id::text`,
		acctID, wfID).Scan(&propPending); err != nil {
		t.Fatalf("insert propPending: %v", err)
	}
	for _, pid := range []string{propActive, propDone, propPending} {
		if _, err := d.Owner.Exec(t.Context(),
			`INSERT INTO grimm_workflow_runs (proposal_id, session_id, account_id, requested_by) VALUES ($1, $2, $3, 'manager')`,
			pid, created.ID, acctID); err != nil {
			t.Fatalf("link proposal %s: %v", pid, err)
		}
	}

	// 1. GET /api/grimm/sessions/{id}/hosts
	listRec := get(t, h, "/api/grimm/sessions/"+created.ID+"/hosts", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET hosts: %d %s", listRec.Code, listRec.Body)
	}
	var payload grimmHostsPayload
	if err := json.Unmarshal(listRec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode hosts: %v", err)
	}
	if payload.ManagerHost != "host-1" {
		t.Errorf("manager_host = %q, want host-1", payload.ManagerHost)
	}
	if payload.Limits.CPUPct != 85 || payload.Limits.MemPct != 80 || payload.Limits.MemPeakPct != 95 || payload.Limits.LoadPerCPU != 1.5 {
		t.Errorf("unexpected limits: %+v", payload.Limits)
	}
	// Expected sort order:
	// 1. host-1 (is_manager=true)
	// 2. host-run (queued_runs=1)
	// 3. host-worker (queued_runs=0, session_workers=1)
	// 4. host-prop (queued_runs=0, session_workers=0, session_running_runs=0, pending_proposals=1)
	// host-done and host-archived must NOT be present.
	wantOrder := []string{"host-1", "host-run", "host-worker", "host-prop"}
	if len(payload.Hosts) != len(wantOrder) {
		t.Fatalf("got %d hosts (%+v), want %v", len(payload.Hosts), payload.Hosts, wantOrder)
	}
	for i, want := range wantOrder {
		if payload.Hosts[i].Host != want {
			t.Errorf("hosts[%d] = %q, want %q", i, payload.Hosts[i].Host, want)
		}
	}
	byHost := map[string]grimmHostSummary{}
	for _, hs := range payload.Hosts {
		byHost[hs.Host] = hs
	}
	if !byHost["host-1"].IsManager || byHost["host-1"].AdmissionState != "ok" {
		t.Errorf("host-1 = %+v", byHost["host-1"])
	}
	hr := byHost["host-run"]
	if hr.AdmissionState != "full" || hr.QueuedRuns != 1 || hr.RunningRuns != 1 || hr.SessionRunningRuns != 1 || hr.QueueHeadReason != "host-run is near capacity: memory 84% used" {
		t.Errorf("host-run = %+v", hr)
	}
	hw := byHost["host-worker"]
	if hw.AdmissionState != "near" || hw.SessionWorkers != 1 {
		t.Errorf("host-worker = %+v", hw)
	}
	hp := byHost["host-prop"]
	if hp.SessionPendingProposals != 1 || hp.HasReading {
		t.Errorf("host-prop = %+v", hp)
	}

	// 2. GET /api/grimm/sessions/{id}/hosts/host-run (lazy detail)
	detRec := get(t, h, "/api/grimm/sessions/"+created.ID+"/hosts/host-run", nil)
	if detRec.Code != http.StatusOK {
		t.Fatalf("GET detail host-run: %d %s", detRec.Code, detRec.Body)
	}
	var detail grimmHostDetail
	if err := json.Unmarshal(detRec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Host != "host-run" || detail.AdmissionState != "full" {
		t.Errorf("detail summary = %+v", detail.grimmHostSummary)
	}
	if len(detail.Filesystems) != 1 || detail.Filesystems[0].Mount != "/" {
		t.Errorf("detail filesystems = %+v", detail.Filesystems)
	}
	if len(detail.RecentOOMs) != 1 || detail.RecentOOMs[0].Comm != "go-test" {
		t.Errorf("detail recent_ooms = %+v", detail.RecentOOMs)
	}
	if len(detail.QueuedList) != 1 || detail.QueuedList[0].RunID != queuedRunID || detail.QueuedList[0].Position != 1 || detail.QueuedList[0].IsSessionRun {
		t.Errorf("detail queued_list = %+v", detail.QueuedList)
	}

	// Detail for host-worker should include its session agent ag-wk-1.
	detWkRec := get(t, h, "/api/grimm/sessions/"+created.ID+"/hosts/host-worker", nil)
	if detWkRec.Code != http.StatusOK {
		t.Fatalf("GET detail host-worker: %d %s", detWkRec.Code, detWkRec.Body)
	}
	var detailWk grimmHostDetail
	_ = json.Unmarshal(detWkRec.Body.Bytes(), &detailWk)
	if len(detailWk.SessionAgents) != 1 || detailWk.SessionAgents[0].AgentID != "ag-wk-1" || detailWk.SessionAgents[0].Name != "wk-live" {
		t.Errorf("detail host-worker session_agents = %+v", detailWk.SessionAgents)
	}

	// Unknown host returns 404.
	if nf := get(t, h, "/api/grimm/sessions/"+created.ID+"/hosts/no-such-host", nil); nf.Code != http.StatusNotFound {
		t.Errorf("unknown host status = %d, want 404", nf.Code)
	}

	// 3. RLS account isolation: a second account gets 404 for both list and detail.
	ts := h.(*testServer)
	bob, err := ts.store.Create(t.Context(), "otheruser", testPassword)
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	asBob := sessionFor(t, ts.store, bob)
	if r := call(t, h, http.MethodGet, "/api/grimm/sessions/"+created.ID+"/hosts", "", nil, asBob); r.Code != http.StatusNotFound {
		t.Errorf("other account list status = %d, want 404", r.Code)
	}
	if r := call(t, h, http.MethodGet, "/api/grimm/sessions/"+created.ID+"/hosts/host-1", "", nil, asBob); r.Code != http.StatusNotFound {
		t.Errorf("other account detail status = %d, want 404", r.Code)
	}
}

func TestGrimmHostsSSEEventAndDynamicSubscription(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream1 := grimmRig(t, h) // host-1
	stream2 := openStream(t, h, "host-2")
	d := h.(*testServer).d

	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":8}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream1, stream1.command(), `{"workspaceId":"w-app"}`)

	// Open SSE stream.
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

	events := make(chan [2]string, 128)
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

	waitForEvent := func(wantEv string, check func(string) bool) string {
		t.Helper()
		deadline := time.After(8 * time.Second)
		for {
			select {
			case e, ok := <-events:
				if !ok {
					t.Fatalf("stream closed waiting for %s", wantEv)
				}
				if e[0] == wantEv && check(e[1]) {
					return e[1]
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s event", wantEv)
			}
		}
	}

	// Initial connect pushes `event: hosts` with host-1.
	initial := waitForEvent("hosts", func(data string) bool {
		return strings.Contains(data, `"manager_host":"host-1"`) && strings.Contains(data, `"host":"host-1"`)
	})
	var p0 grimmHostsPayload
	if err := json.Unmarshal([]byte(initial), &p0); err != nil || len(p0.Hosts) != 1 {
		t.Fatalf("initial hosts payload = %s", initial)
	}

	// Host-1 sends a resource frame: BOTH legacy `host_resources` and new `hosts` must fire.
	now := time.Now().UTC().Truncate(time.Minute)
	f64 := func(v float64) *float64 { return &v }
	if ack := stream1.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{
		Minutes: []resources.Minute{{
			Minute: now, Samples: 12, CPUs: 8, CPUAvgPct: f64(42.5), CPUMaxPct: f64(55.0),
			Load1: 2.0, MemTotal: 32 << 30, MemAvailableMin: 16 << 30,
		}},
	}}); ack.Error != "" {
		t.Fatalf("host-1 report: %s", ack.Error)
	}
	gotLegacy, gotHosts := false, false
	deadline := time.After(8 * time.Second)
	for !(gotLegacy && gotHosts) {
		select {
		case e, ok := <-events:
			if !ok {
				t.Fatal("stream closed waiting for host-1 updates")
			}
			if e[0] == "host_resources" && strings.Contains(e[1], `"host":"host-1"`) {
				gotLegacy = true
			}
			if e[0] == "hosts" && strings.Contains(e[1], `"cpu_avg_pct":42.5`) {
				gotHosts = true
			}
		case <-deadline:
			t.Fatalf("timed out: gotLegacy=%v gotHosts=%v", gotLegacy, gotHosts)
		}
	}

	// Now start a linked workflow run on host-2 and notify Grimm session so SSE dynamically subscribes to host-2.
	var acctID int64
	_ = d.Owner.QueryRow(t.Context(), `SELECT account_id FROM grimm_sessions WHERE id = $1`, created.ID).Scan(&acctID)
	wfID := createWorkflow(t, h, workflow.Starting)
	var run2ID, prop2ID string
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		 VALUES ($1, $2, 1, 'host-2', 'Second host run', 'work on host-2', 'running', now(), now()) RETURNING id::text`,
		acctID, wfID).Scan(&run2ID); err != nil {
		t.Fatalf("insert run2: %v", err)
	}
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, started_run_id, host, created_at, expires_at)
		 VALUES ($1, 'host:host-1', 'run', $2, 'run on host-2', 'work', 'applied', $3, 'host-2', now(), now() + interval '7 days') RETURNING id::text`,
		acctID, wfID, run2ID).Scan(&prop2ID); err != nil {
		t.Fatalf("insert prop2: %v", err)
	}
	if _, err := d.Owner.Exec(t.Context(),
		`INSERT INTO grimm_workflow_runs (proposal_id, session_id, account_id, requested_by) VALUES ($1, $2, $3, 'manager')`,
		prop2ID, created.ID, acctID); err != nil {
		t.Fatalf("link prop2: %v", err)
	}
	// Notify Grimm session topic to trigger follow() + sendHosts().
	if _, err := d.Owner.Exec(t.Context(), `SELECT pg_notify('fleet', 'grimm:' || $1)`, created.ID); err != nil {
		t.Fatalf("notify grimm: %v", err)
	}
	waitForEvent("hosts", func(data string) bool {
		return strings.Contains(data, `"host":"host-2"`)
	})

	// Now host-2 sends a resource report; dynamic subscription must push updated `hosts` event with host-2's CPU!
	if ack := stream2.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{
		Minutes: []resources.Minute{{
			Minute: now, Samples: 12, CPUs: 16, CPUAvgPct: f64(63.5), CPUMaxPct: f64(75.0),
			Load1: 4.0, MemTotal: 64 << 30, MemAvailableMin: 32 << 30,
		}},
	}}); ack.Error != "" {
		t.Fatalf("host-2 report: %s", ack.Error)
	}
	waitForEvent("hosts", func(data string) bool {
		return strings.Contains(data, `"host":"host-2"`) && strings.Contains(data, `"cpu_avg_pct":63.5`)
	})

	// When the linked run on host-2 finishes, host-2 leaves the active set and is removed from `event: hosts`.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, run2ID); err != nil {
		t.Fatalf("finish run2: %v", err)
	}
	if _, err := d.Owner.Exec(t.Context(), `SELECT pg_notify('fleet', 'grimm:' || $1)`, created.ID); err != nil {
		t.Fatalf("notify grimm after finish: %v", err)
	}
	waitForEvent("hosts", func(data string) bool {
		return strings.Contains(data, `"host":"host-1"`) && !strings.Contains(data, `"host":"host-2"`)
	})
}

func TestGrimmHostsEdgeCases(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream1 := grimmRig(t, h) // host-1
	streamQ := openStream(t, h, "host-q")
	d := h.(*testServer).d

	// Invalid session IDs -> 404.
	if r := get(t, h, "/api/grimm/sessions/not-a-uuid/hosts", nil); r.Code != http.StatusNotFound {
		t.Errorf("invalid session list = %d, want 404", r.Code)
	}
	if r := get(t, h, "/api/grimm/sessions/not-a-uuid/hosts/host-1", nil); r.Code != http.StatusNotFound {
		t.Errorf("invalid session detail = %d, want 404", r.Code)
	}

	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":8}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream1, stream1.command(), `{"workspaceId":"w-app"}`)

	var acctID int64
	_ = d.Owner.QueryRow(t.Context(), `SELECT account_id FROM grimm_sessions WHERE id = $1`, created.ID).Scan(&acctID)

	// Make host-q over memory limit so its queued run stays queued.
	now := time.Now().UTC().Truncate(time.Minute)
	f64 := func(v float64) *float64 { return &v }
	if ack := streamQ.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &resources.Report{
		Minutes: []resources.Minute{{
			Minute: now, Samples: 12, CPUs: 4, CPUAvgPct: f64(30.0),
			Load1: 1.0, MemTotal: 16 << 30, MemAvailableMin: 2 << 30, // 87.5% used
		}},
	}}); ack.Error != "" {
		t.Fatalf("host-q report: %s", ack.Error)
	}

	wfID := createWorkflow(t, h, workflow.Starting)
	// Session-owned queued run on host-q AND a waiting run on host-q.
	var sessQueuedRunID, waitingRunID string
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, queue_reason, created_at, updated_at)
		 VALUES ($1, $2, 1, 'host-q', 'Session queued run', 'work', 'queued', 'host-q memory full', now(), now()) RETURNING id::text`,
		acctID, wfID).Scan(&sessQueuedRunID); err != nil {
		t.Fatalf("insert sessQueuedRun: %v", err)
	}
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		 VALUES ($1, $2, 1, 'host-q', 'Waiting run', 'work', 'waiting', now(), now()) RETURNING id::text`,
		acctID, wfID).Scan(&waitingRunID); err != nil {
		t.Fatalf("insert waitingRun: %v", err)
	}
	var propQ, propFallback string
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, started_run_id, host, created_at, expires_at)
		 VALUES ($1, 'host:host-1', 'run', $2, 'sess queued', 'work', 'applied', $3, 'host-q', now(), now() + interval '7 days') RETURNING id::text`,
		acctID, wfID, sessQueuedRunID).Scan(&propQ); err != nil {
		t.Fatalf("insert propQ: %v", err)
	}
	// Pending proposal with empty p.host: must fall back to before_state->'definition'->>'host' ("host-1").
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, host, before_state, created_at, expires_at)
		 SELECT $1, 'host:host-1', 'run', w.id, 'default host prop', 'work', 'pending', '',
		        jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition),
		        now(), now() + interval '7 days'
		 FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		 WHERE w.id = $2
		 RETURNING id::text`,
		acctID, wfID).Scan(&propFallback); err != nil {
		t.Fatalf("insert propFallback: %v", err)
	}
	for _, pid := range []string{propQ, propFallback} {
		if _, err := d.Owner.Exec(t.Context(),
			`INSERT INTO grimm_workflow_runs (proposal_id, session_id, account_id, requested_by) VALUES ($1, $2, $3, 'manager')`,
			pid, created.ID, acctID); err != nil {
			t.Fatalf("link %s: %v", pid, err)
		}
	}

	// Verify list shows session_pending_proposals=1 on host-1 (deduped with manager host),
	// and session_queued_runs=1, waiting_runs=1 on host-q.
	listRec := get(t, h, "/api/grimm/sessions/"+created.ID+"/hosts", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET hosts: %d %s", listRec.Code, listRec.Body)
	}
	var payload grimmHostsPayload
	if err := json.Unmarshal(listRec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Hosts) != 2 {
		t.Fatalf("expected 2 hosts (host-1, host-q), got %d: %+v", len(payload.Hosts), payload.Hosts)
	}
	if payload.Hosts[0].Host != "host-1" || payload.Hosts[0].SessionPendingProposals != 1 {
		t.Errorf("host-1 = %+v", payload.Hosts[0])
	}
	if payload.Hosts[1].Host != "host-q" || payload.Hosts[1].SessionQueuedRuns != 1 || payload.Hosts[1].QueuedRuns != 1 || payload.Hosts[1].WaitingRuns != 1 {
		t.Errorf("host-q = %+v", payload.Hosts[1])
	}

	// Verify detail for host-q marks the queued run as is_session_run = true.
	detRec := get(t, h, "/api/grimm/sessions/"+created.ID+"/hosts/host-q", nil)
	if detRec.Code != http.StatusOK {
		t.Fatalf("GET detail host-q: %d %s", detRec.Code, detRec.Body)
	}
	var det grimmHostDetail
	_ = json.Unmarshal(detRec.Body.Bytes(), &det)
	if len(det.QueuedList) != 1 || !det.QueuedList[0].IsSessionRun || det.QueuedList[0].RunID != sessQueuedRunID {
		t.Errorf("queued_list = %+v", det.QueuedList)
	}
}
