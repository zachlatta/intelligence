package workflow

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Host queue priority tiers (1 = highest priority, 6 = lowest):
//  1. started_by_hand
//  2. immediate
//  3. sign-off approved, landing, or in watch
//  4. scheduled (schedule_id set, unless the schedule opted back into normal age)
//  5. already began and put back in the queue (resumed, project selected, evacuated)
//  6. new runs (and schedules opted back into normal age)
const (
	tierStartedByHand = 1
	tierImmediate     = 2
	tierApprovedWatch = 3
	tierScheduled     = 4
	tierResumed       = 5
	tierNormal        = 6
)

// Persisted workflow_runs.queue_priority_reason values explaining why a run went first.
const (
	PriorityReasonStartedByHand   = "started_by_hand"
	PriorityReasonImmediate       = "immediate"
	PriorityReasonApprovedSignoff = "approved_signoff"
	PriorityReasonLanding         = "landing"
	PriorityReasonWatch           = "watch"
	PriorityReasonScheduled       = "scheduled"
	PriorityReasonResumed         = "resumed"
	PriorityReasonFairness        = "fairness"
	PriorityReasonNormal          = "normal"
)

// queueRank is a queued run's priority tier (1..6) and plain reason code.
type queueRank struct {
	Tier   int
	Reason string
	own    int // the tier a run given a fairness turn has without it
	// Since is when the run began to wait in this queue (workflow_run_queue_waits.waiting_since);
	// zero for one that is not in it.
	Since time.Time
}

// ownTier is rk's tier with no fairness turn: where the run may hold the queue. A turn only offers
// it room that is free now.
func (rk queueRank) ownTier() int {
	if rk.Reason == PriorityReasonFairness {
		return rk.own
	}
	return rk.Tier
}

// SQL expressions with the same rules as the workflow_run_queue_priority view (change both together: a
// view change is a new migration), for table alias r (workflow_runs), v (workflow_versions),
// and ws (LEFT JOIN workflow_schedules ON ws.id = r.schedule_id).
const queueTierSQL = `CASE
	WHEN r.started_by_hand THEN 1
	WHEN r.priority = 'immediate' THEN 2
	WHEN coalesce(v.definition->'steps'->r.step->>'id', '') = 'watch'
		OR coalesce(v.definition->'steps'->r.step->>'id', '') LIKE 'watch-%'
		OR lower(coalesce(v.definition->'steps'->r.step->>'title', '')) ~ '\mwatch\M'
		OR EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'landed')
		OR coalesce(v.definition->'steps'->r.step->>'id', '') = 'land'
		OR coalesce(v.definition->'steps'->r.step->>'id', '') LIKE 'land-%'
		OR EXISTS (SELECT 1 FROM repo_land_requests lr WHERE lr.run_id = r.id AND lr.status IN ('waiting', 'landing'))
		OR EXISTS (SELECT 1 FROM land_approvals la WHERE la.run_id = r.id)
		OR EXISTS (
			SELECT 1 FROM workflow_run_events e
			WHERE e.run_id = r.id AND e.kind = 'signoff_approved'
			  AND NOT EXISTS (SELECT 1 FROM signoff_changes c WHERE c.run_id = r.id AND c.approved_event_id = e.id AND c.hold_state IN ('waiting', 'broken', 'withdrawn'))
			  AND NOT EXISTS (SELECT 1 FROM workflow_run_events e2 WHERE e2.run_id = r.id AND e2.kind = 'back' AND e2.id > e.id)
		) THEN 3
	WHEN r.schedule_id IS NOT NULL AND coalesce(ws.queue_priority, 'scheduled') = 'scheduled' THEN 4
	WHEN r.resume_queued_at IS NOT NULL
		OR r.workspace_id <> ''
		OR r.orchestrator_id <> ''
		OR r.project_agent_id <> ''
		OR r.step > 0
		OR EXISTS (SELECT 1 FROM workflow_run_host_moves hm WHERE hm.run_id = r.id AND hm.kind = 'reschedule') THEN 5
	ELSE 6
END`

const queueReasonSQL = `CASE
	WHEN r.started_by_hand THEN 'started_by_hand'
	WHEN r.priority = 'immediate' THEN 'immediate'
	WHEN coalesce(v.definition->'steps'->r.step->>'id', '') = 'watch'
		OR coalesce(v.definition->'steps'->r.step->>'id', '') LIKE 'watch-%'
		OR lower(coalesce(v.definition->'steps'->r.step->>'title', '')) ~ '\mwatch\M'
		OR EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'landed') THEN 'watch'
	WHEN coalesce(v.definition->'steps'->r.step->>'id', '') = 'land'
		OR coalesce(v.definition->'steps'->r.step->>'id', '') LIKE 'land-%'
		OR EXISTS (SELECT 1 FROM repo_land_requests lr WHERE lr.run_id = r.id AND lr.status IN ('waiting', 'landing')) THEN 'landing'
	WHEN EXISTS (SELECT 1 FROM land_approvals la WHERE la.run_id = r.id)
		OR EXISTS (
			SELECT 1 FROM workflow_run_events e
			WHERE e.run_id = r.id AND e.kind = 'signoff_approved'
			  AND NOT EXISTS (SELECT 1 FROM signoff_changes c WHERE c.run_id = r.id AND c.approved_event_id = e.id AND c.hold_state IN ('waiting', 'broken', 'withdrawn'))
			  AND NOT EXISTS (SELECT 1 FROM workflow_run_events e2 WHERE e2.run_id = r.id AND e2.kind = 'back' AND e2.id > e.id)
		) THEN 'approved_signoff'
	WHEN r.schedule_id IS NOT NULL AND coalesce(ws.queue_priority, 'scheduled') = 'scheduled' THEN 'scheduled'
	WHEN r.resume_queued_at IS NOT NULL
		OR r.workspace_id <> ''
		OR r.orchestrator_id <> ''
		OR r.project_agent_id <> ''
		OR r.step > 0
		OR EXISTS (SELECT 1 FROM workflow_run_host_moves hm WHERE hm.run_id = r.id AND hm.kind = 'reschedule') THEN 'resumed'
	ELSE 'normal'
END`

// runQueueRankTx reads the current queue rank for an existing run row in tx.
func runQueueRankTx(ctx context.Context, tx pgx.Tx, runID string) (queueRank, error) {
	var rk queueRank
	err := tx.QueryRow(ctx, `SELECT `+queueTierSQL+`, `+queueReasonSQL+`
		FROM workflow_runs r
		JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		LEFT JOIN workflow_schedules ws ON ws.id = r.schedule_id
		WHERE r.id = $1`, runID).Scan(&rk.Tier, &rk.Reason)
	return rk, err
}

// newRunQueueRank returns the queue rank for a run not yet inserted into workflow_runs.
func newRunQueueRank(priority, scheduleID, scheduleQueuePriority string) queueRank {
	if priority == PriorityImmediate {
		return queueRank{Tier: tierImmediate, Reason: PriorityReasonImmediate}
	}
	if scheduleID != "" && strings.TrimSpace(scheduleQueuePriority) != "normal" {
		return queueRank{Tier: tierScheduled, Reason: PriorityReasonScheduled}
	}
	return queueRank{Tier: tierNormal, Reason: PriorityReasonNormal}
}

// resumeQueueRank returns the queue rank for a waiting run being resumed (possibly with an
// approval not yet written to workflow_run_events/signoff_changes).
func resumeQueueRank(ctx context.Context, tx pgx.Tx, r run, approve bool) (queueRank, error) {
	if r.StartedByHand {
		return queueRank{Tier: tierStartedByHand, Reason: PriorityReasonStartedByHand}, nil
	}
	if r.Priority == PriorityImmediate {
		return queueRank{Tier: tierImmediate, Reason: PriorityReasonImmediate}, nil
	}
	rk, err := runQueueRankTx(ctx, tx, r.ID)
	if err != nil {
		return queueRank{}, err
	}
	if rk.Tier <= tierApprovedWatch {
		return rk, nil
	}
	if approve {
		return queueRank{Tier: tierApprovedWatch, Reason: PriorityReasonApprovedSignoff}, nil
	}
	if rk.Tier < tierResumed {
		return rk, nil
	}
	return queueRank{Tier: tierResumed, Reason: PriorityReasonResumed}, nil
}

// scheduledStartsSince counts how many scheduled-priority runs on host started after both
// waitingSince and the most recent non-scheduled lower-tier (resumed/normal/fairness) start on host.
func scheduledStartsSince(ctx context.Context, tx pgx.Tx, host string, waitingSince time.Time) (int, error) {
	var count int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM workflow_runs r
		WHERE r.host = $1
		  AND r.status <> $2
		  AND r.queue_priority_reason = $3
		  AND coalesce(r.dequeued_at, r.created_at) > GREATEST(
			$4::timestamptz,
			coalesce((
				SELECT max(coalesce(x.dequeued_at, x.created_at))
				FROM workflow_runs x
				WHERE x.host = $1
				  AND x.status <> $2
				  AND x.queue_priority_reason IN ('resumed', 'normal', 'fairness')
			), '-infinity'::timestamptz)
		  )`, host, Queued, PriorityReasonScheduled, waitingSince).Scan(&count)
	return count, err
}

// applyScheduledBurstFairness prevents permanent starvation of resumed/new runs when scheduled
// runs keep arriving in bursts: once at least cap scheduled runs have already started on host
// while a tier-5/6 run waited (with no tier-5/6 start in between), the oldest waiting tier-5/6
// run is promoted immediately ahead of tier-4 scheduled runs (still strictly behind tiers 1..3)
// and tagged with PriorityReasonFairness. It takes that turn only if it fits now: it never holds
// the queue for runs ahead of its own tier (ownTier).
func applyScheduledBurstFairness(ctx context.Context, tx pgx.Tx, host string, cap int, queue []run, created []time.Time, ranks []queueRank) ([]run, []time.Time, []queueRank, error) {
	if cap <= 0 || len(queue) < 2 {
		return queue, created, ranks, nil
	}
	firstScheduled := -1
	oldestLower := -1
	for i, rk := range ranks {
		if rk.Tier == tierScheduled && firstScheduled == -1 {
			firstScheduled = i
		}
		if rk.Tier >= tierResumed && oldestLower == -1 {
			oldestLower = i
		}
	}
	if firstScheduled == -1 || oldestLower == -1 || oldestLower < firstScheduled {
		return queue, created, ranks, nil
	}
	n, err := scheduledStartsSince(ctx, tx, host, created[oldestLower])
	if err != nil || n < cap {
		return queue, created, ranks, err
	}
	// Promote oldestLower to firstScheduled, shifting [firstScheduled, oldestLower) right by 1.
	qOut := append([]run(nil), queue...)
	cOut := append([]time.Time(nil), created...)
	rOut := append([]queueRank(nil), ranks...)
	promRun := qOut[oldestLower]
	promAt := cOut[oldestLower]
	promRank := queueRank{Tier: tierScheduled, Reason: PriorityReasonFairness, own: rOut[oldestLower].Tier, Since: rOut[oldestLower].Since}
	copy(qOut[firstScheduled+1:oldestLower+1], qOut[firstScheduled:oldestLower])
	copy(cOut[firstScheduled+1:oldestLower+1], cOut[firstScheduled:oldestLower])
	copy(rOut[firstScheduled+1:oldestLower+1], rOut[firstScheduled:oldestLower])
	qOut[firstScheduled] = promRun
	cOut[firstScheduled] = promAt
	rOut[firstScheduled] = promRank
	return qOut, cOut, rOut, nil
}

// queuePriorityEventLabel is the plain-English label appended to dequeued event messages.
func queuePriorityEventLabel(reason string) string {
	switch reason {
	case PriorityReasonStartedByHand:
		return "started by hand"
	case PriorityReasonImmediate:
		return "immediate priority"
	case PriorityReasonApprovedSignoff:
		return "sign-off approved"
	case PriorityReasonLanding:
		return "landing"
	case PriorityReasonWatch:
		return "in watch"
	case PriorityReasonScheduled:
		return "scheduled run"
	case PriorityReasonResumed:
		return "already began and returned to queue"
	case PriorityReasonFairness:
		return "fairness turn after scheduled runs"
	default:
		return ""
	}
}
