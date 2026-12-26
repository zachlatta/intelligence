package browsertest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestDevboxProposeBrowser runs testdata/devbox_propose_browser.py against /hosts#devboxes in
// headless Chromium on a server with a fake provider: the form shows the spec and price fields;
// with nothing waiting and no machine full (one has room, one last reported an hour ago) it asks for
// a reason, which the card then shows as text, HTML and all, without widening a phone's page;
// asking for more RAM than any listing has shows a note and the closest listings, not an error;
// Use these specs fills the form; Propose burst devbox with a repository then shows the pending
// proposal's card with Approve and Deny and the specs it asked for, and a second Propose shows
// the conflict inline. Proposing provisions nothing: one pending proposal, no instance. It saves a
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
	// Nothing has more than 128 GiB: asking for more shows the closest listings.
	fake.MaxRAMGiB = 128
	fake.Closest = []devbox.Spec{
		{Provider: devbox.ProviderHetznerAuction, ProductID: "1000006", Location: "fsn1", CPUs: 12, RAMGiB: 64, DiskGB: 1024, HourlyUSD: 0.2356},
		{Provider: devbox.ProviderHetznerAuction, ProductID: "1000004", Location: "nbg1", CPUs: 32, RAMGiB: 128, DiskGB: 1024, HourlyUSD: 0.2987},
	}
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, MonthlyBudgetUSD: 40}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec}
	h := newServer(t, d, func(c *web.Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	for _, host := range []string{"host-alpha", "host-beta"} {
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen) VALUES ($1, now())`, host); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, 'key-' || $1::text, now())`, host, h.Account.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min) VALUES
		('host-alpha', now() - interval '65 seconds', 1, 8, 21, 1.5, 100, 57),
		('host-beta', now() - interval '61 minutes', 1, 8, 97, 14, 100, 4)`); err != nil {
		t.Fatal(err)
	}
	srv := webtest.Serve(t, h)
	c := h.Cookie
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

	var pending, instances, ram int
	var repos string
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*), coalesce(string_agg(repos::text, ','), ''),
		coalesce(max((spec_json->'limits'->>'minRamGiB')::int), 0) FROM devbox_proposals WHERE status = 'pending'`).Scan(&pending, &repos, &ram); err != nil {
		t.Fatal(err)
	}
	if ram != 128 {
		t.Errorf("the proposal asked for %d GiB, want the 128 GiB Use these specs filled in", ram)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM devbox_instances`).Scan(&instances); err != nil {
		t.Fatal(err)
	}
	if pending != 1 || instances != 0 || !strings.Contains(repos, "acme/app") {
		t.Fatalf("after Propose: %d pending proposals (repos %s), %d instances; want 1 with acme/app, 0", pending, repos, instances)
	}
}
