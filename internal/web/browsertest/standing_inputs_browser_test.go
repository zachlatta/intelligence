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
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestStandingInputsBrowser runs testdata/standing_inputs_browser.py against /workflows in
// headless Chromium with throwaway data and saves standing-inputs.png in
// STANDING_INPUTS_BROWSER_OUT (What's New uses it). Skipped unless that env var is set.
func TestStandingInputsBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("STANDING_INPUTS_BROWSER_OUT")
	if out == "" {
		t.Skip("STANDING_INPUTS_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, _ := dbServer(t)
	webtest.SendReport(t, h, webtest.WorkflowReport())
	key := webtest.KeyOf(t, h, "host-1")
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := webtest.CreateWorkflow(t, h, d)

	if rec := webtest.Call(t, h, http.MethodPost, "/api/workflow-standing-inputs",
		`{"text":"Proceed without asking unless blocked; skip staging checks for docs-only updates.","expires":"24h","workflowId":"`+wf+`","repo":"/w/app"}`,
		webtest.SameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create active standing input = %d %s", rec.Code, rec.Body)
	}
	if rec := webtest.Call(t, h, http.MethodPost, "/api/workflow-standing-inputs",
		`{"text":"Routine test-env resets are approved during the sprint.","expires":"12h","repo":"/w/app"}`,
		map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", workflow.AgentHeader: "helper-agent"}); rec.Code != http.StatusCreated {
		t.Fatalf("propose pending standing input = %d %s", rec.Code, rec.Body)
	}

	srv := webtest.Serve(t, h)
	c := h.Cookie
	script := filepath.Join("testdata", "standing_inputs_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("standing inputs browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}
