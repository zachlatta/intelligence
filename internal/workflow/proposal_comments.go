package workflow

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Comment records discussion without approving, changing, or resuming a workflow.
// Author is supplied by the authenticated transport, never by the request body.
func (e *Engine) Comment(ctx context.Context, account int64, proposal, author, text string) error {
	if !uuidRe.MatchString(proposal) {
		return ErrNotFound
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 20000 {
		return bad("comment must contain 1 to 20000 bytes")
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var comment int64
		err := tx.QueryRow(ctx, `INSERT INTO workflow_proposal_comments (proposal_id,author,text,created_at)
 SELECT id,$3,$4,$5 FROM workflow_proposals WHERE id=$1 AND account_id=$2 RETURNING id`, proposal, account, author, text, e.Now()).Scan(&comment)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return e.auditProposal(ctx, tx, account, proposal, "commented", map[string]any{"comment_id": comment})
	})
}
