package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/signoff"
)

// Phases of the Go-driven 3-step V2 coding workflow state machine (workflow_direct_runs.phase).
const (
	DirectPhasePending        = "pending"
	DirectPhaseBuilding       = "building"
	DirectPhaseChecking       = "checking"
	DirectPhaseReviewing      = "reviewing"
	DirectPhaseSignoffReading = "signoff_reading"
	DirectPhaseParkedSignoff  = "parked_signoff"
	DirectPhasePushing        = "pushing"
	DirectPhaseSucceeded      = "succeeded"
	DirectPhaseFailed         = "failed"
)

// Command TTLs for direct V2 coding steps.
const (
	directTurnTTL  = 50 * time.Minute
	directCheckTTL = runner.MaxGateTotal + time.Hour
	directPushTTL  = 15 * time.Minute
)

type directRun struct {
	RunID                string
	Account              int64
	Phase                string
	BuilderAgentID       string
	ReviewerAgentID      string
	HeadSHA              string
	BaseSHA              string
	CheckRetries         int
	MaxCheckRetries      int
	ReviewRound          int
	ReviewSendBacks      int
	MaxReviewSendBacks   int
	PriorBlockers        []string
	Followups            []string
	LastCheckOutput      string
	LastReviewSummary    string
	BuildTokenCap        int64
	ReviewTokenCap       int64
	BuildTokensBaseline  int64
	ReviewTokensBaseline int64
	ActiveCommandID      *string
	Error                string
}

func scanDirectRun(row pgx.Row) (directRun, error) {
	var d directRun
	var blockersRaw, followupsRaw []byte
	err := row.Scan(
		&d.RunID, &d.Account, &d.Phase, &d.BuilderAgentID, &d.ReviewerAgentID,
		&d.HeadSHA, &d.BaseSHA, &d.CheckRetries, &d.MaxCheckRetries,
		&d.ReviewRound, &d.ReviewSendBacks, &d.MaxReviewSendBacks,
		&blockersRaw, &followupsRaw, &d.LastCheckOutput, &d.LastReviewSummary,
		&d.BuildTokenCap, &d.ReviewTokenCap, &d.BuildTokensBaseline, &d.ReviewTokensBaseline,
		&d.ActiveCommandID, &d.Error,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	_ = json.Unmarshal(blockersRaw, &d.PriorBlockers)
	_ = json.Unmarshal(followupsRaw, &d.Followups)
	return d, nil
}

const directRunCols = `run_id::text, account_id, phase, builder_agent_id, reviewer_agent_id,
	head_sha, base_sha, check_retries, max_check_retries, review_round, review_sendbacks, max_review_sendbacks,
	prior_blockers, followups, last_check_output, last_review_summary,
	build_token_cap, review_token_cap, build_tokens_baseline, review_tokens_baseline,
	active_command_id::text, error`

func loadDirectRun(ctx context.Context, tx pgx.Tx, runID string) (directRun, error) {
	return scanDirectRun(tx.QueryRow(ctx, `SELECT `+directRunCols+` FROM workflow_direct_runs WHERE run_id = $1 FOR UPDATE`, runID))
}

func directStepIndex(d Definition, kindOrID string) int {
	for i, s := range d.Steps {
		if s.ID == kindOrID || s.Kind == kindOrID {
			return i
		}
	}
	if len(d.Steps) == 0 {
		return 0
	}
	return len(d.Steps) - 1
}

// directBuildStepIndex returns the index of the build step: the first KindStep before the review
// gate (or 0 when the gate is first or no earlier KindStep exists), regardless of step ID.
func directBuildStepIndex(d Definition) int {
	gate := directStepIndex(d, KindGate)
	for i := 0; i < gate && i < len(d.Steps); i++ {
		if d.Steps[i].Kind == KindStep {
			return i
		}
	}
	return 0
}

func formatTokenCap(n int64) string {
	if n >= 1_000_000 && n%1_000_000 == 0 {
		return fmt.Sprintf("%dM tokens", n/1_000_000)
	}
	return fmt.Sprintf("%d tokens", n)
}

func (e *Engine) recordDirectTransition(ctx context.Context, tx pgx.Tx, dr directRun, from, to, reason, sha string, attempt int) error {
	_, err := tx.Exec(ctx, `INSERT INTO workflow_direct_transitions (run_id, account_id, from_phase, to_phase, reason, head_sha, attempt, at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, dr.RunID, dr.Account, from, to, reason, sha, attempt, e.Now())
	return err
}

func (e *Engine) saveDirectRun(ctx context.Context, tx pgx.Tx, dr directRun) error {
	blockers, _ := json.Marshal(nonNilStrings(dr.PriorBlockers))
	followups, _ := json.Marshal(nonNilStrings(dr.Followups))
	_, err := tx.Exec(ctx, `UPDATE workflow_direct_runs SET
		phase = $2, builder_agent_id = $3, reviewer_agent_id = $4, head_sha = $5, base_sha = $6,
		check_retries = $7, review_round = $8, review_sendbacks = $9,
		prior_blockers = $10, followups = $11, last_check_output = $12, last_review_summary = $13,
		build_tokens_baseline = $14, review_tokens_baseline = $15,
		active_command_id = $16::uuid, error = $17, updated_at = $18
		WHERE run_id = $1`,
		dr.RunID, dr.Phase, dr.BuilderAgentID, dr.ReviewerAgentID, dr.HeadSHA, dr.BaseSHA,
		dr.CheckRetries, dr.ReviewRound, dr.ReviewSendBacks,
		blockers, followups, dr.LastCheckOutput, dr.LastReviewSummary,
		dr.BuildTokensBaseline, dr.ReviewTokensBaseline,
		dr.ActiveCommandID, dr.Error, e.Now(),
	)
	return err
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func directRunTokensUsed(ctx context.Context, tx pgx.Tx, runID string) (int64, error) {
	var used int64
	err := tx.QueryRow(ctx, `SELECT coalesce(sum(input_tokens + cache_write_tokens + cache_read_tokens + output_tokens), 0)::bigint
		FROM gateway_requests WHERE run_id = $1`, runID).Scan(&used)
	return used, err
}

// applyDirectStepTokenCap sets the run's live gateway derived credential cap to baseline+stepCap
// (never exceeding any tighter explicit workflow_runs.token_cap_tokens when smaller) so a single
// Builder or Reviewer step cannot burn unbounded tokens. Only clears cap_exceeded_at when raising
// the active credential cap.
func applyDirectStepTokenCap(ctx context.Context, tx pgx.Tx, runID string, baseline, stepCap int64) error {
	if stepCap <= 0 {
		return nil
	}
	target := baseline + stepCap
	var runCap *int64
	if err := tx.QueryRow(ctx, `SELECT token_cap_tokens FROM workflow_runs WHERE id = $1`, runID).Scan(&runCap); err != nil {
		return err
	}
	if runCap != nil && *runCap > 0 && *runCap < target {
		target = *runCap
	}
	_, err := tx.Exec(ctx, `UPDATE derived_credentials d SET
		cap_tokens = $2,
		cap_source = 'requested',
		cap_exceeded_at = CASE WHEN $2 > d.cap_tokens THEN NULL ELSE d.cap_exceeded_at END
		FROM run_credentials c WHERE c.id = d.run_credential_id AND c.run_id = $1 AND d.kind = 'gateway' AND d.revoked_at IS NULL`,
		runID, target)
	return err
}

// directMergeTarget resolves the target branch for the Git-proxy merge queue ref
// refs/heads/merge/<target>/<runID>, using workflow_runs.merge_target set on container creation.
func directMergeTarget(r run) string {
	if runner.ValidBranch(r.MergeTarget) {
		return r.MergeTarget
	}
	return "main"
}

func (e *Engine) resolveDirectModel(ctx context.Context, tx pgx.Tx, r run, cfg DirectModelConfig, role string) (provider, model, thinking, serviceTier string, err error) {
	if group := GroupRef(cfg.ModelGroup); group != "" {
		if err := lockModels(ctx, tx, r.Account); err != nil {
			return "", "", "", "", err
		}
		need := modelNeed{Group: group, Who: role, Account: r.Account, InContainer: r.Runtime == RuntimeContainer}
		g, err := groupOnHost(withCandidateMemo(ctx), tx, r.Host, need)
		if err != nil {
			return "", "", "", "", err
		}
		if g.why != "" {
			return "", "", "", "", &noModelError{need, g}
		}
		s, err := e.suggestModelFor(ctx, tx, r, max(r.Step, 0), role, group, g.refused)
		if err != nil {
			return "", "", "", "", err
		}
		if !s.Eligible {
			g.why = "waiting for model quota: " + s.Inline
			return "", "", "", "", &noModelError{need, g}
		}
		return candidateString(s.chosen, "provider"), candidateString(s.chosen, "model"), candidateString(s.chosen, "thinking"), "", nil
	}
	return strings.TrimSpace(cfg.Provider), strings.TrimSpace(cfg.Model), strings.TrimSpace(cfg.Thinking), strings.TrimSpace(cfg.ServiceTier), nil
}

// startDirectRun initializes (or resumes after container restart) a direct Go-driven V2 coding
// workflow inside r's ready container, spawning ZERO LLM orchestrator agents.
func (e *Engine) startDirectRun(ctx context.Context, tx pgx.Tx, r run) error {
	if r.Repo == "" {
		return e.failDirectRun(ctx, tx, r, directRun{RunID: r.ID, Account: r.Account, Phase: DirectPhasePending}, "direct coding workflow requires a repository")
	}
	if r.Title == "" || r.Title == firstLine(r.Input) {
		r.Title = taskName(r.Input)
	}
	dr, err := loadDirectRun(ctx, tx, r.ID)
	if errors.Is(err, ErrNotFound) {
		maxRetries := DefaultDirectMaxCheckRetries
		maxSendBacks := DefaultDirectMaxReviewSendBacks
		buildCap := int64(DefaultDirectBuildTokenCap)
		reviewCap := int64(DefaultDirectReviewTokenCap)
		if r.Def.Direct != nil {
			if r.Def.Direct.MaxCheckRetries > 0 {
				maxRetries = r.Def.Direct.MaxCheckRetries
			}
			if r.Def.Direct.MaxReviewSendBacks > 0 {
				maxSendBacks = r.Def.Direct.MaxReviewSendBacks
			}
			if r.Def.Direct.BuildTokenCap > 0 {
				buildCap = r.Def.Direct.BuildTokenCap
			}
			if r.Def.Direct.ReviewTokenCap > 0 {
				reviewCap = r.Def.Direct.ReviewTokenCap
			}
		}
		now := e.Now()
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_direct_runs (
			run_id, account_id, phase, max_check_retries, max_review_sendbacks, build_token_cap, review_token_cap, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)`,
			r.ID, r.Account, DirectPhasePending, maxRetries, maxSendBacks, buildCap, reviewCap, now); err != nil {
			return err
		}
		dr, err = loadDirectRun(ctx, tx, r.ID)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	if err := e.recordProject(ctx, tx, r, r.Repo); err != nil {
		return err
	}
	now := e.Now()
	buildStep := directBuildStepIndex(r.Def)
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = greatest(step, $3), orchestrator_id = '', pending_command = NULL, error = '', title = $4, updated_at = $5 WHERE id = $1`,
		r.ID, Running, buildStep, r.Title, now); err != nil {
		return err
	}
	r.Status = Running

	// Resume from persisted phase after a container replacement, or start fresh at building.
	switch dr.Phase {
	case DirectPhaseChecking:
		if dr.HeadSHA != "" {
			return e.enqueueDirectCheck(ctx, tx, r, dr, "Resumed deterministic checks after container restart")
		}
	case DirectPhaseReviewing:
		if dr.HeadSHA != "" {
			return e.enqueueDirectReviewer(ctx, tx, r, dr, "Resumed fresh review after container restart")
		}
	case DirectPhaseSignoffReading:
		if dr.HeadSHA != "" {
			return e.enqueueDirectSignoffRead(ctx, tx, r, dr, "Resumed risk sign-off read after container restart")
		}
	case DirectPhasePushing:
		if dr.HeadSHA != "" {
			return e.enqueueDirectMergePush(ctx, tx, r, dr, "Resumed merge queue push after container restart")
		}
	case DirectPhaseParkedSignoff:
		// Parked for human sign-off at 0 tokens: do not wake any agent.
		_, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, updated_at = $3 WHERE id = $1`, r.ID, ParkedSignoff, now)
		return err
	case DirectPhaseSucceeded, DirectPhaseFailed:
		return nil
	}

	// Container replacement loses in-container Paseo agents; clear builder_agent_id if restarting from checkpoint.
	if dr.Phase != DirectPhasePending {
		dr.BuilderAgentID = ""
	}
	return e.enqueueDirectBuilder(ctx, tx, r, dr, directBuilderPrompt(r), "Started Builder (no LLM orchestrator)")
}

func (e *Engine) enqueueDirectBuilder(ctx context.Context, tx pgx.Tx, r run, dr directRun, prompt, reason string) error {
	provider, model, thinking, tier, err := e.resolveDirectModel(ctx, tx, r, r.Def.directBuilderModel(), "builder")
	if err != nil {
		return err
	}
	used, err := directRunTokensUsed(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	from := dr.Phase
	if dr.BuilderAgentID == "" {
		dr.BuildTokensBaseline = used
	}
	if err := applyDirectStepTokenCap(ctx, tx, r.ID, dr.BuildTokensBaseline, dr.BuildTokenCap); err != nil {
		return err
	}
	args, err := json.Marshal(hostclient.RunContainerDirectTurnArgs{
		RunID:          r.ID,
		Role:           runner.DirectRoleBuilder,
		Prompt:         prompt,
		ReuseAgentID:   dr.BuilderAgentID,
		Title:          "Builder",
		Provider:       provider,
		Model:          model,
		Thinking:       thinking,
		ServiceTier:    tier,
		TimeoutSeconds: int64((45 * time.Minute) / time.Second),
	})
	if err != nil {
		return err
	}
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerDirectTurnKind, args, directTurnTTL, e.Now())
	if err != nil {
		return err
	}
	dr.Phase = DirectPhaseBuilding
	dr.ActiveCommandID = &c.ID
	if err := e.saveDirectRun(ctx, tx, dr); err != nil {
		return err
	}
	if err := e.recordDirectTransition(ctx, tx, dr, from, DirectPhaseBuilding, reason, dr.HeadSHA, dr.CheckRetries); err != nil {
		return err
	}
	buildStep := directBuildStepIndex(r.Def)
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = $3, updated_at = $4 WHERE id = $1`, r.ID, Running, buildStep, e.Now()); err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "direct_build", ptr(buildStep), nil, reason); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

func (e *Engine) enqueueDirectCheck(ctx context.Context, tx pgx.Tx, r run, dr directRun, reason string) error {
	var checks []runner.GateCheck
	if r.Def.Direct != nil {
		checks = r.Def.Direct.Checks
	}
	args, err := json.Marshal(hostclient.RunContainerDirectCheckArgs{
		RunID:  r.ID,
		Sha:    dr.HeadSHA,
		Checks: checks,
	})
	if err != nil {
		return err
	}
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerDirectCheckKind, args, directCheckTTL, e.Now())
	if err != nil {
		return err
	}
	from := dr.Phase
	dr.Phase = DirectPhaseChecking
	dr.ActiveCommandID = &c.ID
	if err := e.saveDirectRun(ctx, tx, dr); err != nil {
		return err
	}
	if err := e.recordDirectTransition(ctx, tx, dr, from, DirectPhaseChecking, reason, dr.HeadSHA, dr.CheckRetries); err != nil {
		return err
	}
	buildStep := directBuildStepIndex(r.Def)
	if err := e.event(ctx, tx, r, "direct_checks_started", ptr(buildStep), nil, fmt.Sprintf("%s at %s.", reason, shortSha(dr.HeadSHA))); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

func (e *Engine) enqueueDirectReviewer(ctx context.Context, tx pgx.Tx, r run, dr directRun, reason string) error {
	provider, model, thinking, tier, err := e.resolveDirectModel(ctx, tx, r, r.Def.directReviewerModel(), "reviewer")
	if err != nil {
		return err
	}
	used, err := directRunTokensUsed(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	from := dr.Phase
	dr.ReviewRound++
	dr.ReviewTokensBaseline = used
	dr.ReviewerAgentID = "" // Always a fresh independent reviewer.
	if err := applyDirectStepTokenCap(ctx, tx, r.ID, dr.ReviewTokensBaseline, dr.ReviewTokenCap); err != nil {
		return err
	}
	prompt := directReviewerPrompt(r, dr)
	args, err := json.Marshal(hostclient.RunContainerDirectTurnArgs{
		RunID:          r.ID,
		Role:           runner.DirectRoleReviewer,
		Prompt:         prompt,
		ExcludeAgentID: dr.BuilderAgentID,
		Title:          fmt.Sprintf("Reviewer (round %d)", dr.ReviewRound),
		Provider:       provider,
		Model:          model,
		Thinking:       thinking,
		ServiceTier:    tier,
		TimeoutSeconds: int64((30 * time.Minute) / time.Second),
	})
	if err != nil {
		return err
	}
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerDirectTurnKind, args, directTurnTTL, e.Now())
	if err != nil {
		return err
	}
	dr.Phase = DirectPhaseReviewing
	dr.ActiveCommandID = &c.ID
	if err := e.saveDirectRun(ctx, tx, dr); err != nil {
		return err
	}
	if err := e.recordDirectTransition(ctx, tx, dr, from, DirectPhaseReviewing, reason, dr.HeadSHA, dr.ReviewRound); err != nil {
		return err
	}
	reviewStep := directStepIndex(r.Def, KindGate)
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = $3, updated_at = $4 WHERE id = $1`, r.ID, Running, reviewStep, e.Now()); err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "direct_review_started", ptr(reviewStep), nil, fmt.Sprintf("Fresh combined reviewer (round %d) started on %s.", dr.ReviewRound, shortSha(dr.HeadSHA))); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

func (e *Engine) enqueueDirectSignoffRead(ctx context.Context, tx pgx.Tx, r run, dr directRun, reason string) error {
	signoffStep := directStepIndex(r.Def, KindSignoff)
	args, _ := json.Marshal(hostclient.RunContainerCheckpointArgs{
		RunID:  r.ID,
		Reason: "next",
		Step:   &signoffStep,
	})
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerCheckpointKind, args, replyTTL, e.Now())
	if err != nil {
		return err
	}
	from := dr.Phase
	dr.Phase = DirectPhaseSignoffReading
	dr.ActiveCommandID = &c.ID
	if err := e.saveDirectRun(ctx, tx, dr); err != nil {
		return err
	}
	if err := e.recordDirectTransition(ctx, tx, dr, from, DirectPhaseSignoffReading, reason, dr.HeadSHA, dr.ReviewRound); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = $3, updated_at = $4 WHERE id = $1`, r.ID, Running, signoffStep, e.Now()); err != nil {
		return err
	}
	r.Step = signoffStep
	if err := e.recordReview(withSignoffHead(ctx, dr.HeadSHA), tx, r, 0, reviewPending, nil, nil, &c.ID); err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "signoff_review", ptr(r.Step), ptr(signoffStep), "Reading the verified commit to evaluate sign-off risk policy."); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

func (e *Engine) enqueueDirectMergePush(ctx context.Context, tx pgx.Tx, r run, dr directRun, reason string) error {
	landStep := directStepIndex(r.Def, LandStepID)
	target := directMergeTarget(r)
	args, err := json.Marshal(hostclient.RunContainerMergePushArgs{
		RunID:  r.ID,
		Sha:    dr.HeadSHA,
		Target: target,
	})
	if err != nil {
		return err
	}
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerMergePushKind, args, directPushTTL, e.Now())
	if err != nil {
		return err
	}
	from := dr.Phase
	dr.Phase = DirectPhasePushing
	dr.ActiveCommandID = &c.ID
	if err := e.saveDirectRun(ctx, tx, dr); err != nil {
		return err
	}
	if err := e.recordDirectTransition(ctx, tx, dr, from, DirectPhasePushing, reason, dr.HeadSHA, 0); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = $3, note = '', updated_at = $4 WHERE id = $1`, r.ID, Running, landStep, e.Now()); err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "direct_merge_push", ptr(landStep), nil, fmt.Sprintf("Pushing %s to merge/%s/%s.", shortSha(dr.HeadSHA), target, r.ID)); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

func (e *Engine) failDirectRun(ctx context.Context, tx pgx.Tx, r run, dr directRun, reason string) error {
	now := e.Now()
	from := dr.Phase
	dr.Phase = DirectPhaseFailed
	dr.ActiveCommandID = nil
	dr.Error = reason
	if from != "" {
		if err := e.saveDirectRun(ctx, tx, dr); err != nil {
			return err
		}
		if err := e.recordDirectTransition(ctx, tx, dr, from, DirectPhaseFailed, reason, dr.HeadSHA, dr.CheckRetries+dr.ReviewSendBacks); err != nil {
			return err
		}
	}
	if err := e.event(ctx, tx, r, "error", ptr(r.Step), nil, reason); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, pending_command = NULL, updated_at = $4, finished_at = $4 WHERE id = $1`,
		r.ID, Failed, reason, now); err != nil {
		return err
	}
	if err := e.recordFailureAlert(ctx, tx, r, reason); err != nil {
		return err
	}
	noteEndedRun(ctx, r, Failed)
	if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID)); err != nil {
		return err
	}
	return e.archiveRun(ctx, tx, r)
}

// directTurnCommandUpdated advances the Go state machine when a Builder or Reviewer turn ends.
func (e *Engine) directTurnCommandUpdated(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	if !c.Finished() {
		return nil
	}
	var a hostclient.RunContainerDirectTurnArgs
	if err := json.Unmarshal(c.Args, &a); err != nil || !uuidRe.MatchString(a.RunID) {
		return nil
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	ctx, flushEnded := e.collectEndedRuns(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, c.Host); err != nil {
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", a.RunID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		dr, err := loadDirectRun(ctx, tx, r.ID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if dr.ActiveCommandID == nil || *dr.ActiveCommandID != c.ID {
			return nil // stale or already processed
		}
		if r.Status == Succeeded || r.Status == Failed || r.Status == Canceled {
			return nil
		}
		var turn *runner.DirectTurnResult
		if res.RunContainer != nil {
			turn = res.RunContainer.DirectTurn
		}
		switch a.Role {
		case runner.DirectRoleBuilder:
			return e.handleDirectBuilderTurnDone(ctx, tx, r, dr, c, turn)
		case runner.DirectRoleReviewer:
			return e.handleDirectReviewerTurnDone(ctx, tx, r, dr, c, turn)
		}
		return nil
	})
	if err == nil {
		flushEnded()
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	return err
}

func (e *Engine) handleDirectBuilderTurnDone(ctx context.Context, tx pgx.Tx, r run, dr directRun, c fleet.Command, turn *runner.DirectTurnResult) error {
	if turn != nil && turn.AgentID != "" {
		dr.BuilderAgentID = turn.AgentID
	}
	used, err := directRunTokensUsed(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if dr.BuildTokenCap > 0 && used-dr.BuildTokensBaseline >= dr.BuildTokenCap {
		return e.failDirectRun(ctx, tx, r, dr, fmt.Sprintf("Builder exceeded per-step token cap (%s)", formatTokenCap(dr.BuildTokenCap)))
	}
	if c.Status != hostclient.CommandSucceeded || turn == nil {
		why := c.Error
		if why == "" {
			why = "builder turn did not report a result"
		}
		if strings.Contains(why, "Agent not found") {
			dr.BuilderAgentID = ""
		}
		if dr.CheckRetries < dr.MaxCheckRetries {
			dr.CheckRetries++
			return e.enqueueDirectBuilder(ctx, tx, r, dr, directCheckFailurePrompt("builder", why, dr.CheckRetries, dr.MaxCheckRetries),
				fmt.Sprintf("Builder turn failed (%s); retry %d/%d", why, dr.CheckRetries, dr.MaxCheckRetries))
		}
		return e.failDirectRun(ctx, tx, r, dr, "Builder failed: "+why)
	}
	if turn.Status == "error" || turn.Status == "timeout" {
		if dr.CheckRetries < dr.MaxCheckRetries {
			dr.CheckRetries++
			return e.enqueueDirectBuilder(ctx, tx, r, dr, directCheckFailurePrompt("builder", "previous builder turn ended with status "+turn.Status, dr.CheckRetries, dr.MaxCheckRetries),
				fmt.Sprintf("Builder ended with %s; retry %d/%d", turn.Status, dr.CheckRetries, dr.MaxCheckRetries))
		}
		return e.failDirectRun(ctx, tx, r, dr, "Builder turn ended with status "+turn.Status)
	}
	if turn.Dirty || turn.Head == "" || turn.Ahead == 0 {
		var problem string
		switch {
		case turn.Dirty:
			problem = "Uncommitted changes remain in the working tree. Stage and commit all intended changes cleanly (git status must be clean)."
		case turn.Head == "" || turn.Ahead == 0:
			problem = "No commit was created ahead of the base branch. Implement the requested change, verify tests locally, and commit cleanly."
		}
		if dr.CheckRetries < dr.MaxCheckRetries {
			dr.CheckRetries++
			return e.enqueueDirectBuilder(ctx, tx, r, dr, directCheckFailurePrompt("git-commit", problem, dr.CheckRetries, dr.MaxCheckRetries),
				fmt.Sprintf("Builder left unverified commit state; retry %d/%d", dr.CheckRetries, dr.MaxCheckRetries))
		}
		return e.failDirectRun(ctx, tx, r, dr, "Builder retry cap exhausted: "+problem)
	}
	dr.HeadSHA = turn.Head
	dr.BaseSHA = turn.Base
	return e.enqueueDirectCheck(ctx, tx, r, dr, "Running deterministic checks (preflight, lint-go, test-unit, test-affected)")
}

// directCheckCommandUpdated records deterministic check attestations and either starts a fresh
// combined reviewer (on pass) or feeds truncated failure output back to the same Builder.
func (e *Engine) directCheckCommandUpdated(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	if !c.Finished() {
		return nil
	}
	var a hostclient.RunContainerDirectCheckArgs
	if err := json.Unmarshal(c.Args, &a); err != nil || !uuidRe.MatchString(a.RunID) {
		return nil
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	ctx, flushEnded := e.collectEndedRuns(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, c.Host); err != nil {
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", a.RunID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		dr, err := loadDirectRun(ctx, tx, r.ID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if dr.ActiveCommandID == nil || *dr.ActiveCommandID != c.ID {
			return nil
		}
		if r.Status == Succeeded || r.Status == Failed || r.Status == Canceled {
			return nil
		}
		var dc *runner.DirectCheckResult
		if res.RunContainer != nil {
			dc = res.RunContainer.DirectCheck
		}
		reviewStep := directStepIndex(r.Def, KindGate)
		passed := c.Status == hostclient.CommandSucceeded && dc != nil && dc.Head == a.Sha && dc.Passed

		// Persist deterministic check outcomes into gate_attestations so MergeGate / landAttested see them.
		if dc != nil && len(dc.Checks) > 0 {
			for _, o := range dc.Checks {
				exit, ms := o.ExitCode, o.DurationMS
				if _, err := tx.Exec(ctx, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, required, command,
					source, exit_code, duration_ms, log_tail, command_id)
					VALUES ($1, $2, $3, $4, 'check', $5, $6, $7, $8, 'direct', $9, $10, $11, $12) ON CONFLICT DO NOTHING`,
					r.Account, r.ID, reviewStep, a.Sha, o.Name, o.Result, o.Required, o.Run, &exit, &ms, o.Output, c.ID); err != nil {
					return err
				}
			}
		} else if passed {
			if _, err := tx.Exec(ctx, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, required, command,
				source, log_tail, command_id)
				VALUES ($1, $2, $3, $4, 'check', 'direct', 'pass', true, '', 'direct', 'All deterministic checks passed.', $5) ON CONFLICT DO NOTHING`,
				r.Account, r.ID, reviewStep, a.Sha, c.ID); err != nil {
				return err
			}
		}

		if passed {
			dr.LastCheckOutput = ""
			if err := e.event(ctx, tx, r, "direct_checks_passed", ptr(directBuildStepIndex(r.Def)), nil,
				fmt.Sprintf("Deterministic checks passed at %s.", shortSha(a.Sha))); err != nil {
				return err
			}
			return e.enqueueDirectReviewer(ctx, tx, r, dr, "Deterministic checks passed; spawning one fresh combined reviewer")
		}

		failedName := "checks"
		feedback := c.Error
		if dc != nil {
			if dc.FailedCheck != "" {
				failedName = dc.FailedCheck
			}
			if dc.Feedback != "" {
				feedback = dc.Feedback
			}
		}
		if feedback == "" {
			feedback = "deterministic checks failed without output"
		}
		dr.LastCheckOutput = feedback
		if dr.CheckRetries < dr.MaxCheckRetries {
			dr.CheckRetries++
			reason := fmt.Sprintf("Deterministic check %q failed at %s; feeding output back to Builder (retry %d/%d)",
				failedName, shortSha(a.Sha), dr.CheckRetries, dr.MaxCheckRetries)
			return e.enqueueDirectBuilder(ctx, tx, r, dr, directCheckFailurePrompt(failedName, feedback, dr.CheckRetries, dr.MaxCheckRetries), reason)
		}
		return e.failDirectRun(ctx, tx, r, dr, fmt.Sprintf("Deterministic checks failed at %s (%s) after %d/%d retries: %s",
			shortSha(a.Sha), failedName, dr.CheckRetries, dr.MaxCheckRetries, firstLine(feedback)))
	})
	if err == nil {
		flushEnded()
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	return err
}

func (e *Engine) handleDirectReviewerTurnDone(ctx context.Context, tx pgx.Tx, r run, dr directRun, c fleet.Command, turn *runner.DirectTurnResult) error {
	used, err := directRunTokensUsed(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if dr.ReviewTokenCap > 0 && used-dr.ReviewTokensBaseline >= dr.ReviewTokenCap {
		return e.failDirectRun(ctx, tx, r, dr, fmt.Sprintf("Reviewer exceeded per-step token cap (%s)", formatTokenCap(dr.ReviewTokenCap)))
	}
	if c.Status != hostclient.CommandSucceeded || turn == nil {
		why := c.Error
		if why == "" {
			why = "reviewer turn did not report a result"
		}
		return e.failDirectRun(ctx, tx, r, dr, "Fresh combined reviewer failed: "+why)
	}
	if turn.AgentID == "" || turn.AgentID == dr.BuilderAgentID {
		return e.failDirectRun(ctx, tx, r, dr, "reviewer independence violation: reviewer agent must be fresh and distinct from builder")
	}
	if turn.Head != "" && dr.HeadSHA != "" && turn.Head != dr.HeadSHA {
		return e.failDirectRun(ctx, tx, r, dr, fmt.Sprintf("reviewer must not modify commits (expected %s, got %s)", shortSha(dr.HeadSHA), shortSha(turn.Head)))
	}
	dr.ReviewerAgentID = turn.AgentID
	verdict := runner.ParseDirectReview(turn.Reply)
	dr.Followups = verdict.Followups
	dr.LastReviewSummary = verdict.Summary

	reviewStep := directStepIndex(r.Def, KindGate)
	resultStr := runner.GateFail
	if verdict.Pass {
		resultStr = runner.GatePass
	}
	summary := verdict.Summary
	if summary == "" && len(verdict.Blockers) > 0 {
		summary = strings.Join(verdict.Blockers, "; ")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id, log_tail)
		VALUES ($1, $2, $3, $4, 'review', 'review', $5, $6, $7)`,
		r.Account, r.ID, reviewStep, dr.HeadSHA, resultStr, turn.AgentID, summary); err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "review", ptr(reviewStep), nil,
		fmt.Sprintf("Combined review round %d at %s by %s: %s. %s", dr.ReviewRound, shortSha(dr.HeadSHA), turn.AgentID, resultStr, summary)); err != nil {
		return err
	}

	if verdict.Pass {
		dr.PriorBlockers = nil
		return e.enqueueDirectSignoffRead(ctx, tx, r, dr, "Combined review passed; reading commit for risk sign-off")
	}

	if dr.ReviewSendBacks < dr.MaxReviewSendBacks {
		dr.ReviewSendBacks++
		dr.PriorBlockers = verdict.Blockers
		reason := fmt.Sprintf("Combined review found %d blocker(s) at %s; sending back to Builder (%d/%d)",
			len(verdict.Blockers), shortSha(dr.HeadSHA), dr.ReviewSendBacks, dr.MaxReviewSendBacks)
		return e.enqueueDirectBuilder(ctx, tx, r, dr, directReviewSendBackPrompt(verdict, dr.ReviewSendBacks, dr.MaxReviewSendBacks), reason)
	}
	return e.failDirectRun(ctx, tx, r, dr, fmt.Sprintf("Combined review failed at %s after %d/%d send-backs: %s",
		shortSha(dr.HeadSHA), dr.ReviewSendBacks, dr.MaxReviewSendBacks, strings.Join(verdict.Blockers, "; ")))
}

// directSignoffChangeRead evaluates internal/signoff on HEAD once the sign-off checkpoint completes
// for a direct run: low-risk pushes directly to the Git-proxy merge queue; high-risk posts an
// inline approval card (ask + signoff_reviews + parked_signoff) and parks the container at 0 tokens.
func (e *Engine) directSignoffChangeRead(ctx context.Context, c fleet.Command, res hostclient.CommandResult) (bool, error) {
	ctx, flushPushes := e.CollectPushes(ctx)
	ctx, flushEnded := e.collectEndedRuns(ctx)
	handled := false
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, c.Host); err != nil {
			return err
		}
		var runID string
		err := tx.QueryRow(ctx, `SELECT run_id::text FROM workflow_direct_runs WHERE active_command_id = $1 AND phase = $2 FOR UPDATE`,
			c.ID, DirectPhaseSignoffReading).Scan(&runID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		handled = true
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", runID))
		if err != nil {
			return err
		}
		dr, err := loadDirectRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		var reviewID int64
		_ = tx.QueryRow(ctx, `SELECT id FROM signoff_reviews WHERE command_id = $1 AND decision = 'pending' FOR UPDATE`, c.ID).Scan(&reviewID)

		var change *signoff.Diff
		decideCtx := withSignoffHead(ctx, dr.HeadSHA)
		if c.Status == hostclient.CommandSucceeded && res.RunContainer != nil && res.RunContainer.Checkpoint != nil {
			change = res.RunContainer.Checkpoint.Change
			if res.RunContainer.Checkpoint.Head != "" {
				decideCtx = withSignoffHead(ctx, res.RunContainer.Checkpoint.Head)
			}
		}
		signoffStep := directStepIndex(r.Def, KindSignoff)
		r.Step = signoffStep
		requireHuman := signoffStep < len(r.Def.Steps) && r.Def.Steps[signoffStep].RequireHumanSignoff
		d := signoff.Decide(ctx, r.Def.SignoffPolicy(), requireHuman, change, e.classifier())
		if !d.Human && r.Def.SignoffPolicy() == signoff.PolicyRisk && (change == nil || !commitRe.MatchString(change.Base) || change.Head != dr.HeadSHA) {
			d = signoff.Decision{Human: true, Reasons: []string{"the checkpoint must identify the committed range reviewed separately from the working tree"}}
		}
		d = setupNeedsPerson(d, change)
		if change == nil && c.Error != "" {
			d.Reasons = append(d.Reasons, "the checkpoint failed: "+c.Error)
		}

		why := strings.Join(d.Reasons, "; ")
		if !d.Human {
			if err := e.recordReview(decideCtx, tx, r, reviewID, reviewAuto, &d, change, nil); err != nil {
				return err
			}
			evID, err := e.eventID(ctx, tx, r, "signoff_auto", ptr(signoffStep), nil, why)
			if err != nil {
				return err
			}
			approved := SignoffChange{Head: dr.HeadSHA}
			if change != nil {
				approved.Base = change.Base
			}
			if err := e.approveChange(ctx, tx, r, evID, approved); err != nil {
				return err
			}
			return e.enqueueDirectMergePush(ctx, tx, r, dr, "Low-risk sign-off auto-approved: "+why)
		}

		// High-risk: record human sign-off requirement, post inline approval card ask, park at 0 tokens.
		if err := e.recordReview(decideCtx, tx, r, reviewID, reviewHuman, &d, change, nil); err != nil {
			return err
		}
		if err := e.event(ctx, tx, r, "signoff_required", ptr(signoffStep), nil, why); err != nil {
			return err
		}
		askNote := directSignoffAskNote(r, dr, d, change)
		askEvID, err := e.eventID(ctx, tx, r, "ask", ptr(signoffStep), nil, askNote)
		if err != nil {
			return err
		}
		asked := &SignoffChange{Head: dr.HeadSHA}
		if change != nil {
			asked.Base = change.Base
		}
		if err := e.recordAskedChange(ctx, tx, r, askEvID, asked); err != nil {
			return err
		}
		from := dr.Phase
		dr.Phase = DirectPhaseParkedSignoff
		dr.ActiveCommandID = nil
		if err := e.saveDirectRun(ctx, tx, dr); err != nil {
			return err
		}
		if err := e.recordDirectTransition(ctx, tx, dr, from, DirectPhaseParkedSignoff, "High-risk change parked for human sign-off: "+why, dr.HeadSHA, 0); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = $3, note = $4, updated_at = $5 WHERE id = $1`,
			r.ID, ParkedSignoff, signoffStep, askNote, e.Now()); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
		return err
	})
	if err == nil && handled {
		flushEnded()
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	return handled, err
}

// directReplyDecision handles browser/inline-card approval or feedback on a parked direct run
// without waking any LLM orchestrator.
func (e *Engine) directReplyDecision(ctx context.Context, tx pgx.Tx, r run, text, recorded string, approve bool) (bool, error) {
	if !r.Def.IsDirect() {
		return false, nil
	}
	dr, err := loadDirectRun(ctx, tx, r.ID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if dr.Phase != DirectPhaseParkedSignoff {
		return true, conflict("direct run is in phase %s, not parked for sign-off", dr.Phase)
	}
	if signoffHoldFrom(ctx) != "" {
		return true, conflict("direct V2 coding workflows do not support sign-off holds; approve without a hold or reply with requested changes")
	}
	if err := e.event(ctx, tx, r, "reply", ptr(r.Step), nil, recorded); err != nil {
		return true, err
	}
	if err := e.recordDecision(ctx, tx, r, approve, recorded); err != nil {
		return true, err
	}
	if err := e.dismissPendingSecrets(ctx, tx, r); err != nil {
		return true, err
	}
	if approve {
		return true, e.enqueueDirectMergePush(ctx, tx, r, dr, "Human sign-off approved; pushing to merge queue")
	}
	// Human replied without approving: record back transition and feed feedback to the SAME Builder.
	buildStep := directBuildStepIndex(r.Def)
	if err := e.event(ctx, tx, r, "back", ptr(r.Step), ptr(buildStep), "Owner requested changes at sign-off; resuming Builder."); err != nil {
		return true, err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET note = '', updated_at = $2 WHERE id = $1`, r.ID, e.Now()); err != nil {
		return true, err
	}
	feedback := fmt.Sprintf("Owner sign-off feedback (not approved yet):\n\n%s\n\nAddress this feedback, run relevant tests, and commit cleanly.", strings.TrimSpace(text))
	return true, e.enqueueDirectBuilder(ctx, tx, r, dr, feedback, "Owner requested changes at sign-off; resuming Builder")
}

// directMergePushCommandUpdated finishes a direct run once its verified, signed-off commit is
// pushed to the Git-proxy merge queue (fire-and-forget: zero polling/waiting).
func (e *Engine) directMergePushCommandUpdated(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	if !c.Finished() {
		return nil
	}
	var a hostclient.RunContainerMergePushArgs
	if err := json.Unmarshal(c.Args, &a); err != nil || !uuidRe.MatchString(a.RunID) {
		return nil
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	ctx, flushEnded := e.collectEndedRuns(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, c.Host); err != nil {
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", a.RunID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		dr, err := loadDirectRun(ctx, tx, r.ID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if dr.ActiveCommandID == nil || *dr.ActiveCommandID != c.ID {
			return nil
		}
		if r.Status == Succeeded || r.Status == Failed || r.Status == Canceled {
			return nil
		}
		var push *runner.MergePushResult
		if res.RunContainer != nil {
			push = res.RunContainer.MergePush
		}
		if c.Status == hostclient.CommandSucceeded && push != nil && push.Pushed {
			now := e.Now()
			from := dr.Phase
			dr.Phase = DirectPhaseSucceeded
			dr.ActiveCommandID = nil
			if err := e.saveDirectRun(ctx, tx, dr); err != nil {
				return err
			}
			if err := e.recordDirectTransition(ctx, tx, dr, from, DirectPhaseSucceeded, "Pushed to merge queue: "+push.Ref, a.Sha, 0); err != nil {
				return err
			}
			landStep := directStepIndex(r.Def, LandStepID)
			summary := fmt.Sprintf("Pushed verified commit %s to merge queue (%s).", shortSha(a.Sha), push.Ref)
			if len(dr.Followups) > 0 {
				summary += "\n\nReviewer follow-ups (non-blocking):\n- " + strings.Join(dr.Followups, "\n- ")
			}
			if err := e.event(ctx, tx, r, "done", ptr(landStep), nil, summary); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = $3, note = '', error = '', pending_command = NULL, updated_at = $4, finished_at = $4 WHERE id = $1`,
				r.ID, Succeeded, landStep, now); err != nil {
				return err
			}
			noteEndedRun(ctx, r, Succeeded)
			if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID)); err != nil {
				return err
			}
			return e.archiveRun(ctx, tx, r)
		}
		why := c.Error
		if push != nil && push.Output != "" {
			why = push.Output
		}
		if why == "" {
			why = "merge queue push failed"
		}
		return e.failDirectRun(ctx, tx, r, dr, "Merge queue push failed: "+why)
	})
	if err == nil {
		flushEnded()
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
		e.reconcileDependenciesBestEffort(ctx)
	}
	return err
}

func (e *Engine) cancelDirectRun(ctx context.Context, tx pgx.Tx, r run, reason string) error {
	dr, err := loadDirectRun(ctx, tx, r.ID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if dr.Phase == DirectPhaseSucceeded || dr.Phase == DirectPhaseFailed {
		return nil
	}
	from := dr.Phase
	dr.Phase = DirectPhaseFailed
	dr.ActiveCommandID = nil
	dr.Error = "canceled"
	if reason != "" {
		dr.Error = "canceled: " + reason
	}
	if err := e.saveDirectRun(ctx, tx, dr); err != nil {
		return err
	}
	return e.recordDirectTransition(ctx, tx, dr, from, DirectPhaseFailed, dr.Error, dr.HeadSHA, 0)
}

// ReconcileDirectRuns ensures restart durability: any active direct coding run whose host command
// finished or expired while the server was down is replayed through CommandUpdated.
func (e *Engine) ReconcileDirectRuns(ctx context.Context) error {
	at := e.Now()
	rows, err := e.p.Query(ctx, `SELECT d.active_command_id::text FROM workflow_direct_runs d
		JOIN commands c ON c.id = d.active_command_id
		WHERE d.phase NOT IN ('succeeded', 'failed', 'parked_signoff')
		  AND (c.status IN ('succeeded', 'failed', 'expired') OR c.expires_at <= $1)
		ORDER BY d.updated_at LIMIT 200`, at)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := e.reg.ExpireCommands(ctx, ids, at); err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := e.CommandUpdated(ctx, id); err != nil {
			failures = append(failures, fmt.Errorf("direct run command %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func directBuilderPrompt(r run) string {
	var b strings.Builder
	b.WriteString("You are the Builder for this V2 coding workflow run.\n\n")
	b.WriteString("Task:\n")
	b.WriteString(strings.TrimSpace(r.Input))
	b.WriteString("\n\nRules:\n")
	b.WriteString("- Follow the repository's AGENTS.md (work test-first where applicable).\n")
	b.WriteString("- Do NOT run git push or open pull requests; Intelligence runs deterministic checks, independent review, risk sign-off, and merge-queue landing automatically after you commit.\n")
	b.WriteString("- Keep the change minimal, clean, well-tested, and free of private strings or scratch artifacts.\n")
	b.WriteString("- Stage and commit your work cleanly on the current branch (`git status` must be clean) before ending your turn.\n")
	if extra := strings.TrimSpace(r.Def.Orchestrator.Instructions); extra != "" {
		b.WriteString("\nAdditional workflow guidance:\n")
		b.WriteString(extra)
		b.WriteString("\n")
	}
	return b.String()
}

func directCheckFailurePrompt(checkName, truncatedOutput string, retry, maxRetries int) string {
	return fmt.Sprintf("Deterministic verification failed on check %q (retry %d of %d).\n\n"+
		"Truncated failure output:\n```\n%s\n```\n\n"+
		"Fix the root cause cleanly, verify locally, and commit cleanly (`git status` clean) before ending your turn. Do not push.",
		checkName, retry, maxRetries, strings.TrimSpace(truncatedOutput))
}

func directReviewSendBackPrompt(verdict runner.DirectReviewVerdict, sendBack, maxSendBacks int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Independent review requested changes (send-back %d of %d).\n\n", sendBack, maxSendBacks)
	if verdict.Summary != "" {
		fmt.Fprintf(&b, "Summary: %s\n\n", verdict.Summary)
	}
	b.WriteString("Blocking findings to fix:\n")
	for _, item := range verdict.Blockers {
		fmt.Fprintf(&b, "- %s\n", item)
	}
	if len(verdict.Followups) > 0 {
		b.WriteString("\nNon-blocking follow-ups (optional, do not expand scope):\n")
		for _, item := range verdict.Followups {
			fmt.Fprintf(&b, "- %s\n", item)
		}
	}
	b.WriteString("\nFix every blocking finding with targeted regression tests, keep changes focused, and commit cleanly (`git status` clean). Do not push.")
	return b.String()
}

func directReviewerPrompt(r run, dr directRun) string {
	var b strings.Builder
	diffSpec := dr.HeadSHA
	if dr.BaseSHA != "" {
		diffSpec = dr.BaseSHA + ".." + dr.HeadSHA
	}
	fmt.Fprintf(&b, "You are the independent fresh Combined Reviewer (round %d) for commit %s (diff range %s).\n\n",
		dr.ReviewRound, dr.HeadSHA, diffSpec)
	b.WriteString("Task requested:\n")
	b.WriteString(strings.TrimSpace(r.Input))
	b.WriteString("\n\n")
	if dr.ReviewRound > 1 && len(dr.PriorBlockers) > 0 {
		b.WriteString("RE-REVIEW SCOPE (STRICT):\n")
		b.WriteString("Check ONLY whether the prior blocking findings below are resolved and whether the fix introduced any regressions. Do NOT raise new unrelated nits or broaden scope.\n")
		b.WriteString("Prior blockers:\n")
		for _, item := range dr.PriorBlockers {
			fmt.Fprintf(&b, "- %s\n", item)
		}
		b.WriteString("\n")
	} else {
		b.WriteString("Inspect the verified diff (`git diff " + diffSpec + "`) and check all three dimensions:\n")
		b.WriteString("(i) Correctness / scope + meaningful tests: implements the task accurately, handles real edge cases, and includes meaningful non-tautological tests.\n")
		b.WriteString("(ii) Codebase fit / simplicity: follows repository conventions, stays minimal and clear, avoids bloat.\n")
		b.WriteString("(iii) Risk / hygiene: no security flaws, credential/private-data leaks, unsafe migrations, or hidden side effects.\n\n")
	}
	b.WriteString("Verdict policy:\n")
	b.WriteString("- Do NOT edit files or create commits.\n")
	b.WriteString("- ONLY real bugs, missing requirements, security/hygiene issues, or clear bloat fail the review.\n")
	b.WriteString("- Minor style nits or optional improvements belong under FOLLOWUPS and must NOT fail the review.\n\n")
	b.WriteString("End your final message with this exact block:\n")
	b.WriteString("VERDICT: PASS or FAIL\n")
	b.WriteString("SUMMARY: <concise 1-line summary>\n")
	b.WriteString("BLOCKERS:\n- <none, or one line per real blocker>\n")
	b.WriteString("FOLLOWUPS:\n- <none, or one line per non-blocking nit>\n")
	return b.String()
}

func directSignoffAskNote(r run, dr directRun, d signoff.Decision, change *signoff.Diff) string {
	var b strings.Builder
	fmt.Fprintf(&b, "High-risk change requires human sign-off before merging commit `%s`.\n\n", shortSha(dr.HeadSHA))
	b.WriteString("**Risk reasons:**\n")
	for _, reason := range d.Reasons {
		fmt.Fprintf(&b, "- %s\n", reason)
	}
	if dr.LastReviewSummary != "" {
		fmt.Fprintf(&b, "\n**Combined review:** %s\n", dr.LastReviewSummary)
	}
	if change != nil && len(change.Files) > 0 {
		b.WriteString("\n**Changed files:**\n")
		limit := min(len(change.Files), 20)
		for _, f := range change.Files[:limit] {
			fmt.Fprintf(&b, "- `%s` (%s, +%d/-%d)\n", f.Path, f.Status, f.Added, f.Deleted)
		}
		if len(change.Files) > limit {
			fmt.Fprintf(&b, "- … and %d more\n", len(change.Files)-limit)
		}
	}
	if len(dr.Followups) > 0 {
		b.WriteString("\n**Reviewer follow-ups (non-blocking):**\n")
		for _, item := range dr.Followups {
			fmt.Fprintf(&b, "- %s\n", item)
		}
	}
	b.WriteString("\nApprove sign-off to push directly to the merge queue, or reply with changes to resume the Builder.")
	return b.String()
}
