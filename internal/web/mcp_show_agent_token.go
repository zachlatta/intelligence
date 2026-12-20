package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
)

// show_agent_token: the review card for an agent approval token request (README, Agent approval
// tokens). Like show_schedule it writes nothing and, while the request waits on the owner, returns
// a presigned embedURL for the card to frame. Unlike a proposal's or a schedule's, that link only
// shows the request: deciding it takes the owner's account password, typed into Intelligence's
// own framed panel, which no tool result, host key, MCP token or agent token carries.

func agentTokenMCPTools() []mcpTool {
	return []mcpTool{
		{"show_agent_token", "Show an agent approval token request in this account, by id or unique prefix, for the human to review: when an agent asked for a token (intelligence agent-token request), or the human asks what needs their input, call this for each request waiting on them (agent_approval_token_status.effective_status = 'pending'). Returns id, status (effective_status), needsDecision, agentTokenURL (the signed-in Intelligence page) and, while it waits and PUBLIC_URL is configured, a presigned embedURL so the MCP App card frames the request inline: who asked, why, the exact targets, actions and lifetime, and Approve, narrow or Deny. It changes nothing, and its result cannot decide: the panel takes the owner's account password, which only the human types, in Intelligence's own frame. Never ask the human for their password in the chat.", map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "string", "maxLength": 36, "description": "agent_approval_token_status.id, or a unique prefix of it"}}}, map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}, mcpUIToolMeta()},
	}
}

// mcpAgentTokenCall answers show_agent_token.
func (a *app) mcpAgentTokenCall(w http.ResponseWriter, r *http.Request, id json.RawMessage, acct accounts.Account, args json.RawMessage) {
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
	result, err := a.mcpShowAgentToken(r, acct.ID, req.ID)
	if err != nil {
		mcpResult(w, id, map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": err.Error()}}})
		return
	}
	body, _ := json.Marshal(result)
	mcpResult(w, id, map[string]any{"isError": false, "structuredContent": result, "content": []any{map[string]string{"type": "text", "text": string(body)}}})
}

// mcpShowAgentToken: the account's request that ref (an id or unique prefix) names, with its page
// and, while it waits on the owner, a freshly presigned embedURL. It reads no hash and returns no
// secret: the claim secret and the token never leave the requesting agent's host.
func (a *app) mcpShowAgentToken(r *http.Request, account int64, ref string) (map[string]any, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	switch {
	case ref == "":
		return nil, errors.New("id is required: an agent_approval_token_status.id or a unique prefix of one")
	case !proposalPrefixRe.MatchString(ref):
		return nil, errors.New("id must be an agent token request id or a prefix of one")
	}
	rows, err := a.cfg.DB.Query(r.Context(), `SELECT id::text, effective_status FROM agent_approval_token_status
		WHERE account_id = $1 AND id::text LIKE $2 || '%'
		ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, account, ref)
	if err != nil {
		return nil, err
	}
	type match struct{ id, status string }
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (match, error) {
		var m match
		return m, row.Scan(&m.id, &m.status)
	})
	if err != nil {
		return nil, err
	}
	switch {
	case len(found) == 0:
		return nil, fmt.Errorf("no agent token request matching %q in this account", ref)
	case len(found) > 1 && found[0].id != ref:
		return nil, fmt.Errorf("id %q matches more than one agent token request; use a longer prefix", ref)
	}
	m := found[0]
	needs := m.status == "pending"
	res := map[string]any{"id": m.id, "status": m.status, "needsDecision": needs,
		"agentTokenURL": requestOrigin(a.cfg, r) + "/agent-tokens#token-" + m.id}
	if needs {
		if embedURL := a.embedAgentTokenURL(account, m.id); embedURL != "" {
			res["embedURL"] = embedURL
		}
	}
	return res, nil
}
