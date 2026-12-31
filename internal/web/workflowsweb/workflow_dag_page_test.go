package workflowsweb

import (
	"net/http"
	"strings"
	"testing"
)

// The workflow map's script and stylesheet are served, and /workflows loads them and holds a place
// for the map.
func TestWorkflowMapOnWorkflows(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	d := h.(*testServer).DB
	srv := newServer(t, d, d.Owner, "v")

	js := get(t, srv, "/workflow_dag.js", nil)
	if js.Code != http.StatusOK || !strings.HasPrefix(js.Header().Get("Content-Type"), "text/javascript") ||
		!strings.Contains(js.Body.String(), "data-workflow-dag") || !strings.Contains(js.Body.String(), "workflow_graph_nodes") {
		t.Fatalf("GET /workflow_dag.js: %d %s", js.Code, js.Header().Get("Content-Type"))
	}
	css := get(t, srv, "/workflow_dag.css", nil)
	if css.Code != http.StatusOK || !strings.HasPrefix(css.Header().Get("Content-Type"), "text/css") || !strings.Contains(css.Body.String(), ".dag-node") {
		t.Fatalf("GET /workflow_dag.css: %d", css.Code)
	}

	page := get(t, srv, "/workflows", nil).Body.String()
	for _, want := range []string{
		`<link rel="stylesheet" href="/workflow_dag.css">`,
		`<script src="/workflow_dag.js" defer></script>`,
		`<section id="workflow-map"`,
		`data-workflow-dag`,
		`data-dag-count`,
		`data-dag-toggle`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("/workflows misses %s", want)
		}
	}
	// The map sits between what needs a reply and what is in progress, outside the sections the
	// page's own refresh swaps (so the map keeps its pan, zoom and selection).
	waiting, mapAt, active := strings.Index(page, `id="waiting-runs"`), strings.Index(page, `id="workflow-map"`), strings.Index(page, `id="active-runs"`)
	if !(waiting >= 0 && waiting < mapAt && mapAt < active) {
		t.Errorf("map at %d, want between Needs you (%d) and In progress (%d)", mapAt, waiting, active)
	}

}
