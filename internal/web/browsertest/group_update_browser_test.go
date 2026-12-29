package browsertest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestGroupUpdateBrowser runs testdata/group_update_browser.py against the review pages of a proposal
// for two workflows and one for two schedules, on a phone in headless Chromium: each item shows its own
// change inside the screen, every button has room for its words, and one tap on Approve applies both.
// It saves PNGs of each in GROUP_UPDATE_BROWSER_OUT, and is skipped unless that is set, or when uv,
// Playwright or Chromium is missing.
func TestGroupUpdateBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("GROUP_UPDATE_BROWSER_OUT")
	if out == "" {
		t.Skip("GROUP_UPDATE_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, d := dbServer(t)
	webtest.SendReport(t, h, webtest.WorkflowReport())
	post := func(path string, body any, header map[string]string) string {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := webtest.Call(t, h, "POST", path, string(b), header)
		if r.Code != 201 {
			t.Fatalf("POST %s: %d %s", path, r.Code, r.Body)
		}
		var made struct{ ID string }
		webtest.Decode(t, r.Body.Bytes(), &made)
		return made.ID
	}
	definition := func(instructions string) workflow.Definition {
		def := workflow.Starting
		def.Host = "host-1"
		def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
		def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do the task", Instructions: instructions}}
		return def
	}
	var workflows, schedules []map[string]any
	for i, name := range []string{"Daily Digest", "Weekly Cleanup"} {
		wf := post("/api/workflows", map[string]any{"name": name, "definition": definition("Do it.")}, webtest.SameOriginFetch)
		workflows = append(workflows, map[string]any{"workflowId": wf, "baseVersion": 1, "workflow": map[string]any{"name": name, "definition": definition("Do it with care.")}})
		sc := post("/api/workflow-schedules", map[string]any{"workflowId": wf, "name": name, "input": "Look around.",
			"cron": fmt.Sprintf("0 9 * * %d", i+1), "timezone": "America/New_York"}, webtest.SameOriginFetch)
		schedules = append(schedules, map[string]any{"scheduleId": sc, "schedule": map[string]any{"cron": fmt.Sprintf("30 7 * * %d", i+1)}})
	}
	host := map[string]string{"Authorization": "Bearer " + webtest.KeyOf(t, h, "host-1"), workflow.AgentHeader: "a2000000-0000-4000-8000-000000000002"}
	propose := func(operation, items string, list []map[string]any) string {
		return post("/api/workflow-proposals", map[string]any{"operation": operation, "summary": "Run both a little differently", items: list}, host)
	}
	ofWorkflows := propose(workflow.OpWorkflowUpdate, "workflows", workflows)
	ofSchedules := propose(workflow.OpScheduleUpdate, "schedules", schedules)

	srv := webtest.Serve(t, h)
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "group_update_browser.py"),
		srv.URL, h.Cookie.Name, h.Cookie.Value, out, "workflows=/workflow-proposals/"+ofWorkflows, "schedules=/workflow-proposals/"+ofSchedules)
	b, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
		t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
	}
	if err != nil {
		t.Fatalf("group update browser check failed: %v\n%s", err, b)
	}
	if n := webtest.Value[int](t, d, `SELECT (SELECT count(*) FROM workflow_versions WHERE version = 2 AND definition->'steps'->0->>'instructions' = 'Do it with care.')
		+ (SELECT count(*) FROM workflow_schedules WHERE cron LIKE '30 7 %')`); n != 4 {
		t.Errorf("%d of the 4 changes were applied", n)
	}
}
