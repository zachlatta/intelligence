package web

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
)

// TestDevboxProposeBrowser runs testdata/devbox_propose_browser.py against /hosts#devboxes in
// headless Chromium on a server with a fake provider: Propose burst devbox with a repository
// shows the pending proposal's card with Approve and Deny, and a second Propose shows the
// conflict inline. Proposing provisions nothing: one pending proposal, no instance. It saves a
// PNG of the section in DEVBOX_PROPOSE_BROWSER_OUT (What's New uses it), and is skipped unless
// that is set, or when uv, Playwright or Chromium is missing.
func TestDevboxProposeBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("DEVBOX_PROPOSE_BROWSER_OUT")
	if out == "" {
		t.Skip("DEVBOX_PROPOSE_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, MonthlyBudgetUSD: 40}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	srv := serve(t, h)
	c := h.cookie
	script := filepath.Join("testdata", "devbox_propose_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("devbox propose browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))

	var pending, instances int
	var repos string
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*), coalesce(string_agg(repos::text, ','), '') FROM devbox_proposals WHERE status = 'pending'`).Scan(&pending, &repos); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM devbox_instances`).Scan(&instances); err != nil {
		t.Fatal(err)
	}
	if pending != 1 || instances != 0 || !strings.Contains(repos, "acme/app") {
		t.Fatalf("after Propose: %d pending proposals (repos %s), %d instances; want 1 with acme/app, 0", pending, repos, instances)
	}
}
