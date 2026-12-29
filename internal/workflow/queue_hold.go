package workflow

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// A queued run that needs more room than there is is passed by those behind it that fit. When runs
// that came after it use the room, the queue holds for it at once (heldFor). When something else does,
// a run from before it or another program, it used to be passed without end. So once it has waited
// Limits.HoldAfter it is passed no more, as long as holding can help it: with every run gone from the
// host, it would fit.

// overdue says that a run ranked rk has waited so long that it is passed no more.
func (c *capacity) overdue(rk queueRank, now time.Time) bool {
	return c.limits.HoldAfter > 0 && !rk.Since.IsZero() && !now.Before(rk.Since.Add(c.limits.HoldAfter))
}

// withoutRuns is c as it would be with every run but k gone: less the memory, and the CPU and load,
// that their agents used in its minute. A run that waits (hostRun.Waiting) stays, as holding ends none.
// With no run going, the signals of the dynamic check and the checks of heavy starts keep nothing
// waiting (strained, heavyWait): only the limits are left to judge by.
func (c *capacity) withoutRuns(k candidate) *capacity {
	left := *c
	var mem int64
	var cores float64
	left.runs = nil
	for _, r := range c.runs {
		if r.ID == k.ID || r.Waiting {
			left.runs = append(left.runs, r)
			continue
		}
		mem += r.Resident
		cores += r.Cores
	}
	left.m.MemMin = min(c.m.MemMin+mem, c.m.MemTotal)
	left.m.Load1 = max(c.m.Load1-cores, 0)
	if c.m.CPU != nil && c.m.CPUs > 0 {
		cpu := max(*c.m.CPU-100*cores/float64(c.m.CPUs), 0)
		left.m.CPU = &cpu
	}
	return &left
}

// holdHelps says whether k, which has no room now, would have it once the runs going have ended.
func (c *capacity) holdHelps(k candidate) bool { return c.withoutRuns(k).fits(k, false) == "" }

// passesHold says that a run ranked rk never waits for an overdue one: it is of a tier ahead of the
// runs that have begun and the new ones (by hand, immediate, approved, landing, watched, scheduled),
// or it is light, in memory or by its workflow's measured CPU, or it is the start retry of a run that had
// begun (candidate.BegunRetry).
func (c *capacity) passesHold(rk queueRank, k candidate) bool {
	return rk.ownTier() < tierResumed || k.BegunRetry || k.Memory <= c.limits.LightRunMaxBytes || c.light(k.Workflow)
}

// overdueHold is the one queued run that a host's queue holds for (none: queue is nil): of those that
// have waited HoldAfter and fit now, or would once the runs going have ended, the one that has waited
// longest. With a single one, no two runs can keep each other waiting.
type overdueHold struct {
	at    int // its place in queue
	queue []run
	ranks []queueRank
	heavy bool // only the checks of heavy starts keep it waiting: it holds none but those (holdsFor)
}

// overdueHold finds it. skip are the runs that wait here for something else than room (offDevbox).
func (e *Engine) overdueHold(ctx context.Context, tx pgx.Tx, c *capacity, queue []run, created []time.Time, ranks []queueRank, skip map[string]string) (overdueHold, error) {
	none := overdueHold{at: -1}
	if c.hold != "" || c.away != "" {
		return none, nil // nothing starts here now, whatever goes first
	}
	var late []int
	for i := range queue {
		if ranks[i].ownTier() >= tierApprovedWatch && skip[queue[i].ID] == "" && c.overdue(ranks[i], e.Now()) {
			late = append(late, i)
		}
	}
	slices.SortStableFunc(late, func(a, b int) int { return ranks[a].Since.Compare(ranks[b].Since) })
	for _, i := range late {
		k := queue[i].candidate(created[i])
		lacks := c.fits(k, false) != ""
		if lacks && !c.holdHelps(k) {
			continue
		}
		if waits, err := e.waitsForRoom(ctx, tx, c.host, queue[i]); err != nil {
			return none, err
		} else if waits {
			return overdueHold{at: i, queue: queue, ranks: ranks, heavy: lacks && !c.holdsEvery(k)}, nil
		}
	}
	return none, nil
}

// holds says whether the hold keeps k, ranked rk, waiting: k may not pass it (passesHold), and comes
// after it, in the queue's order (after) or by when it began to wait (Since; zero: only now).
func (h overdueHold) holds(c *capacity, rk queueRank, k candidate, after bool) bool {
	if h.queue == nil || k.ID == h.queue[h.at].ID || c.passesHold(rk, k) || h.heavy && !c.heavy(k) {
		return false
	}
	return after || rk.Since.IsZero() || rk.Since.After(h.ranks[h.at].Since)
}

// reason is why a run that the hold keeps waiting waits.
func (h overdueHold) reason(c *capacity) string {
	return fmt.Sprintf("%s has no room for it yet: the queue holds for %q, which has waited over %.0f minutes for room",
		c.host, h.queue[h.at].Title, c.limits.HoldAfter.Minutes())
}

// holdIsNoHelp ends the reason of an overdue run that is still passed.
func (c *capacity) holdIsNoHelp() string {
	return "; the queue does not hold for it, as it would not fit even with every run on " + c.host + " gone"
}

// waitsForRoom says that queued run q, with no room on host, waits for nothing else. One that waits for
// its host to reconnect or to update its client (handoverHold), for a model, for its retry to be due or on
// a devbox about to end would not start with room either, so the queue does not hold for it. What startNext
// holds any run for comes first, before the answers that only some runs get. It only reads: startNext
// records those waits.
func (e *Engine) waitsForRoom(ctx context.Context, tx pgx.Tx, host string, q run) (bool, error) {
	if why, err := e.wakeHold(ctx, tx, q); err != nil || why != "" {
		return false, err
	}
	if why, err := handoverHold(ctx, tx, q); err != nil || why != "" {
		return false, err
	}
	needs := runModelNeeds(q)
	for _, n := range needs {
		if n.Group == "" {
			continue
		}
		if g, err := groupOnHost(ctx, tx, host, n); err != nil || g.why != "" {
			return false, err
		}
	}
	if q.StartRetryAt != nil {
		held, err := e.retryHeld(ctx, tx, q)
		return held == "", err
	}
	if why, err := catalogReason(ctx, tx, host, needs); err != nil || why != "" {
		return false, err
	}
	if q.ResumeQueuedAt != nil || q.WorkspaceID != "" {
		return true, nil
	}
	why, err := e.devboxLifetimeReason(ctx, tx, host, q.Account, q.WorkflowID, e.Now())
	return why == "", err
}
