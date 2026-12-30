package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// notWaitingOnLiveRun excludes a run waiting (status --waiting-on <run id>) on another live run
// of its account, such as a claim holder waiting on Zach (claim_wait.go): Intelligence wakes it
// when that run lands or ends, and a nudge while the holder is live would contradict its wait.
// Once the waited-on run is over (succeeded, failed or canceled), the predicate is true so any
// missed wake surfaces as a stall.
const notWaitingOnLiveRun = `NOT EXISTS (` + waitedRunSQL + ` AND w.status NOT IN ` + overStatuses + `)`

// waitedRunSQL finds the run that r names with --waiting-on, live or over.
const waitedRunSQL = `SELECT 1 FROM workflow_runs w WHERE w.account_id = r.account_id AND w.id <> r.id
  AND w.id = CASE WHEN lower(btrim(r.activity_waiting_on)) ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
   THEN btrim(r.activity_waiting_on)::uuid END`

// A worker wait never sets paused_at. A deliberate pause ends when the
// named run ends, even if the message announcing it was lost.
const stillPausedSQL = `r.paused_at IS NOT NULL AND NOT EXISTS (` + waitedRunSQL + ` AND w.status IN ` + overStatuses + `)`

// Startup retries and admission own their states. Recheck this predicate under
// the row lock so another reconciler cannot change eligibility between the scan and delivery.
// The watchdog reads Paseo agents, so it watches only paseo runs, and leaves alone a run waiting
// on another live run (notWaitingOnLiveRun). It wakes nobody on a burst devbox being torn down: what an
// agent commits there once its work is saved is lost with the box, and the run goes home. Nor does it
// wake the agent of a run leaving a devbox that stays up, which has ended its turn for good (onItsWayHome),
// or of one that waits for its turn to land, which callLandTurns wakes (waitsForLandTurn), or whose change is in
// the merge queue, which wakes it with the outcome (tellTrain).
const stallEligible = `r.runtime='paseo' AND r.fixed_action='' AND (r.status='running' OR (r.status='stalled' AND r.orchestrator_recovery->>'phase' IN ('waiting','archiving','creating'))) AND r.pending_command IS NULL
 AND r.start_retry_at IS NULL AND NOT r.start_retry_queued
 AND NOT EXISTS (SELECT 1 FROM hosts h WHERE h.name=r.host AND h.ephemeral AND h.draining)
 AND NOT ` + onItsWayHome + ` AND ` + notWaitingOnLiveRun + ` AND NOT ` + waitsForLandTurn + `
 AND NOT EXISTS (SELECT 1 FROM repo_land_requests q WHERE q.run_id=r.id AND ` + handedOver + `)`

// handedOver says of the land request q that its run handed the change to the merge queue and has not heard yet.
const handedOver = `(q.status='landing' AND q.handover IS NOT NULL)`

// ReconcileStalls follows RetryStarts: isolate each run and report all failures after
// processing the batch. Run locks serialize recovery with moves, replies and cancellation.
// Only a confirmed quota failure can trigger a handoff. It never advances a step.
func (e *Engine) ReconcileStalls(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT r.id::text FROM workflow_runs r WHERE `+stallEligible+`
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
			r, err := scanRun(tx.QueryRow(ctx, runSelect+`WHERE r.id=$1 AND `+stallEligible+` `+sweepLock, id))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if r.Step < 0 || r.Step >= len(r.Def.Steps) {
				return fmt.Errorf("invalid current step %d", r.Step)
			}
			return e.reconcileStall(ctx, tx, r)
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("run %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

// idleSnapshot includes workers in the workspace even if a restart lost a
// parent link, and descendants in other workspaces. An agent of the tree waiting for a
// working login (agent_interruptions) counts as pending: a nudge would fail on the same dead login
// and spend the run's continuations, and login recovery resumes it once a login works.
// A continuation no run waits on any more (settleContinuation) is not pending: its run has moved on.
// The children of an orchestrator the host does not report (archived: parkedWake) count too.
const idleSnapshot = `WITH tree AS (
 SELECT a.* FROM workflow_runs r CROSS JOIN LATERAL (` + runMembersSQL + ` SELECT id FROM members) m
 JOIN agents a ON a.host=$1 AND a.id=m.id WHERE r.id=$5 AND r.host=$1
 ) SELECT
 EXISTS(SELECT 1 FROM hosts h WHERE h.name=$1 AND h.connected AND h.status_error=''
   AND h.stream_id IS NOT NULL AND h.last_seen > $3::timestamptz-interval '1 minute'
   AND h.report_received_at > $3::timestamptz-interval '1 minute'),
 coalesce((SELECT status FROM tree WHERE id=$2),''),
 EXISTS(SELECT 1 FROM tree WHERE waiting_on>0 OR (id<>$2 AND status NOT IN ('idle','closed','error')) OR attention_reason='permission')
 OR EXISTS(SELECT 1 FROM permission_resolutions p JOIN tree t ON p.host=t.host AND p.agent_id=t.id
   WHERE p.status IN ('pending','error','stuck') AND p.cleared_at IS NULL),
 EXISTS(SELECT 1 FROM commands c WHERE c.host=$1 AND c.status IN ('queued','sent','running')
  AND c.expires_at>$3 AND (c.kind<>'continue_email' OR EXISTS(SELECT 1 FROM workflow_runs w WHERE w.pending_command=c.id))
  AND (c.args->>'agentId' IN (SELECT id FROM tree) OR c.args->>'agentId'=$2
    OR c.args->>'workspaceId'=$4))
 OR EXISTS(SELECT 1 FROM agent_interruptions i JOIN tree t ON i.host=t.host AND i.agent_id=t.id WHERE i.status='waiting'),
 coalesce((SELECT jsonb_agg(jsonb_build_array(id,status,attention_reason='permission',updated_at,last_user_message_at) ORDER BY id)::text FROM tree),'')`

// failedWake is a wake-up of a parked orchestrator that did not arrive.
type failedWake struct {
	Command string   // the newest message that failed
	Retried bool     // the watchdog (or Resume) already sent it again since the run's last transition
	Unpark  []string // the sub-agents parked with it, which the failed messages were to unpark
}

// parkedWakeSQL finds a failed wake-up of run $3's orchestrator $2 on host $1, at $4. An ask parks the
// orchestrator: its host archives it and stops reporting it (or reports it closed). Whatever then
// has the run go on (a reply, leaving the queue, a model available again, more input, a watchdog's
// continuation) is a send_message that wakes it. It counts as failed when every message
// since the last that arrived failed or expired, and nothing shows that the newest arrived all the
// same: the agent is not back, wrote down no message since, and made no move since.
const parkedWakeSQL = `WITH sends AS MATERIALIZED (
 SELECT c.id, c.kind, c.args, c.created_at, c.status='succeeded' AS arrived,
  c.status IN ('failed','expired') OR (c.status<>'succeeded' AND c.expires_at<=$4) AS failed
 FROM commands c JOIN workflow_runs r ON r.id=$3::uuid
 WHERE c.host=$1 AND c.args->>'agentId'=$2 AND c.kind IN ('send_message','continue_email') AND c.created_at>=r.created_at
), lost AS (
 SELECT * FROM sends WHERE failed AND kind='send_message'
  AND created_at > coalesce((SELECT max(created_at) FROM sends WHERE arrived), '-infinity')
), newest AS (
 SELECT id, created_at FROM lost ORDER BY created_at DESC, id DESC LIMIT 1
) SELECT n.id::text,
 EXISTS(SELECT 1 FROM workflow_run_continuations k JOIN lost l ON l.id=k.command_id
  WHERE k.run_id=$3::uuid AND k.event_id=(SELECT event_id FROM workflow_run_latest_transition WHERE run_id=$3::uuid)),
 coalesce((SELECT array_agg(DISTINCT u.id ORDER BY u.id) FROM lost l, jsonb_array_elements_text(l.args->'unparkAgents') u(id)), '{}')
 FROM newest n
 WHERE NOT EXISTS (SELECT 1 FROM agents a WHERE a.host=$1 AND a.id=$2
   AND (a.status<>'closed' OR a.last_user_message_at>=n.created_at))
 AND NOT EXISTS (SELECT 1 FROM transcript_entries t WHERE t.host=$1 AND t.agent_id=$2
   AND t.kind='user_message' AND coalesce(t.at, t.received_at)>=n.created_at)
 AND NOT EXISTS (SELECT 1 FROM workflow_run_events v WHERE v.run_id=$3::uuid
   AND v.kind IN ('next','skip','back') AND v.at>n.created_at)`

// parkedWake is the failed wake-up r's parked orchestrator waits on, or nil.
func parkedWake(ctx context.Context, tx pgx.Tx, r run, now time.Time) (*failedWake, error) {
	var w failedWake
	err := tx.QueryRow(ctx, parkedWakeSQL, r.Host, r.Orchestrator, r.ID, now).Scan(&w.Command, &w.Retried, &w.Unpark)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &w, nil
}

type paseoRecovery struct {
	wake    *failedWake
	stopped string
}

// A closed agent can still be parked. Check for a lost wake first so its retry
// keeps the original sub-agents and grace period. Only that case permits a missing agent.
func recoveryFor(ctx context.Context, tx pgx.Tx, r run, now time.Time, status string) (*paseoRecovery, error) {
	if status == "closed" || status == "" {
		wake, err := parkedWake(ctx, tx, r, now)
		if err != nil {
			return nil, err
		}
		if wake != nil {
			return &paseoRecovery{wake: wake}, nil
		}
	}
	switch status {
	case "idle":
		return &paseoRecovery{}, nil
	case "closed":
		return &paseoRecovery{stopped: "the orchestrator was closed"}, nil
	case "error":
		return &paseoRecovery{stopped: "the orchestrator stopped with an error"}, nil
	}
	return nil, nil
}

// dropStrandedSends fails the messages to r's orchestrator that wait for one that failed: the host
// is never sent them (fleet.Claim), so they would count as pending until they expire, and the inputs
// they carry as on their way. One that expired may still report that it arrived, for a while.
func dropStrandedSends(ctx context.Context, tx pgx.Tx, r run, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE commands c SET status='failed', error='Canceled: the message it waited for failed', finished_at=$3
 FROM commands prior WHERE c.host=$1 AND c.kind='send_message' AND c.status='queued' AND c.args->>'agentId'=$2
 AND prior.id::text=c.args->>'afterCommand' AND prior.host=c.host AND prior.kind='send_message'
 AND (prior.status='failed' OR (prior.status='expired' AND prior.finished_at<=$3::timestamptz-interval '2 minutes'))`, r.Host, r.Orchestrator, now)
	return err
}

type stallAction uint8

const (
	stallClearIdle stallAction = iota
	stallWait
	stallContinue
	stallMarkStalled
)

func decideStallAction(hasEpoch, eligible bool, count int, elapsed time.Duration) (stallAction, int) {
	if !hasEpoch || !eligible {
		return stallClearIdle, 0
	}
	delay := 2 * time.Minute
	if count == 1 {
		delay = 10 * time.Minute
	}
	if count >= 2 {
		delay = 12 * time.Minute
	}
	if elapsed < delay {
		return stallWait, 0
	}
	if count >= 2 {
		return stallMarkStalled, 0
	}
	return stallContinue, count + 1
}

// decideParkedAction is decideStallAction for a parked orchestrator whose wake-up failed: after two
// minutes' grace it is woken once more, and when that failed too the run is stalled.
func decideParkedAction(retried bool, count int, elapsed time.Duration) (stallAction, int) {
	switch {
	case elapsed < 2*time.Minute:
		return stallWait, 0
	case retried || count >= 2:
		return stallMarkStalled, 0
	}
	return stallContinue, count + 1
}

func (e *Engine) reconcileStall(ctx context.Context, tx pgx.Tx, r run) error {
	now := e.Now()
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET stall_checked_at=$2 WHERE id=$1", r.ID, now); err != nil {
		return err
	}
	if r.quotaHeld() {
		return e.recheckQuota(ctx, tx, r, false)
	}
	if held, err := e.quotaHold(ctx, tx, r); err != nil || held {
		return err
	}
	if err := dropStrandedSends(ctx, tx, r, now); err != nil {
		return err
	}
	var fresh, blocked, pending bool
	var status, observation string
	if err := tx.QueryRow(ctx, idleSnapshot, r.Host, r.Orchestrator, now, r.WorkspaceID, r.ID).Scan(&fresh, &status, &blocked, &pending, &observation); err != nil {
		return err
	}
	var previous string
	var since *time.Time
	var event *int64
	var starting, paused bool
	if err := tx.QueryRow(ctx, `SELECT idle_observation,idle_since,pending_command IS NOT NULL,
 `+stillPausedSQL+`,
 (SELECT event_id FROM workflow_run_latest_transition WHERE run_id=$1) FROM workflow_runs r WHERE id=$1`, r.ID).Scan(&previous, &since, &starting, &paused, &event); err != nil {
		return err
	}
	if pending {
		return nil
	}
	modelWait, err := hasOpenModelWait(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if modelWait {
		return nil
	}
	var recovery *paseoRecovery
	if fresh && !blocked && !starting {
		if recovery, err = recoveryFor(ctx, tx, r, now, status); err != nil {
			return err
		}
		// Paseo unloads idle agents as closed. Respect a deliberate pause
		// in either state, but retry a failed wake even on a closed agent.
		if paused && (status == "idle" || status == "closed") && recovery != nil && recovery.wake == nil {
			recovery = nil
		}
	}
	if event == nil || recovery == nil {
		_, err := tx.Exec(ctx, "UPDATE workflow_runs SET idle_since=NULL,idle_observation='' WHERE id=$1", r.ID)
		return err
	}
	observation += ":" + strconv.FormatInt(*event, 10)
	if wake := recovery.wake; wake != nil {
		observation += ":" + wake.Command // each failure gets its own grace: a late result may still come
	}
	if since == nil || observation != previous {
		_, err := tx.Exec(ctx, "UPDATE workflow_runs SET idle_since=$2,idle_observation=$3 WHERE id=$1", r.ID, now, observation)
		return err
	}
	var count int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM workflow_run_continuations WHERE run_id=$1 AND event_id=$2", r.ID, *event).Scan(&count); err != nil {
		return err
	}
	reason := "Stalled: orchestrator remained idle without progress after two continuation attempts. Inspect worker outcomes before continuing."
	action, attempt := decideStallAction(true, true, count, now.Sub(*since))
	if wake := recovery.wake; wake != nil {
		reason = "Stalled: the message to wake the parked orchestrator failed, and so did the one sent again. Check the host's Paseo daemon, then Resume wakes it again."
		action, attempt = decideParkedAction(wake.Retried, count, now.Sub(*since))
	} else if recovery.stopped != "" {
		reason = "Stalled: " + recovery.stopped + ". Two continuation attempts made no progress. Inspect worker outcomes before continuing."
	}
	switch action {
	case stallWait, stallClearIdle:
		return nil
	case stallMarkStalled:
		if err := e.event(ctx, tx, r, "stalled", ptr(r.Step), nil, reason); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workflow_runs SET status='stalled',error=$2,updated_at=$3 WHERE id=$1`, r.ID, reason, now)
		return err
	case stallContinue:
		// We already hold the run. Never wait for the queue in this order.
		// A busy queue leaves the attempt due for the next pass.
		if r.Waits {
			if ok, err := tryLockQueue(ctx, tx, r.Host); err != nil || !ok {
				return err
			}
		}
		return e.continueRun(ctx, tx, r, *event, attempt, recovery)
	}
	return nil
}

const (
	continueSameTurn    = "Continue this workflow in the same turn. "
	inspectBeforeMoving = "Inspect worker outcomes before moving; follow the current step and all gates. Never skip a gate or repeat an external action without checking its result.\n\n"
	continueWorkflow    = continueSameTurn + inspectBeforeMoving
)

// continueRun asks the existing orchestrator to continue the current step.
// Container runs use the default prompt and pass nil for recovery.
func (e *Engine) continueRun(ctx context.Context, tx pgx.Tx, r run, event int64, attempt int, recovery *paseoRecovery) error {
	d, err := e.fillModels(ctx, tx, r, r.Step)
	if err != nil {
		return err
	}
	v, err := e.runVars(ctx, tx, r)
	if err != nil {
		return err
	}
	step, err := StepMessage(d, r.Step, v)
	if err != nil {
		return credentialRefusal(err)
	}
	// Zach's input that failed to arrive (the host was down when it was sent) comes first: the step
	// alone would have the orchestrator ask an answered question again.
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil {
		return err
	}
	prompt := continueSameTurn
	note := fmt.Sprintf("Continuation %d of 2: asked the existing orchestrator to continue the current step.", attempt)
	msg := hostclient.AgentArgs{AgentID: r.Orchestrator, Behavior: hostclient.Queue}
	if recovery != nil && recovery.wake != nil {
		note = "Woke the parked orchestrator again: the message meant to wake it had failed."
		msg.UnparkAgents = recovery.wake.Unpark
	} else if recovery != nil && recovery.stopped != "" {
		prompt = "Paseo reported that " + recovery.stopped + ". Continue this workflow at the current step. "
		note = fmt.Sprintf("Continuation %d of 2: %s. Inspect worker outcomes before continuing.", attempt, recovery.stopped)
	}
	prompt += inspectBeforeMoving + step + sameTurnReminder
	msg.Text = prompt
	if queued, err := e.wakeRun(ctx, tx, r, "", "", msg); err != nil || queued {
		return err
	}
	msg.Text = withRedelivery(lost, prompt)
	args, _ := json.Marshal(msg)
	if err := goesOn(ctx, tx, r.ID); err != nil {
		return err
	}
	// A V2 run's orchestrator is in its container's own Paseo daemon: the command goes there.
	c, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.SendMessageKind, args, time.Minute)
	if err != nil {
		return err
	}
	if err := e.carried(ctx, tx, r, lost, "redelivery", &c.ID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO workflow_run_continuations(run_id,account_id,event_id,attempt,command_id,created_at) VALUES($1,$2,$3,$4,$5,$6)`, r.ID, r.Account, event, attempt, c.ID, e.Now())
	if err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "continuation", ptr(r.Step), nil, note); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE workflow_runs SET updated_at=$2 WHERE id=$1", r.ID, e.Now())
	return err
}

// Resume explicitly starts a new recovery generation on the existing orchestrator.
// Missing, busy and permission-blocked agents must be inspected rather than replaced.
func (e *Engine) Resume(ctx context.Context, account int64, id string) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := e.lockQueueAndRun(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if r.Status != Stalled {
			return conflict("this run is not stalled (%s)", r.Status)
		}
		if r.Runtime == RuntimeContainer {
			return e.resumeContainer(ctx, tx, r)
		}
		if r.Runtime != RuntimePaseo {
			return conflict("this run is on the %s runtime, which Resume cannot continue", r.Runtime)
		}
		if r.quotaHeld() {
			return e.recheckQuota(ctx, tx, r, true)
		}
		if held, err := e.quotaHold(ctx, tx, r); err != nil || held {
			return err
		}
		var fresh, blocked, pending bool
		var status, observation string
		now := e.Now()
		if err := tx.QueryRow(ctx, idleSnapshot, r.Host, r.Orchestrator, now, r.WorkspaceID, r.ID).Scan(&fresh, &status, &blocked, &pending, &observation); err != nil {
			return err
		}
		lost, err := undeliveredInputs(ctx, tx, r.ID, now)
		if err != nil {
			return err
		}
		restore, err := needsRestore(ctx, tx, r, lost)
		if err != nil {
			return err
		}
		var recovery *paseoRecovery
		if fresh && !blocked && !pending {
			if recovery, err = recoveryFor(ctx, tx, r, now, status); err != nil {
				return err
			}
			if recovery == nil && restore && status == "" {
				// An archived orchestrator is not reported, and is restored as it is sent this.
				recovery = &paseoRecovery{}
			}
		}
		if recovery == nil {
			return conflict("Resume needs a fresh online host and an orchestrator reported as idle, closed or in error, or a parked one whose wake-up failed. Check for active workers, permission blocks, pending commands or agents waiting for a working login.")
		}
		resumeText := "Resumed the existing orchestrator."
		if actor := apiActorFrom(ctx); actor.KeyID != "" {
			resumeText = fmt.Sprintf("Resumed by API key %q.", actor.KeyName)
		}
		if err := e.event(ctx, tx, r, "resume", ptr(r.Step), nil, resumeText); err != nil {
			return err
		}
		if restore {
			var unpark []string
			if recovery.wake != nil {
				unpark = recovery.wake.Unpark
			}
			return e.resumeRestored(ctx, tx, r, lost, unpark)
		}
		var event int64
		if err := tx.QueryRow(ctx, "SELECT event_id FROM workflow_run_latest_transition WHERE run_id=$1", r.ID).Scan(&event); err != nil {
			return err
		}
		if err := e.continueRun(ctx, tx, r, event, 1, recovery); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE workflow_runs SET status='running',error='',updated_at=$2,idle_since=NULL,idle_observation='' WHERE id=$1 AND status='stalled'`, r.ID, e.Now())
		return err
	})
}

// unstall records explicit activity, not another watchdog attempt. It must share
// the caller's transaction so rejected input or invalid moves leave the stall intact.
func (e *Engine) unstall(ctx context.Context, tx pgx.Tx, r run, why string) error {
	if r.quotaHeld() {
		return conflict("Orchestrator quota recovery is pending.")
	}
	if r.Status != Stalled {
		return nil
	}
	if err := e.event(ctx, tx, r, "resume", ptr(r.Step), nil, why); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE workflow_runs SET status='running',error='',idle_since=NULL,idle_observation='',updated_at=$2 WHERE id=$1`, r.ID, e.Now())
	return err
}
