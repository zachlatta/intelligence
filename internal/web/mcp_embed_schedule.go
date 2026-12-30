package web

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/schedule"
)

// The presigned schedule panel, /embed/workflow-schedules/{id}: what the MCP App review card frames
// so the owner approves a schedule an agent made or changed (status pending_approval, or a staged
// one paused and never approved) inside the chat. Its token is signed for one account and one
// schedule (scope "schedule", so no proposal's token opens it), lasts 24 hours and dies with a
// password change, as a proposal panel's does. It also offers the applicable turn-down action. An approval names the version it showed (the schedule's updated_at, in
// microseconds) and is refused if the schedule changed since, so it approves only what was read.

// embedScheduleInputRunes bounds the input the panel quotes; longer input says where to read it all.
const embedScheduleInputRunes = 20000

func (a *app) embedScheduleURL(r *http.Request, accountID int64, scheduleID string) string {
	origin := embedOrigin(a.cfg)
	if origin == "" || accountID <= 0 || !proposalIDRe.MatchString(scheduleID) {
		return ""
	}
	tok := a.panelToken(r, embedScopeSchedule, accountID, scheduleID)
	return origin + "/embed/workflow-schedules/" + scheduleID + "?token=" + url.QueryEscape(tok)
}

// parseScheduleVersion: microseconds, as Postgres keeps updated_at (schedule.Schedule.Version), so
// an approval compares equal to the row it was read from.
func parseScheduleVersion(v string) (time.Time, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.UnixMicro(n), true
}

const hostPanelScope = "schedule-host:"

// The timestamp stays first for the compact card's consistency check.
// The host signature also covers any model change displayed alongside it.
func hostPanelVersion(s schedule.Schedule) string {
	return panelScheduleVersion(s) + ".host." + s.HostChangeVersion()
}

type embedSchedulePageData struct {
	HostAsked, HostWhy, HostBy string
	Changed                    bool
	panelControls
	Compact        bool
	State          string
	Theme          string
	Username       string
	ScheduleID     string
	Name           string
	WorkflowName   string
	Cadence        string
	Timezone       string
	Place          string
	Limits         string
	Overlap        string
	Orchestrator   string
	ModelAsked     string // a change of only the model waits for approval
	CreatedBy      string
	UpdatedBy      string
	Source         string
	Input          string
	InputTruncated bool
	Status         string
	StatusText     string
	Approved       bool
	CanDelete      bool
	Queue          string
	NeedsApproval  bool
	Staged         bool
	RunsMayEnd     bool
	Version        string
	Token          string
	Decided        string
	Error          string
}

func schedulePlace(host, repo string) string {
	place := schedule.HostText(host)
	if repo != "" {
		place += " · " + repo
	}
	return place
}

func scheduleOverlapText(overlap string) string {
	switch overlap {
	case schedule.OverlapQueue:
		return "a slot starts a run that waits for the last one"
	case schedule.OverlapAllow:
		return "a slot starts a run even while one is going"
	default:
		return "a slot is skipped while a run is still going"
	}
}

func scheduleLimits(s schedule.Schedule) string {
	var parts []string
	if s.MaxRuns != nil {
		parts = append(parts, fmt.Sprintf("at most %d runs", *s.MaxRuns))
	}
	if s.ExpiresAt != nil {
		parts = append(parts, "until "+s.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return strings.Join(parts, " · ")
}

func scheduleStatusText(s schedule.Schedule) string {
	switch {
	case s.Status == schedule.StatusActive:
		return "Approved · active"
	case s.Status == schedule.StatusPaused && s.ApprovedAt != nil:
		return "Approved · paused"
	case s.Status == schedule.StatusEnded:
		return "Ended: " + s.EndReason
	}
	return s.Status
}

func (a *app) embedSchedulePage(w http.ResponseWriter, r *http.Request) {
	setEmbedPageHeaders(w)
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	id := r.PathValue("id")
	if !proposalIDRe.MatchString(id) {
		http.Error(w, "invalid schedule id", http.StatusBadRequest)
		return
	}
	tok := r.URL.Query().Get("token")
	data := embedSchedulePageData{
		Compact:    r.URL.Query().Get("compact") == "1",
		State:      "invalid",
		Theme:      normalizeEmbedTheme(r.URL.Query().Get("theme")),
		ScheduleID: id,
		Error:      embedErrorMessage(r.URL.Query().Get("err")),
	}
	version := r.URL.Query().Get("version")
	scope := embedScopeSchedule
	if version != "" {
		if !ownerPanelHeaders(w, r) {
			return
		}
		scope = hostPanelScope + version
	}
	v, err := a.embedViewerFor(r, scope, id, tok)
	switch {
	case errors.Is(err, errEmbedTokenExpired):
		data.State = "expired"
	case errors.Is(err, errEmbedTokenInvalid):
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	default:
		data.Username = v.acct.Username
		s, err := a.schedules.Get(r.Context(), v.acct.ID, id)
		switch {
		case errors.Is(err, schedule.ErrNotFound):
			data.State = "not-found"
			if r.URL.Query().Get("decided") == "delete" {
				data.Decided = "delete"
			}
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		case s.Expired(a.cfg.Now()):
			data.State = "schedule-expired"
		default:
			data.State = "ready"
			// The workflow's name, read as the account (row-level security), never another's.
			_ = v.pool.QueryRow(r.Context(), "SELECT name FROM workflows WHERE id = $1", s.WorkflowID).Scan(&data.WorkflowName)
			data.Name, data.Cadence, data.Timezone = s.Name, s.Cadence(), s.Timezone
			data.Place, data.Limits, data.Overlap = schedulePlace(s.Host, s.Repo), scheduleLimits(s), scheduleOverlapText(s.Overlap)
			groups, _ := readModelGroups(r.Context(), v.pool) // names only: a group reads as its token without them
			names := modelGroupNames(groups)
			if s.Uses() != (schedule.Model{}) || s.PendingModel != nil {
				data.Orchestrator = s.Uses().Text(names)
			}
			if s.PendingModel != nil {
				data.ModelAsked = s.PendingModel.Text(names)
			}
			data.CreatedBy, data.UpdatedBy, data.Source = s.CreatedBy, s.UpdatedBy, s.Source
			data.Input, data.InputTruncated = truncateRunes(strings.TrimSpace(s.Input), embedScheduleInputRunes)
			data.Status, data.StatusText, data.Approved = s.Status, scheduleStatusText(s), s.ApprovedAt != nil
			data.NeedsApproval = s.NeedsScheduleOrModelApproval()
			data.RunsMayEnd = s.RunsMayEnd
			data.Staged = s.Status == schedule.StatusPaused && s.PendingModel == nil
			data.Version = panelScheduleVersion(s)
			if s.QueuePriority != "" && s.QueuePriority != "scheduled" {
				data.Queue = "Priority " + s.QueuePriority
			}
			if s.CatchUpSeconds != 3600 {
				data.Queue += fmt.Sprintf(" Catch up for %d seconds", s.CatchUpSeconds)
			}
			if data.NeedsApproval && s.PendingModel == nil {
				data.CanDelete, _ = a.schedules.NeverApproved(r.Context(), v.acct.ID, id)
			}
			if r.URL.Query().Get("decided") == "keep-model" && !data.NeedsApproval {
				data.Decided = "keep-model"
			}
			var decisions []string
			if data.NeedsApproval {
				decisions = []string{"approve"}
				if data.ModelAsked != "" {
					decisions = append(decisions, "keep-model")
				} else if data.CanDelete {
					decisions = append(decisions, "delete")
				}
			}
			if version != "" {
				data.Version = version
				data.Decided = r.URL.Query().Get("decided")
				data.Changed = s.PendingHost == nil || version != hostPanelVersion(s)
				if data.Changed {
					data.NeedsApproval = false
					decisions = nil
				} else {
					data.NeedsApproval = true
					data.HostAsked, data.HostWhy, data.HostBy = schedule.HostText(s.PendingHost.Host), s.PendingHost.Why, s.PendingHost.By
					decisions = append(decisions, "approve-host", "keep-host")
				}
			}
			data.panelControls = a.controls(r, v, "workflow-schedules", id, data.Version, decisions...)
			if data.NeedsApproval && !data.NeedsProof {
				data.Token = tok
			}
			if r.URL.Query().Get("decided") == "approve" && s.ApprovedAt != nil {
				data.Decided = "approve"
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = embedScheduleTmpl.Execute(w, data)
}

// embedApproveSchedule: POST /embed/api/workflow-schedules/{id}/approve with {"version"} and the
// presigned token in X-Embed-Token, from the panel's own origin: 200 {"decision":"approve"}.
func (a *app) embedApproveSchedule(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if !requireJSON(w, r) {
		return
	}
	id := r.PathValue("id")
	if !proposalIDRe.MatchString(id) {
		http.Error(w, "invalid schedule id", http.StatusBadRequest)
		return
	}
	v, err := a.embedViewerFor(r, embedScopeSchedule, id, r.Header.Get(embedTokenHeader))
	if err != nil {
		writeEmbedTokenError(w, err)
		return
	}
	var body struct {
		Version string `json:"version"`
	}
	if !decodePanelJSON(w, r, &body) {
		return
	}
	if !a.decidePanelSchedule(w, r, v, id, "approve", body.Version) {
		return
	}
	writeJSON(w, decideProposalResponse{Decision: "approve"})
}

// embedFormApproveSchedule is the same approval as a native form post, for a panel framed in a
// sandbox without allow-same-origin (opaque origin), answered with a 303 back to the panel.
func (a *app) embedFormApproveSchedule(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	if !a.embedFormOriginAllowed(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if !parseEmbedForm(w, r) {
		return
	}
	id := r.PathValue("id")
	if !proposalIDRe.MatchString(id) {
		http.Error(w, "invalid schedule id", http.StatusBadRequest)
		return
	}
	tok := r.PostForm.Get("token")
	action, version := r.PathValue("action"), r.PostForm.Get("version")
	scope := embedScopeSchedule
	host := strings.Contains(version, ".host.")
	if host || action == "approve-host" || action == "keep-host" {
		if !ownerPanelHeaders(w, r) {
			return
		}
		scope = hostPanelScope + version
	}
	v, err := a.embedViewerFor(r, scope, id, tok)
	if err != nil {
		writeEmbedTokenError(w, err)
		return
	}
	back := func(extra url.Values) {
		http.Redirect(w, r, embedRedirectURL("/embed/workflow-schedules/"+id, tok, r.PostForm.Get("theme"), keepCompact(r, extra)), http.StatusSeeOther)
	}
	if !a.usePanelAction(w, r, v, "workflow-schedules", id, r.PostForm.Get("version"), action) {
		return
	}
	if host {
		sc, err := a.schedules.Get(r.Context(), v.acct.ID, id)
		if err != nil || sc.PendingHost == nil || version != hostPanelVersion(sc) {
			panelConflict(w, r)
			return
		}
		actor := schedule.Actor{Browser: true, Name: v.acct.Username}
		switch action {
		case "approve-host":
			err = a.schedules.ApproveHost(r.Context(), v.acct.ID, actor, id, sc.HostChangeVersion())
		case "keep-host":
			err = a.schedules.KeepHost(r.Context(), v.acct.ID, actor, id, sc.HostChangeVersion())
		case "approve", "keep-model":
			if sc.PendingModel == nil {
				panelConflict(w, r)
				return
			}
			if !a.decidePanelSchedule(w, r, v, id, action, panelScheduleVersion(sc)) {
				return
			}
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			panelConflict(w, r)
			return
		}
		back(url.Values{"decided": {action}, "version": {version}})
		return
	}
	if a.decidePanelSchedule(w, r, v, id, action, version) {
		back(url.Values{"decided": {action}})
	}
}

// The timestamp identifies a single read. The rest binds the configuration and model
// independently of the firing clock.
func scheduleReview(s schedule.Schedule) string {
	b, _ := json.Marshal(schedule.Shown{Revision: s.Revision, Status: s.Status, Pending: s.PendingModel})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func panelScheduleVersion(s schedule.Schedule) string { return s.Version() + "." + scheduleReview(s) }

func (a *app) decidePanelSchedule(w http.ResponseWriter, r *http.Request, v viewer, id, action, version string) bool {
	decide := a.schedules.ApproveShown
	switch action {
	case "keep-model":
		decide = a.schedules.KeepModelShown
	case "delete":
		decide = a.schedules.DeleteNeverApproved
	case "approve":
	default:
		http.NotFound(w, r)
		return false
	}
	stamp, review, _ := strings.Cut(version, ".")
	seen, ok := parseScheduleVersion(stamp)
	sc, err := a.schedules.Get(r.Context(), v.acct.ID, id)
	if err != nil && !errors.Is(err, schedule.ErrNotFound) {
		scheduleError(w, err)
		return false
	}
	if !ok || err != nil || review != scheduleReview(sc) {
		panelConflict(w, r)
		return false
	}
	shown := schedule.Shown{UpdatedAt: seen, Revision: sc.Revision, Status: sc.Status, Pending: sc.PendingModel}
	err = decide(r.Context(), v.acct.ID, schedule.Actor{Browser: true, Name: v.acct.Username}, id, shown)
	var se *schedule.Error
	if errors.Is(err, schedule.ErrNotFound) || errors.As(err, &se) && (se.Stale || se.Status == 409) {
		panelConflict(w, r)
		return false
	}
	if err != nil {
		scheduleError(w, err)
		return false
	}
	return true
}
