package web

import (
	_ "embed"
	"html/template"
	"net/http"
	"time"
	_ "time/tzdata" // schedules' times show in their own zones, whatever the image has

	"github.com/zachlatta/intelligence/internal/schedule"
)

//go:embed schedules.html
var schedulesHTML string

var schedulesTmpl = template.Must(template.New("schedules").Funcs(localFuncs).Funcs(template.FuncMap{
	"short": short, "ago": ago, "until": nextIn, "hostText": schedule.HostText,
	"rfc3339": func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
}).Parse(layoutHTML + schedulesHTML + workflowSchedulesHTML))

func renderSchedules(w http.ResponseWriter, name string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := schedulesTmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func schedulesPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		schedules, err := readWorkflowSchedules(r.Context(), v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		pending := 0
		for _, s := range schedules {
			if s.WaitsForApproval() {
				pending++
			}
		}
		renderSchedules(w, "schedules", map[string]any{"Version": cfg.Version, "Now": cfg.Now(), "WorkflowSchedules": schedules, "Pending": pending,
			"WaitingModels": waitingModels(schedules), "WaitingHosts": waitingHosts(schedules)})
	}
}

// nextIn is how long until t (until), "" for none.
func nextIn(now, t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return until(now, t)
}
