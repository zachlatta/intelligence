package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// EmailReplyRule reaches every email workflow's orchestrator prompt (OrchestratorPrompt), including
// workflows saved before it changed, and every follow-up's input (email.Service), so resumed agents
// and email continuations get the current rule too.
const EmailReplyRule = `For follow-up email replies, compare your answer with earlier sent replies in the thread. ` +
	`Use "Correction:" only when an earlier sent reply in the thread was wrong about the same question: a wrong fact, number, date, link, or a recommendation that was wrong under the criteria Zach had given. In that sentence, say what was wrong and what is right. ` +
	`When Zach's new email adds or changes a criterion ("cheaper", "open source", "anything more modern?", "what about X?"), the earlier reply was not wrong: do not say "Correction:". Answer the new ask directly and name the criterion in the first sentence, for example "For a free, open-source option: ...". ` +
	`When Zach asks which option to choose (apps, products, hotels, services, models), the first reply puts the recommendation first, then a ranked HTML table of 3 to 5 options with the facts that decide the choice (price, licence, platforms and the criteria he named), so later criteria can be answered from the same table. "Any other options?" gets more rows, not one new pick. ` +
	`Use "Done" or "Changed" only for an action actually taken outside the email (a booking, payment or message sent). For a hypothetical or recalculation, say "Nothing was changed". ` +
	`When asked "did you do it" or "do I need to do anything", the first words must be yes/no, answering that question directly; put any Correction: explanation immediately after that answer. ` +
	`Read the entire thread before answering. Answer this new email once; earlier sent answers do not count as delivery of this follow-up. Pass these rules to every worker.`

// ContinueEmailTx reserves a separate request/answer lifecycle with the same agent,
// on the earlier workflow version. Admission and startup use the ordinary engine paths. It
// continues only a V1 (paseo) run whose workflow is still on V1: after a switch of runtime the
// follow-up must start fresh on the current version (ok false), never keep the old environment.
// One V1 version to the next still resumes, as it always has.
//
// It works in a savepoint, undone unless the run continues, which gives up the locks taken to look
// at the earlier run: its caller then starts a run in the same tx, and that locks the workflow
// before any queue (lockQueue).
func (e *Engine) ContinueEmailTx(ctx context.Context, tx pgx.Tx, account int64, previous, input string, requestedAt time.Time) (string, bool, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	id, ok, err := e.continueEmailTx(ctx, sp, account, previous, input, requestedAt)
	if err != nil || !ok {
		return "", false, errors.Join(err, sp.Rollback(ctx))
	}
	return id, true, sp.Commit(ctx)
}

func (e *Engine) continueEmailTx(ctx context.Context, tx pgx.Tx, account int64, previous, input string, requestedAt time.Time) (string, bool, error) {
	if err := agenttext.Validate(input); err != nil {
		return "", false, credentialRefusal(err)
	}
	if !uuidRe.MatchString(previous) {
		return "", false, ErrNotFound
	}
	if requestedAt.IsZero() {
		requestedAt = e.Now()
	}
	// Queue-before-run is also the lock order used by startup reconciliation.
	var host string
	if err := tx.QueryRow(ctx, "SELECT host FROM workflow_runs WHERE id=$1 AND account_id=$2", previous, account).Scan(&host); err != nil {
		return "", false, err
	}
	if err := ownsHost(ctx, tx, account, host); err != nil {
		return "", false, err
	}
	if err := lockQueue(ctx, tx, host); err != nil {
		return "", false, err
	}
	r, err := e.lockRun(ctx, tx, account, previous)
	if err != nil {
		return "", false, err
	}
	var finished *time.Time
	if err = tx.QueryRow(ctx, "SELECT finished_at FROM workflow_runs WHERE id=$1", r.ID).Scan(&finished); err != nil {
		return "", false, err
	}
	// Only a paseo run's orchestrator can be continued here; a container run's follow-up starts cold.
	if r.Runtime != RuntimePaseo || finished == nil || !finished.After(e.Now().Add(-24*time.Hour)) || r.Orchestrator == "" || (r.Status != Succeeded && r.Status != Failed && r.Status != Canceled) {
		return "", false, nil
	}
	current, err := currentRuntimeTx(ctx, tx, account, r.WorkflowID)
	if err != nil {
		return "", false, err
	}
	if current != r.Runtime {
		return "", false, nil
	}
	// An agent on a burst devbox goes on there only with work the system may put on one; otherwise
	// the follow-up starts fresh on the workflow's host.
	box, err := IsDevbox(ctx, tx, r.Host)
	if err != nil {
		return "", false, err
	}
	if box {
		repos, err := runPlacementRepos(ctx, tx, r)
		if err != nil {
			return "", false, err
		}
		if ok, err := devboxAllows(ctx, tx, r.work(repos)); err != nil || !ok {
			return "", false, err
		}
	}
	estimate, err := repositoryMemory(ctx, tx, account, r.Host, r.WorkflowID, r.Repo, true)
	if err != nil {
		return "", false, err
	}
	priority := r.Def.EffectivePriority()
	newRank := newRunQueueRank(priority, "", "")
	var why, admitReason string
	var yieldSetup bool
	if priority != PriorityImmediate {
		why, admitReason, yieldSetup, err = e.roomDecision(ctx, tx, r.Host, "", r.WorkflowID, r.Repo, estimate, newRank.Tier)
	} else {
		why, yieldSetup, err = e.roomImmediate(ctx, tx, r.Host, "", r.WorkflowID, r.Repo, estimate)
		if why == "" {
			admitReason = "immediate priority"
		}
	}
	if err != nil {
		return "", false, err
	}
	status := FindingProject
	if why != "" {
		status = Queued
		admitReason = ""
	} else if admitReason == "" {
		admitReason = "normal"
	}
	var id string
	err = tx.QueryRow(ctx, `INSERT INTO workflow_runs(account_id,workflow_id,version,host,title,input,status,repo,branch,workspace_id,orchestrator_id,continued_run_id,created_at,updated_at,
 requested_at,answer_expected,project_selected,estimated_memory_bytes,priority,queued_at_creation,queue_reason,admission_reason,estimated_memory_source,queue_priority_reason)
 SELECT account_id,workflow_id,version,host,$2,$3,$5,repo,branch,workspace_id,orchestrator_id,id,$4,$4,$6,true,true,$7,$8,$9,$10,$11,$12,$13 FROM workflow_runs WHERE id=$1 RETURNING id::text`, r.ID, taskName(input), input, e.Now(), status, requestedAt, estimate.Bytes, priority, why != "", why, admitReason, estimate.Source, newRank.Reason).Scan(&id)
	if err != nil {
		return "", false, err
	}
	next, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id=$1", id))
	if err != nil {
		return "", false, err
	}
	if err = e.event(ctx, tx, next, "started", nil, nil, input); err != nil {
		return "", false, err
	}
	if err = holdToGateReviews(ctx, tx, next); err != nil {
		return "", false, err
	}
	if err = e.applyStandingInputsTx(ctx, tx, next); err != nil {
		return "", false, err
	}
	if err = e.recordProject(ctx, tx, next, r.Repo); err != nil {
		return "", false, err
	}
	if err = e.continuityEvent(ctx, tx, account, id, "email_continuation_requested", fmt.Sprintf("Follow-up to run %s: resuming its orchestrator %s", r.ID, r.Orchestrator), r.ID); err != nil {
		return "", false, err
	}
	if why != "" {
		err = e.event(ctx, tx, next, "queued", nil, nil, why)
	} else {
		e.logAdmissionStage(next.ID, next.Host, "email_continuation", admitReason)
		e.recordAdmitted(ctx, tx, next.ID)
		next.yieldSetup = yieldSetup
		err = e.launch(ctx, tx, next)
	}
	return id, true, err
}

func (e *Engine) startEmailContinuation(ctx context.Context, tx pgx.Tx, r run) error {
	var archive *string
	if err := tx.QueryRow(ctx, "SELECT archive_command::text FROM workflow_runs WHERE id=$1", r.ContinuedRun).Scan(&archive); err != nil {
		return err
	}
	// Use the same prompt builder as a fresh launch, including live-run handoffs,
	// subscription policy, credential checks and answer-recording instructions.
	raw, err := e.orchestratorStartArgs(ctx, tx, r)
	if err != nil {
		return err
	}
	var ws hostclient.CreateWorkspaceArgs
	if err = json.Unmarshal(raw, &ws); err != nil {
		return err
	}
	args, _ := json.Marshal(hostclient.ContinueEmailArgs{RunID: r.ID, AgentID: r.Orchestrator, AfterCommand: archive, Text: fmt.Sprintf("Continue your earlier email task in new run %s (earlier run %s is over). Use only the NEW run ID for all workflow commands and answer records. Keep your research and earlier answers. Earlier sends do not answer this new request.\n\n%s", r.ID, r.ContinuedRun, ws.Agent.Prompt)})
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.ContinueEmailKind, args, replyTTL, e.Now())
	if err != nil {
		return credentialRefusal(err)
	}
	if _, err = tx.Exec(ctx, "UPDATE workflow_runs SET status='running',pending_command=$2,updated_at=$3 WHERE id=$1", r.ID, c.ID, e.Now()); err != nil {
		return err
	}
	if err = e.event(ctx, tx, r, "workspace", nil, nil, r.Orchestrator); err != nil {
		return err
	}
	r.Status = Running
	return e.refreshActivity(ctx, tx, r)
}

func (e *Engine) emailContinued(ctx context.Context, tx pgx.Tx, r run, c fleet.Command, res hostclient.CommandResult) error {
	over := r.Status == Succeeded || r.Status == Failed || r.Status == Canceled
	if !over {
		if moved, err := movedByOrchestrator(ctx, tx, r.ID); err != nil {
			return err
		} else if moved { // it has the prompt, whatever the host says of the send
			if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET pending_command=NULL WHERE id=$1", r.ID); err != nil {
				return err
			}
			if err := e.holdBehind(ctx, tx, c.ID); err != nil {
				return err
			}
			if err := e.recordContinued(ctx, tx, r); err != nil {
				return err
			}
			if err := e.lateAgentResult(ctx, tx, c, res); err != nil {
				return err
			}
			return e.sendHeld(ctx, tx, r.ID)
		}
	}
	if c.Status == hostclient.CommandSucceeded {
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET pending_command=NULL WHERE id=$1", r.ID); err != nil {
			return err
		}
		if err := e.recordContinued(ctx, tx, r); err != nil {
			return err
		}
		return e.deliverQueuedInputs(ctx, tx, r, nil)
	}
	// A late delivery result cannot undo a lifecycle decision already made by the agent.
	if over {
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET pending_command=NULL WHERE id=$1", r.ID); err != nil {
			return err
		}
		return e.event(ctx, tx, r, "error", nil, nil, "Late email continuation delivery result: "+c.Error)
	}
	if err := e.holdBehind(ctx, tx, c.ID); err != nil {
		return err
	}
	resent, err := promptResent(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if resent {
		if replace, err := replaceable(ctx, tx, r, c, res); err != nil {
			return err
		} else if replace {
			// The first may have been acted on: the replacement is told so (lostContext).
			return e.loseOrchestrator(ctx, tx, r, c.Error)
		}
	}
	if c.Status == hostclient.CommandExpired && c.SentAt.IsZero() {
		res.NotDelivered, res.FailureStage = true, "never sent" // no host ever took it
	}
	// A second delivery that failed before sending says nothing about the first.
	if !resent && (res.AgentGone || res.NotDelivered && c.Attempts <= 1) {
		// Additional emails are in r.Input and reach the replacement's first prompt; the other
		// inputs follow once it has started (deliverQueuedInputs).
		lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
		if err != nil {
			return err
		}
		if err := e.carried(ctx, tx, r, ofKind(lost, "message"), "redelivery", nil); err != nil {
			return err
		}
		if err := e.continuityEvent(ctx, tx, r.Account, r.ID, "email_cold_start", fmt.Sprintf("New orchestrator: the one of run %s could not be resumed before sending (%s): %s. Earlier sent answers and run notes are in the input.", r.ContinuedRun, res.FailureStage, c.Error), r.ContinuedRun); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET orchestrator_id='',workspace_id='',pending_command=NULL,launch_command=NULL,launched_at=NULL WHERE id=$1`, r.ID); err != nil {
			return err
		}
		r.Orchestrator, r.WorkspaceID = "", ""
		rk, err := runQueueRankTx(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		var why, admitReason string
		if !r.skipsQueue() {
			why, admitReason, r.yieldSetup, err = e.roomDecision(ctx, tx, r.Host, r.ID, r.WorkflowID, r.Repo, r.estimate(), rk.Tier)
		} else {
			why, r.yieldSetup, err = e.roomImmediate(ctx, tx, r.Host, r.ID, r.WorkflowID, r.Repo, r.estimate())
			if why == "" {
				admitReason = r.skipReason()
			}
		}
		if err != nil {
			return err
		}
		if why != "" {
			if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET status='queued',queue_reason=$2,queue_priority_reason=$3 WHERE id=$1", r.ID, why, rk.Reason); err != nil {
				return err
			}
			return e.event(ctx, tx, r, "queued", nil, nil, why)
		}
		if err := e.recordAdmission(ctx, tx, r.ID, r.Host, "email_cold_start", admitReason, rk.Reason); err != nil {
			return err
		}
		return e.launch(ctx, tx, r)
	}
	// An uncertain send must never launch a competing answering agent.
	return e.stallUncertain(ctx, tx, r, c, resent)
}

// EmailColdStartTx records that follow-up run started a new orchestrator although it replies
// to previous, which finished too long ago, had no orchestrator to resume, or ran on another
// runtime than the workflow's current version.
func (e *Engine) EmailColdStartTx(ctx context.Context, tx pgx.Tx, account int64, run, previous string) error {
	reason := fmt.Sprintf("New orchestrator: run %s finished over 24 hours ago, had none, or ran on a burst devbox this work may not use.", previous)
	var prevRuntime, nextRuntime string
	var prevVersion, nextVersion int
	err := tx.QueryRow(ctx, `SELECT p.runtime, p.version, n.runtime, n.version FROM workflow_runs p, workflow_runs n
		WHERE p.id = $1 AND p.account_id = $3 AND n.id = $2 AND n.account_id = $3`, previous, run, account).Scan(&prevRuntime, &prevVersion, &nextRuntime, &nextVersion)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err == nil && prevRuntime != nextRuntime {
		reason = fmt.Sprintf("New orchestrator on %s: run %s ran on %s (workflow version %d); the workflow is now %s (version %d), so this follow-up started fresh there. No agent, workspace, access or sent answer of run %s carries over; earlier sent answers and run notes are in the input.",
			runtimeLabel(nextRuntime), previous, runtimeLabel(prevRuntime), prevVersion, runtimeLabel(nextRuntime), nextVersion, previous)
	}
	return e.EmailColdStartReasonTx(ctx, tx, account, run, previous, reason)
}

// runtimeLabel is how a run page names runtime: V1 (paseo) or V2 (container).
func runtimeLabel(runtime string) string {
	if runtime == RuntimeContainer {
		return "V2"
	}
	return "V1"
}

// currentRuntimeTx is the runtime a new run of workflowID would be on: its current version's.
// A deleted (or missing) workflow is on no runtime ("").
func currentRuntimeTx(ctx context.Context, tx pgx.Tx, account int64, workflowID string) (string, error) {
	d, err := currentDefinitionTx(ctx, tx, account, workflowID)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return d.EffectiveRuntime(), nil
}

func currentDefinitionTx(ctx context.Context, tx pgx.Tx, account int64, workflowID string) (Definition, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT v.definition FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $1 AND w.account_id = $2 AND w.deleted_at IS NULL`, workflowID, account).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Definition{}, ErrNotFound
	}
	if err != nil {
		return Definition{}, err
	}
	var d Definition
	if err := json.Unmarshal(raw, &d); err != nil {
		return Definition{}, err
	}
	return d.normalized(), nil
}

// FollowUpModelHostTx is the host a model named for a follow-up of workflowID is checked against:
// where a fresh run of its current version starts. That is the workflow's host for V1 (the
// account's every host when it is placed), and the account's every host for V2, whose agents
// call their models through the gateway, not a host's own logins.
func (e *Engine) FollowUpModelHostTx(ctx context.Context, tx pgx.Tx, account int64, workflowID string) (string, error) {
	d, err := currentDefinitionTx(ctx, tx, account, workflowID)
	if err != nil {
		return "", err
	}
	if d.IsV2() || d.Host == HostAuto {
		return "", nil
	}
	return d.Host, nil
}

// EmailColdStartReasonTx records an email_cold_start event with a custom explanation linking to previous.
func (e *Engine) EmailColdStartReasonTx(ctx context.Context, tx pgx.Tx, account int64, run, previous, reason string) error {
	return e.continuityEvent(ctx, tx, account, run, "email_cold_start", reason, previous)
}

// FollowUpRun starts a continuation of a finished run from the run page. When provider and model
// are supplied, it starts a new orchestrator cold with that override and records a model_override
// event; otherwise it resumes the previous orchestrator when eligible, or cold-starts on the
// workflow's default model.
func (e *Engine) FollowUpRun(ctx context.Context, account int64, previous, text, provider, model string) (string, error) {
	if err := agenttext.Validate(text); err != nil {
		return "", credentialRefusal(err)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", bad("follow-up needs text")
	}
	if strings.ContainsRune(text, 0) {
		return "", bad("follow-up cannot contain a NUL character")
	}
	if !uuidRe.MatchString(previous) {
		return "", ErrNotFound
	}
	var id string
	err := e.CheckingRepository(ctx, func(ctx context.Context) (err error) {
		id, err = e.followUpRun(ctx, account, previous, text, provider, model)
		return err
	})
	return id, err
}

func (e *Engine) followUpRun(ctx context.Context, account int64, previous, text, provider, model string) (string, error) {
	ctx, flushPushes := e.CollectPushes(ctx)
	var id string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var workflowID, status, prevInput string
		var deleted bool
		err := tx.QueryRow(ctx, `SELECT r.workflow_id::text, r.status, r.input, w.deleted_at IS NOT NULL
			FROM workflow_runs r JOIN workflows w ON w.id = r.workflow_id
			WHERE r.id = $1 AND r.account_id = $2`, previous, account).Scan(&workflowID, &status, &prevInput, &deleted)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if deleted {
			return conflict("the workflow of this run was deleted")
		}
		if status != Succeeded && status != Failed && status != Canceled {
			return conflict("follow-ups can only be sent to a finished run (%s)", status)
		}
		history, err := followUpRunHistoryTx(ctx, tx, account, previous)
		if err != nil {
			return err
		}
		fullInput := fmt.Sprintf("%s\n\nFollow-up to earlier run %s (%s).\n\nEarlier run request:\n%s\n\n%s",
			text, previous, status, prevInput, history)
		now := e.Now()
		if strings.TrimSpace(provider) != "" || strings.TrimSpace(model) != "" {
			host, err := e.FollowUpModelHostTx(ctx, tx, account, workflowID)
			if err != nil {
				return err
			}
			ov, err := e.ValidateManualModelOverride(ctx, tx, account, host, provider, model)
			if err != nil {
				return err
			}
			id, err = e.StartRunWithOverrideTx(ctx, tx, account, workflowID, fullInput, now, ov)
			if err != nil {
				return err
			}
			reason := fmt.Sprintf("New orchestrator: manual follow-up to run %s with model %s/%s.", previous, ov.Provider, ov.Model)
			if err := e.EmailColdStartReasonTx(ctx, tx, account, id, previous, reason); err != nil {
				return err
			}
			overrideMsg := fmt.Sprintf("Manual model override: switched orchestrator to %s/%s (follow-up to run %s)", ov.Provider, ov.Model, previous)
			return e.RecordModelOverrideTx(ctx, tx, account, id, previous, overrideMsg)
		}
		continuedID, ok, err := e.ContinueEmailTx(ctx, tx, account, previous, fullInput, now)
		if err != nil {
			return err
		}
		if ok {
			id = continuedID
			return nil
		}
		id, err = e.StartRunTx(ctx, tx, account, workflowID, fullInput, now)
		if err != nil {
			return err
		}
		return e.EmailColdStartTx(ctx, tx, account, id, previous)
	})
	if err == nil {
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	return id, err
}

func followUpRunHistoryTx(ctx context.Context, tx pgx.Tx, account int64, runID string) (string, error) {
	rows, err := tx.Query(ctx, `SELECT kind, text FROM workflow_run_events
		WHERE account_id = $1 AND run_id = $2 AND kind IN ('done', 'next', 'ask', 'reply', 'fail', 'input', 'model_override')
		ORDER BY id`, account, runID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	b.WriteString("Earlier run notes and events (quoted evidence):\n")
	for rows.Next() {
		var kind, text string
		if err := rows.Scan(&kind, &text); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "\nRun %s (%s):\n%s\n", runID, kind, text)
	}
	return b.String(), rows.Err()
}

// continuityEvent records a follow-up's link to the earlier run, readable in SQL and on the run page.
func (e *Engine) continuityEvent(ctx context.Context, tx pgx.Tx, account int64, run, kind, text, previous string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_events(run_id,account_id,at,kind,text,continued_run_id) VALUES($1,$2,$3,$4,$5,$6)`, run, account, e.Now(), kind, text, previous); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(run))
	return err
}
