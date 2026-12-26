package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// maxMCPBody lets one MCP request carry a full run brief or input (workflow.MaxAPITextBytes)
// with room for the JSON-RPC envelope.
const maxMCPBody = workflow.MaxAPITextBytes + 64<<10

var runPrefixRe = regexp.MustCompile(`^[0-9a-f-]{1,36}$`)

func workflowMCPTools() []mcpTool {
	write := map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false, "openWorldHint": false}
	str := func(desc string, max int) map[string]any {
		return map[string]any{"type": "string", "maxLength": max, "description": desc}
	}
	return []mcpTool{
		{"workflow_input", fmt.Sprintf("Send mid-run guidance to a queued, starting, running or stalled workflow run in this account, as this MCP token. The orchestrator reads it as an MCP client's input, not the human's. Refused for a run waiting on the human (an ask or sign-off: use workflow_prefill to draft a reply instead), during a human sign-off step, and for finished runs. At most %d MCP inputs per run per hour, all tokens together. Read workflow_runs and workflow_run_events with query first.", workflow.MaxMCPInputsPerRun),
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"runId", "text"}, "properties": map[string]any{
				"runId": str("workflow_runs.id, or a unique prefix of it", 36),
				"text":  map[string]any{"type": "string", "minLength": 1, "maxLength": workflow.MaxAPITextBytes, "description": "The guidance, in plain words"},
			}}, write, nil},
		{"workflow_prefill", "Suggest edits to a pending workflow proposal, or draft a reply to a run's waiting ask, for the human to review in the browser. It never edits, approves, denies or answers anything: the human applies, sends or dismisses it on the proposal review page or the run page. A new prefill replaces this account's earlier MCP prefill on the same target. summary, input (the run brief), repo and host apply only to pending run proposals; a definition proposal takes recommend and note only. For a waiting ask, input is the drafted reply. Read active prefills from workflow_prefills with query.",
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"target"}, "properties": map[string]any{
				"target":    str("workflow_proposals.id or workflow_runs.id (a waiting run), or a unique prefix of one", 36),
				"summary":   str("Pending run proposal: suggested summary (Markdown)", 2000),
				"input":     map[string]any{"type": "string", "maxLength": workflow.MaxAPITextBytes, "description": "Pending run proposal: suggested full brief. Waiting ask: drafted reply"},
				"repo":      str("Pending run proposal: suggested repository directory on the run's host", 1000),
				"host":      str("Pending run proposal: suggested host, one of the account's hosts, or auto", 100),
				"recommend": map[string]any{"type": "string", "enum": []string{"approve", "deny", "not_now", "look_first", "send_back", "answer"}, "description": "Pending proposal: approve, deny, not_now or look_first. Waiting ask: approve, send_back, answer or deny"},
				"note":      str("Why, for the human", 2000),
			}}, write, mcpUIToolMeta()},
		{"suggest_model", "Pick a model from one of this account's model groups for an agent to launch, outside any workflow run (a run's agents use intelligence workflow suggest --run instead). The group is its token (such as s_tier_model, with or without {{ }}), name or id: read model_groups with query. Returns the provider, model, thinking, login, host and launch flags (--provider ... --mode ...), or eligible=false with why nothing qualifies. Each suggestion is recorded in workflow_model_suggestions and briefly holds back its quota pool, like a run's, so ask once per agent you launch. It never launches an agent or switches a host's login.",
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"group"}, "properties": map[string]any{
				"group":   str("Model group token, name or id", 200),
				"host":    str("Optional: rank this host's candidates (one of the account's hosts); empty picks the best on any host", 100),
				"exclude": map[string]any{"type": "array", "maxItems": 50, "items": map[string]any{"type": "string", "maxLength": 200}, "description": "Optional provider/model routes to skip, such as claude/claude-opus-5-6"},
			}}, write, nil},
	}
}

func (a *app) mcpWorkflowCall(w http.ResponseWriter, r *http.Request, id json.RawMessage, acct accounts.Account, tokenID, name string, args json.RawMessage) {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	var result any
	var err error
	switch name {
	case "workflow_input":
		var req struct {
			RunID string `json:"runId"`
			Text  string `json:"text"`
		}
		if err := decodeMCP(dec, &req); err != nil {
			mcpError(w, id, -32602, err.Error())
			return
		}
		result, err = a.mcpWorkflowInput(r.Context(), acct, tokenID, req.RunID, req.Text)
	case "suggest_model":
		var req workflow.ModelRequest
		if err := decodeMCP(dec, &req); err != nil {
			mcpError(w, id, -32602, err.Error())
			return
		}
		result, err = a.wf.SuggestGroupModel(r.Context(), acct.ID, "mcp:"+tokenID, req)
	case "workflow_prefill":
		var req workflow.PrefillRequest
		if err := decodeMCP(dec, &req); err != nil {
			mcpError(w, id, -32602, err.Error())
			return
		}
		if strings.TrimSpace(req.Target) == "" {
			mcpError(w, id, -32602, "target is required: a proposal or run id")
			return
		}
		var res workflow.PrefillResult
		res, err = a.wf.PrefillForAccount(r.Context(), acct.ID, "mcp:"+tokenID, req)
		result = a.withReviewURL(r, acct.ID, res)
	}
	if err != nil {
		var pe *workflow.PrefillError
		msg := err.Error()
		if errors.As(err, &pe) {
			msg = pe.Msg
		}
		mcpResult(w, id, map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": msg}}})
		return
	}
	body, _ := json.Marshal(result)
	mcpResult(w, id, map[string]any{"isError": false, "structuredContent": result, "content": []any{map[string]string{"type": "text", "text": string(body)}}})
}

// mcpWorkflowInput sends text to the account's run ref (an id or unique prefix) as the MCP
// token. The engine applies every rule the browser's input does, and MCP's own: no input during
// a human sign-off, and a per-run rate limit.
func (a *app) mcpWorkflowInput(ctx context.Context, acct accounts.Account, tokenID, ref, text string) (map[string]any, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	text = strings.TrimSpace(text)
	switch {
	case ref == "":
		return nil, errors.New("runId is required")
	case !runPrefixRe.MatchString(ref):
		return nil, errors.New("runId must be a workflow run id or a prefix of one")
	case text == "":
		return nil, errors.New("text is required")
	case len(text) > workflow.MaxAPITextBytes:
		return nil, errors.New("text is longer than 1 MiB")
	case strings.ContainsRune(text, 0):
		return nil, errors.New("text cannot contain NUL characters")
	}
	id, err := a.resolveRunRef(ctx, acct.ID, ref)
	if err != nil {
		return nil, err
	}
	storedAsSecret, err := a.wf.AddInput(workflow.WithMCPActor(ctx, workflow.MCPActor{TokenID: tokenID}), acct.ID, id, text)
	if errors.Is(err, workflow.ErrNotFound) {
		return nil, fmt.Errorf("no workflow run matching %q in this account", ref)
	}
	return sentInput(storedAsSecret, map[string]any{"runId": id, "status": "sent"}), err
}

// resolveRunRef's errors: a reference that names no run of the account, or a prefix of several.
var (
	errNoRunMatch      = errors.New("no workflow run matching")
	errAmbiguousRunRef = errors.New("matches more than one run; use a longer prefix")
)

// resolveRunRef is the id of account's run that ref, a lowercase run id or a prefix of one,
// names. An exact id wins; a prefix of several runs is refused (wrapping errAmbiguousRunRef). A
// reference to no run wraps errNoRunMatch.
func (a *app) resolveRunRef(ctx context.Context, account int64, ref string) (string, error) {
	rows, err := a.cfg.DB.Query(ctx, `SELECT id::text FROM workflow_runs
		WHERE account_id = $1 AND id::text LIKE $2 || '%'
		ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, account, ref)
	if err != nil {
		return "", err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	return oneRunOf(ids, ref)
}

// oneRunOf is the one run of ids, those that ref is the id or a prefix of, the id itself first.
func oneRunOf(ids []string, ref string) (string, error) {
	switch {
	case len(ids) == 0:
		return "", fmt.Errorf("%w %q in this account", errNoRunMatch, ref)
	case len(ids) > 1 && ids[0] != ref:
		return "", fmt.Errorf("runId %q %w", ref, errAmbiguousRunRef)
	}
	return ids[0], nil
}
