package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// ChannelPost is the operation of a proposal to post a message in Channels (docs/workflows.md). Its
// owner alone approves it, as it is posted in their name.
const ChannelPost = "channel_post"

// PostProposalHandler validates, edits and posts what channel_post proposals carry, inside their transactions.
type PostProposalHandler interface {
	// PreparePostTx checks raw, the payload, and is its proposed_state: what the owner reviews.
	PreparePostTx(ctx context.Context, tx pgx.Tx, account int64, raw json.RawMessage) (proposed []byte, err error)
	// RevisePostTx is proposed with the owner's edit, checked again.
	RevisePostTx(ctx context.Context, tx pgx.Tx, account int64, proposed []byte, edit PostEdit) ([]byte, error)
	// ApplyPostTx posts the approved proposal id, and is its after_state.
	ApplyPostTx(ctx context.Context, tx pgx.Tx, account int64, id, actorName string, proposed []byte) (after []byte, stale bool, err error)
}

// PostEdit is the owner's edit of a pending channel_post: its whole text, and for a new topic its title and channel
// ("" keeps them).
type PostEdit struct {
	Text    string `json:"text"`
	Topic   string `json:"topic,omitempty"`
	Channel string `json:"channel,omitempty"`
}

// postChange compares what the owner would send. A preview's wake list, reference labels
// and the current title of a reply's topic can change between checks of the same message.
func postChange(snapshot []byte) []byte {
	var p struct {
		Channel, Topic, TopicID, Text, Owner string
		Refs                                 []struct{ Kind, ID, Bot, Path string }
	}
	_ = json.Unmarshal(snapshot, &p)
	if p.TopicID != "" {
		p.Channel, p.Topic = "", ""
	}
	b, _ := json.Marshal(p)
	return b
}

// approvePostTx posts pending proposal id for its owner and records it, unless it is stale.
func (e *Engine) approvePostTx(ctx context.Context, tx pgx.Tx, account int64, username, id string, proposed []byte, rev int) (stale bool, err error) {
	if e.PostProposals == nil {
		return false, bad("proposals to post in Channels are not enabled on this server")
	}
	decidedBy, actor := "", "account:owner"
	if username = strings.TrimSpace(username); username != "" {
		decidedBy = "account:" + username
		actor = decidedBy
	}
	after, stale, err := e.PostProposals.ApplyPostTx(ctx, tx, account, id, actor, proposed)
	if err != nil || stale {
		return stale, err
	}
	now := e.Now()
	if _, err := tx.Exec(ctx, `UPDATE workflow_proposals SET status = 'applied', after_state = $2, decided_at = $3, approved_at = $3, approved_by = $4, decided_by = $4 WHERE id = $1`,
		id, after, now, decidedBy); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, revision, on_behalf_of, at, caller)
		VALUES ($1, $2, 'approved', $3, $4, false, $5, $6)`, id, account, decidedBy, rev, now, audit.Caller(ctx))
	return false, err
}

// editPostProposal is EditRunProposal for a channel_post: a new revision, checked as a new proposal is.
func (e *Engine) editPostProposal(ctx context.Context, account int64, username, id string, edit RunProposalEdit) error {
	summary := strings.TrimSpace(edit.Summary)
	switch {
	case edit.Input != "" || edit.Repo != nil || edit.Host != "":
		return prefillBad("a message for Channels has only post and summary to edit")
	case len(summary) > 2000:
		return prefillBad("summary is longer than 2000 bytes")
	case strings.ContainsRune(summary+edit.Post.Text+edit.Post.Topic+edit.Post.Channel, 0):
		return prefillBad("request fields cannot contain NUL characters")
	case e.PostProposals == nil:
		return prefillBad("proposals to post in Channels are not enabled on this server")
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		var status, op string
		var expired bool
		var proposed []byte
		err := tx.QueryRow(ctx, `SELECT status, operation, expires_at <= $3, proposed_state FROM workflow_proposals WHERE id = $1 AND account_id = $2 FOR UPDATE`,
			id, account, e.Now()).Scan(&status, &op, &expired, &proposed)
		if errors.Is(err, pgx.ErrNoRows) {
			return prefillRefuse(404, "no such workflow proposal")
		}
		if err != nil {
			return err
		}
		if op != ChannelPost {
			return prefillBad("post is only for a proposal to post in Channels")
		}
		if status != "pending" || expired {
			return prefillConflict("cannot edit the message: the request is no longer pending")
		}
		next, err := e.PostProposals.RevisePostTx(ctx, tx, account, proposed, *edit.Post)
		if err != nil {
			return asPrefillRefusal(err)
		}
		if err := keepFirstRevisionTx(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_proposals SET proposed_state = $2, summary = coalesce(nullif($3, ''), summary), revision = revision + 1 WHERE id = $1`,
			id, next, summary); err != nil {
			return err
		}
		return e.recordOwnerEditTx(ctx, tx, id, username)
	})
}
