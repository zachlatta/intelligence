package hostclient

import (
	"context"
	"log"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Why a bot's warm agent is reloaded before it is given a turn.
const (
	ReloadNone     = "none"     // it is not: the agent is ready
	ReloadClosed   = "closed"   // Paseo closed it for being idle
	ReloadArchived = "archived" // it was parked
	ReloadStale    = "stale"    // it holds an Antigravity token from before the login rotated
)

// turnReload is why ag is to be reloaded before it is given a turn.
func (w *Watcher) turnReload(ag *paseo.Agent) string {
	switch {
	case !ag.ArchivedAt.IsZero():
		return ReloadArchived
	case ag.Status == "closed":
		return ReloadClosed
	case ag.Provider == "antigravity" && ag.Status == "idle" && w.staleForTurn(ag.ID):
		return ReloadStale
	}
	return ReloadNone
}

// reloadForTurn reloads ag, which is about to be given a turn. Caller must hold lockAgent(ag.ID).
func (w *Watcher) reloadForTurn(ctx context.Context, c *paseo.Client, ag *paseo.Agent) error {
	if w.metFailedEarlyReload(ag.ID) {
		return errEarlyReloadFailed
	}
	gen := w.antigravityLeaseGen()
	if err := c.RefreshAgent(ctx, ag.ID); err != nil {
		return err
	}
	if ag.Provider == "antigravity" {
		w.noteAntigravityAgentFresh(ag.ID, gen)
	}
	return nil
}

// setAgentLocked records ag's newest state and, when a turn of its ended, when. Only running to
// not running ends one: a reload shows as initializing, then idle. Called with w.mu held.
func (w *Watcher) setAgentLocked(ag paseo.Agent) {
	ended := w.agents[ag.ID].Status == "running" && !busy(ag.Status)
	w.agents[ag.ID] = ag
	if ended {
		if w.turnEnds == nil {
			w.turnEnds = map[string]time.Time{}
		}
		w.turnEnds[ag.ID] = w.now()
		if w.wantsEarlyReloadLocked(ag) { // the login rotated while the turn ran
			w.queueEarlyReloadLocked(ag.ID)
		}
	}
}

// What an agent's idle time counts from.
const (
	IdleFromTurnEnd     = "turn_end"     // the end of its last turn, which the host saw
	IdleFromLastMessage = "last_message" // that turn's message: the host client started since, so the turn ended later than this
)

// lastTurnEndLocked is when ag's last turn ended, or zero when it is in one or none is known. When
// this host client did not see the end, it is that turn's message instead, which is never later.
// Called with w.mu held.
func (w *Watcher) lastTurnEndLocked(ag *paseo.Agent) (at time.Time, from string) {
	if busy(ag.Status) {
		return time.Time{}, ""
	}
	end := w.turnEnds[ag.ID]
	switch {
	case end.IsZero() && ag.LastUserMessageAt.IsZero():
		return time.Time{}, ""
	case ag.LastUserMessageAt.After(end):
		return ag.LastUserMessageAt, IdleFromLastMessage
	}
	return end, IdleFromTurnEnd
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) log(format string, args ...any) {
	if w.logf != nil {
		w.logf(format, args...)
		return
	}
	log.Printf(format, args...)
}
