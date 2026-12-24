package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ScheduledRun is one run a workflow schedule starts (internal/schedule): the schedule's workflow,
// input and placement, as a run started by hand would have them.
type ScheduledRun struct {
	ScheduleID    string
	QueuePriority string // "scheduled" (default) or "normal"
	WorkflowID    string
	Title         string               // the run's title: the schedule's name
	Input         func(v2 bool) string // what the run is told, for a V2 run or a V1 one
	Host          string               // "" (the workflow's host), HostAuto, or one of the account's hosts
	Repo          string               // explicit repository for a match-project workflow, or ""
	Override      OrchestratorOverride
	DependsOn     []string // runs it waits for (on_any_finish): the overlap policy "queue"
	RequestedAt   time.Time
}

// scheduledRunContext is the schedule starting a run: its id and queue priority.
type scheduledRunContext struct {
	scheduleID    string
	queuePriority string
}

type scheduledRunCtxKey struct{}

// withScheduledRun marks ctx as starting a run of schedule scheduleID.
func withScheduledRun(ctx context.Context, scheduleID, queuePriority string) context.Context {
	return context.WithValue(ctx, scheduledRunCtxKey{}, scheduledRunContext{
		scheduleID:    scheduleID,
		queuePriority: strings.TrimSpace(queuePriority),
	})
}

func scheduledRunFrom(ctx context.Context) scheduledRunContext {
	v, _ := ctx.Value(scheduledRunCtxKey{}).(scheduledRunContext)
	return v
}

// StartScheduledRunTx starts sr in tx, through the same path as any other run, and records the
// schedule on it (workflow_runs.schedule_id). A Refusal or ErrNotFound says the engine will not
// start it; tx is then unusable for this run, so callers start it in a savepoint.
func (e *Engine) StartScheduledRunTx(ctx context.Context, tx pgx.Tx, account int64, sr ScheduledRun) (string, error) {
	if !uuidRe.MatchString(sr.ScheduleID) {
		return "", bad("schedule %q is not a schedule id", sr.ScheduleID)
	}
	ctx = withExplicitTitle(ctx, strings.TrimSpace(sr.Title))
	ctx = WithOrchestratorOverride(withScheduledRun(ctx, sr.ScheduleID, sr.QueuePriority), sr.Override)
	var deps []resolvedDep
	if len(sr.DependsOn) > 0 {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return "", err
		}
		var err error
		if deps, err = resolveDependencies(ctx, tx, account, sr.DependsOn, DependencyOnAnyFinish); err != nil {
			return "", err
		}
	}
	v2, err := workflowIsV2Tx(ctx, tx, account, sr.WorkflowID)
	if err != nil {
		return "", err
	}
	id, err := e.startRunWithDepsAndSecretsTx(ctx, tx, account, sr.WorkflowID, sr.Input(v2), strings.TrimSpace(sr.Host), strings.TrimSpace(sr.Repo), sr.RequestedAt, deps, nil)
	if err != nil {
		return "", err
	}
	// A V1 run is made with it (its place in the queue needs it); a V2 run gets it here.
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET schedule_id = $2 WHERE id = $1 AND account_id = $3 AND schedule_id IS NULL", id, sr.ScheduleID, account); err != nil {
		return "", err
	}
	return id, nil
}

// AfterScheduledStarts sends the failure alerts committed starts recorded (a run that failed at
// once), as the other start paths do after their transaction.
func (e *Engine) AfterScheduledStarts(ctx context.Context) {
	e.sendFailureAlertsBestEffort(ctx)
}

// workflowIsV2Tx reports whether a run of the account's workflow started in tx is a V2 run. It
// holds the workflow's row (as the start does), so the start that follows reads the same version;
// a caller that also locks the account (lockWorkflowAccount) does so first. A workflow that is
// gone is not V2: the start refuses it.
func workflowIsV2Tx(ctx context.Context, tx pgx.Tx, account int64, workflowID string) (bool, error) {
	var def []byte
	err := tx.QueryRow(ctx, `SELECT v.definition FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $1 AND w.account_id = $2 AND w.deleted_at IS NULL FOR SHARE OF w`, workflowID, account).Scan(&def)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var d Definition
	if err := json.Unmarshal(def, &d); err != nil {
		return false, err
	}
	return d.normalized().IsV2(), nil
}

// RecordScheduleEndTx adds to run's history that it ended the schedule that started it.
func (e *Engine) RecordScheduleEndTx(ctx context.Context, tx pgx.Tx, account int64, runID, schedule, why string) error {
	text := "Ended its schedule “" + schedule + "”"
	if why != "" {
		text += ": " + why
	}
	return e.event(ctx, tx, run{ID: runID, Account: account}, "schedule_ended", nil, nil, text)
}
