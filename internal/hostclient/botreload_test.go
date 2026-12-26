package hostclient

import (
	"testing"
	"time"
)

// agentIs waits until w has seen agent in status.
func agentIs(t *testing.T, w *Watcher, agent, status string) {
	t.Helper()
	eventually(t, w, agent+" "+status, func(s PaseoStatus) bool {
		for _, a := range s.Agents {
			if a.ID == agent {
				return a.Status == status
			}
		}
		return false
	})
}

func TestTheHostSeesATurnEndButNoneInAReload(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	id := first.AgentID
	ended := func() (time.Time, string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		ag := w.agents[id]
		return w.lastTurnEndLocked(&ag)
	}
	see := func(status string) {
		t.Helper()
		d.MoveAgent(id, status)
		agentIs(t, w, id, status)
	}
	see("running")
	if at, _ := ended(); !at.IsZero() {
		t.Fatalf("a running agent's turn ended at %s", at)
	}
	before := time.Now()
	see("idle")
	end, from := ended()
	if end.Before(before) || from != IdleFromTurnEnd {
		t.Fatalf("the turn ended at %s (%s), want after %s", end, from, before)
	}
	see("initializing")
	see("idle")
	if at, _ := ended(); !at.Equal(end) {
		t.Fatalf("a reload moved the turn's end from %s to %s", end, at)
	}
}
