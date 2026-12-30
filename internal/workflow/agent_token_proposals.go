package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// AgentTokenProposalEditRequest holds the fields an agent approval token or bot agent session
// with proposal-edit may change on a pending proposal.
type AgentTokenProposalEditRequest struct {
	Summary       *string        `json:"summary,omitempty"`
	Input         *string        `json:"input,omitempty"`
	Repo          *string        `json:"repo,omitempty"`
	ProposedState *WorkflowState `json:"proposedState,omitempty"`
}

// AgentTokenProposalResult summarizes an allowed proposal action by an agent token or bot session.
type AgentTokenProposalResult struct {
	ProposalID   string `json:"proposalId"`
	Status       string `json:"status"`
	Revision     int    `json:"revision,omitempty"`
	StartedRunID string `json:"startedRunId,omitempty"`
	WorkflowID   string `json:"workflowId,omitempty"`
	BotID        string `json:"botId,omitempty"`
}

// isPrivilegedProposal reports whether approving a proposal of operation creates or changes a
// workflow, schedule, secret, or token (anything other than starting a workflow run).
func isPrivilegedProposal(operation string) bool {
	return operation != "run"
}

func fixedRepoFromStateJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var st WorkflowState
	if err := json.Unmarshal(raw, &st); err != nil {
		return ""
	}
	if st.Definition.Project.Mode != ProjectFixed || strings.TrimSpace(st.Definition.Project.Directory) == "" {
		return ""
	}
	c, err := canonicalAgentTokenRepo(st.Definition.Project.Directory)
	if err != nil {
		return ""
	}
	return c
}

// proposalScopeRepo returns the canonical repository a proposal operates in, or "" if it is not
// bound to a single repository.
func proposalScopeRepo(operation, repo string, beforeRaw, proposedRaw []byte) string {
	switch operation {
	case "run":
		if r := strings.TrimSpace(repo); r != "" {
			c, err := canonicalAgentTokenRepo(r)
			if err != nil {
				return ""
			}
			return c
		}
		return fixedRepoFromStateJSON(beforeRaw)
	case "create":
		return fixedRepoFromStateJSON(proposedRaw)
	case "update":
		b := fixedRepoFromStateJSON(beforeRaw)
		p := fixedRepoFromStateJSON(proposedRaw)
		if b != "" && b == p {
			return b
		}
		return ""
	case "delete":
		return fixedRepoFromStateJSON(beforeRaw)
	}
	return ""
}

// agentTokenProposalScopeMatches reports whether token t's scope covers a proposal for workflowID
// and canonical repository repo. A run scope covers only a single run, never proposals.
func agentTokenProposalScopeMatches(t AgentToken, workflowID, repo string) bool {
	switch t.Scope {
	case AgentTokenScopeAll:
		return true
	case AgentTokenScopeWorkflow:
		return workflowID != "" && strings.EqualFold(t.ScopeValue, workflowID)
	case AgentTokenScopeWorkflows:
		return workflowID != "" && slices.Contains(t.WorkflowIDs, strings.ToLower(workflowID))
	case AgentTokenScopeRepo:
		want, err := canonicalAgentTokenRepo(t.ScopeValue)
		return err == nil && repo != "" && want == repo
	}
	return false
}

func agentTokenActorLabel(t AgentToken, agentID string) string {
	if agentID != "" {
		return agentID
	}
	if t.RequestedAgentID != "" {
		return t.RequestedAgentID
	}
	return "agent-token:" + shortRef(t.ID)
}

func nullableUUID(id string) any {
	if uuidRe.MatchString(id) {
		return id
	}
	return nil
}

func (e *Engine) recordAgentTokenProposalRefusal(ctx context.Context, t AgentToken, action, agentID, proposalID string, wfRef any, err error, notFound string) error {
	why := err.Error()
	if errors.Is(err, ErrNotFound) {
		why = notFound
	}
	if len(why) > 500 {
		why = why[:500]
	}
	var propRef any
	if uuidRe.MatchString(proposalID) {
		var ok bool
		if qerr := e.p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_proposals WHERE id = $1 AND account_id = $2)`, proposalID, t.Account).Scan(&ok); qerr == nil && ok {
			propRef = proposalID
		}
	}
	if _, lerr := e.p.Exec(ctx, `INSERT INTO agent_approval_token_uses
		(token_id, account_id, workflow_id, proposal_id, action, agent_id, at, allowed, refusal, bot_turn_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, false, $8, $9)`,
		t.ID, t.Account, wfRef, propRef, action, agentID, e.Now(), why, botTurnOf(ctx)); lerr != nil {
		return errors.Join(err, lerr)
	}
	return err
}

func (e *Engine) lookupProposalWorkflowRef(ctx context.Context, account int64, proposalID string) any {
	if !uuidRe.MatchString(proposalID) {
		return nil
	}
	var wf *string
	if err := e.p.QueryRow(ctx, `SELECT workflow_id::text FROM workflow_proposals WHERE id = $1 AND account_id = $2`, proposalID, account).Scan(&wf); err == nil && wf != nil {
		return *wf
	}
	return nil
}

// RejectProposalWithAgentToken rejects a pending proposal in scope using token t, requiring a
// reason stored as reject_reason and recording the token/session in the proposal's history.
func (e *Engine) RejectProposalWithAgentToken(ctx context.Context, t AgentToken, proposalID, reason, agentID string) (AgentTokenProposalResult, error) {
	proposalID = strings.ToLower(strings.TrimSpace(proposalID))
	reason = strings.TrimSpace(reason)
	refuse := func(err error) (AgentTokenProposalResult, error) {
		return AgentTokenProposalResult{}, e.recordAgentTokenProposalRefusal(ctx, t, AgentTokenProposalReject, agentID, proposalID, e.lookupProposalWorkflowRef(ctx, t.Account, proposalID), err, "no such proposal in this account")
	}
	agentID, err := e.tokenCaller(ctx, agentID)
	if err != nil {
		return refuse(err)
	}
	if !uuidRe.MatchString(proposalID) {
		return refuse(ErrNotFound)
	}
	if reason == "" || len(reason) > 2000 {
		return refuse(bad("rejecting a proposal requires a reason (up to 2000 characters)"))
	}
	if strings.ContainsRune(reason, 0) {
		return refuse(bad("reject reason cannot contain a NUL character"))
	}
	var out AgentTokenProposalResult
	var refusal error
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		if !cur.HasAction(AgentTokenProposalReject) {
			return forbidden("this agent approval token does not allow %s (it allows %s)", AgentTokenProposalReject, strings.Join(cur.Actions, ", "))
		}
		if err := lockWorkflowAccount(ctx, tx, cur.Account); err != nil {
			return err
		}
		var status, op, repo string
		var wid *string
		var before, proposed []byte
		var expired bool
		var rev int
		err = tx.QueryRow(ctx, `SELECT status, operation, workflow_id::text, repo, before_state, proposed_state, expires_at <= $3, revision
			FROM workflow_proposals WHERE id = $1 AND account_id = $2 FOR UPDATE`, proposalID, cur.Account, e.Now()).Scan(
			&status, &op, &wid, &repo, &before, &proposed, &expired, &rev)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		wfID := ""
		if wid != nil {
			wfID = *wid
		}
		if IsScheduleAction(op) {
			return errScheduleUpdateOwnerOnly
		}
		if !agentTokenProposalInScope(cur, op, wfID, repo, before, proposed) {
			return forbidden("this proposal is outside the agent approval token's scope (%s)", AgentTokenScopeLabel(cur.Scope, cur.ScopeValue))
		}
		if status != "pending" {
			return conflict("proposal is %s", status)
		}
		if expired {
			refusal = conflict("proposal expired; propose again")
			_, err = tx.Exec(ctx, `UPDATE workflow_proposals SET status = 'expired', decided_at = $2 WHERE id = $1`, proposalID, e.Now())
			return err
		}
		if err := e.checkDecisionTurnTx(ctx, tx, cur, proposalID, expectedProposalRevisionOf(ctx)); err != nil {
			return err
		}
		if wantRev := expectedProposalRevisionOf(ctx); wantRev > 0 && rev != wantRev {
			return conflict("proposal changed (now revision %d, expected revision %d); review it again", rev, wantRev)
		}
		now := e.Now()
		actor := agentTokenActorLabel(cur, agentID)
		if _, err := tx.Exec(ctx, `UPDATE workflow_proposals
			SET status = 'rejected', decided_at = $2, reject_reason = $3, decided_by = $4, decided_agent_token_id = $5, decided_agent_id = $6
			WHERE id = $1`, proposalID, now, reason, actor, cur.ID, agentID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_events
			(proposal_id, account_id, kind, actor, actor_agent_id, agent_token_id, bot_id, bot_turn_id, revision, reason, on_behalf_of, at, caller)
			VALUES ($1, $2, 'rejected', $3, $4, $5, $6, $7, $8, $9, true, $10, $11)`,
			proposalID, cur.Account, actor, agentID, cur.ID, nullableUUID(cur.BotID), botTurnOf(ctx), rev, reason, now, audit.Caller(ctx)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agent_approval_token_uses
			(token_id, account_id, workflow_id, proposal_id, action, agent_id, at, allowed, bot_turn_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)`,
			cur.ID, cur.Account, wid, proposalID, AgentTokenProposalReject, agentID, now, botTurnOf(ctx)); err != nil {
			return err
		}
		out = AgentTokenProposalResult{ProposalID: proposalID, Status: "rejected", Revision: rev, WorkflowID: wfID}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrAgentTokenInvalid) {
			return AgentTokenProposalResult{}, err
		}
		return refuse(err)
	}
	if refusal != nil {
		return refuse(refusal)
	}
	e.reconcileDependenciesBestEffort(ctx)
	e.afterCommit(ctx, e.TellAskersBestEffort)
	return out, nil
}

// WithdrawProposalWithAgentToken withdraws any pending proposal in scope using token t, requiring
// a reason stored as withdraw_reason and recording the token/session in the proposal's history.
func (e *Engine) WithdrawProposalWithAgentToken(ctx context.Context, t AgentToken, proposalID, reason, agentID string) (AgentTokenProposalResult, error) {
	proposalID = strings.ToLower(strings.TrimSpace(proposalID))
	reason = strings.TrimSpace(reason)
	refuse := func(err error) (AgentTokenProposalResult, error) {
		return AgentTokenProposalResult{}, e.recordAgentTokenProposalRefusal(ctx, t, AgentTokenProposalWithdraw, agentID, proposalID, e.lookupProposalWorkflowRef(ctx, t.Account, proposalID), err, "no such proposal in this account")
	}
	agentID, err := e.tokenCaller(ctx, agentID)
	if err != nil {
		return refuse(err)
	}
	if !uuidRe.MatchString(proposalID) {
		return refuse(ErrNotFound)
	}
	if reason == "" || len(reason) > 2000 {
		return refuse(bad("withdrawing a proposal requires a reason (up to 2000 characters)"))
	}
	if strings.ContainsRune(reason, 0) {
		return refuse(bad("withdraw reason cannot contain a NUL character"))
	}
	var out AgentTokenProposalResult
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		if !cur.HasAction(AgentTokenProposalWithdraw) {
			return forbidden("this agent approval token does not allow %s (it allows %s)", AgentTokenProposalWithdraw, strings.Join(cur.Actions, ", "))
		}
		if err := lockWorkflowAccount(ctx, tx, cur.Account); err != nil {
			return err
		}
		var status, op, repo string
		var wid *string
		var before, proposed []byte
		var expired bool
		var rev int
		err = tx.QueryRow(ctx, `SELECT status, operation, workflow_id::text, repo, before_state, proposed_state, expires_at <= $3, revision
			FROM workflow_proposals WHERE id = $1 AND account_id = $2 FOR UPDATE`, proposalID, cur.Account, e.Now()).Scan(
			&status, &op, &wid, &repo, &before, &proposed, &expired, &rev)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		wfID := ""
		if wid != nil {
			wfID = *wid
		}
		if !agentTokenProposalInScope(cur, op, wfID, repo, before, proposed) {
			return forbidden("this proposal is outside the agent approval token's scope (%s)", AgentTokenScopeLabel(cur.Scope, cur.ScopeValue))
		}
		if err := e.checkDecisionTurnTx(ctx, tx, cur, proposalID, 0); err != nil {
			return err
		}
		if status != "pending" || expired {
			return conflict("withdrawing requires a pending, unexpired proposal")
		}
		now := e.Now()
		actor := agentTokenActorLabel(cur, agentID)
		if _, err := tx.Exec(ctx, `UPDATE workflow_proposals
			SET status = 'withdrawn', withdraw_reason = $2, decided_at = $3, decided_by = $4, decided_agent_token_id = $5, decided_agent_id = $6
			WHERE id = $1`, proposalID, reason, now, actor, cur.ID, agentID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_events
			(proposal_id, account_id, kind, actor, actor_agent_id, agent_token_id, bot_id, bot_turn_id, revision, reason, on_behalf_of, at, caller)
			VALUES ($1, $2, 'withdrawn', $3, $4, $5, $6, $7, $8, $9, true, $10, $11)`,
			proposalID, cur.Account, actor, agentID, cur.ID, nullableUUID(cur.BotID), botTurnOf(ctx), rev, reason, now, audit.Caller(ctx)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agent_approval_token_uses
			(token_id, account_id, workflow_id, proposal_id, action, agent_id, at, allowed, bot_turn_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)`,
			cur.ID, cur.Account, wid, proposalID, AgentTokenProposalWithdraw, agentID, now, botTurnOf(ctx)); err != nil {
			return err
		}
		out = AgentTokenProposalResult{ProposalID: proposalID, Status: "withdrawn", Revision: rev, WorkflowID: wfID}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrAgentTokenInvalid) {
			return AgentTokenProposalResult{}, err
		}
		return refuse(err)
	}
	e.reconcileDependenciesBestEffort(ctx)
	return out, nil
}

// keepFirstRevisionTx records a proposal as it was filed as revision 1, before its first edit, so
// its whole history is kept. Every edit calls it before changing the proposal.
func keepFirstRevisionTx(ctx context.Context, tx pgx.Tx, proposalID string) error {
	_, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_revisions
		(proposal_id, account_id, revision, summary, input, repo, proposed_state, actor, actor_agent_id, at)
		SELECT id, account_id, 1, summary, input, repo, proposed_state, proposer, proposed_by, created_at
		FROM workflow_proposals WHERE id = $1 AND revision = 1
		ON CONFLICT (proposal_id, revision) DO NOTHING`, proposalID)
	return err
}

// EditProposalWithAgentToken edits a pending proposal's summary, input, repo, or proposed state
// using token t. It records a new revision in workflow_proposal_revisions, resets any prior
// approval, and records the edit in workflow_proposal_events and agent_approval_token_uses.
func (e *Engine) EditProposalWithAgentToken(ctx context.Context, t AgentToken, proposalID string, req AgentTokenProposalEditRequest, agentID string) (AgentTokenProposalResult, error) {
	proposalID = strings.ToLower(strings.TrimSpace(proposalID))
	refuse := func(err error) (AgentTokenProposalResult, error) {
		return AgentTokenProposalResult{}, e.recordAgentTokenProposalRefusal(ctx, t, AgentTokenProposalEdit, agentID, proposalID, e.lookupProposalWorkflowRef(ctx, t.Account, proposalID), err, "no such proposal in this account")
	}
	agentID, err := e.tokenCaller(ctx, agentID)
	if err != nil {
		return refuse(err)
	}
	if !uuidRe.MatchString(proposalID) {
		return refuse(ErrNotFound)
	}
	if req.Summary == nil && req.Input == nil && req.Repo == nil && req.ProposedState == nil {
		return refuse(bad("edit requires at least one of summary, input, repo or proposedState"))
	}
	var out AgentTokenProposalResult
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		if !cur.HasAction(AgentTokenProposalEdit) {
			return forbidden("this agent approval token does not allow %s (it allows %s)", AgentTokenProposalEdit, strings.Join(cur.Actions, ", "))
		}
		if err := lockWorkflowAccount(ctx, tx, cur.Account); err != nil {
			return err
		}
		var status, op, curSummary, curInput, curHost, curRepo string
		var wid *string
		var beforeRaw, proposedRaw []byte
		var expired bool
		var curRev int
		err = tx.QueryRow(ctx, `SELECT status, operation, workflow_id::text, summary, input, host, repo,
			before_state, proposed_state, expires_at <= $3, revision
			FROM workflow_proposals WHERE id = $1 AND account_id = $2 FOR UPDATE`, proposalID, cur.Account, e.Now()).Scan(
			&status, &op, &wid, &curSummary, &curInput, &curHost, &curRepo,
			&beforeRaw, &proposedRaw, &expired, &curRev)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		wfID := ""
		if wid != nil {
			wfID = *wid
		}
		if !agentTokenProposalInScope(cur, op, wfID, curRepo, beforeRaw, proposedRaw) {
			return forbidden("this proposal is outside the agent approval token's scope (%s)", AgentTokenScopeLabel(cur.Scope, cur.ScopeValue))
		}
		if err := e.checkDecisionTurnTx(ctx, tx, cur, proposalID, 0); err != nil {
			return err
		}
		if status != "pending" || expired {
			return conflict("cannot edit: proposal is no longer pending")
		}

		nextSummary := curSummary
		if req.Summary != nil {
			s := strings.TrimSpace(*req.Summary)
			if s == "" || len(s) > 2000 {
				return bad("summary is required (up to 2000 characters)")
			}
			if strings.ContainsRune(s, 0) {
				return bad("summary cannot contain a NUL character")
			}
			nextSummary = s
		}

		nextInput := curInput
		if req.Input != nil {
			if op != "run" {
				return bad("input can only be edited on run proposals")
			}
			in := strings.TrimSpace(*req.Input)
			if in == "" || len(in) > MaxAPITextBytes {
				return bad("run input must contain 1 to 1048576 bytes")
			}
			if strings.ContainsRune(in, 0) {
				return bad("input cannot contain a NUL character")
			}
			nextInput = in
		}

		nextRepo := curRepo
		if req.Repo != nil {
			if op != "run" {
				return bad("repo can only be edited on run proposals")
			}
			r := strings.TrimSpace(*req.Repo)
			if strings.ContainsRune(r, 0) {
				return bad("repo cannot contain a NUL character")
			}
			d, v2, err := proposalV2Definition(ctx, tx, proposalID)
			if err != nil {
				return err
			}
			if v2 {
				_, resolved, err := v2ProposalHostRepo(ctx, tx, cur.Account, d, curHost, r)
				if err != nil {
					return err
				}
				nextRepo = resolved
			} else if r != "" {
				if d.Project.Mode == ProjectMap {
					return bad("mapped project workflows do not accept an explicit repo")
				}
				if d.Project.Mode == ProjectMatch && curHost != HostAuto {
					var hasDeps bool
					_ = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_proposal_dependencies WHERE proposal_id = $1)`, proposalID).Scan(&hasDeps)
					if !hasDeps {
						targetHost := d.Host
						if curHost != "" {
							targetHost = curHost
						}
						_, has, err := namedRepoOn(ctx, tx, cur.Account, targetHost, d.Host, r)
						if err != nil {
							return err
						}
						if !has {
							hint, err := ReportedReposHint(ctx, tx, targetHost, r)
							if err != nil {
								return err
							}
							return bad("host %s has not reported the repository %s%s", targetHost, r, hint)
						}
					}
				}
				nextRepo = r
			} else {
				nextRepo = ""
			}
		}

		nextProposedRaw := proposedRaw
		if req.ProposedState != nil {
			if op != "create" && op != "update" {
				return bad("proposedState can only be edited on create or update proposals")
			}
			st := *req.ProposedState
			name, err := checkName(st.Name)
			if err != nil {
				return err
			}
			st.Name = name
			st.Description = strings.TrimSpace(st.Description)
			if err := st.Definition.Validate(); err != nil {
				return bad("%s", err)
			}
			if err := validateModelTokens(ctx, tx, cur.Account, st.Definition); err != nil {
				return err
			}
			if err := ownsDefinitionHost(ctx, tx, cur.Account, st.Definition); err != nil {
				return err
			}
			if err := uniqueEmailTrigger(ctx, tx, cur.Account, wfID, st.Definition); err != nil {
				return err
			}
			if op == "update" {
				if err := keepsInherited(ctx, tx, cur.Account, wfID, st.Definition); err != nil {
					return err
				}
				var before WorkflowState
				if err := json.Unmarshal(beforeRaw, &before); err != nil {
					return err
				}
				st.Version = before.Version + 1
				st.IsDefault = before.IsDefault && st.Definition.Trigger == TriggerTask
				st.Deleted = false
			} else {
				st.Version = 1
				st.IsDefault = false
				st.Deleted = false
			}
			nextProposedRaw, err = json.Marshal(&st)
			if err != nil {
				return err
			}
		}

		// Ensure the edited proposal still stays inside the token's repo scope.
		if cur.Scope == AgentTokenScopeRepo {
			if !agentTokenProposalInScope(cur, op, wfID, nextRepo, beforeRaw, nextProposedRaw) {
				return forbidden("edited proposal would leave the agent approval token's scope (%s)", AgentTokenScopeLabel(cur.Scope, cur.ScopeValue))
			}
		}

		now := e.Now()
		actor := agentTokenActorLabel(cur, agentID)

		if err := keepFirstRevisionTx(ctx, tx, proposalID); err != nil {
			return err
		}

		nextRev := curRev + 1
		if _, err := tx.Exec(ctx, `UPDATE workflow_proposals
			SET summary = $2, input = $3, repo = $4, proposed_state = $5, revision = $6,
			    approved_at = NULL, approved_by = '', decided_at = NULL, decided_by = '',
			    decided_agent_token_id = NULL, decided_agent_id = ''
			WHERE id = $1`, proposalID, nextSummary, nextInput, nextRepo, nextProposedRaw, nextRev); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_revisions
			(proposal_id, account_id, revision, summary, input, repo, proposed_state, actor, actor_agent_id, agent_token_id, bot_id, bot_turn_id, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			proposalID, cur.Account, nextRev, nextSummary, nextInput, nextRepo, nextProposedRaw,
			actor, agentID, cur.ID, nullableUUID(cur.BotID), botTurnOf(ctx), now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_prefill_entries SET status = 'superseded', updated_at = $2
			WHERE proposal_id = $1 AND target_kind = 'proposal' AND status = 'pending'`, proposalID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_events
			(proposal_id, account_id, kind, actor, actor_agent_id, agent_token_id, bot_id, bot_turn_id, revision, on_behalf_of, at, caller)
			VALUES ($1, $2, 'edited', $3, $4, $5, $6, $7, $8, true, $9, $10)`,
			proposalID, cur.Account, actor, agentID, cur.ID, nullableUUID(cur.BotID), botTurnOf(ctx), nextRev, now, audit.Caller(ctx)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agent_approval_token_uses
			(token_id, account_id, workflow_id, proposal_id, action, agent_id, at, allowed, bot_turn_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)`,
			cur.ID, cur.Account, wid, proposalID, AgentTokenProposalEdit, agentID, now, botTurnOf(ctx)); err != nil {
			return err
		}
		if err := retireProposalPostsTx(ctx, tx, proposalID); err != nil {
			return err
		}
		if op == "run" {
			if err := e.routeProposalTx(ctx, tx, cur.Account, proposalID, ""); err != nil {
				return err
			}
		}
		out = AgentTokenProposalResult{ProposalID: proposalID, Status: "pending", Revision: nextRev, WorkflowID: wfID}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrAgentTokenInvalid) {
			return AgentTokenProposalResult{}, err
		}
		return refuse(err)
	}
	return out, nil
}

// ApproveProposalWithAgentToken approves a pending proposal in scope using token t. It enforces:
//   - proposal-approve action is held
//   - proposal is within token scope
//   - token/agent/bot did not file or edit the proposal itself, and the server knows who did
//     (proposal_filer.go)
//   - privileged proposals (creating/changing a workflow, schedule, secret, or token) require the
//     separate proposal-approve-privileged permission
func (e *Engine) ApproveProposalWithAgentToken(ctx context.Context, t AgentToken, proposalID, agentID string) (AgentTokenProposalResult, error) {
	proposalID = strings.ToLower(strings.TrimSpace(proposalID))
	refuse := func(err error) (AgentTokenProposalResult, error) {
		return AgentTokenProposalResult{}, e.recordAgentTokenProposalRefusal(ctx, t, AgentTokenProposalApprove, agentID, proposalID, e.lookupProposalWorkflowRef(ctx, t.Account, proposalID), err, "no such proposal in this account")
	}
	agentID, err := e.tokenCaller(ctx, agentID)
	if err != nil {
		return refuse(err)
	}
	if !uuidRe.MatchString(proposalID) {
		return refuse(ErrNotFound)
	}
	// Fail before any tree verification. The shared authorization check
	// repeats this against the locked session before acting.
	if err := checkProposalGrant(t, e.Now()); err != nil {
		return refuse(err)
	}

	// Verify git tree before acquiring locks for run proposals without dependencies (same as DecideWithSecrets).
	var verifyErr error
	{
		var operation, input, host, repo string
		var wid *string
		err := e.p.QueryRow(ctx, `SELECT operation, workflow_id::text, input, host, repo FROM workflow_proposals
			WHERE id = $1 AND account_id = $2 AND status = 'pending'`, proposalID, t.Account).Scan(&operation, &wid, &input, &host, &repo)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return refuse(err)
		}
		if err == nil && operation == "run" && wid != nil {
			var hasDeps bool
			_ = e.p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_proposal_dependencies WHERE proposal_id = $1)`, proposalID).Scan(&hasDeps)
			if !hasDeps {
				var vt *verifiedTreeData
				vt, verifyErr = e.verifiedTree(ctx, t.Account, *wid, input, host)
				ctx = withVerifiedTree(ctx, vt)
			}
			ctx = e.checkSetupRepository(ctx, t.Account, *wid, input, repo)
		}
	}

	ctx, flushPushes := e.CollectPushes(ctx)
	var out AgentTokenProposalResult
	var refusal error
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockSessionsOfProposal(ctx, tx, t.Account, t.ID, proposalID); err != nil {
			return err
		}
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if err := lockWorkflowAccount(ctx, tx, cur.Account); err != nil {
			return err
		}
		p, err := lockProposalTx(ctx, tx, cur.Account, proposalID, e.Now())
		if err != nil {
			return err
		}
		who, err := approverTx(ctx, tx, cur, agentID)
		if err != nil {
			return err
		}
		by, err := proposalByTx(ctx, tx, cur.Account, proposalID, p.proposer, p.proposedBy, p.filedByAgentID, p.filedByBotID)
		if err != nil {
			return err
		}
		approval := proposalApproval{operation: p.op, workflow: p.workflowID(), repo: p.repo, before: p.before, proposed: p.proposed, secrets: p.hasSecretSlots, by: by}
		if err := approval.checkTx(ctx, tx, cur, who, e.Now()); err != nil {
			return err
		}
		if p.status != "pending" {
			return conflict("proposal is %s", p.status)
		}
		if p.expired {
			refusal = conflict("proposal expired; propose again")
			_, err = tx.Exec(ctx, `UPDATE workflow_proposals SET status = 'expired', decided_at = $2 WHERE id = $1`, proposalID, e.Now())
			return err
		}
		if err := e.checkDecisionTurnTx(ctx, tx, cur, proposalID, expectedProposalRevisionOf(ctx)); err != nil {
			return err
		}
		if wantRev := expectedProposalRevisionOf(ctx); wantRev > 0 && p.rev != wantRev {
			return conflict("proposal changed (now revision %d, expected revision %d); review it again", p.rev, wantRev)
		}
		out, err = e.applyProposalWithTokenTx(ctx, tx, cur, agentID, AgentTokenProposalApprove, false, p, verifyErr, &refusal)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrAgentTokenInvalid) {
			return AgentTokenProposalResult{}, err
		}
		return refuse(err)
	}
	if refusal != nil {
		return refuse(refusal)
	}
	e.afterCommit(ctx, func(ctx context.Context) {
		e.sendFailureAlertsBestEffort(ctx)
		e.sendDependencyAlertsBestEffort(ctx)
		e.reconcileDependenciesBestEffort(ctx)
		flushPushes()
		e.TellAskersBestEffort(ctx)
	})
	return out, nil
}
