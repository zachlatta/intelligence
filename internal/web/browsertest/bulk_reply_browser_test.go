package browsertest

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestBulkReplyBrowser drives Needs you on a 390 px wide phone in Chromium: three runs with drafted
// replies and one without; the human reviews, edits and sends two. Set BULK_REPLY_BROWSER_OUT to a
// directory for its screenshots; it skips without Playwright.
func TestBulkReplyBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("BULK_REPLY_BROWSER_OUT")
	if out == "" {
		t.Skip("BULK_REPLY_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, _ := dbServer(t)
	b := webtest.SendReport(t, h, webtest.WorkflowReport())
	key := webtest.KeyOf(t, h, "host-1")
	wf := webtest.FixedWorkflow(t, h, "/w/app")
	_, token := webtest.MintMCP(t, h)
	asks := []struct{ task, note, draft string }{
		{"Add CSV export to the reports page", "Auto-deploy is broken for this repository. Is it OK to deploy by hand?", "OK to deploy by hand."},
		{"Fix the login redirect loop", "Auto-deploy is broken for this repository. Is it OK to deploy by hand?", "OK to deploy by hand."},
		{"Show build times on the hosts page", "Auto-deploy is broken for this repository. Is it OK to deploy by hand?", "OK to deploy by hand."},
		{"Rename the settings tab", "Should the old /settings link redirect, or show a 404?", ""},
	}
	for i, a := range asks {
		run := webtest.StartRun(t, h, wf, a.task)
		agent := "orch-" + string(rune('1'+i))
		webtest.Succeed(t, b, b.Command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`"}`)
		if code, msg := webtest.MoveAny(t, h, key, run, map[string]string{"move": "ask", "note": a.note}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		webtest.Succeed(t, b, b.Command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`","archivedAgents":1,"parkedAgents":["`+agent+`"]}`)
		if a.draft != "" {
			webtest.MCPOK(t, h, token, "workflow_prefill", map[string]any{"target": run, "input": a.draft})
		}
	}

	srv := webtest.Serve(t, h)
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "bulk_reply_browser.py"),
		srv.URL+"/workflows", h.Cookie.Name, h.Cookie.Value, out)
	cmd.Env = os.Environ()
	o, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(o)))
		}
		t.Fatalf("bulk reply browser check failed: %v\n%s", err, o)
	}
}
