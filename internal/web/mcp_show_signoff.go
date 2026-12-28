package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// show_signoff: the review card for a run waiting on its sign-off (README, Inline review cards in
// MCP Apps hosts): an ordinary V1 sign-off step's ask, a requireHumanSignoff step's, or a V2 run
// parked for its sign-off. Like show_agent_token it writes nothing and, while the run waits on that
// ask, returns a presigned embedURL for the card to frame. That link only shows the ask: approving
// the sign-off or replying to it takes the owner's account password, typed into Intelligence's own
// framed panel, which no tool result, host key, MCP token or agent token carries, so the agent that
// asked can never sign off its own work. Secrets the ask asks for are typed into that panel too:
// this tool gives their names, never a value.

func signoffMCPTools() []mcpTool {
	return []mcpTool{
		{"show_signoff", "Show a workflow run waiting on the human's sign-off, by run id or unique prefix, for the human to decide: when a run asks for sign-off, or the human asks what needs their input, call this for each run waiting on a sign-off step (workflow_runs.status 'parked_signoff', or 'waiting' on a step of kind signoff). Returns id, status, kind (ordinary, required or parked), stepTitle, needsDecision, askEventId (the exact ask), secretsPending (names of secrets it also asks for, never values), signoffURL (the run page in Intelligence) and, while it waits on that ask and PUBLIC_URL is configured, a presigned embedURL so the MCP App card frames the ask inline: the run, the step, what it asks, why the sign-off needs the human and the changed files, with Approve sign-off and a separate Reply that never approves. An ask for secrets renders inline too: the panel has a masked field for each, stored encrypted for the run, so do not send the human elsewhere to give them. It changes nothing, and its result cannot decide: each decision takes the human's account password, which only the human types, in Intelligence's own frame, and applies only to the ask shown. Never approve for the human, and never ask for their password or a secret's value in the chat.", map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "string", "maxLength": 36, "description": "workflow_runs.id, or a unique prefix of it"}}}, map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}, mcpUIToolMeta()},
	}
}

// mcpSignoffCall answers show_signoff.
func (a *app) mcpSignoffCall(w http.ResponseWriter, r *http.Request, id json.RawMessage, acct accounts.Account, args json.RawMessage) {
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
	result, err := a.mcpShowSignoff(r, acct.ID, req.ID)
	if err != nil {
		mcpResult(w, id, map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": err.Error()}}})
		return
	}
	body, _ := json.Marshal(result)
	mcpResult(w, id, map[string]any{"isError": false, "structuredContent": result, "content": []any{map[string]string{"type": "text", "text": string(body)}}})
}

// mcpShowSignoff: the account's run that ref (an id or unique prefix) names, on its sign-off step,
// with its page and, while the panel may decide its ask, a freshly presigned embedURL.
func (a *app) mcpShowSignoff(r *http.Request, account int64, ref string) (map[string]any, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	switch {
	case ref == "":
		return nil, missingTarget("id is required: a workflow_runs.id or a unique prefix of one")
	case !proposalPrefixRe.MatchString(ref):
		return nil, missingTarget("id must be a run id or a prefix of one")
	}
	rows, err := a.cfg.DB.Query(r.Context(), `SELECT id::text FROM workflow_runs
		WHERE account_id = $1 AND id::text LIKE $2 || '%'
		ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, account, ref)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	switch {
	case len(found) == 0:
		return nil, missingTargetf("no run matching %q in this account", ref)
	case len(found) > 1 && found[0] != ref:
		return nil, missingTargetf("id %q matches more than one run; use a longer prefix", ref)
	}
	s, err := a.wf.SignoffAskOf(r.Context(), account, found[0], 0)
	switch {
	case errors.Is(err, workflow.ErrNotSignoff):
		return nil, missingTargetf("run %s is not on a sign-off step: to draft a reply to its ask for the human, use workflow_prefill; the human answers at %s/workflow-runs/%s", found[0], requestOrigin(a.cfg, r), found[0])
	case err != nil:
		return nil, err
	}
	secrets := s.PendingSecrets
	if secrets == nil {
		secrets = []string{}
	}
	res := map[string]any{"id": s.RunID, "status": s.Status, "kind": s.Kind, "step": s.Step, "stepTitle": s.StepTitle,
		"needsDecision": s.Waiting, "askEventId": s.AskEventID, "secretsPending": secrets,
		"signoffURL": requestOrigin(a.cfg, r) + "/workflow-runs/" + s.RunID}
	if s.Review != nil && s.Review.Environment.State != "" {
		env := s.Review.Environment
		scripts := env.Scripts
		if scripts == nil {
			scripts = []string{}
		}
		res["setupFile"] = map[string]any{"path": runner.EnvironmentFile, "state": env.State, "reason": env.Reason, "needsFix": env.Fix, "shownInFull": env.Full,
			"changedSetupScripts": scripts}
	}
	if s.Decidable() {
		if embedURL := a.embedSignoffURL(r, account, s.RunID, s.AskEventID); embedURL != "" {
			res["embedURL"] = embedURL
		}
	}
	return res, nil
}
