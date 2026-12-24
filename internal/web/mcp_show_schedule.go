package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
)

func scheduleMCPTools() []mcpTool {
	return []mcpTool{
		{"show_schedule", "Show a workflow schedule in this account, by id or unique prefix, for the human to review: when they ask what needs their input, call this for each schedule waiting for approval (an agent's host key made or changed it: status pending_approval, or paused with approved_at NULL; or an approved one with pending_model set, which keeps firing with its current model while a new one waits). Returns id, name, status, needsApproval, scheduleURL and, while it needs approval and PUBLIC_URL is configured, a fresh 24h presigned embedURL scoped to that schedule, so the MCP App card frames an inline Approve button. It changes nothing; the embedURL only approves the version it shows (no pause, edit or delete).", map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "string", "maxLength": 36, "description": "workflow_schedules.id, or a unique prefix of it"}}}, map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}, mcpUIToolMeta()},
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
		mcpError(w, id, -32602, err.Error())
		return
	}
	result, err := a.mcpShowSchedule(r, acct.ID, req.ID)
	if err != nil {
		mcpResult(w, id, map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": err.Error()}}})
		return
	}
	body, _ := json.Marshal(result)
	mcpResult(w, id, map[string]any{"isError": false, "structuredContent": result, "content": []any{map[string]string{"type": "text", "text": string(body)}}})
}

// mcpShowSchedule: the account's schedule that ref (an id or unique prefix) names, with its page
// and, while it waits for approval, a freshly presigned embedURL for the review card's inline
// Approve. Like show_proposal it writes nothing. The link approves only the version the panel
// shows, which the owner reads before clicking.
func (a *app) mcpShowSchedule(r *http.Request, account int64, ref string) (map[string]any, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	switch {
	case ref == "":
		return nil, errors.New("id is required: a workflow_schedules.id or a unique prefix of one")
	case !proposalPrefixRe.MatchString(ref):
		return nil, errors.New("id must be a schedule id or a prefix of one")
	}
	rows, err := a.cfg.DB.Query(r.Context(), `SELECT id::text, name, status, approved_at, pending_model IS NOT NULL FROM workflow_schedules
		WHERE account_id = $1 AND id::text LIKE $2 || '%'
		ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, account, ref)
	if err != nil {
		return nil, err
	}
	type match struct {
		id, name, status string
		approvedAt       *time.Time
		modelWaits       bool
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (match, error) {
		var m match
		return m, row.Scan(&m.id, &m.name, &m.status, &m.approvedAt, &m.modelWaits)
	})
	if err != nil {
		return nil, err
	}
	switch {
	case len(found) == 0:
		return nil, fmt.Errorf("no workflow schedule matching %q in this account", ref)
	case len(found) > 1 && found[0].id != ref:
		return nil, fmt.Errorf("id %q matches more than one schedule; use a longer prefix", ref)
	}
	s := found[0]
	needs := scheduleNeedsApproval(s.status, s.approvedAt) || s.modelWaits
	res := map[string]any{"id": s.id, "name": s.name, "status": s.status, "needsApproval": needs,
		"scheduleURL": requestOrigin(a.cfg, r) + "/schedules/" + s.id}
	if needs {
		if embedURL := a.embedScheduleURL(account, s.id); embedURL != "" {
			res["embedURL"] = embedURL
		}
	}
	return res, nil
}
