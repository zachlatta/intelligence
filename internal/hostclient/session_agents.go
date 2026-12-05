package hostclient

import (
	"context"
	"reflect"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

// A V2 Grimm session's manager and workers are agents of its container's own Paseo daemon, not of
// the host's (README, Grimm on containers). The host reports them beside its own agents, each
// naming its container (Agent.Container), and copies their transcripts from that daemon, so the
// server follows them as it follows a V1 session's: the supervisor reads their status and replies
// from what the host reports, whichever daemon they are in.

// SessionContainers is implemented by a RunContainers that runs V2 Grimm session containers.
type SessionContainers interface {
	// SessionRuns are the session containers (by session id) live on this host.
	SessionRuns() []string
}

// The host's runner (HOST_RUNNER) runs session containers.
var _ SessionContainers = (*runner.Manager)(nil)

// containerAgentsTimeout bounds one read of a session container's agents.
const containerAgentsTimeout = 10 * time.Second

// RefreshContainerAgents re-reads the agents of every Grimm session container on this host. A
// container whose daemon does not answer keeps the agents last read; a container that is gone has
// none. It signals Changed when anything differs (and FastChanged when a live agent's status
// does, as the host's own daemon's updates do).
func (w *Watcher) RefreshContainerAgents(ctx context.Context) {
	sc, ok := w.RunContainers.(SessionContainers)
	if !ok {
		return
	}
	w.init()
	w.boxRefresh.Lock()
	defer w.boxRefresh.Unlock()
	runs := sc.SessionRuns()
	read := make(map[string][]paseo.Agent, len(runs))
	for _, run := range runs {
		rctx, cancel := context.WithTimeout(ctx, containerAgentsTimeout)
		c, err := w.RunContainers.Paseo(rctx, run)
		var list []paseo.Agent
		if err == nil {
			list, err = c.Agents(rctx)
		}
		cancel()
		if err == nil {
			read[run] = list
		}
	}
	w.mu.Lock()
	next := make(map[string]map[string]paseo.Agent, len(runs))
	fast := false
	for _, run := range runs {
		list, ok := read[run]
		if !ok {
			if old, had := w.boxAgents[run]; had {
				next[run] = old
			}
			continue
		}
		m := make(map[string]paseo.Agent, len(list))
		for _, a := range list {
			m[a.ID] = a
			old, had := w.boxAgents[run][a.ID]
			if a.Labels[LiveLabel] == LiveFast && (!had || old.Status != a.Status) {
				fast = true
			}
		}
		for id, old := range w.boxAgents[run] {
			if _, still := m[id]; !still && old.Labels[LiveLabel] == LiveFast {
				fast = true
			}
		}
		next[run] = m
	}
	changed := !reflect.DeepEqual(next, w.boxAgents) && (len(next) > 0 || len(w.boxAgents) > 0)
	w.boxAgents = next
	w.mu.Unlock()
	if fast {
		w.signalFast()
	}
	if changed {
		w.signal()
	}
}

// containerAgentsLocked are the session containers' agents as the host reports them.
func (w *Watcher) containerAgentsLocked() []Agent {
	var out []Agent
	for run, agents := range w.boxAgents {
		for _, a := range agents {
			model, thinking := flatAgentModel(w.catalog, a.Provider, a.ModelName(), a.Thinking())
			out = append(out, Agent{ID: a.ID, WorkspaceID: a.WorkspaceID, ParentID: a.ParentAgentID(), Title: a.Title,
				Provider: a.Provider, Model: model, Thinking: thinking, Status: a.Status, Cwd: a.Cwd,
				RequiresAttention: a.RequiresAttention, AttentionReason: a.AttentionReason, CreatedAt: a.CreatedAt,
				UpdatedAt: a.UpdatedAt, LastUserMessageAt: a.LastUserMessageAt, Live: a.Labels[LiveLabel], Container: run})
		}
	}
	return out
}

// containerOf is the session container whose daemon has agentID ("" for none).
func (w *Watcher) containerOf(agentID string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	for run, agents := range w.boxAgents {
		if _, ok := agents[agentID]; ok {
			return run
		}
	}
	return ""
}
