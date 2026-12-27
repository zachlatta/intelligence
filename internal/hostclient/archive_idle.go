package hostclient

import (
	"context"
	"fmt"
	"strings"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// archiveIfIdle archives agent id unless it or a sub-agent of it, at any depth, is in use (inUse) as the daemon says
// now: the server asked when it last knew them idle, which may be a while ago. One at work is left as it is
// (AgentBusy), for the server to ask again; one the daemon does not know is AgentGone. Both are answers, not
// failures. The agent's lock keeps out a message this host is delivering to it.
func (w *Watcher) archiveIfIdle(ctx context.Context, c *paseo.Client, id string) (CommandResult, error) {
	r := CommandResult{AgentID: id}
	unlock, err := w.lockAgent(ctx, id)
	if err != nil {
		return r, err
	}
	defer unlock()
	ag, err := inspectKnown(ctx, c, id)
	switch {
	case err != nil:
		return r, err
	case ag == nil:
		r.AgentGone = true
		return r, nil
	case !ag.ArchivedAt.IsZero():
		return r, nil
	}
	live, err := c.Agents(ctx)
	if err != nil {
		return r, fmt.Errorf("list agents: %w", err)
	}
	if r.AgentBusy, err = treeBusy(live, id, func(id string) (*paseo.Agent, error) { return inspectKnown(ctx, c, id) }); err != nil || r.AgentBusy {
		return r, err
	}
	err = c.ArchiveAgent(ctx, id)
	if err != nil && strings.Contains(err.Error(), "Agent not found:") {
		r.AgentGone, err = true, nil
	}
	return r, err
}

// inspectKnown is the daemon's agent id, archived or not; nil when it knows none.
func inspectKnown(ctx context.Context, c *paseo.Client, id string) (*paseo.Agent, error) {
	ag, err := c.InspectAgent(ctx, id)
	if err != nil && strings.Contains(err.Error(), "not found") {
		return nil, nil
	}
	return ag, err
}

// treeBusy reports whether agent root, or one of live started from it at any depth, is in use: at work, waiting for a
// permission or with background work, as for a one-time session (inUse). lookup finds
// an agent that is not live (nil: there is none): one that was archived may have left sub-agents working.
func treeBusy(live []paseo.Agent, root string, lookup func(id string) (*paseo.Agent, error)) (bool, error) {
	parents := make(map[string]string, len(live))
	for _, a := range live {
		parents[a.ID] = a.ParentAgentID()
	}
	for _, a := range live {
		if inUse(a) == "" {
			continue
		}
		seen := map[string]bool{}
		for id := a.ID; id != "" && !seen[id]; id = parents[id] {
			if id == root {
				return true, nil
			}
			seen[id] = true
			if _, known := parents[id]; !known {
				p, err := lookup(id)
				if err != nil {
					return false, fmt.Errorf("look up agent %s: %w", id, err)
				}
				parents[id] = ""
				if p != nil {
					parents[id] = p.ParentAgentID()
				}
			}
		}
	}
	return false, nil
}
