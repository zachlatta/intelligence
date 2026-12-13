package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// maxBulkReplies bounds one bulk send. The send that prompted it (2026-12-13) was 13 runs.
const maxBulkReplies = 50

// bulkReplyToRuns is POST /api/workflow-runs/replies {"replies": [{"runId", "text"}]}.
// Browser-session only (a.write): the human sends several waiting runs their replies at once,
// for example the drafts an MCP client prefilled. Each reply goes through ReplyFromBrowser, as the
// run page's reply box sends it, in its own transaction, so one refusal does not stop the others.
// It never approves a sign-off: a run on a human sign-off step, or one asking for secrets, is
// answered on its own page ("needs_individual").
func (a *app) bulkReplyToRuns(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var body bulkReplyRequest
		if !decodeJSON(w, r, &body) {
			return
		}
		if len(body.Replies) == 0 {
			http.Error(w, "replies: give at least one run and its reply", http.StatusBadRequest)
			return
		}
		if len(body.Replies) > maxBulkReplies {
			http.Error(w, fmt.Sprintf("replies: at most %d runs at once", maxBulkReplies), http.StatusBadRequest)
			return
		}
		seen := map[string]bool{}
		for i, item := range body.Replies {
			id := strings.ToLower(strings.TrimSpace(item.RunID))
			if !proposalIDRe.MatchString(id) {
				http.Error(w, fmt.Sprintf("replies[%d]: %q is not a run id", i, item.RunID), http.StatusBadRequest)
				return
			}
			if seen[id] {
				http.Error(w, fmt.Sprintf("replies[%d]: run %s is listed twice", i, id), http.StatusBadRequest)
				return
			}
			seen[id] = true
			body.Replies[i].RunID = id
		}
		results := make([]bulkReplyResult, 0, len(body.Replies))
		for _, item := range body.Replies {
			if why, err := needsOwnReply(r.Context(), v.pool, item.RunID); err != nil {
				results = append(results, bulkReplyResult{RunID: item.RunID, Status: "error", Message: err.Error()})
				continue
			} else if why != "" {
				results = append(results, bulkReplyResult{RunID: item.RunID, Status: "needs_individual", Message: why})
				continue
			}
			err := a.wf.ReplyFromBrowser(r.Context(), v.acct.ID, item.RunID, item.Text, false)
			results = append(results, bulkReplyOutcome(item.RunID, err))
		}
		writeJSON(w, bulkReplyResponse{Results: results})
	}
}

// needsOwnReply says why a run must be answered on its own page, or "": it is on a step that
// needs the human's explicit sign-off, or it asks for secrets a plain reply would dismiss.
// It reads through the account's read-only pool, so another account's run reads as not found
// here and ReplyFromBrowser refuses it.
func needsOwnReply(ctx context.Context, pool *pgxpool.Pool, runID string) (string, error) {
	var signoff, secrets bool
	err := pool.QueryRow(ctx, `SELECT r.status = 'parked_signoff'
			OR coalesce((v.definition -> 'steps' -> r.step ->> 'requireHumanSignoff')::boolean, false),
			EXISTS (SELECT 1 FROM workflow_run_secrets s WHERE s.run_id = r.id AND s.status = 'pending')
		FROM workflow_runs r JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		WHERE r.id = $1::uuid`, runID).Scan(&signoff, &secrets)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case signoff:
		return "it waits on your sign-off; approve or reply on its page", nil
	case secrets:
		return "it asks for secrets; store them or reply on its page", nil
	}
	return "", nil
}

func bulkReplyOutcome(id string, err error) bulkReplyResult {
	var ref *workflow.Refusal
	switch {
	case err == nil:
		return bulkReplyResult{RunID: id, Status: "sent"}
	case errors.Is(err, workflow.ErrNotFound):
		return bulkReplyResult{RunID: id, Status: "not_found", Message: "no such run in this account"}
	case errors.As(err, &ref) && ref.Conflict:
		return bulkReplyResult{RunID: id, Status: "conflict", Message: ref.Msg}
	case errors.As(err, &ref):
		return bulkReplyResult{RunID: id, Status: "error", Message: ref.Msg}
	default:
		return bulkReplyResult{RunID: id, Status: "error", Message: "could not send this reply; try again"}
	}
}
