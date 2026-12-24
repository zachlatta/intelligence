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
)

// TestProxySecretsBrowser runs testdata/proxy_secrets_browser.py against /proxy-secrets in
// headless Chromium, at a phone's width and a desktop's, with throwaway data: it registers a
// synthetic proxy secret, reviews and grants it to a V2 workflow, sees a stale review refused,
// revokes the grant, checks nothing overflows the narrow page, and saves screenshots in
// PROXY_SECRETS_BROWSER_OUT. Skipped unless that env var is set.
func TestProxySecretsBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("PROXY_SECRETS_BROWSER_OUT")
	if out == "" {
		t.Skip("PROXY_SECRETS_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	out, err := filepath.Abs(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, vp := range []struct{ name, size string }{{"narrow", "390x844"}, {"desktop", "1280x900"}} {
		t.Run(vp.name, func(t *testing.T) {
			t.Parallel()
			d := dbtest.New(t)
			h := newServer(t, d, func(c *web.Config) {
				c.QueueInterval = time.Hour
				c.SecretRequests = &webtest.FakeSecretRequests{}
			})
			acct := h.Account
			for _, wf := range []struct{ name, def string }{
				{"Billing sync", `{"runtime":"v2","secrets":["acme/BILLING_API"],"project":{"mode":"fixed","directory":"https://github.com/acme/billing"},"steps":[]}`},
				{"Triage any repo", `{"runtime":"v2","steps":[]}`},
			} {
				var id string
				if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, $2, 1, now(), now()) RETURNING id::text`, acct.ID, wf.name).Scan(&id); err != nil {
					t.Fatal(err)
				}
				if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, $3::jsonb, now())`, id, acct.ID, wf.def); err != nil {
					t.Fatal(err)
				}
			}
			srv := webtest.Serve(t, h)
			c := h.Cookie
			cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "proxy_secrets_browser.py"),
				srv.URL, c.Name, c.Value, out, vp.name, vp.size)
			cmd.Env = os.Environ()
			b, err := cmd.CombinedOutput()
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
					t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
				}
				t.Fatalf("proxy secrets browser check failed: %v\n%s", err, b)
			}
			t.Log(string(b))
			// The browser's changes went through the owner routes: one grant, revoked by the owner.
			var granted, revoked int
			if err := d.Owner.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE revoked_by = $1) FROM secret_grants WHERE principal_kind = 'workflow' AND delivery = 'proxy'`,
				acct.Username).Scan(&granted, &revoked); err != nil || granted != 1 || revoked != 1 {
				t.Fatalf("grants %d revoked %d %v", granted, revoked, err)
			}
		})
	}
}
