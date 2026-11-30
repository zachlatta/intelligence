package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestGrimmHostsBrowser serves a throwaway Grimm session that uses four hosts (the manager's
// host-1, a worker's gpu-box, build-box with a linked run and a queued one, and spare-box that a
// pending proposal targets) and runs testdata/grimm_hosts_browser.py against it in headless
// Chromium on a phone and a desktop viewport: the header badge stays whole beside a long title,
// the phone's Fleet tab (the desktop's Team column) opens with one chip per host, and a chip or the badge opens the host sheet. It
// writes screenshots to GRIMM_HOSTS_BROWSER_OUT (What's New captures them) and is skipped unless
// that is set, or when Playwright or Chromium is missing.
func TestGrimmHostsBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("GRIMM_HOSTS_BROWSER_OUT")
	if out == "" {
		t.Skip("GRIMM_HOSTS_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, _ := dbServer(t)
	mgrHost := grimmRig(t, h) // host-1
	d := h.(*testServer).d
	gpu := openStream(t, h, "gpu-box")
	build := openStream(t, h, "build-box")
	_ = openStream(t, h, "spare-box")

	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","title":"Tighten the release pipeline and ship the 4.2 changelog","maxWorkers":8}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, mgrHost, mgrHost.command(), `{"workspaceId":"w-app"}`)
	wfID := createWorkflow(t, h, workflow.Starting)
	var acct int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM grimm_sessions WHERE id = $1`, created.ID).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO grimm_managers (session_id, account_id, epoch, host, agent_id, provider, model, status)
		 VALUES ($1, $2, 1, 'host-1', 'mgr-a', 'claude', 'claude-opus-5-5', 'live')
		 ON CONFLICT (session_id, epoch) DO UPDATE SET agent_id = EXCLUDED.agent_id, status = EXCLUDED.status`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, host, agent_id, status, task)
		 VALUES ($1, $2, 'nova', 'builder', 'claude', 'claude-opus-5-5', 'gpu-box', 'ag-nova', 'running', 'Rebuild the release image')`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, host, agent_id, status, task)
		 VALUES ($1, $2, 'hermes', 'reviewer', 'codex', 'gpt-5.4', 'host-1', 'ag-hermes', 'idle', 'Review the changelog')`,
	} {
		if _, err := d.Owner.Exec(t.Context(), stmt, created.ID, acct); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	now := time.Now().UTC().Truncate(time.Minute)
	f64 := func(v float64) *float64 { return &v }
	report := func(s *rawHost, name string, rep resources.Report) {
		if ack := s.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
			t.Fatalf("%s report: %s", name, ack.Error)
		}
	}
	report(mgrHost, "host-1", resources.Report{Minutes: []resources.Minute{{
		Minute: now, Samples: 12, CPUs: 16, CPUAvgPct: f64(31), CPUMaxPct: f64(48), Load1: 4.1, Load5: 3.6, Load15: 3.0,
		MemTotal: 64 << 30, MemAvailableMin: 35 << 30, DiskTotal: 500 << 30, DiskAvailableMin: 260 << 30,
		PSICPUSome: f64(0.6), PSIMemSome: f64(0), PSIIOSome: f64(0.2),
		Filesystems: []resources.Filesystem{{Mount: "/", Device: "/dev/demo0", Type: "ext4", Total: 500 << 30, Available: 260 << 30}},
	}}, Agents: []resources.AgentMinute{
		{AgentID: "mgr-a", Minute: now, CPUSeconds: f64(18), CPUSource: "ebpf", MemMax: 2 << 30, ProcessesMax: 3},
		{AgentID: "ag-hermes", Minute: now, CPUSeconds: f64(6), CPUSource: "ebpf", MemMax: 1 << 30, ProcessesMax: 2},
	}})
	report(gpu, "gpu-box", resources.Report{Minutes: []resources.Minute{{
		Minute: now, Samples: 12, CPUs: 8, CPUAvgPct: f64(73), CPUMaxPct: f64(88), Load1: 7.4, Load5: 6.2, Load15: 5.1,
		MemTotal: 32 << 30, MemAvailableMin: 15 << 30, DiskTotal: 200 << 30, DiskAvailableMin: 90 << 30,
	}}, Agents: []resources.AgentMinute{
		{AgentID: "ag-nova", Minute: now, CPUSeconds: f64(41), CPUSource: "ebpf", MemMax: 3 << 30, ProcessesMax: 8},
	}})
	report(build, "build-box", resources.Report{Minutes: []resources.Minute{{
		Minute: now, Samples: 12, CPUs: 16, CPUAvgPct: f64(46), CPUMaxPct: f64(62), Load1: 9.6, Load5: 8.1, Load15: 6.0,
		MemTotal: 64 << 30, MemAvailableMin: 10 << 30, DiskTotal: 500 << 30, DiskAvailableMin: 120 << 30,
		PSICPUSome: f64(1.2), PSIMemSome: f64(2.5), PSIIOSome: f64(0.8),
		Filesystems: []resources.Filesystem{{Mount: "/", Device: "/dev/demo1", Type: "ext4", Total: 500 << 30, Available: 120 << 30}},
	}}})

	var active, queued string
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		 VALUES ($1, $2, 1, 'build-box', 'Cut release 4.2', 'cut it', 'running', now(), now()) RETURNING id::text`,
		acct, wfID).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(),
		`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, queue_reason, created_at, updated_at)
		 VALUES ($1, $2, 1, 'build-box', 'Nightly integration suite', 'run it', 'queued', 'build-box is near capacity', now(), now()) RETURNING id::text`,
		acct, wfID).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	var props []string
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, started_run_id, host, created_at, expires_at)
		  VALUES ($1, 'host:host-1', 'run', $2, 'Cut release 4.2', 'cut it', 'applied', $3, 'build-box', now(), now() + interval '7 days') RETURNING id::text`, []any{acct, wfID, active}},
		{`INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, started_run_id, host, created_at, expires_at)
		  VALUES ($1, 'host:host-1', 'run', $2, 'Nightly integration suite', 'run it', 'applied', $3, 'build-box', now(), now() + interval '7 days') RETURNING id::text`, []any{acct, wfID, queued}},
		{`INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, host, before_state, created_at, expires_at)
		  SELECT $1, 'host:host-1', 'run', w.id, 'Benchmark the new image', 'bench', 'pending', 'spare-box',
		         jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition),
		         now(), now() + interval '7 days'
		  FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version WHERE w.id = $2 RETURNING id::text`, []any{acct, wfID}},
	} {
		var id string
		if err := d.Owner.QueryRow(t.Context(), q.sql, q.args...).Scan(&id); err != nil {
			t.Fatalf("proposal: %v", err)
		}
		props = append(props, id)
	}
	for _, p := range props {
		if _, err := d.Owner.Exec(t.Context(),
			`INSERT INTO grimm_workflow_runs (proposal_id, session_id, account_id, requested_by) VALUES ($1, $2, $3, 'manager')`,
			p, created.ID, acct); err != nil {
			t.Fatal(err)
		}
	}

	srv := serve(t, h)
	c := h.(*testServer).cookie
	script := filepath.Join("testdata", "grimm_hosts_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL+"/grimm/"+created.ID, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("hosts browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}
