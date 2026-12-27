package browsertest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestAuditBrowser drives the audit log page and the host removal dialog in headless Chromium, as
// a phone and as a desktop (testdata/audit_browser.py). Skipped without uv or Chromium.
func TestAuditBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	h, d := dbServer(t)
	webtest.SendReport(t, h, webtest.SampleReport)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO transcripts (host, agent_id, epoch, synced_at)
		SELECT 'host-1', 'agent-' || n, 'e1', now() FROM generate_series(1, 12) n`); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a-very-long-host-name-", 6)
	webtest.AddAudit(t, d, h.Account.ID, 1, "browser", h.Account.Username, "host.remove", "host", long, "done", `{"host":"`+long+`"}`, `{"transcripts":312}`, "Chrome on Mac")

	srv := webtest.Serve(t, h)
	skipped, out, err := runner.RunDriver(t.Context(), filepath.Join("testdata", "audit_browser.py"), srv.URL, h.Cookie.Name, h.Cookie.Value)
	if err != nil {
		t.Fatalf("audit log browser check failed: %v\n%s", err, out)
	}
	if skipped {
		t.Skip(out)
	}
	var archived, there bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT archived_at IS NOT NULL, EXISTS (SELECT 1 FROM transcripts WHERE host = 'host-1') FROM hosts WHERE name = 'host-1'`).Scan(&archived, &there); err != nil {
		t.Fatal(err)
	}
	if !archived || !there {
		t.Fatalf("after Archive instead: archived=%v, chats kept=%v, want both", archived, there)
	}
}
