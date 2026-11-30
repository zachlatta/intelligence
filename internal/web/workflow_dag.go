package web

import (
	_ "embed"
	"net/http"
)

// The workflow map: an interactive graph of every unfinished run and pending run proposal and
// the dependency edges between them, on /workflows and in Grimm. The browser reads it with
// read-only SQL (the workflow_graph_nodes and workflow_graph_edges views) and changes nothing.

//go:embed dist/workflow_dag.js
var workflowDagJS []byte

//go:embed workflow_dag.css
var workflowDagCSS []byte

var (
	workflowDagScript = asset("workflow_dag.js", "text/javascript; charset=utf-8", workflowDagJS)
	workflowDagStyle  = asset("workflow_dag.css", "text/css; charset=utf-8", workflowDagCSS)
)

func workflowDagRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /workflow_dag.js", workflowDagScript)
	mux.HandleFunc("GET /workflow_dag.css", workflowDagStyle)
}
