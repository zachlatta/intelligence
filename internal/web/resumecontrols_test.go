package web

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestResumeButtonWorksAfterRunsTableRefresh(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/workflows_list.test.ts", "resume button")
}

// Verify the run template wires data-run-id and /workflows_run.js, and exercise the script under Bun.
func TestRunPageResumeIsWiredAfterRefresh(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	if err := workflowsTmpl.ExecuteTemplate(rec, "run", map[string]any{
		"Version": "test",
		"Run":     runRow{ID: "run-1", Title: "Sample", Status: workflow.Stalled, Steps: []workflow.Step{{Title: "Build"}}},
		"Now":     t0,
		"Agents":  []agentRow{},
		"Steps":   []stepView{},
		"Events":  []runEvent{},
	}); err != nil {
		t.Fatal(err)
	}
	page := rec.Body.String()
	for _, want := range []string{`data-run-id="run-1"`, `src="/workflows_run.js"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("run page missing %s", want)
		}
	}
	runBunTest(t, "ts/workflows_run.test.ts", "")
}
