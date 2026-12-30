package browsertest

import (
	"encoding/json"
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

// TestWorkflowPrefillBrowser drives the standard pages in Chromium: an MCP client's prefill on a
// run proposal is applied by the human, and its drafted ask reply is dismissed. Set
// WORKFLOW_PREFILL_BROWSER_OUT to a directory for its screenshots; it skips without Playwright.
func TestWorkflowPrefillBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("WORKFLOW_PREFILL_BROWSER_OUT")
	if out == "" {
		t.Skip("WORKFLOW_PREFILL_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, db := dbServer(t)
	host := webtest.SendReport(t, h, webtest.WorkflowReport())
	key := webtest.KeyOf(t, h, "host-1")
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	rec := webtest.Call(t, h, http.MethodPost, "/api/workflows", webtest.WorkflowBody(t, "Reports app task", d), webtest.SameOriginFetch)
	var wf struct{ ID string }
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &wf) != nil {
		t.Fatalf("workflow: %d %s", rec.Code, rec.Body)
	}
	_, token := webtest.MintMCP(t, h)
	var proposed struct{ ID string }
	if err := json.Unmarshal([]byte(webtest.MCPOK(t, h, token, "propose_mutation", map[string]any{
		"operation": "run", "workflowId": wf.ID, "summary": "CSV export", "input": "Add CSV export.",
	})), &proposed); err != nil {
		t.Fatal(err)
	}
	webtest.MCPOK(t, h, token, "workflow_prefill", map[string]any{
		"target": proposed.ID, "summary": "Add CSV export to the reports page",
		"input":     "Add CSV export to the reports page. Quote commas in values.",
		"recommend": "approve", "note": "Small and self-contained; the reports page has tests.",
	})
	run := webtest.StartRun(t, h, wf.ID, "Deploy the reports service")
	webtest.Succeed(t, host, host.Command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if code, msg := webtest.MoveAny(t, h, key, run, map[string]string{"move": "ask", "note": "Which region should the reports service deploy to?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	webtest.MCPOK(t, h, token, "workflow_prefill", map[string]any{
		"target": run, "input": "Use us-east-1, as production does.", "recommend": "answer", "note": "Production and its database are in us-east-1.",
	})

	srv := webtest.Serve(t, h)
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "workflow_prefill_browser.py"),
		srv.URL+"/workflow-proposals/"+proposed.ID, srv.URL+"/workflow-runs/"+run, h.Cookie.Name, h.Cookie.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("prefill browser check failed: %v\n%s", err, b)
	}
	if status := webtest.Value[string](t, db, "SELECT status FROM workflow_runs WHERE id = $1", run); status != workflow.Waiting {
		t.Fatalf("dismissing the prefill moved the run: status = %q", status)
	}
}
