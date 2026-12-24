package browsertest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestDevboxTeardownDeadlineBrowser runs testdata/devbox_deadline_browser.py against /workflows in
// headless Chromium with throwaway data and saves devbox-teardown-deadline.png in
// DEVBOX_DEADLINE_BROWSER_OUT (What's New uses it). Skipped unless that env var is set.
func TestDevboxTeardownDeadlineBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("DEVBOX_DEADLINE_BROWSER_OUT")
	if out == "" {
		t.Skip("DEVBOX_DEADLINE_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	d := dbtest.New(t)
	now := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
	h := newServer(t, d, func(c *web.Config) {
		c.QueueInterval = time.Hour
		c.Now = func() time.Time { return now }
	})
	webtest.SendReport(t, h, webtest.WorkflowReport())
	wf := webtest.CreateWorkflow(t, h, workflow.Starting)

	var accountID int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM host_keys WHERE host = 'host-1'`).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen, ephemeral) VALUES ('devbox-20261215-a1b2c3', $1, true)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
		VALUES ($1, 'devbox-20261215-a1b2c3', 'hetzner_auction', 'ready', 0.18, $2, $2, $3)`,
		accountID, now.Add(-6*time.Hour), now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	r1 := webtest.StartRun(t, h, wf, "Fix invoice cache invalidation")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET host = 'devbox-20261215-a1b2c3', status = 'waiting', step = 4,
		note = 'Tests pass on the burst devbox. Ready to merge — should we enable the cache flag on deploy?' WHERE id = $1`, r1); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
		SELECT id, account_id, $2, 'ask', 4, note FROM workflow_runs WHERE id = $1`, r1, now.Add(-18*time.Minute)); err != nil {
		t.Fatal(err)
	}

	r2 := webtest.StartRun(t, h, wf, "Refresh weekly metrics export")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'waiting', step = 2,
		note = 'Should the CSV export include archived accounts or active accounts only?' WHERE id = $1`, r2); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
		SELECT id, account_id, $2, 'ask', 2, note FROM workflow_runs WHERE id = $1`, r2, now.Add(-42*time.Minute)); err != nil {
		t.Fatal(err)
	}

	srv := webtest.Serve(t, h)
	c := h.Cookie
	script := filepath.Join("testdata", "devbox_deadline_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("devbox deadline browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}
