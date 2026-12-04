package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/grimm"
)

//go:embed dist/grimm_runs.js
var grimmRunsJS []byte

//go:embed grimm_runs.css
var grimmRunsCSS []byte

var (
	grimmRunsScript = asset("grimm_runs.js", "text/javascript; charset=utf-8", grimmRunsJS)
	grimmRunsStyle  = asset("grimm_runs.css", "text/css; charset=utf-8", grimmRunsCSS)
)

func (a *app) grimmWorkflowRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /grimm_runs.js", grimmRunsScript)
	mux.HandleFunc("GET /grimm_runs.css", grimmRunsStyle)
	mux.HandleFunc("POST /api/grimm/sessions/{id}/workflow-requests/{pid}/input", a.write(a.grimmWorkflowInput))
	mux.HandleFunc("PUT /api/grimm/sessions/{id}/workflow-requests/{pid}", a.write(a.grimmWorkflowEdit))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/workflow-prefills/{prefillId}/dismiss", a.write(a.grimmWorkflowPrefillDismiss))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/run-links/{lid}/approve", a.write(a.grimmRunLinkDecide(true)))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/run-links/{lid}/deny", a.write(a.grimmRunLinkDecide(false)))
}

// grimmRunLinkDecide is POST /api/grimm/sessions/{id}/run-links/{lid}/approve|deny {}.
// Browser-session only (a.write): the human approves or denies a Grimm session's request to steer
// a workflow run it did not propose. Grimm's agents reach the server with a host key, never a
// browser session, so they cannot decide it.
func (a *app) grimmRunLinkDecide(approve bool) func(v viewer) http.HandlerFunc {
	return func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var req struct{}
			if !decodeGrimm(w, r, &req) {
				return
			}
			lid, err := strconv.ParseInt(r.PathValue("lid"), 10, 64)
			if err != nil || lid <= 0 {
				grimmError(w, &grimm.Error{Status: http.StatusNotFound, Msg: "no such steer request in this session"})
				return
			}
			if err := a.grimm.DecideRunLink(r.Context(), v.acct.ID, r.PathValue("id"), lid, approve); err != nil {
				grimmError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

// grimmWorkflowInput is POST /api/grimm/sessions/{id}/workflow-requests/{pid}/input {"input": "..."}.
// Browser-session only (a.write): lets the human edit the task input of a pending Grimm workflow
// run proposal before clicking Approve.
func (a *app) grimmWorkflowInput(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, (1<<20)+4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			grimmError(w, &grimm.Error{Status: http.StatusBadRequest, Msg: "bad request: " + err.Error()})
			return
		}
		if err := a.grimm.UpdateWorkflowRequestInput(r.Context(), v.acct.ID, r.PathValue("id"), r.PathValue("pid"), req.Input); err != nil {
			grimmError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// grimmWorkflowEdit is PUT /api/grimm/sessions/{id}/workflow-requests/{pid} {"input", "summary", "repo", "host"}.
// Browser-session only (a.write): lets the human edit the brief, summary, repo, and host of a
// pending Grimm workflow run proposal inline before approving it.
func (a *app) grimmWorkflowEdit(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req grimm.WorkflowRequestEdit
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, (1<<20)+8192))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			grimmError(w, &grimm.Error{Status: http.StatusBadRequest, Msg: "bad request: " + err.Error()})
			return
		}
		if err := a.grimm.UpdateWorkflowRequest(r.Context(), v.acct.ID, r.PathValue("id"), r.PathValue("pid"), req); err != nil {
			grimmError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// grimmWorkflowPrefillDismiss is POST /api/grimm/sessions/{id}/workflow-prefills/{prefillId}/dismiss {}.
// Browser-session only (a.write): lets the human dismiss a pending Grimm prefill suggestion.
func (a *app) grimmWorkflowPrefillDismiss(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeGrimm(w, r, &req) {
			return
		}
		if err := a.grimm.DismissWorkflowPrefill(r.Context(), v.acct.ID, r.PathValue("id"), r.PathValue("prefillId")); err != nil {
			grimmError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// notifyGrimmProposal wakes every Grimm session's SSE stream and supervisor that requested
// or attached proposalID. Best-effort after a proposal decision or withdrawal commits.
func (a *app) notifyGrimmProposal(ctx context.Context, proposalID string) {
	rows, err := a.cfg.DB.Query(ctx, `SELECT DISTINCT session_id::text FROM (
		SELECT session_id FROM grimm_workflow_runs WHERE proposal_id = $1
		UNION
		SELECT session_id FROM grimm_workflow_attachments WHERE proposal_id = $1
	) s`, proposalID)
	if err != nil {
		return
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return
	}
	for _, sid := range ids {
		_, _ = a.cfg.DB.Exec(ctx, fleet.NotifySQL, fleet.GrimmTopic(sid))
	}
	_, _ = a.cfg.DB.Exec(ctx, fleet.NotifySQL, fleet.GrimmTopic(""))
}

// grimmFollowWorkflowRuns subscribes to fleet.WorkflowRunTopic for each started run linked or
// attached to session id so the Grimm SSE stream updates live as the workflow run progresses.
func (a *app) grimmFollowWorkflowRuns(ctx context.Context, p *pgxpool.Pool, sessionID string, subs map[string]func(), out chan struct{}) error {
	ids, err := grimmFollowedRunIDs(ctx, p, sessionID)
	if err != nil {
		return err
	}
	for _, rid := range ids {
		if subs[rid] != nil {
			continue
		}
		ch, stop := a.changes.Subscribe(fleet.WorkflowRunTopic(rid))
		done := make(chan struct{})
		go relay(ctx, done, ch, out)
		subs[rid] = func() { close(done); stop() }
	}
	return nil
}

// grimmFollowedRunIDs are the started runs the session's page follows live: those of
// grimm_session_workflow_items, which leaves out runs the session tracked and then released.
func grimmFollowedRunIDs(ctx context.Context, p *pgxpool.Pool, sessionID string) ([]string, error) {
	rows, err := p.Query(ctx, `SELECT DISTINCT run_id::text FROM grimm_session_workflow_items WHERE session_id = $1 AND run_id IS NOT NULL`, sessionID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// grimmSendWorkflowRuns reads the session's grimm_session_workflow_items rows (its own requests,
// the runs it tracks or steers, and attached external account items) through the viewer's
// read-only pool and pushes a `workflow_runs` SSE event when anything changed.
func grimmSendWorkflowRuns(ctx context.Context, p *pgxpool.Pool, w http.ResponseWriter, flusher http.Flusher, sessionID, eventID string, last *string) error {
	items, err := grimmJSON(ctx, p, `SELECT to_jsonb(r) FROM grimm_session_workflow_items r WHERE r.session_id = $1 ORDER BY r.created_at`, sessionID)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(grimmStreamWorkflowRunsEvent{Items: items})
	if string(b) == *last {
		return nil
	}
	*last = string(b)
	return writeSSE(w, flusher, "workflow_runs", eventID, json.RawMessage(b))
}

// grimmSendNow sends the session's `now` event (the chat header's Now running bar and reconnect
// banner) when it changed: grimm_now_running and grimm_session_connection, read as the viewer.
func grimmSendNow(ctx context.Context, p *pgxpool.Pool, w http.ResponseWriter, flusher http.Flusher, sessionID, eventID string, last *string) error {
	now, err := grimmNow(ctx, p, sessionID)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(now)
	if string(b) == *last {
		return nil
	}
	*last = string(b)
	return writeSSE(w, flusher, "now", eventID, json.RawMessage(b))
}

func grimmNow(ctx context.Context, p *pgxpool.Pool, sessionID string) (grimmStreamNowEvent, error) {
	out := grimmStreamNowEvent{Items: []grimmNowRunningItem{}}
	rows, err := p.Query(ctx, `SELECT kind, item_key, title, role, status, host, coalesce(run_id::text, ''), since, step, step_count,
		step_title, step_since, eta, eta_estimated, wait_kind, coalesce(wait_reason, '')
		FROM grimm_now_running WHERE session_id = $1 ORDER BY kind DESC, since, item_key`, sessionID)
	if err != nil {
		return out, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grimmNowRunningItem, error) {
		var it grimmNowRunningItem
		err := r.Scan(&it.Kind, &it.ItemKey, &it.Title, &it.Role, &it.Status, &it.Host, &it.RunID, &it.Since, &it.Step, &it.StepCount,
			&it.StepTitle, &it.StepSince, &it.ETA, &it.ETAEstimated, &it.WaitKind, &it.WaitReason)
		return it, err
	})
	if err != nil {
		return out, err
	}
	out.Items = append(out.Items, items...)
	err = p.QueryRow(ctx, `SELECT state, host, host_availability, paseo_error, queued_messages
		FROM grimm_session_connection WHERE session_id = $1`, sessionID).Scan(
		&out.Connection.State, &out.Connection.Host, &out.Connection.HostAvailability, &out.Connection.PaseoError, &out.Connection.QueuedMessages)
	if errors.Is(err, pgx.ErrNoRows) { // an ended session: nothing to reconnect
		out.Connection.State = "ok"
		err = nil
	}
	return out, err
}
