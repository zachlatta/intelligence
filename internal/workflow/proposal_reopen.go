package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Reopen restores review state only. Applying the snapshot still needs approval.
func (e *Engine) Reopen(ctx context.Context, account int64, id string) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		return e.reopenProposalTx(ctx, tx, account, id, "reviewer", nil)
	})
}

// The account lock precedes the proposal lock, just as for approval.
func (e *Engine) reopenProposalTx(ctx context.Context, tx pgx.Tx, account int64, id, actor string, question *int64) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	var status, operation string
	var wid, bid *string
	var before, proposed []byte
	var expired bool
	var rejected *time.Time
	err := tx.QueryRow(ctx, `SELECT status,operation,workflow_id::text,bot_id::text,before_state,proposed_state,expires_at<=$3,decided_at FROM workflow_proposals WHERE id=$1 AND account_id=$2 FOR UPDATE`, id, account, e.Now()).Scan(&status, &operation, &wid, &bid, &before, &proposed, &expired, &rejected)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "rejected" || expired {
		return conflict("reopening requires a rejected, unexpired proposal")
	}
	if operation == ChannelPost {
		var fresh bool
		if err := tx.QueryRow(ctx, `SELECT channel_post_fresh($1, $2::jsonb)`, account, proposed).Scan(&fresh); err != nil {
			return err
		}
		if !fresh {
			return conflict("proposal is stale; its channel or topic changed")
		}
	} else if IsTargetOperation(operation) {
		if IsScheduleAction(operation) {
			pending, err := pendingActionTx(ctx, tx, account, ProposalRequest{Operation: operation, ScheduleID: targetObjectID(operation, before)})
			if err != nil {
				return err
			}
			if pending != "" {
				return conflict("the same schedule action is already pending")
			}
		}
		botID := ""
		if bid != nil {
			botID = *bid
		}
		fresh, err := e.targetFreshTx(ctx, tx, account, operation, botID, before)
		if err != nil {
			return err
		}
		if !fresh {
			return conflict("proposal is stale; %s changed", ProposalNoun(operation))
		}
	} else if IsGroupOperation(operation) {
		changed, err := e.changedGroupItemTx(ctx, tx, account, operation, before)
		if err != nil {
			return err
		}
		if changed != "" {
			return conflict("proposal is stale; %s %s changed", groupNoun(operation), changed)
		}
	} else {
		var current, base *WorkflowState
		if wid != nil {
			current, err = workflowState(ctx, tx, account, *wid)
			if err != nil {
				return err
			}
		}
		if err = json.Unmarshal(before, &base); err != nil {
			return err
		}
		if !reflect.DeepEqual(current, base) {
			return conflict("proposal is stale; workflow changed")
		}
	}
	if err := e.refuseV1ProposalTx(ctx, tx, account, operation, before, proposed); err != nil {
		return err
	}
	now := e.Now()
	// Why it was rejected is kept here: the next rejection writes over it on the proposal.
	if _, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_reopens(proposal_id,actor,question_id,rejected_at,reopened_at,reject_reason)
		SELECT id,$2,$3,$4,$5,coalesce(reject_reason,'') FROM workflow_proposals WHERE id=$1`, id, actor, question, rejected, now); err != nil {
		return err
	}
	// Reopening is an owner review of the same revision.
	if _, err = tx.Exec(ctx, `UPDATE workflow_proposal_routes SET released_at=coalesce(released_at,$2) WHERE proposal_id=$1`, id, now); err != nil {
		return err
	}
	// Pending again: the rejection's decider no longer describes the proposal (its history keeps it).
	if _, err = tx.Exec(ctx, `UPDATE workflow_proposals SET status='pending',decided_at=NULL,decided_by='',decided_agent_token_id=NULL,decided_agent_id='',advisor_woken_revision=0,advisor_woken_at=NULL,advisor_wake_attempts=0 WHERE id=$1`, id); err != nil {
		return err
	}
	return audit.RecordRequest(ctx, tx, audit.RequestEvent{At: now, Account: account, ID: id, Kind: "reopened", Actor: actor})
}
