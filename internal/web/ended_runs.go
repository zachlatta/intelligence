package web

import (
	_ "embed"
	"html/template"
	"net/http"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

//go:embed ended_runs.html
var endedRunsHTML string

var endedRunsTmpl = template.Must(template.New("endedruns").Funcs(localFuncs).Parse(endedRunsHTML + layoutHTML))

// endedRunsPage lists the morning's drops and the other runs, even on a quiet day.
func endedRunsPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		day, err := time.Parse(time.DateOnly, r.PathValue("day"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		runs, err := workflow.EndedRuns(r.Context(), v.pool, v.acct.ID, day.Format(time.DateOnly))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		dropped, other := workflow.SplitEndedRuns(runs)
		_ = endedRunsTmpl.ExecuteTemplate(w, "endedruns", map[string]any{"Version": cfg.Version, "Day": day.Format("Monday, January 2"), "Dropped": dropped, "Other": other, "Legacy": len(runs) > 0 && runs[0].Legacy})
	}
}
