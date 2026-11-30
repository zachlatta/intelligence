package web

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestTaskComposerAccessibleControls(t *testing.T) {
	t.Parallel()
	for _, voice := range []string{"", "/api/dictation/token"} {
		r := httptest.NewRecorder()
		w := workflowRow{ID: "task", Name: "Task", Definition: workflow.Starting}
		renderWorkflows(r, "list", map[string]any{"Workflows": []workflowRow{w}, "Tasks": []workflowRow{w}, "Dictation": voice})
		for _, want := range []string{`for="task">New task</label>`, `aria-describedby="task-hint"`, `id="task-error" role="alert"`, `id="submit-task" disabled`, `class="composer-toolbar task-actions"`, `id="task-attachments"`, `Cmd/Ctrl + Enter`, `src="/workflows_list.js"`} {
			if !strings.Contains(r.Body.String(), want) {
				t.Errorf("composer missing %s", want)
			}
		}
	}
}

// Exercise the actual task submission script, including an upload in flight and a failed API call.
func TestTaskComposerSubmission(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/workflows_list.test.ts", "task composer")
}
