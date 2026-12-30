package workflow

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

// ContainerAgentsRestarted records that the Paseo daemon in container run runID's container ended, and every agent with
// it, for the times-th time. It was started again, so the run's orchestrator is told at once, and need not be found idle
// first; or, with gone, it was not, and the run stalls.
func (e *Engine) ContainerAgentsRestarted(ctx context.Context, account int64, runID string, times int, gone bool) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := e.lockQueueAndRun(ctx, tx, account, runID)
		if err != nil {
			return err
		}
		const why = "This happens when the container runs out of memory, or when something in it ends every process of that name."
		text := fmt.Sprintf("The agent service in the run's container ended and was started again (time %d). %s", times, why)
		if gone {
			text = fmt.Sprintf("The agent service in the run's container ended again, after %d new starts, and is not started any more: no agent in it can go on. %s", times, why)
		}
		if err := e.event(ctx, tx, r, "container", ptr(r.Step), nil, text); err != nil {
			return err
		}
		if !gone && r.Status == Running && r.Orchestrator != "" {
			if err := e.messageLocked(ctx, tx, r, "The agent service in this run's container ended and was started again",
				"Every agent in the container stopped in the middle of its turn, you too. "+why+" Your files are as they were. "+
					"Look at which of your agents were at work and have each go on, and run what needs much memory in smaller parts, one at a time."); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
		return err
	})
}
