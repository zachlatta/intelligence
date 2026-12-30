package hostclient

import (
	"context"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Only the watcher of this turn reads the container daemon's agent updates.
// A push can bring the first inspection forward, never confirm an idle state.
// Re-read the agent after a full interval even if the subscription fails,
// coalesces updates or disconnects.
type botCompletion struct {
	interval time.Duration
	events   <-chan paseo.Event
	done     <-chan struct{}
	updated  time.Time
	idle     int
}

func (b *botCompletion) subscribe(ctx context.Context, rc RunContainers, turnID string) {
	ctx, cancel := context.WithTimeout(ctx, min(b.interval, 500*time.Millisecond))
	defer cancel()
	if c, err := rc.Paseo(ctx, turnID); err == nil {
		b.events, b.done = c.Events(), c.Done()
		_, _ = c.Agents(ctx)
	}
}

// wait also drains duplicate and unrelated updates without moving the deadline.
func (b *botCompletion) wait(ctx context.Context, agent string) bool {
	timer := time.NewTimer(b.interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		case <-b.done:
			b.events, b.done = nil, nil
			b.idle = 0
		case event, ok := <-b.events:
			if !ok {
				b.events = nil
				continue
			}
			a := event.Agent
			if a == nil || a.ID != agent {
				continue
			}
			if a.Status != "idle" {
				b.idle = 0
				if a.Status == "closed" || a.Status == "error" {
					return true
				}
			} else if b.idle == 0 {
				return true
			}
		}
	}
}

func (b *botCompletion) observe(a *paseo.Agent) bool {
	// Background work can outlive an answer. A wake-up changes the
	// status or updatedAt and starts a new quiet interval.
	if a.Status != "idle" {
		b.idle = 0
		return false
	}
	// A continuation can begin and finish between polls, even while the
	// connection is down. A changed record needs another quiet interval.
	if !a.UpdatedAt.Equal(b.updated) {
		b.idle = 0
	}
	b.updated = a.UpdatedAt
	b.idle++
	return b.idle >= 2
}
