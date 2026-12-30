package hostclient

import (
	"context"
	"fmt"
	"strings"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// archiveDone archives a.AgentID, a session nobody goes on with, unless that would cut something off: then
// it is left alone and the result says why. Paseo archives an agent's children with it, so they count too.
// It never waits: the server asks again.
func (w *Watcher) archiveDone(ctx context.Context, c *paseo.Client, a ParkAgentsArgs) (CommandResult, error) {
	r := CommandResult{AgentID: a.AgentID}
	unlock, err := w.lockAgent(ctx, a.AgentID) // no message of ours starts a turn meanwhile
	if err != nil {
		return r, err
	}
	defer unlock()
	family, why, err := doneFamily(ctx, c, a.AgentID)
	if err != nil || why != "" {
		r.NotArchived = why
		return r, err
	}
	// It is loaded, so reading its timeline starts nothing. Once archived it could not be copied.
	tl, err := c.Timeline(ctx, a.AgentID, nil)
	if err != nil {
		return r, fmt.Errorf("read its transcript: %w", err)
	}
	end := 0
	for _, e := range tl.Entries {
		end = max(end, e.SeqEnd)
	}
	if tl.Epoch != a.DoneAt.Epoch || end > a.DoneAt.Seq {
		r.NotArchived = "its transcript has more than the server does"
		return r, nil
	}
	w.mu.Lock()
	daemon := w.status.PID
	w.mu.Unlock()
	if (&leftovers{}).working(daemon, family) { // not every provider tells Paseo of these
		r.NotArchived = "a command it or a child of it started still runs"
		return r, nil
	}
	// That took a while: look again just before.
	if _, why, err = doneFamily(ctx, c, a.AgentID); err != nil || why != "" {
		r.NotArchived = why
		return r, err
	}
	if err := c.ArchiveAgent(ctx, a.AgentID); err != nil {
		return r, fmt.Errorf("archive agent %s: %w", a.AgentID, err)
	}
	r.ArchivedAgents = 1
	return r, nil
}

// doneFamily is agent id and its live descendants as the daemon has them now, or why id is not to be archived.
func doneFamily(ctx context.Context, c *paseo.Client, id string) (ids []string, why string, err error) {
	live, err := c.Agents(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("list agents: %w", err)
	}
	family := collectParkTargets(live, ParkAgentsArgs{AgentID: id})
	root, ok := family[id]
	switch {
	case !ok:
		return nil, "it is archived already, or gone", nil
	case !loaded[root.Status]:
		return nil, "it is " + root.Status + ", so it holds nothing", nil
	}
	if why := inUse(root); why != "" {
		return nil, why, nil
	}
	for child, ag := range family {
		if why := inUse(ag); why != "" {
			return nil, "its child " + child + ": " + why, nil
		}
		ids = append(ids, child)
	}
	return ids, "", nil
}

// inUse is why ag, by the daemon's word, still has something to do, or "".
func inUse(ag paseo.Agent) string {
	if busy(ag.Status) {
		return "it is " + ag.Status
	}
	return otherWork(ag)
}

func otherWork(ag paseo.Agent) string {
	switch {
	case len(ag.PendingPermissions) > 0 || strings.EqualFold(ag.AttentionReason, "permission"):
		return "it waits for a permission"
	case ag.BackgroundWork.Count > 0 || ag.WaitCount() > 0:
		return "it has background work"
	}
	return ""
}
