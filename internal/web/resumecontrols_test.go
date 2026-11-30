package web

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestResumeButtonWorksAfterRunsTableRefresh(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/workflows_page.test.ts", "Resume button added by a runs-table refresh")
}

// Execute the actual run template script, rather than an editor or list fragment.
func TestRunPageResumeIsWiredAfterRefresh(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	if err := workflowsTmpl.ExecuteTemplate(rec, "run", map[string]any{"Version": "test", "Run": runRow{ID: "run-1", Title: "Sample", Status: workflow.Stalled, Steps: []workflow.Step{{Title: "Build"}}}, "Now": t0, "Agents": []agentRow{}, "Steps": []stepView{}, "Events": []runEvent{}}); err != nil {
		t.Fatal(err)
	}
	page := rec.Body.String()
	var script string
	for rest := page; ; {
		_, body, ok := strings.Cut(rest, "<script>")
		if !ok {
			break
		}
		candidate, tail, ok := strings.Cut(body, "</script>")
		if !ok {
			t.Fatal("unterminated script")
		}
		if strings.Contains(candidate, "const run =") {
			script = candidate
			break
		}
		rest = tail
	}
	if script == "" {
		t.Fatal("missing run script")
	}
	// The rendered script is the template's with its one action, the run ID, filled in; the Bun test
	// runs that template script with the ID substituted.
	if !strings.Contains(script, `const run = "run-1";`) {
		t.Fatalf("run script does not start from the run ID:\n%.300s", script)
	}
	runBunTest(t, "ts/workflows_page.test.ts", "run page wires Resume")
}
