package workflow

import (
	"context"
	"time"
)

const (
	// DefaultCoalesceTargetMinBatch is the ready handover count at which a
	// release train dispatches immediately without waiting for more arrivals.
	DefaultCoalesceTargetMinBatch = 3
	// DefaultCoalesceMaxWait bounds how long the oldest waiting handover waits
	// for companions to arrive before starting a smaller train anyway.
	DefaultCoalesceMaxWait = 20 * time.Second
)

// CoalesceConfig controls the short batching window before starting a new release train.
type CoalesceConfig struct {
	TargetMinBatch int
	MaxWait        time.Duration
}

// DefaultCoalesceConfig returns the default coalesce window (target 3 changes, max 20s wait).
func DefaultCoalesceConfig() CoalesceConfig {
	return CoalesceConfig{
		TargetMinBatch: DefaultCoalesceTargetMinBatch,
		MaxWait:        DefaultCoalesceMaxWait,
	}
}

// shouldCoalesceTrain decides whether to wait briefly before starting a train
// so concurrent handovers can batch together. It dispatches immediately (wait=false)
// when no handovers are ready, readyCount >= TargetMinBatch, oldestReadyAge >= MaxWait,
// or any waiting handover is solo or prioritized.
func shouldCoalesceTrain(readyCount int, oldestReadyAge time.Duration, hasSoloOrPriority bool, cfg CoalesceConfig) (wait bool, delay time.Duration) {
	if readyCount <= 0 || hasSoloOrPriority {
		return false, 0
	}
	target := cfg.TargetMinBatch
	if target <= 0 {
		target = DefaultCoalesceTargetMinBatch
	}
	maxWait := cfg.MaxWait
	if maxWait <= 0 {
		maxWait = DefaultCoalesceMaxWait
	}
	if readyCount >= target || oldestReadyAge >= maxWait {
		return false, 0
	}
	age := max(oldestReadyAge, 0)
	return true, maxWait - age
}

// waitingHandovers summarizes unassigned handovers waiting to assemble for one repository.
type waitingHandovers struct {
	Count             int
	OldestAt          *time.Time
	HasSoloOrPriority bool
}

// readWaitingHandovers reads the count, oldest requested_at timestamp, and whether any
// unassigned handover for (accountID, repo) is marked solo or prioritized.
func readWaitingHandovers(ctx context.Context, q rowQuerier, accountID int64, repo string) (waitingHandovers, error) {
	var w waitingHandovers
	err := q.QueryRow(ctx, `SELECT
		count(*)::int,
		min(r.requested_at),
		coalesce(bool_or(
			i.priority_rank IS NOT NULL
			OR coalesce(i.solo_why, '') <> ''
			OR coalesce(i.alone_why, '') <> ''
			OR coalesce(r.handover->'Item'->>'soloWhy', '') <> ''
		), false)
	FROM repo_land_requests r
	LEFT JOIN repo_queue_items i ON i.run_id = r.run_id
	WHERE r.account_id = $1
		AND r.repo = $2
		AND r.status = 'landing'
		AND r.handover IS NOT NULL
		AND r.train_id IS NULL`, accountID, repo).Scan(&w.Count, &w.OldestAt, &w.HasSoloOrPriority)
	return w, err
}

// shouldCoalesceWaitingHandovers checks whether advanceTrains should defer creating
// a new release train for k so nearby handovers can coalesce into one batch.
func (e *Engine) shouldCoalesceWaitingHandovers(ctx context.Context, q rowQuerier, k queueRepo, cfg CoalesceConfig) (bool, time.Duration, error) {
	w, err := readWaitingHandovers(ctx, q, k.account, k.repo)
	if err != nil || w.Count == 0 || w.OldestAt == nil {
		return false, 0, err
	}
	wait, delay := shouldCoalesceTrain(w.Count, e.Now().Sub(*w.OldestAt), w.HasSoloOrPriority, cfg)
	return wait, delay, nil
}
