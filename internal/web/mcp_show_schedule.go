package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/schedule"
)

func scheduleMCPTools() []mcpTool {
	return []mcpTool{
		{"show_schedule", "Show a workflow schedule in this account, by id or unique prefix, for the human to review: when they ask what needs their input, call this for each schedule waiting for approval (an agent's host key made or changed it: status pending_approval, or paused with approved_at NULL; or pending_model or pending_host on an approved schedule). Returns id, name, status, needsApproval and scheduleURL. The human can approve the schedule or delete a never-approved schedule after confirmation. They can approve or keep the current model and approve or keep the current host separately.", map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "string", "maxLength": 36, "description": "workflow_schedules.id, or a unique prefix of it"}}}, map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}, mcpUIToolMeta()},
	}
}

// mcpScheduleCall answers show_schedule.
func (a *app) mcpScheduleCall(w http.ResponseWriter, r *http.Request, id json.RawMessage, acct accounts.Account, args json.RawMessage) {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	var req struct {
		ID string `json:"id"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := decodeMCP(dec, &req); err != nil {
		mcpError(w, id, -32602, "expected a schedule id")
		return
	}
	result, address, err := a.mcpShowSchedule(r, acct.ID, req.ID)
	if err != nil {
		mcpResult(w, id, map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": err.Error()}}})
		return
	}
	privateReviewResult(w, id, result, address)
}

// mcpShowSchedule: the account's schedule that ref (an id or unique prefix) names, with its page
// and, while it waits for approval, a freshly presigned embedURL for the review card's inline
// Approve. Like show_proposal it writes nothing. The link approves only the version the panel
// shows, which the owner reads before clicking.
func (a *app) mcpShowSchedule(r *http.Request, account int64, ref string) (map[string]any, string, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	switch {
	case ref == "":
		return nil, "", missingTarget("id is required: a workflow_schedules.id or a unique prefix of one")
	case !proposalPrefixRe.MatchString(ref):
		return nil, "", missingTarget("id must be a schedule id or a prefix of one")
	}
	rows, err := a.cfg.DB.Query(r.Context(), `SELECT id::text, name, status, approved_at, pending_model, pending_host, updated_at, revision, expires_at FROM workflow_schedules
		WHERE account_id = $1 AND id::text LIKE $2 || '%'
		ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, account, ref)
	if err != nil {
		return nil, "", err
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (schedule.Schedule, error) {
		var s schedule.Schedule
		err := row.Scan(&s.ID, &s.Name, &s.Status, &s.ApprovedAt, &s.PendingModel, &s.PendingHost, &s.UpdatedAt, &s.Revision, &s.ExpiresAt)
		return s, err
	})
	if err != nil {
		return nil, "", err
	}
	switch {
	case len(found) == 0:
		return nil, "", missingTargetf("no workflow schedule matching %q in this account", ref)
	case len(found) > 1 && found[0].ID != ref:
		return nil, "", missingTargetf("id %q matches more than one schedule; use a longer prefix", ref)
	}
	s := found[0]
	needs := s.NeedsApproval() && !s.Expired(a.cfg.Now())
	res := map[string]any{"id": s.ID, "name": s.Name, "status": s.Status, "needsApproval": needs,
		"scheduleURL": requestOrigin(a.cfg, r) + "/schedules/" + s.ID}
	if needs && s.PendingHost != nil {
		res["hostPending"] = true
		if origin := embedOrigin(a.cfg); origin != "" {
			version := hostPanelVersion(s)
			tok := a.panelToken(r, hostPanelScope+version, account, s.ID)
			return res, origin + "/embed/workflow-schedules/" + s.ID + "?token=" + url.QueryEscape(tok) + "&version=" + url.QueryEscape(version), nil
		}
	} else if needs {
		if embedURL := a.embedScheduleURL(r, account, s.ID); embedURL != "" {
			res["embedURL"] = embedURL
		}
	}
	return res, "", nil
}
