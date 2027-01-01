package paseo

import (
	"context"
	"strings"
	"time"
)

// Schedules: the daemon runs a prompt on a cadence, each time in a new agent (or in an existing
// one). The daemon pushes nothing when a schedule changes, so a reader lists them again.
//
// A schedule's new-agent config can carry a system prompt, MCP servers (with their credentials)
// and provider options; those are never decoded here.

// Schedule is the part of a schedule Intelligence reads.
type Schedule struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Status    string    `json:"status"` // active, paused, completed
	NextRunAt time.Time `json:"nextRunAt"`
	Target    struct {
		Config struct {
			Provider string `json:"provider"`
		} `json:"config"` // the new agent of each run; none for a schedule that runs in an existing one
	} `json:"target"`
}

func (c *Client) Schedules(ctx context.Context) ([]Schedule, error) {
	var p struct {
		Schedules []Schedule `json:"schedules"`
	}
	if err := c.command(ctx, map[string]any{"type": "schedule/list"}, &p); err != nil {
		return nil, err
	}
	return p.Schedules, nil
}

// PauseSchedule stops a schedule's runs. Pausing a paused one changes nothing.
func (c *Client) PauseSchedule(ctx context.Context, id string) error {
	return c.command(ctx, map[string]any{"type": "schedule/pause", "scheduleId": id}, nil)
}

// DeleteSchedule deletes a schedule. One that is not there fails (IsScheduleNotFound).
func (c *Client) DeleteSchedule(ctx context.Context, id string) error {
	return c.command(ctx, map[string]any{"type": "schedule/delete", "scheduleId": id}, nil)
}

// IsScheduleNotFound reports whether err is the daemon saying it has no such schedule.
func IsScheduleNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Schedule not found")
}
