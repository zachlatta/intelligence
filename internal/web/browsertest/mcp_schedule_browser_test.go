package browsertest

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestMCPScheduleApprovalBrowser runs testdata/mcp_schedule_browser.py in headless Chromium: an
// MCP Apps host renders show_schedule's card, which frames the presigned schedule panel without any
// login or cookies; Approve there starts the schedule and the card turns Approved, both with
// allow-same-origin and in T3 Code's opaque-origin sandbox. Skipped unless MCP_APP_BROWSER_OUT is
// set (What's New captures its screenshots).
func TestMCPScheduleApprovalBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("MCP_APP_BROWSER_OUT")
	if out == "" {
		t.Skip("MCP_APP_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	d := dbtest.New(t)
	h := newServer(t, d, func(c *web.Config) {
		c.PublicURL = baseURL
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: webtest.Anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)

	webtest.SendReport(t, h, webtest.WorkflowReport())
	wf := webtest.ScheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + webtest.KeyOf(t, h, "host-1")}
	_, _, first := webtest.CreateSchedule(t, webtest.Anon(h), asHost, `{"workflowId":"`+wf+`","name":"Weekly dependency report","input":"List the dependencies with new releases this week.\n\nOpen one issue per major upgrade, with its changelog.","cron":"0 9 * * 1","timezone":"America/New_York","maxRuns":26,"source":"agent:release-helper"}`)
	_, _, second := webtest.CreateSchedule(t, webtest.Anon(h), asHost, `{"workflowId":"`+wf+`","name":"Nightly link check","input":"Check every link on the docs site.","every":"24h"}`)
	_, token := webtest.MintMCP(t, h)

	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python",
		filepath.Join("testdata", "mcp_schedule_browser.py"), baseURL, token, first, second, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP schedule browser check failed: %v\n%s", err, b)
	}
	for _, id := range []string{first, second} {
		if s := webtest.Value[string](t, d, "SELECT status FROM workflow_schedule_status WHERE id = $1", id); s != "active" {
			t.Errorf("schedule %s = %s, want active", id, s)
		}
	}
}
