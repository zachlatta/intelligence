package workflow

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// The container watchdog (V2; README, Run container liveness) is the stall watchdog for container
// runs. A container run's agents live in the container's own Paseo daemon, which the server does
// not see, so V1's agent snapshot cannot say whether it is idle. Instead it reads the run's
// liveness (run_liveness_at): the gateway's calls for the run (in flight, and the last one) and the
// container's cgroup CPU. A run that holds a stream, made a call in the last ten minutes or kept 2%
// of a CPU busy is working, even when it says nothing (a long test suite); a run with none of
// these is idle, and so is one whose container is not running. An idle run stalls on the
// existing schedule: twelve unchanged idle minutes, measured from idle_since. It sends no
// continuation: the server cannot yet reach a container's orchestrator.

// containerStallEligible mirrors stallEligible for the container runtime.
const containerStallEligible = `r.runtime='container' AND r.status='running' AND r.pending_command IS NULL
 AND r.start_retry_at IS NULL AND NOT r.start_retry_queued`

// ContainerStallAfter is the existing schedule's stall: twelve unchanged idle minutes.
const ContainerStallAfter = 12 * time.Minute

// Liveness states (run_liveness_at). Only these two count toward a stall; every other state
// either shows work or says nothing about the run (it has no container yet, is starting or
// stopping, its gateway is down, or its host sends no samples: the scheduler's case).
const (
	LivenessIdle          = "idle"
	LivenessContainerDown = "container_down"
)

// livenessCountsIdle reports whether a run in state is idle for the stall schedule.
func livenessCountsIdle(state string) bool {
	return state == LivenessIdle || state == LivenessContainerDown
}

// containerStallAction is what the container watchdog does with one observation.
type containerStallAction uint8

const (
	containerClearIdle   containerStallAction = iota // not idle: close the idle window
	containerStartIdle                               // newly idle, or idle differently: open it
	containerWait                                    // idle, not yet for long enough
	containerMarkStalled                             // idle for ContainerStallAfter
)

// decideContainerStall is the container watchdog's decision for one observation: clear the idle
// window (the run is not idle), start it (newly idle, or idle differently), wait, or mark stalled.
func decideContainerStall(state string, since *time.Time, sameObservation bool, now time.Time) containerStallAction {
	switch {
	case !livenessCountsIdle(state):
		return containerClearIdle
	case since == nil || !sameObservation:
		return containerStartIdle
	case now.Sub(*since) >= ContainerStallAfter:
		return containerMarkStalled
	}
	return containerWait
}

// ReconcileContainerStalls checks up to 100 running container runs, oldest checked first, each in
// its own transaction, and reports all failures after the batch, as ReconcileStalls does.
func (e *Engine) ReconcileContainerStalls(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT r.id::text FROM workflow_runs r WHERE `+containerStallEligible+`
 ORDER BY r.stall_checked_at NULLS FIRST,r.id LIMIT 100`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			r, err := scanRun(tx.QueryRow(ctx, runSelect+`WHERE r.id=$1 AND `+containerStallEligible+` FOR UPDATE OF r SKIP LOCKED`, id))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if r.Step < 0 || r.Step >= len(r.Def.Steps) {
				return fmt.Errorf("invalid current step %d", r.Step)
			}
			return e.reconcileContainerStall(ctx, tx, r)
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("container run %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) reconcileContainerStall(ctx context.Context, tx pgx.Tx, r run) error {
	now := e.Now()
	var state string
	var phase *string
	if err := tx.QueryRow(ctx, `SELECT state, phase FROM run_liveness_at($1, $2)`, r.ID, now).Scan(&state, &phase); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET stall_checked_at=$2,liveness=$3,liveness_at=$2 WHERE id=$1", r.ID, now, state); err != nil {
		return err
	}
	var previous string
	var since *time.Time
	var event *int64
	if err := tx.QueryRow(ctx, `SELECT idle_observation,idle_since,
 (SELECT event_id FROM workflow_run_latest_transition WHERE run_id=$1) FROM workflow_runs WHERE id=$1`, r.ID).Scan(&previous, &since, &event); err != nil {
		return err
	}
	modelWait, err := hasOpenModelWait(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if modelWait {
		state = "model_wait" // waiting for a model's quota is not idleness
	}
	// A lifecycle transition starts a new window, as in V1.
	observation := "liveness:" + state
	if event != nil {
		observation += ":" + strconv.FormatInt(*event, 10)
	}
	switch decideContainerStall(state, since, observation == previous, now) {
	case containerWait:
		return nil
	case containerClearIdle:
		if since == nil && previous == "" {
			return nil
		}
		_, err := tx.Exec(ctx, "UPDATE workflow_runs SET idle_since=NULL,idle_observation='' WHERE id=$1", r.ID)
		return err
	case containerStartIdle:
		_, err := tx.Exec(ctx, "UPDATE workflow_runs SET idle_since=$2,idle_observation=$3 WHERE id=$1", r.ID, now, observation)
		return err
	case containerMarkStalled:
		reason := "Stalled: the run made no gateway call, held no stream and used under 2% of a CPU for twelve minutes after ten quiet ones. Inspect its agents before continuing."
		if state == LivenessContainerDown {
			p := ""
			if phase != nil {
				p = " (phase " + *phase + ")"
			}
			reason = "Stalled: the run's container is not running" + p + " and has not come back for twelve minutes. Inspect the container before continuing."
		}
		if err := e.event(ctx, tx, r, "stalled", ptr(r.Step), nil, reason); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workflow_runs SET status='stalled',error=$2,updated_at=$3 WHERE id=$1`, r.ID, reason, now)
		return err
	}
	return nil
}
