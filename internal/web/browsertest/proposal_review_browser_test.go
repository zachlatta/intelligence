package browsertest

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestProposalReviewBrowser seeds throwaway proposals (a run with a Markdown brief and a
// discussion, a workflow update, and a few decided ones for the list) and runs
// testdata/proposal_review_browser.py against them in headless Chromium at phone and desktop
// sizes: no page scrolls sideways or throws, and each is saved as a PNG in
// PROPOSAL_REVIEW_BROWSER_OUT (What's New and review screenshots use them). It is skipped unless
// that is set, or when uv, Playwright or Chromium is missing.
func TestProposalReviewBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("PROPOSAL_REVIEW_BROWSER_OUT")
	if out == "" {
		t.Skip("PROPOSAL_REVIEW_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, d := dbServer(t)
	webtest.SendReport(t, h, webtest.WorkflowReport())
	hostKey := map[string]string{"Authorization": "Bearer " + webtest.KeyOf(t, h, "host-1")}
	propose := func(body map[string]any) string {
		t.Helper()
		b, _ := json.Marshal(body)
		r := webtest.Call(t, webtest.Anon(h), "POST", "/api/workflow-proposals", string(b), hostKey)
		if r.Code != 201 {
			t.Fatalf("propose: %d %s", r.Code, r.Body)
		}
		var p struct{ ID string }
		_ = json.Unmarshal(r.Body.Bytes(), &p)
		return p.ID
	}
	decide := func(id, action string) {
		t.Helper()
		if r := webtest.Call(t, h, "POST", "/api/workflow-proposals/"+id+"/"+action, `{}`, webtest.SameOriginFetch); r.Code != 200 {
			t.Fatalf("%s: %d %s", action, r.Code, r.Body)
		}
	}

	def := workflow.Starting
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app", Provider: "claude", Model: "claude-opus-5-5", Thinking: "medium"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build it", Instructions: "Do the task below, test-first.\n\n{{input}}"},
		{ID: "review", Kind: workflow.KindGate, Title: "Review", Instructions: "A fresh agent reads the diff and runs the tests."},
	}
	wfJSON := func(name, description string, d workflow.Definition) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"name": name, "description": description, "definition": d})
		return b
	}
	create := func(name string) string {
		r := webtest.Call(t, h, "POST", "/api/workflows", string(wfJSON(name, "Builds a small feature and reviews it.", def)), webtest.SameOriginFetch)
		if r.Code != 201 {
			t.Fatalf("create workflow: %d %s", r.Code, r.Body)
		}
		var w struct{ ID string }
		_ = json.Unmarshal(r.Body.Bytes(), &w)
		return w.ID
	}
	ship := create("Ship a feature")
	digest := create("Nightly digest")

	brief := "## Goal\n\nAdd a **CSV export** button to the reports page so people can take a filtered report into a spreadsheet.\n\n" +
		"## Requirements\n\n- Export exactly the rows the current filters show.\n- Name the file `report-<date>.csv`.\n- Escape commas, quotes and new lines.\n\n" +
		"## Out of scope\n\nExcel files and scheduled exports.\n\n<script>alert(1)</script>"
	run := propose(map[string]any{"operation": "run", "workflowId": ship, "summary": "Add **CSV export** to the reports page",
		"input": brief, "proposedBy": "planning agent", "host": "host-1", "repo": "/w/app"})
	ask := func(id, text string) {
		b, _ := json.Marshal(map[string]string{"text": text})
		if r := webtest.Call(t, h, "POST", "/api/workflow-proposals/"+id+"/comments", string(b), webtest.SameOriginFetch); r.Code != 201 {
			t.Fatalf("ask: %d %s", r.Code, r.Body)
		}
	}
	ask(run, "Does the export respect the date filter too?")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_proposal_comments (proposal_id, author, text) VALUES ($1, 'host:host-1', $2)`, run,
		"Yes. The export reads the **same query** as the table, so every filter (dates included) applies. The test covers a date range."); err != nil {
		t.Fatal(err)
	}

	changed := def
	changed.Steps = append([]workflow.Step(nil), def.Steps...)
	changed.Steps[1].Instructions = "A fresh agent reads the diff, runs the tests and opens the page in a browser."
	changed.Steps = append(changed.Steps, workflow.Step{ID: "notes", Kind: workflow.KindStep, Title: "Release notes", Instructions: "Write a short release note."})
	var state workflow.WorkflowState
	_ = json.Unmarshal(wfJSON("Ship a feature", "Builds a small feature, reviews it in a browser and writes a release note.", changed), &state)
	update := propose(map[string]any{"operation": "update", "workflowId": ship, "baseVersion": 1, "proposedBy": "workflow editor",
		"summary": "Check the page in a browser and add a **Release notes** step", "workflow": state})

	rejected := propose(map[string]any{"operation": "run", "workflowId": ship, "summary": "Rewrite the reports page in a new framework", "input": "Rewrite it."})
	decide(rejected, "reject")
	var digestState workflow.WorkflowState
	_ = json.Unmarshal(wfJSON("Nightly digest", "Sends a short digest every night.", def), &digestState)
	applied := propose(map[string]any{"operation": "update", "workflowId": digest, "baseVersion": 1, "summary": "Describe the nightly digest", "workflow": digestState})
	decide(applied, "approve")

	srv := webtest.Serve(t, h)
	c := h.Cookie
	script := filepath.Join("testdata", "proposal_review_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL, c.Name, c.Value, out,
		"run=/workflow-proposals/"+run, "update=/workflow-proposals/"+update, "list=/workflow-proposals")
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("proposal review browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}
