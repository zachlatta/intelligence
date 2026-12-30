package hostclient

import (
	"context"
	"encoding/json"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// StallCheck binds a stop to the exact timeline the server checked, including
// the start of this turn in a reused session. Old clients reject unknown fields.
type StallCheck struct {
	UpdatedAt time.Time `json:"updatedAt"`
	Epoch     string    `json:"epoch"`
	Seq       int       `json:"seq"`
	After     int       `json:"after"`
}

func (w *Watcher) stopStalled(ctx context.Context, c *paseo.Client, id string, check StallCheck) (CommandResult, error) {
	r := CommandResult{AgentID: id}
	unlock, err := w.lockAgent(ctx, id)
	if err != nil {
		return r, err
	}
	defer unlock()
	live, err := c.Agents(ctx)
	if err != nil {
		return r, err
	}
	family := collectParkTargets(live, ParkAgentsArgs{AgentID: id})
	ag, ok := family[id]
	if !ok || len(family) != 1 || !canStopStall(ag) || !ag.UpdatedAt.Truncate(time.Microsecond).Equal(check.UpdatedAt) {
		return r, nil
	}
	w.mu.Lock()
	pid := w.status.PID
	w.mu.Unlock()
	if (&leftovers{}).working(pid, []string{id}) {
		return r, nil
	}
	tl, err := c.Timeline(ctx, id, nil)
	if err != nil || tl.Epoch != check.Epoch {
		return r, err
	}
	// A timeline can be ahead of the host report, even on the same connection.
	end := check.After
	for _, e := range tl.Entries {
		if e.SeqEnd <= check.After {
			continue
		}
		var item struct{ Type string }
		if e.SeqStart != end+1 || json.Unmarshal(e.Item, &item) != nil || (item.Type != "user_message" && item.Type != "reasoning") {
			return r, nil
		}
		end = e.SeqEnd
	}
	if end != check.Seq {
		return r, nil
	}
	current, err := c.InspectAgent(ctx, id)
	if err != nil || current == nil || !canStopStall(*current) || !current.UpdatedAt.Equal(ag.UpdatedAt) || !current.LastUserMessageAt.Equal(ag.LastUserMessageAt) {
		return r, err
	}
	if err := c.CancelAgent(ctx, id); err != nil {
		return r, err
	}
	r.StallStopped = true
	return r, nil
}

func canStopStall(ag paseo.Agent) bool {
	return ag.Status == "running" && ag.Labels[botLabel] != "" && !ag.RequiresAttention && otherWork(ag) == ""
}
