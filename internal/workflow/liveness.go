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
// these is idle, and so is one whose container is not running. An idle run's orchestrator, in the
// container's own Paseo daemon, is asked to continue on V1's schedule (two minutes into the idle
// window, then ten), through the same agent command path as moves and answers; one still idle
// twelve minutes in stalls. A run whose container is not running cannot be asked: it stalls
// twelve minutes in, and Resume restarts its container.

// containerStallEligible mirrors stallEligible for the container runtime. A run whose land waits for its
// turn was told to end its turn, and hears when it landed. So was one whose change is in
// the merge queue, or whose gate's checks run.
const containerStallEligible = `r.runtime='container' AND r.status='running' AND r.pending_command IS NULL
 AND r.start_retry_at IS NULL AND NOT r.start_retry_queued
 AND NOT EXISTS (SELECT 1 FROM workflow_direct_runs d WHERE d.run_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM repo_land_requests q WHERE q.run_id=r.id AND (q.status='waiting' OR ` + handedOver + `))
 AND NOT ` + checksRunning + ` AND ` + notWaitingOnLiveRun

// ContainerStallAfter is the existing schedule's stall: twelve unchanged idle minutes.
const ContainerStallAfter = 12 * time.Minute

// Liveness states (run_liveness_at). Only these two count toward a stall; every other state
// either shows work or says nothing about the run (it has no container yet, is starting or
// stopping, its gateway is down, or its host sends no samples: the scheduler's case).
// LivenessNoContainer (none yet, or removed) is Resume's: it restarts the run's container.
const (
	LivenessIdle          = "idle"
	LivenessContainerDown = "container_down"
	LivenessNoContainer   = "no_container"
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
	containerContinue                                // idle: ask the orchestrator to continue
	containerMarkStalled                             // idle for ContainerStallAfter
)

// decideContainerStall is the container watchdog's decision for one observation, given the
// continuations already sent in this idle window: clear the idle window (the run is not idle),
// start it (newly idle, or idle differently), wait, continue (V1's schedule), or mark stalled.
func decideContainerStall(state string, since *time.Time, sameObservation bool, sent int, now time.Time) containerStallAction {
	switch {
	case !livenessCountsIdle(state):
		return containerClearIdle
	case since == nil || !sameObservation:
		return containerStartIdle
	case state == LivenessContainerDown:
		// Nothing in a stopped container can be asked to continue.
		if now.Sub(*since) >= ContainerStallAfter {
			return containerMarkStalled
		}
		return containerWait
	}
	switch action, _ := decideStallAction(true, true, sent, now.Sub(*since)); action {
	case stallContinue:
		return containerContinue
	case stallMarkStalled:
		return containerMarkStalled
	case stallClearIdle, stallWait:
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
	var paused bool
	if err := tx.QueryRow(ctx, `SELECT idle_observation,idle_since,`+stillPausedSQL+`,
 (SELECT event_id FROM workflow_run_latest_transition WHERE run_id=$1) FROM workflow_runs r WHERE id=$1`, r.ID).Scan(&previous, &since, &paused, &event); err != nil {
		return err
	}
	modelWait, err := hasOpenModelWait(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if modelWait {
		state = "model_wait" // waiting for a model's quota is not idleness
	}
	if paused && state == LivenessIdle {
		state = "paused" // clear the idle window, but still surface a dead container
	}
	// A lifecycle transition starts a new window, as in V1.
	observation := "liveness:" + state
	if event != nil {
		observation += ":" + strconv.FormatInt(*event, 10)
	}
	// As in V1, a step's transition gets two continuations in all: a run that wakes briefly and
	// goes idle again each time still stalls.
	sent := 0
	if event != nil {
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM workflow_run_continuations WHERE run_id=$1 AND event_id=$2",
			r.ID, *event).Scan(&sent); err != nil {
			return err
		}
	}
	action := decideContainerStall(state, since, observation == previous, sent, now)
	if action == containerContinue && (event == nil || r.Orchestrator == "") {
		// Nothing to continue yet: wait out the schedule, which then stalls the run.
		action = decideContainerStall(state, since, observation == previous, 2, now)
	}
	switch action {
	case containerWait:
		return nil
	case containerContinue:
		if event == nil {
			return nil
		}
		return e.continueRun(ctx, tx, r, *event, sent+1, nil)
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
		reason := "Stalled: the run made no gateway call, held no stream and used under 2% of a CPU for twelve minutes after ten quiet ones, and two continuations sent to its orchestrator did not wake it. Inspect its agents before continuing."
		if state == LivenessContainerDown {
			p := ""
			if phase != nil {
				p = " (phase " + *phase + ")"
			}
			reason = "Stalled: the run's container is not running" + p + " and has not come back for twelve minutes. Inspect the container, then Resume restarts it from its last checkpoint."
		}
		if err := e.event(ctx, tx, r, "stalled", ptr(r.Step), nil, reason); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workflow_runs SET status='stalled',error=$2,updated_at=$3 WHERE id=$1`, r.ID, reason, now)
		return err
	}
	return nil
}

// resumeContainer is Resume for a stalled V2 container run. An idle orchestrator in a running
// container is asked to continue, as Resume asks a V1 run's; a container that is working again
// just has its run running again; a container that is not running (or gone) is restarted: the run
// goes back to its pool, and its next container restores the last checkpoint, where a new
// orchestrator goes on from the current step (the scheduler's lost-host path). Anything else (the
// container starting or stopping, its gateway down, its host silent) is refused until it settles.
func (e *Engine) resumeContainer(ctx context.Context, tx pgx.Tx, r run) error {
	now := e.Now()
	var state string
	var phase *string
	if err := tx.QueryRow(ctx, `SELECT state, phase FROM run_liveness_at($1, $2)`, r.ID, now).Scan(&state, &phase); err != nil {
		return err
	}
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT pending_command IS NOT NULL FROM workflow_runs WHERE id = $1`, r.ID).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return conflict("this run has a command in flight: wait for it before Resume")
	}
	who := ""
	if actor := apiActorFrom(ctx); actor.KeyID != "" {
		who = fmt.Sprintf(" by API key %q", actor.KeyName)
	}
	switch state {
	case LivenessNoContainer, LivenessContainerDown:
		return e.restartContainer(ctx, tx, r, state, phase, who)
	case LivenessIdle:
		if r.Orchestrator == "" {
			return conflict("this run's container has no orchestrator to continue yet")
		}
		var event int64
		if err := tx.QueryRow(ctx, "SELECT event_id FROM workflow_run_latest_transition WHERE run_id=$1", r.ID).Scan(&event); err != nil {
			return err
		}
		if err := e.event(ctx, tx, r, "resume", ptr(r.Step), nil, "Resumed"+who+": asked the orchestrator in the run's container to continue."); err != nil {
			return err
		}
		if err := e.continueRun(ctx, tx, r, event, 1, nil); err != nil {
			return err
		}
	case "streaming", "calling", "working_silently":
		if err := e.event(ctx, tx, r, "resume", ptr(r.Step), nil,
			fmt.Sprintf("Resumed%s: the run's container is working again (%s), so no continuation was sent.", who, state)); err != nil {
			return err
		}
	default:
		return conflict("Resume needs the run's container idle, working, or stopped; it is %s. Try again once it settles.", state)
	}
	_, err := tx.Exec(ctx, `UPDATE workflow_runs SET status='running',error='',updated_at=$2,idle_since=NULL,idle_observation='' WHERE id=$1`, r.ID, now)
	return err
}

// restartContainer sends a stalled container run whose container is not running back to its pool,
// as the scheduler does with a run whose host was lost: the next pass places it again (preferring
// its workflow's last host), LaunchContainer creates its next container generation, which restores
// the run's last checkpoint into a new checkout (or keeps the host's surviving one), and a new
// orchestrator starts there on the current step.
func (e *Engine) restartContainer(ctx context.Context, tx pgx.Tx, r run, state string, phase *string, who string) error {
	now := e.Now()
	var pool string
	err := tx.QueryRow(ctx, `UPDATE run_placements SET host = NULL, gpu_uuids = '{}', queued_at = $2, queue_reason = ''
		WHERE run_id = $1 RETURNING pool`, r.ID, now).Scan(&pool)
	if errors.Is(err, pgx.ErrNoRows) {
		return conflict("this run's container is not running (%s), and the run has no placement to restart it from", state)
	}
	if err != nil {
		return err
	}
	why := state
	if phase != nil && *phase != "" {
		why += ", phase " + *phase
	}
	text := fmt.Sprintf("Resumed%s: the run's container is not running (%s), so the run goes back to pool %q to restart its container from its last checkpoint; a new orchestrator goes on from the current step.", who, why, pool)
	if err := e.event(ctx, tx, r, "resume", ptr(r.Step), nil, text); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET status = 'queued', host = '', queue_reason = 'Restarting its container (Resume)', error = '',
		idle_since = NULL, idle_observation = '', pending_command = NULL, updated_at = $2 WHERE id = $1`, r.ID, now)
	return err
}
