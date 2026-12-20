package paseo

import (
	"container/list"
	"sync"
	"time"
)

var (
	// updateStall is how long the reader of Events may leave an update untaken before it counts as
	// stuck and the connection ends. A reader that is merely slow to be scheduled takes it long
	// before then; how many updates arrive meanwhile does not matter (updateQueue merges them).
	updateStall = 30 * time.Second
	// maxWaitingUpdates bounds the agents and workspaces whose updates may wait for the reader at
	// once: past it the connection ends, as the reader cannot be keeping up.
	maxWaitingUpdates = 4096
)

// updateQueue is the pushed updates waiting for the reader of Events, oldest first, at most one
// per agent and per workspace: a newer update replaces the waiting one and goes to the back. Every
// update carries the whole record (or is a removal), so the one replaced says nothing the newer
// one does not, and the order of the rest is the daemon's. What waits is bounded by the agents and
// workspaces, not by how fast the daemon pushes.
type updateQueue struct {
	max  int
	more chan struct{} // receives after a push (coalesced: one pending signal at most)

	mu    sync.Mutex
	order *list.List // of Event
	at    map[string]*list.Element
}

func newUpdateQueue(max int) *updateQueue {
	return &updateQueue{max: max, more: make(chan struct{}, 1), order: list.New(), at: map[string]*list.Element{}}
}

// key names what e is about: one agent or one workspace, whether changed or removed.
func (e Event) key() string {
	switch {
	case e.Agent != nil:
		return "agent:" + e.Agent.ID
	case e.AgentRemoved != "":
		return "agent:" + e.AgentRemoved
	case e.Workspace != nil:
		return "workspace:" + e.Workspace.ID
	default:
		return "workspace:" + e.WorkspaceRemoved
	}
}

// push adds e at the back, replacing a waiting update for the same agent or workspace, and returns
// how many now wait.
func (q *updateQueue) push(e Event) int {
	k := e.key()
	q.mu.Lock()
	if old, ok := q.at[k]; ok {
		q.order.Remove(old)
	}
	q.at[k] = q.order.PushBack(e)
	n := q.order.Len()
	q.mu.Unlock()
	select {
	case q.more <- struct{}{}:
	default:
	}
	return n
}

// pop takes the oldest waiting update; false when none waits.
func (q *updateQueue) pop() (Event, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	front := q.order.Front()
	if front == nil {
		return Event{}, false
	}
	e, _ := q.order.Remove(front).(Event)
	delete(q.at, e.key())
	return e, true
}
