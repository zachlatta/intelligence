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

// TestDevboxProposalBrowser proposes a throwaway burst devbox on a server with a fake provider and
// runs testdata/devbox_proposal_browser.py against /hosts#devboxes in headless Chromium: the
// pending proposal shows with Approve and Deny, Deny decides it and the stream takes the card
// away, and nothing throws. It saves a PNG of the card in DEVBOX_PROPOSAL_BROWSER_OUT (What's New
// uses it), and is skipped unless that is set, or when uv, Playwright or Chromium is missing.
func TestDevboxProposalBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("DEVBOX_PROPOSAL_BROWSER_OUT")
	if out == "" {
		t.Skip("DEVBOX_PROPOSAL_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, MonthlyBudgetUSD: 40}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec}
	h := newServer(t, d, func(c *web.Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	if r := webtest.Call(t, h, "POST", "/api/devbox/proposals", `{"repos":[{"repo":"acme/app"}],"reason":"a test"}`, webtest.SameOriginFetch); r.Code != 200 {
		t.Fatalf("propose: %d %s", r.Code, r.Body)
	}
	srv := webtest.Serve(t, h)
	c := h.Cookie
	script := filepath.Join("testdata", "devbox_proposal_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("devbox proposal browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}
