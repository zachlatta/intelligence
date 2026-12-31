package workflow

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Built-in merge agent for pushed branches (docs/workflows.md, Merging pushed branches).
// Plain Go merges one branch at a time when things are clean. An agent wakes only when:
//   - a branch conflicts with its target,
//   - a branch fails a required check of its own, or
//   - three or more branches wait for the same target (batching).
//
// The agent runs as a normal V2 container run with the waiting branch(es) fetched as local
// refs/heads/merge-input/<id> branches, gets a fresh review at its review gate, passes risk
// sign-off (asking the owner if the resolution touches risky paths), and pushes its combined result
// as merge/<target>/<agent-run-id>, ending immediately with zero waiting.

// BuiltinMergeAgent marks the built-in merge-agent workflow in workflows.builtin.
const BuiltinMergeAgent = "merge_agent"

const (
	MergeAgentWorkflowName        = "Merge queue agent"
	MergeAgentWorkflowDescription = "Built-in V2 workflow woken by the merge queue on conflicts, failing checks, or batches of three or more waiting branches."

	// mergeBatchThreshold is the waiting branch count on one target that wakes a batching agent.
	mergeBatchThreshold = 3
	// mergeBatchMax bounds how many waiting branches one batching agent combines at once.
	mergeBatchMax = 10
	// mergeAgentTries caps how many times an agent is woken for a branch before marking it stuck.
	mergeAgentTries = 2
	// mergeAgentRetryDelay waits briefly before retrying after an agent run ends without pushing.
	mergeAgentRetryDelay = 2 * time.Minute

	agentReasonConflict     = "conflict"
	agentReasonChecksFailed = "checks_failed"
	agentReasonBatch        = "batch"
)

// MergeAgentDefinition is the built-in V2 workflow for resolving merge conflicts, fixing check
// failures, and combining batches of waiting branches.
var MergeAgentDefinition = Definition{
	Trigger: TriggerTask,
	Runtime: RuntimeContainer,
	Signoff: "risk",
	Project: Project{
		Mode:         ProjectMatch,
		Provider:     "claude",
		Model:        "claude-opus-5-6",
		Thinking:     "medium",
		Instructions: "Every merge-agent run already has its repository set when it starts.",
	},
	Orchestrator: Orchestrator{
		Provider: "claude",
		Model:    "claude-opus-5-6",
		Thinking: "medium",
		Instructions: OrchestratorInstructions + "\n\n" +
			"You are the merge-queue agent. Your checkout already has the waiting branch(es) as local refs " +
			"refs/heads/merge-input/<id>. Combine or fix them cleanly on top of origin/<target>, have a fresh " +
			"sub-agent review your resolution, pass sign-off, push your branch, and finish immediately.",
	},
	Steps: []Step{
		{
			ID:    "build",
			Kind:  KindStep,
			Title: "Merge and verify",
			Instructions: "Task details:\n\n{{input}}\n\n" +
				"Each waiting branch is already available locally as `merge-input/<branch_id>`.\n" +
				"1. Fetch `origin` and check out `origin/<target>` on your branch.\n" +
				"2. Merge each `merge-input/<branch_id>` branch in order (`git merge --no-ff` where clean to preserve original commits), resolving any conflicts or fixing the failing check.\n" +
				"3. Do not drop changes from any waiting branch unless it is already superseded on `origin/<target>`.\n" +
				"4. Run the repository's required checks and preflight until they pass, with a clean working tree (`git status`).\n" +
				"5. Move on to review once HEAD passes all checks.",
		},
		{
			ID:    "review",
			Kind:  KindGate,
			Title: "Review the resolution",
			Instructions: "Have a fresh sub-agent that did not author the merge review what changed (`git log -p origin/<target>..HEAD` and the conflict/check resolution):\n" +
				"- Every waiting branch's intent is preserved.\n" +
				"- Conflict resolutions and check fixes are minimal, correct, and tested.\n" +
				"- No secrets, private paths, or unintended edits were introduced.\n" +
				"Record `intelligence workflow review --run {{run}} pass` or send back to `build` with blockers.",
		},
		{
			ID:    "signoff",
			Kind:  KindSignoff,
			Title: "Risk sign-off",
			Instructions: "Intelligence evaluates the risk rules automatically on HEAD. If the resolution touches risky paths, " +
				"ask the owner once with a concise summary of what changed and wait for approval; otherwise move on.",
		},
		{
			ID:    LandStepID,
			Kind:  KindStep,
			Title: "Push merged branch",
			Instructions: "Check that HEAD is the reviewed commit and `git status` is clean. " +
				"Push your branch with `{{push}}`, then finish immediately with " +
				"`intelligence workflow next --run {{run}}`. Do not wait for the merge.",
		},
	},
}

// MergeInput is one waiting branch's metadata served to the merge-agent run woken for it.
type MergeInput struct {
	BranchID int64  `json:"branch_id"`
	RunID    string `json:"run_id"`
	SHA      string `json:"sha"`
	SHA256   string `json:"sha256"`
	Bytes    int64  `json:"bytes"`
	Title    string `json:"title"`
	Target   string `json:"target"`
}

// ensureMergeAgentWorkflowTx returns the account's built-in merge-agent workflow ID, creating it
// once on demand so accounts need zero manual setup.
func (e *Engine) ensureMergeAgentWorkflowTx(ctx context.Context, tx pgx.Tx, account int64) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM workflows WHERE account_id = $1 AND builtin = $2 AND deleted_at IS NULL LIMIT 1`,
		account, BuiltinMergeAgent).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if err := lockWorkflowAccount(ctx, tx, account); err != nil {
		return "", err
	}
	err = tx.QueryRow(ctx, `SELECT id::text FROM workflows WHERE account_id = $1 AND builtin = $2 AND deleted_at IS NULL LIMIT 1`,
		account, BuiltinMergeAgent).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// If a previous builtin row was soft-deleted, clear its builtin tag so the unique index stays clean.
	if _, err := tx.Exec(ctx, `UPDATE workflows SET builtin = '' WHERE account_id = $1 AND builtin = $2 AND deleted_at IS NOT NULL`,
		account, BuiltinMergeAgent); err != nil {
		return "", err
	}
	id, _, err = e.applyWorkflowState(ctx, tx, account, "", nil, &WorkflowState{
		Name:        MergeAgentWorkflowName,
		Description: MergeAgentWorkflowDescription,
		Definition:  MergeAgentDefinition,
	})
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflows SET builtin = $2 WHERE id = $1`, id, BuiltinMergeAgent); err != nil {
		return "", err
	}
	return id, nil
}

// reconcileMergeAgents settles ended merge-agent runs and wakes new merge agents for:
//  1. batches of >= mergeBatchThreshold waiting branches on the same (account, repo, target), and
//  2. single branches in state='agent' with agent_run_id IS NULL (conflict or culprit check failure).
func (e *Engine) reconcileMergeAgents(ctx context.Context) error {
	if !e.ContainerRuntime {
		return nil
	}
	errs := []error{
		e.settleEndedMergeAgents(ctx),
		e.wakeBatchMergeAgents(ctx),
		e.wakePendingMergeAgents(ctx),
	}
	return errors.Join(errs...)
}

// settleEndedMergeAgents handles merge-agent runs that ended without pushing a replacement branch.
func (e *Engine) settleEndedMergeAgents(ctx context.Context) error {
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT DISTINCT b.agent_run_id::text
		FROM merge_branches b
		JOIN workflow_runs r ON r.id = b.agent_run_id
		WHERE b.state = 'agent' AND b.carried_by IS NULL
		  AND r.status IN ('failed', 'canceled', 'succeeded')
		ORDER BY 1 LIMIT 50`)
	if err != nil {
		return err
	}
	agentRuns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, agentRunID := range agentRuns {
		errs = append(errs, pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			var status, runErr string
			if err := tx.QueryRow(ctx, `SELECT status, coalesce(error, '') FROM workflow_runs WHERE id = $1`, agentRunID).Scan(&status, &runErr); err != nil {
				return err
			}
			// Check if this agent run already pushed a branch that was somehow not linked yet.
			var carrierID int64
			err := tx.QueryRow(ctx, `SELECT id FROM merge_branches WHERE run_id = $1 AND state NOT IN ('replaced', 'removed') ORDER BY id DESC LIMIT 1`, agentRunID).Scan(&carrierID)
			if err == nil && carrierID > 0 {
				_, err = tx.Exec(ctx, `UPDATE merge_branches SET carried_by = $2, detail = 'Combined by a merge agent; waiting in line with its result.', updated_at = $3
					WHERE agent_run_id = $1 AND state = 'agent' AND carried_by IS NULL`, agentRunID, carrierID, now)
				return err
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			why := strings.TrimSpace(runErr)
			if why == "" {
				why = "merge agent ended (" + status + ") without pushing a result"
			}
			// Exhausted branches go stuck (so tellMerges notifies the owner and requester).
			if _, err := tx.Exec(ctx, `UPDATE merge_branches
				SET state = 'stuck',
				    detail = CASE WHEN detail <> '' THEN detail || E'\n' || $2 ELSE $2 END,
				    updated_at = $3
				WHERE agent_run_id = $1 AND state = 'agent' AND carried_by IS NULL AND agent_tries >= $4`,
				agentRunID, "The merge agent could not fix it: "+why, now, mergeAgentTries); err != nil {
				return err
			}
			// Batch branches with retries left return to waiting; conflict/check branches retry once more with a fresh agent.
			if _, err := tx.Exec(ctx, `UPDATE merge_branches
				SET state = CASE WHEN agent_reason = 'batch' THEN 'waiting' ELSE 'agent' END,
				    agent_run_id = NULL,
				    agent_reason = CASE WHEN agent_reason = 'batch' THEN '' ELSE agent_reason END,
				    next_try = $3,
				    detail = CASE WHEN agent_reason = 'batch' THEN 'The merge agent stopped without pushing; trying again.' ELSE detail END,
				    updated_at = $2
				WHERE agent_run_id = $1 AND state = 'agent' AND carried_by IS NULL AND agent_tries < $4`,
				agentRunID, now, now.Add(mergeAgentRetryDelay), mergeAgentTries); err != nil {
				return err
			}
			return nil
		}))
	}
	return errors.Join(errs...)
}

type agentTargetKey struct {
	account int64
	repo    string
	target  string
}

// wakeBatchMergeAgents wakes one merge agent for any (account, repo, target) that has at least
// mergeBatchThreshold eligible waiting branches and no active merge or agent.
func (e *Engine) wakeBatchMergeAgents(ctx context.Context) error {
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT b.account_id, b.repo, b.target
		FROM merge_branches b
		WHERE b.state = 'waiting'
		  AND (b.next_try IS NULL OR b.next_try <= $1)
		  AND b.agent_tries < $2
		  AND NOT `+branchFell+`
		  AND NOT EXISTS (SELECT 1 FROM merge_branches c WHERE c.carried_by = b.id)
		  AND NOT EXISTS (SELECT 1 FROM merge_switch w WHERE w.account_id = b.account_id AND w.stopped)
		  AND NOT EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.account_id = b.account_id AND t.repo = b.repo AND t.state = 'merging' AND t.release_phase <> 'watching')
		  AND NOT EXISTS (SELECT 1 FROM merge_branches a WHERE a.account_id = b.account_id AND a.repo = b.repo AND a.target = b.target AND a.state = 'agent' AND a.carried_by IS NULL)
		GROUP BY b.account_id, b.repo, b.target
		HAVING count(*) >= $3
		ORDER BY min(b.id) LIMIT 20`, now, mergeAgentTries, mergeBatchThreshold)
	if err != nil {
		return err
	}
	targets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentTargetKey, error) {
		var k agentTargetKey
		return k, row.Scan(&k.account, &k.repo, &k.target)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, k := range targets {
		errs = append(errs, pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			if stopped, err := mergingStopped(ctx, tx, k.account); err != nil || stopped {
				return err
			}
			var busy bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_merge_trains WHERE account_id = $1 AND repo = $2 AND state = 'merging' AND release_phase <> 'watching')
				OR EXISTS (SELECT 1 FROM merge_branches WHERE account_id = $1 AND repo = $2 AND target = $3 AND state = 'agent' AND carried_by IS NULL)`,
				k.account, k.repo, k.target).Scan(&busy); err != nil || busy {
				return err
			}
			brows, err := tx.Query(ctx, `SELECT `+mergeBranchCols+`, b.detail, b.files
				FROM merge_branches b
				WHERE b.account_id = $1 AND b.repo = $2 AND b.target = $3
				  AND b.state = 'waiting'
				  AND (b.next_try IS NULL OR b.next_try <= $4)
				  AND b.agent_tries < $5
				  AND NOT `+branchFell+`
				  AND NOT EXISTS (SELECT 1 FROM merge_branches c WHERE c.carried_by = b.id)
				ORDER BY b.id LIMIT $6 FOR UPDATE`, k.account, k.repo, k.target, now, mergeAgentTries, mergeBatchMax)
			if err != nil {
				return err
			}
			branches, err := collectAgentCandidateBranches(brows)
			if err != nil || len(branches) < mergeBatchThreshold {
				return err
			}
			return e.launchMergeAgentTx(ctx, tx, k, agentReasonBatch, branches)
		}))
	}
	return errors.Join(errs...)
}

// wakePendingMergeAgents launches a merge-agent V2 run for each single branch waiting in
// state='agent' with agent_run_id IS NULL (conflict or culprit failed check).
func (e *Engine) wakePendingMergeAgents(ctx context.Context) error {
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT b.id
		FROM merge_branches b
		WHERE b.state = 'agent'
		  AND b.agent_run_id IS NULL
		  AND b.carried_by IS NULL
		  AND (b.next_try IS NULL OR b.next_try <= $1)
		  AND b.agent_tries < $2
		  AND NOT `+branchFell+`
		  AND NOT EXISTS (SELECT 1 FROM merge_switch w WHERE w.account_id = b.account_id AND w.stopped)
		ORDER BY b.id LIMIT 20`, now, mergeAgentTries)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			brows, err := tx.Query(ctx, `SELECT `+mergeBranchCols+`, b.detail, b.files
				FROM merge_branches b
				WHERE b.id = $1 AND b.state = 'agent' AND b.agent_run_id IS NULL AND b.carried_by IS NULL
				  AND (b.next_try IS NULL OR b.next_try <= $2) AND b.agent_tries < $3 AND NOT `+branchFell+`
				FOR UPDATE`, id, now, mergeAgentTries)
			if err != nil {
				return err
			}
			branches, err := collectAgentCandidateBranches(brows)
			if err != nil || len(branches) != 1 {
				return err
			}
			b := branches[0]
			if stopped, err := mergingStopped(ctx, tx, b.Account); err != nil || stopped {
				return err
			}
			var active bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM merge_branches WHERE account_id = $1 AND repo = $2 AND target = $3 AND state = 'agent' AND agent_run_id IS NOT NULL AND carried_by IS NULL)`,
				b.Account, b.Repo, b.Target).Scan(&active); err != nil || active {
				return err
			}
			reason := b.AgentReason
			if reason == "" {
				reason = agentReasonConflict
			}
			return e.launchMergeAgentTx(ctx, tx, agentTargetKey{b.Account, b.Repo, b.Target}, reason, branches)
		}))
	}
	return errors.Join(errs...)
}

type agentCandidateBranch struct {
	mergeBranch
	Detail string
	Files  []string
}

func collectAgentCandidateBranches(rows pgx.Rows) ([]agentCandidateBranch, error) {
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentCandidateBranch, error) {
		var c agentCandidateBranch
		b := &c.mergeBranch
		err := row.Scan(&b.ID, &b.Account, &b.Run, &b.Repo, &b.Target, &b.SHA, &b.Title, &b.State, &b.Train, &b.Tries, &b.AgentTries, &b.AgentReason, &c.Detail, &c.Files)
		return c, err
	})
}

func (e *Engine) launchMergeAgentTx(ctx context.Context, tx pgx.Tx, k agentTargetKey, reason string, branches []agentCandidateBranch) error {
	wfID, err := e.ensureMergeAgentWorkflowTx(ctx, tx, k.account)
	if err != nil {
		return err
	}
	now := e.Now()
	input := buildMergeAgentInput(k.repo, k.target, reason, branches)
	cloneURL := "https://" + k.repo
	runID, err := e.startRunWithDepsAndSecretsTx(ctx, tx, k.account, wfID, input, "", cloneURL, now, nil, nil)
	if err != nil {
		var no *Refusal
		if errors.As(err, &no) {
			log.Printf("waking merge agent for %s (%s): %s", k.repo, reason, no.Msg)
			return nil
		}
		log.Printf("waking merge agent for %s (%s): %v", k.repo, reason, err)
		return err
	}
	// Lock the merge target immediately so the merge agent can push only merge/<target>/<runID>.
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET merge_target = $2 WHERE id = $1`, runID, k.target); err != nil {
		return err
	}
	ids := make([]int64, len(branches))
	for i, b := range branches {
		ids[i] = b.ID
	}
	detail := ""
	switch reason {
	case agentReasonBatch:
		detail = fmt.Sprintf("An agent is combining %d waiting branches.", len(branches))
	case agentReasonChecksFailed:
		detail = branches[0].Detail
		if detail == "" {
			detail = "An agent is fixing a failed check."
		}
	default:
		detail = branches[0].Detail
		if detail == "" {
			detail = "An agent is resolving a conflict."
		}
	}
	_, err = tx.Exec(ctx, `UPDATE merge_branches
		SET state = 'agent',
		    agent_run_id = $2,
		    agent_tries = agent_tries + 1,
		    agent_reason = $3,
		    train_id = NULL,
		    next_try = NULL,
		    detail = CASE WHEN $3 = 'batch' THEN $4 ELSE coalesce(nullif(detail, ''), $4) END,
		    updated_at = $5
		WHERE id = ANY($1::bigint[])`, ids, runID, reason, detail, now)
	return err
}

func buildMergeAgentInput(repo, target, reason string, branches []agentCandidateBranch) string {
	var sb strings.Builder
	switch reason {
	case agentReasonBatch:
		fmt.Fprintf(&sb, "Combine %d waiting branches for %s into %s:\n\n", len(branches), repo, target)
	case agentReasonChecksFailed:
		fmt.Fprintf(&sb, "Fix the failed check and merge branch into %s (%s):\n\n", target, repo)
	default:
		fmt.Fprintf(&sb, "Resolve the merge conflict into %s (%s):\n\n", target, repo)
	}
	for _, b := range branches {
		fmt.Fprintf(&sb, "- Branch `merge-input/%d` (commit `%s`): %s\n", b.ID, shortSha(b.SHA), oneLine(b.Title))
		if len(b.Files) > 0 {
			fmt.Fprintf(&sb, "  Conflicted files: %s\n", strings.Join(b.Files, ", "))
		}
		if b.Detail != "" && reason != agentReasonBatch {
			fmt.Fprintf(&sb, "  Details: %s\n", clipRunes(strings.TrimSpace(b.Detail), 2000))
		}
	}
	fmt.Fprintf(&sb, "\nTarget branch: `%s`.\n", target)
	return sb.String()
}

// MergeAgentInputs returns the waiting branch inputs assigned to merge-agent run runID.
// Fail-closed: returns empty slice for any run that is not an active merge agent with assigned branches.
func (e *Engine) MergeAgentInputs(ctx context.Context, account int64, runID string) ([]MergeInput, error) {
	if !uuidRe.MatchString(runID) {
		return nil, nil
	}
	rows, err := e.p.Query(ctx, `SELECT b.id, b.run_id::text, b.sha, m.sha256, m.bytes, b.title, b.target
		FROM merge_branches b
		JOIN merge_bundles m ON m.branch_id = b.id
		WHERE b.account_id = $1 AND b.agent_run_id = $2::uuid AND b.state = 'agent' AND b.carried_by IS NULL
		ORDER BY b.id`, account, runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (MergeInput, error) {
		var in MergeInput
		return in, row.Scan(&in.BranchID, &in.RunID, &in.SHA, &in.SHA256, &in.Bytes, &in.Title, &in.Target)
	})
}

// MergeAgentBundle returns the decrypted Git bundle bytes of branchID ONLY when it is currently
// assigned to merge-agent run runID (fail-closed).
func (e *Engine) MergeAgentBundle(ctx context.Context, account int64, runID string, branchID int64) ([]byte, error) {
	if !uuidRe.MatchString(runID) || branchID <= 0 {
		return nil, ErrNotFound
	}
	if e.SecretBox == nil {
		return nil, errors.New("no key to open the branch bundle")
	}
	var sealed []byte
	err := e.p.QueryRow(ctx, `SELECT m.sealed
		FROM merge_branches b
		JOIN merge_bundles m ON m.branch_id = b.id
		WHERE b.id = $1 AND b.account_id = $2 AND b.agent_run_id = $3::uuid AND b.state = 'agent' AND b.carried_by IS NULL`,
		branchID, account, runID).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return e.SecretBox.Open(sealed, bundleAAD(branchID))
}
