package workflow

import (
	"context"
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
	Title         string // the run's title: the schedule's name
	Input         string
	Host          string // "" (the workflow's host), HostAuto, or one of the account's hosts
	Repo          string // explicit repository for a match-project workflow, or ""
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
	id, err := e.startRunWithDepsAndSecretsTx(ctx, tx, account, sr.WorkflowID, sr.Input, strings.TrimSpace(sr.Host), strings.TrimSpace(sr.Repo), sr.RequestedAt, deps, nil)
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
