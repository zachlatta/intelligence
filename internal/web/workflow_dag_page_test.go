package web

import (
	"net/http"
	"strings"
	"testing"
)

// The workflow map's script and stylesheet are served, and both /workflows and Grimm load them
// and hold a place for the map.
func TestWorkflowMapOnWorkflowsAndGrimm(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	d := h.(*testServer).d
	srv := newServer(t, d, d.Owner, "v")

	js := get(t, srv, "/workflow_dag.js", nil)
	if js.Code != http.StatusOK || !strings.HasPrefix(js.Header().Get("Content-Type"), "text/javascript") ||
		!strings.Contains(js.Body.String(), "window.workflowDag") || !strings.Contains(js.Body.String(), "workflow_graph_nodes") {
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

	id, _ := readySession(t, srv)
	gp := get(t, srv, "/grimm/"+id, nil).Body.String()
	for _, want := range []string{
		`<link rel="stylesheet" href="/workflow_dag.css">`,
		`id="g-map-btn"`,
		`id="g-map-count"`,
		`id="g-more-map"`,
		`id="g-workflows-map"`,
		`id="g-map" role="dialog"`,
		`id="g-map-dag"`,
		`data-map-scope="session"`,
		`data-map-scope="all"`,
	} {
		if !strings.Contains(gp, want) {
			t.Errorf("Grimm page misses %s", want)
		}
	}
	dag, runs := strings.Index(gp, `<script src="/workflow_dag.js" defer></script>`), strings.Index(gp, `<script src="/grimm_runs.js" defer></script>`)
	if dag < 0 || dag > runs {
		t.Errorf("workflow_dag.js (%d) must load before grimm_runs.js (%d)", dag, runs)
	}
	if bar := gBar(t, gp); !strings.Contains(bar, `id="g-map-btn"`) {
		t.Errorf("the map button belongs in the Grimm header")
	}
}
