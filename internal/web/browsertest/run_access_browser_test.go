package browsertest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestRunAccessBrowser runs testdata/run_access_browser.py against a V2 run's page in headless
// Chromium with throwaway data (webtest.SeedRunAccess), at a desktop and a narrow width: it approves a
// waiting approval, grants an exact command after its review, revokes it, checks an ended run
// offers nothing to decide, that the panel never overflows a phone's width and that no notice
// repeats the command, and saves run-access.png in RUN_ACCESS_BROWSER_OUT (What's New uses it).
// Skipped unless that env var is set.
func TestRunAccessBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("RUN_ACCESS_BROWSER_OUT")
	if out == "" {
		t.Skip("RUN_ACCESS_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, d := dbServer(t)
	f := webtest.SeedRunAccess(t, h, d)
	srv := webtest.Serve(t, h)
	c := h.Cookie
	script := filepath.Join("testdata", "run_access_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL, c.Name, c.Value, out, f.Live, f.Ended)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("run access browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
	var state string
	if err := d.Owner.QueryRow(t.Context(), `SELECT string_agg(state || ':' || coalesce(command, '*'), ',' ORDER BY granted_at) FROM ssh_grant_status WHERE run_id = $1 AND granted_at > now() - interval '5 minutes'`, f.Live).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "revoked:uptime" {
		t.Fatalf("grants the browser made: %q", state)
	}
}
