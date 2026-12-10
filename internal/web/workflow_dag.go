package web

import (
	_ "embed"
	"fmt"
	"net/http"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
)

// The workflow map: an interactive graph of every unfinished run and pending run proposal and
// the dependency edges between them, on /workflows. The browser reads it with
// read-only SQL (the workflow_graph_nodes and workflow_graph_edges views) and changes nothing.
// GET /api/workflow-map/stream wakes it when any of that changes, and a click on a card opens the
// run's (or proposal's) own live page, framed beside the map (?embed=1, embedded.js).

//go:embed dist/workflow_dag.js
var workflowDagJS []byte

//go:embed workflow_dag.css
var workflowDagCSS []byte

// The run page's stylesheet (run_page.css): its stepper, live chat and side column.
//
//go:embed run_page.css
var runPageCSS []byte

// embedded.js runs in a page framed by the map's side panel: it keeps in-page links in the frame
// and hands the rest to the map.
//
//go:embed dist/embedded.js
var embeddedJS []byte

var (
	workflowDagScript = asset("workflow_dag.js", "text/javascript; charset=utf-8", workflowDagJS)
	workflowDagStyle  = asset("workflow_dag.css", "text/css; charset=utf-8", workflowDagCSS)
	runPageStyle      = asset("run_page.css", "text/css; charset=utf-8", runPageCSS)
	embeddedScript    = asset("embedded.js", "text/javascript; charset=utf-8", embeddedJS)
)

func workflowDagRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /workflow_dag.js", workflowDagScript)
	mux.HandleFunc("GET /workflow_dag.css", workflowDagStyle)
	mux.HandleFunc("GET /run_page.css", runPageStyle)
	mux.HandleFunc("GET /embedded.js", embeddedScript)
}

// embedded reports whether a page was asked for to be framed by the workflow map (?embed=1). If
// so, it lets only Intelligence's own pages frame it.
func embedded(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("embed") != "1" {
		return false
	}
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	return true
}

// workflowMapWakeGap is the least time between two wakes of one map stream: a burst of changes
// (a run's activity, then its step, then its dependents) is one reread.
const workflowMapWakeGap = 400 * time.Millisecond

// workflowMapStream is GET /api/workflow-map/stream: Server-Sent Events that wake the workflow map.
// It sends `ready` once it listens, then `changed` (at most one per workflowMapWakeGap) whenever a
// run, a proposal or a dependency between them changes. Neither carries any state (the data is
// {}): the map reads the graph again with read-only SQL, through the viewer's own role. A change
// in another account wakes it too, which tells it nothing but to look again.
func (a *app) workflowMapStream(viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		ctx := r.Context()
		// Subscribe before ready, so a change between the map's read and its wait is not missed.
		wake, stop := a.changes.Subscribe(fleet.WorkflowMapTopic())
		defer stop()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		empty := struct{}{}
		if err := writeSSE(w, flusher, "ready", "", empty); err != nil {
			return
		}
		interval := a.sseKeepalive
		if interval <= 0 {
			interval = defaultSSEInterval
		}
		keepalive := time.NewTicker(interval)
		defer keepalive.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-keepalive.C:
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
				continue
			case <-wake:
			}
			if err := writeSSE(w, flusher, "changed", "", empty); err != nil {
				return
			}
			// Wakes in the gap wait in wake (it holds one), and go out as one.
			select {
			case <-ctx.Done():
				return
			case <-time.After(workflowMapWakeGap):
			}
		}
	}
}
