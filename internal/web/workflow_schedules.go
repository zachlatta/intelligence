package web

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/schedule"
)

// Workflow schedules' writes (internal/schedule): a signed-in browser's same-origin JSON request,
// or a host's key (an agent, `intelligence schedule`), as the actor the service judges. Reads are
// SQL: workflow_schedules, workflow_schedule_firings and workflow_schedule_status.

// scheduleRoute serves h as the browser's account, or, with a bearer key, as the key's host.
func (a *app) scheduleRoute(h func(account int64, actor schedule.Actor) http.HandlerFunc) http.HandlerFunc {
	session := a.write(func(v viewer) http.HandlerFunc {
		return h(v.acct.ID, schedule.Actor{Browser: true, Name: v.acct.Username})
	})
	host := a.hostWrite(func(acct accounts.Account, host string) http.HandlerFunc {
		return h(acct.ID, schedule.Actor{Name: host})
	})
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := bearerOf(r); ok {
			host(w, r)
			return
		}
		session(w, r)
	}
}

// scheduleError answers err from the schedule service.
func scheduleError(w http.ResponseWriter, err error) {
	var e *schedule.Error
	if errors.As(err, &e) {
		http.Error(w, e.Msg, e.Status)
		return
	}
	workflowError(w, err)
}

func (a *app) routeWorkflowSchedules(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/workflow-schedules", a.scheduleRoute(a.createSchedule))
	mux.HandleFunc("PUT /api/workflow-schedules/{id}", a.scheduleRoute(a.updateSchedule))
	mux.HandleFunc("DELETE /api/workflow-schedules/{id}", a.scheduleRoute(a.scheduleAction("delete")))
	for _, action := range []string{"pause", "resume", "approve"} {
		mux.HandleFunc("POST /api/workflow-schedules/{id}/"+action, a.scheduleRoute(a.scheduleAction(action)))
	}
	mux.HandleFunc("POST /api/workflow-schedules/{id}/run", a.scheduleRoute(a.runScheduleNow))
}

// createSchedule: POST /api/workflow-schedules with a schedule.Spec: 201 {"id", "status"}.
func (a *app) createSchedule(account int64, actor schedule.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var spec schedule.Spec
		if !decodeJSON(w, r, &spec) {
			return
		}
		id, err := a.schedules.Create(r.Context(), account, actor, spec)
		if err != nil {
			scheduleError(w, err)
			return
		}
		s, err := a.schedules.Get(r.Context(), account, id)
		if err != nil {
			scheduleError(w, err)
			return
		}
		w.Header().Set("Location", "/schedules/"+id)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": s.Status, "nextFireAt": s.NextFireAt})
	}
}

// updateSchedule: PUT /api/workflow-schedules/{id} with a schedule.Patch: 204.
func (a *app) updateSchedule(account int64, actor schedule.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p schedule.Patch
		if !decodeJSON(w, r, &p) {
			return
		}
		if err := a.schedules.Update(r.Context(), account, actor, r.PathValue("id"), p); err != nil {
			scheduleError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// scheduleAction: POST /api/workflow-schedules/{id}/pause, /resume, /approve with {}, and DELETE
// /api/workflow-schedules/{id}: 204.
func (a *app) scheduleAction(action string) func(int64, schedule.Actor) http.HandlerFunc {
	return func(account int64, actor schedule.Actor) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete || r.ContentLength > 0 {
				var req struct{}
				if !decodeJSON(w, r, &req) {
					return
				}
			}
			id := r.PathValue("id")
			var err error
			switch action {
			case "pause":
				err = a.schedules.Pause(r.Context(), account, actor, id)
			case "resume":
				err = a.schedules.Resume(r.Context(), account, actor, id)
			case "approve":
				err = a.schedules.Approve(r.Context(), account, actor, id)
			case "delete":
				err = a.schedules.Delete(r.Context(), account, actor, id)
			}
			if err != nil {
				scheduleError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

// runScheduleNow: POST /api/workflow-schedules/{id}/run with {}: 201 {"runId"}.
func (a *app) runScheduleNow(account int64, actor schedule.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeJSON(w, r, &req) {
			return
		}
		run, err := a.schedules.RunNow(r.Context(), account, actor, r.PathValue("id"))
		if err != nil {
			scheduleError(w, err)
			return
		}
		a.kickQueue(r.Context())
		w.Header().Set("Location", "/workflow-runs/"+run)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"runId": run})
	}
}
