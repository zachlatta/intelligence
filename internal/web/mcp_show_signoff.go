package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// show_signoff: the review card for a run waiting on its sign-off (README, Inline review cards in
// MCP Apps hosts): an ordinary V1 sign-off step's ask, a requireHumanSignoff step's, or a V2 run
// parked for its sign-off. Like show_agent_token it writes nothing and, while the run waits on that
// ask, returns a presigned embedURL for the card to frame. In external hosts, approving or
// replying requires the owner's account password in Intelligence's own panel. Bots uses the
// shared browser proof and a one-time value for each decision. The tool gives the names of
// requested secrets, never their values.
//
// A run that waits on a question (an ask at any other step, or one made ahead) is shown too, as kind
// question. Only Bots answers one from its card, with the address it signs for the owner's browser
// session, so the result of the tool itself has no embedURL: other hosts show the question and a link.

func signoffMCPTools() []mcpTool {
	return []mcpTool{
		{"show_signoff", "Show a workflow run waiting on the human's sign-off or with a question for them, by run id or unique prefix, for the human to decide: when a run asks for sign-off or asks a question only the human can answer, or the human asks what needs their input, call this for each such run (workflow_runs.status 'parked_signoff' or 'waiting', at any step, or still at work with a question it asked ahead for a later step). A question has kind question, blockedBy and blockedMeaning (why only the human can answer it, or empty) and never an embedURL: in Bots its card has the run's choices as buttons and a reply field, answered with the human's signed-in session (only a link to its page when the run also waits on secrets of another ask, or asks for a login while on a burst devbox); other hosts show the question and a link to its page. An answer to a question never signs anything off. Returns id, status, kind (ordinary, required, parked or question), stepTitle, needsDecision, askEventId (the exact ask), secretsPending (names of secrets it also asks for, never values), signoffURL (the run page in Intelligence) and, while it waits on that ask and PUBLIC_URL is configured, a presigned embedURL so the MCP App card frames the ask inline: the run, the step, what it asks, why the sign-off needs the human and the changed files, with Approve sign-off and a separate Reply that never approves. An ask for secrets renders inline too: the panel has a masked field for each, stored encrypted for the run, so do not send the human elsewhere to give them. It changes nothing, and its result cannot decide: each decision takes the human's signed-in session in Bots, or in other hosts their account password, which only the human types, in Intelligence's own frame, and applies only to the ask shown. Never approve for the human, and never ask for their password or a secret's value in the chat.", map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "string", "maxLength": 36, "description": "workflow_runs.id, or a unique prefix of it"}}}, map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}, mcpUIToolMeta()},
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

// mcpShowSignoff: the account's run that ref (an id or unique prefix) names, on its sign-off step or
// with its question, with its page and, while the panel may decide its ask, a freshly presigned
// embedURL (of a question, only for a signed-in browser).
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
		return nil, missingTargetf("run %s is not on a sign-off step and waits on no question, so there is nothing to decide: its page is %s/workflow-runs/%s", found[0], requestOrigin(a.cfg, r), found[0])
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
	actor := audit.ActorFrom(r.Context())
	inBots := actor.Kind == audit.ActorBrowser && actor.SessionID != ""
	if s.Kind == workflow.SignoffQuestion {
		// The server's own reason: the card shows no other as Intelligence's words.
		res["blockedBy"], res["blockedMeaning"] = s.BlockedBy, s.BlockedMeaning
	}
	if s.Decidable() && (s.Kind != workflow.SignoffQuestion || inBots) {
		if embedURL := a.embedSignoffURL(r, account, s.RunID, s.AskEventID); embedURL != "" {
			res["embedURL"] = embedURL
		}
	}
	return res, nil
}
