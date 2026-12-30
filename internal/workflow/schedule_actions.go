package workflow

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Caller holds the account lock. A stale or expired request must not hide a new one.
func pendingActionTx(ctx context.Context, tx pgx.Tx, account int64, r ProposalRequest) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM workflow_proposal_status
        WHERE account_id=$1 AND operation=$2 AND object_id=$3 AND effective_status='pending'
        LIMIT 1`, account, r.Operation, strings.ToLower(r.ScheduleID)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// A turn key or the turn's own container proves the requester. Otherwise the
// agent and bot headers are claims, including when they match a known turn.
func scheduleFilerTx(ctx context.Context, tx pgx.Tx, account int64, proposer, claimed string) (label, agent, bot string, err error) {
	if turn := provenTurnOf(ctx); turn != "" && filingBotOf(ctx) != "" {
		err = tx.QueryRow(ctx, `SELECT b.name,t.agent_id,b.id::text FROM bot_turns t JOIN bots b ON b.id=t.bot_id AND b.account_id=t.account_id
 WHERE t.id=$1 AND t.account_id=$2 AND t.host=$3 AND t.bot_id=$4`, turn, account, filingHost(proposer), filingBotOf(ctx)).Scan(&label, &agent, &bot)
		return
	}
	if id := proposalFilerAgentOf(ctx); id != "" {
		claimed = id
	}
	if strings.TrimSpace(claimed) == "" {
		return "Unidentified agent", "", "", nil
	}
	return strings.TrimSpace(claimed) + " (self-reported)", "", "", nil
}

func actionDetails(id string, r ProposalRequest, proposer string) map[string]any {
	return map[string]any{"proposal_id": id, "operation": r.Operation, "schedule_id": strings.ToLower(r.ScheduleID),
		"proposer": proposer, "requested_by": r.ProposedBy}
}

// A pending action can serve many callers. Each accepted key must still
// replay that decision within its own caller's scope after the action settles.
func rememberActionKey(ctx context.Context, tx pgx.Tx, account int64, proposer, key, hash, id string) error {
	if key == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO workflow_schedule_action_keys(account_id,proposer,caller_agent,caller_bot,idempotency_key,request_hash,proposal_id)
 VALUES($1,$2,$3,$4,$5,$6,$7)`, account, proposer, proposalFilerAgentOf(ctx), filingBotOf(ctx), key, hash, id)
	return err
}

func (e *Engine) decideScheduleTx(ctx context.Context, tx pgx.Tx, account int64, owner, id, op, action string, rev int, before, after []byte) (bool, error) {
	if e.ScheduleProposals == nil {
		return false, bad("schedule proposals are not enabled on this server")
	}
	var proposer string
	r := ProposalRequest{Operation: op}
	if err := tx.QueryRow(ctx, `SELECT object_id,proposer,proposed_by FROM workflow_proposals WHERE id=$1`, id).Scan(&r.ScheduleID, &proposer, &r.ProposedBy); err != nil {
		return false, err
	}
	details := actionDetails(id, r, proposer)
	kind := "approved"
	if action == "undo" {
		switch op {
		case "schedule_pause":
			op = "undo_pause"
		case "schedule_resume":
			op = "schedule_pause"
		default:
			return false, conflict("this schedule action cannot be undone")
		}
		before = after
		details["undo"] = true
		kind = "undone"
	}
	state, run, stale, err := e.ScheduleProposals.ApplyActionTx(ctx, tx, account, owner, op, before, details)
	if err != nil {
		return false, err
	}
	if stale {
		if action == "undo" {
			return false, conflict("schedule changed since approval")
		}
		return true, nil
	}
	now := e.Now()
	by := "account:" + owner
	if action == "undo" {
		_, err = tx.Exec(ctx, `UPDATE workflow_proposals SET status='undone',undo_state=$2,undone_at=$3 WHERE id=$1`, id, state, now)
	} else {
		_, err = tx.Exec(ctx, `UPDATE workflow_proposals SET status='applied',after_state=$2,decided_at=$3,approved_at=$3,
            approved_by=$4,decided_by=$4,started_run_id=$5 WHERE id=$1`, id, state, now, by, nullableUUID(run))
	}
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO workflow_proposal_events(proposal_id,account_id,kind,actor,revision,on_behalf_of,at,caller)
        VALUES ($1,$2,$3,$4,$5,false,$6,$7)`, id, account, kind, by, rev, now, audit.Caller(ctx))
	return false, err
}
