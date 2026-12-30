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
	UpdatedAt time.Time     `json:"updatedAt"`
	Epoch     string        `json:"epoch"`
	Seq       int           `json:"seq"`
	After     int           `json:"after"`
	Actions   []StallAction `json:"actions,omitempty"`
}

// StallAction locates an action in the original transcript without
// copying its arguments or output. Running means its effects are unknown.
type StallAction struct {
	Seq    int    `json:"seq"`
	End    int    `json:"end"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// Checkable excludes open remote actions, where the local process list
// cannot tell us whether the tool is still working.
func (a StallAction) Checkable() bool {
	switch a.Status {
	case "completed", "failed", "canceled", "cancelled":
		return true
	case "running":
		return a.Name == "Bash" || a.Name == "shell" || a.Name == "run_command"
	}
	return false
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
	tl, err := c.Timeline(ctx, id, nil)
	if err != nil || tl.Epoch != check.Epoch {
		return r, err
	}
	// A timeline can be ahead of the host report, even on the same connection.
	end, actions, open := check.After, check.Actions, false
	lastTool, lastText := 0, 0
	for _, e := range tl.Entries {
		if e.SeqEnd <= check.After {
			continue
		}
		var item struct{ Type, Name, Status string }
		if e.SeqStart <= check.After || e.SeqStart > end+1 || json.Unmarshal(e.Item, &item) != nil {
			return r, nil
		}
		switch item.Type {
		case "user_message", "reasoning":
		case "assistant_message":
			lastText = e.SeqStart
		case "tool_call":
			a := StallAction{Seq: e.SeqStart, End: e.SeqEnd, Name: item.Name, Status: item.Status}
			if len(actions) == 0 || actions[0] != a || !a.Checkable() {
				return r, nil
			}
			actions = actions[1:]
			lastTool = e.SeqStart
			open = open || a.Status == "running"
		default:
			return r, nil
		}
		end = max(end, e.SeqEnd)
	}
	if end != check.Seq || len(actions) != 0 || lastText > lastTool {
		return r, nil
	}
	var processes leftovers
	if processes.working(pid, []string{id}) || open && !processes.shellGone(pid, id) {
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
