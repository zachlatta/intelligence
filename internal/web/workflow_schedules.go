package web

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/schedule"
	"github.com/zachlatta/intelligence/internal/workflow"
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

func (a *app) routeWorkflowSchedules(mux interface {
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}) {
	mux.HandleFunc("POST /api/workflow-schedules", a.scheduleRoute(a.createSchedule))
	mux.HandleFunc("PUT /api/workflow-schedules/{id}", a.scheduleRoute(a.updateSchedule))
	mux.HandleFunc("DELETE /api/workflow-schedules/{id}", a.scheduleRoute(a.scheduleAction("delete")))
	for _, action := range []string{"pause", "resume", "approve", "keep-model"} {
		mux.HandleFunc("POST /api/workflow-schedules/{id}/"+action, a.scheduleRoute(a.scheduleAction(action)))
	}
	mux.HandleFunc("POST /api/workflow-schedules/{id}/approve-host", a.browserWrite(a.decideScheduleHost(a.schedules.ApproveHost)))
	mux.HandleFunc("POST /api/workflow-schedules/{id}/keep-host", a.browserWrite(a.decideScheduleHost(a.schedules.KeepHost)))
	mux.HandleFunc("POST /api/workflow-schedules/{id}/run", a.scheduleRoute(a.runScheduleNow))
	mux.HandleFunc("POST /api/workflow-runs/{id}/schedule/end", a.hostWrite(a.endRunSchedule))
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

// scheduleSeen reads {"version"}, the schedule's updated_at in microseconds as the caller read it: what
// changed since is refused (412). It is nil when none is named, which a browser must when it approves, and
// when it resumes or runs a schedule never approved (400).
func scheduleSeen(w http.ResponseWriter, r *http.Request) (*time.Time, bool) {
	var req struct {
		Version string `json:"version"`
	}
	if !decodeJSON(w, r, &req) {
		return nil, false
	}
	if req.Version == "" {
		return nil, true
	}
	at, ok := parseScheduleVersion(req.Version)
	if !ok {
		http.Error(w, "version: want the schedule's updated_at in microseconds", http.StatusBadRequest)
		return nil, false
	}
	return &at, true
}

// scheduleAction: POST /api/workflow-schedules/{id}/pause, /resume, /approve and /keep-model (turn
// down the change of model that waits for approval) with {}, and DELETE /api/workflow-schedules/{id}:
// 204. approve and resume take {"version"} (scheduleSeen).
func (a *app) scheduleAction(action string) func(int64, schedule.Actor) http.HandlerFunc {
	return func(account int64, actor schedule.Actor) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var seen *time.Time
			if action == "approve" || action == "resume" {
				var ok bool
				if seen, ok = scheduleSeen(w, r); !ok {
					return
				}
			} else if r.Method != http.MethodDelete || r.ContentLength > 0 {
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
				err = a.schedules.Resume(r.Context(), account, actor, id, seen)
			case "approve":
				switch {
				case seen != nil:
					err = a.schedules.ApproveSeen(r.Context(), account, actor, id, *seen)
				case actor.Browser:
					err = schedule.ErrUnseen
				default:
					err = a.schedules.Approve(r.Context(), account, actor, id) // refuses a host key
				}
			case "keep-model":
				err = a.schedules.KeepModel(r.Context(), account, actor, id)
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

// decideScheduleHost: POST /api/workflow-schedules/{id}/approve-host and /keep-host (turn it down) with
// {"version"}, the change of host as the owner read it (schedule.HostChangeVersion): 204, or 412 when it
// or its schedule changed since. Only the owner's own browser session may (browserWrite).
func (a *app) decideScheduleHost(decide func(ctx context.Context, account int64, actor schedule.Actor, id, version string) error) func(viewer) http.HandlerFunc {
	return func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Version string `json:"version"`
			}
			if !decodeJSON(w, r, &req) {
				return
			}
			if err := decide(r.Context(), v.acct.ID, schedule.Actor{Browser: true, Name: v.acct.Username}, r.PathValue("id"), req.Version); err != nil {
				scheduleError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

// runScheduleNow: POST /api/workflow-schedules/{id}/run with {} or {"version"} (scheduleSeen): 201 {"runId"}.
func (a *app) runScheduleNow(account int64, actor schedule.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		seen, ok := scheduleSeen(w, r)
		if !ok {
			return
		}
		run, err := a.schedules.RunNow(r.Context(), account, actor, r.PathValue("id"), seen)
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

// endRunSchedule: POST /api/workflow-runs/{id}/schedule/end with {"scheduleId", "why"}: the V2 run
// {id} ends the schedule that started it (schedule.EndFromRun): 200 schedule.EndResult, or a
// refusal {"message", "code"}. It takes the run's host key with the run's credential and container,
// which only the host's agent socket has: never a host key alone, a browser or another run.
func (a *app) endRunSchedule(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ScheduleID string `json:"scheduleId"`
			Why        string `json:"why"`
		}
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		id := r.PathValue("id")
		c, ok := a.runRoot(w, r, host, id, r.Header.Get(runner.ContainerHeader))
		if !ok {
			return
		}
		if c.AccountID != acct.ID {
			runCredentialError(w, runcreds.ErrWrongRun)
			return
		}
		res, err := a.schedules.EndFromRun(workflow.WithHostActor(r.Context(), workflow.HostActor{Host: host}), acct.ID, schedule.RunCaller{RunID: id, Host: host, ContainerID: c.ContainerID,
			Generation: c.Generation, CredentialID: c.ID}, req.ScheduleID, req.Why)
		var refused *schedule.Error
		switch {
		case errors.As(err, &refused):
			writeJSONStatus(w, refused.Status, map[string]string{"message": refused.Msg, "code": refused.Code})
		case err != nil:
			log.Printf("run %s: ending its schedule: %v", id, err)
			workflowMessage(w, http.StatusInternalServerError, "Could not end the schedule; nothing changed. Please try again.")
		default:
			writeJSON(w, res)
		}
	}
}
