package paseotest

import (
	"time"
)

// Live makes the daemon keep time, and its agents' timelines, as Paseo does from here on: an agent's
// updatedAt moves with the clock, a new agent is idle a moment before it works, and each message it is
// sent is in its timeline, under the id it was sent with.
func (f *Daemon) Live() { f.mu.Lock(); f.live = true; f.mu.Unlock() }

// Write adds item to the end of agent's timeline, now.
func (f *Daemon) Write(agent string, item map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeLocked(agent, item, false)
}

// Rewrite puts item in place of the last of agent's timeline, now, as a message that grew.
func (f *Daemon) Rewrite(agent string, item map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeLocked(agent, item, true)
}

func (f *Daemon) writeLocked(agent string, item map[string]any, last bool) {
	if f.timelines == nil {
		f.timelines = map[string]timeline{}
	}
	tl := f.timelines[agent]
	if last && len(tl.entries) > 0 {
		tl.entries = tl.entries[:len(tl.entries)-1]
	}
	seq := len(tl.entries) + 1
	e := Entry(seq, seq, item)
	e["timestamp"] = f.now()
	f.timelines[agent] = timeline{"e-" + agent, append(tl.entries[:seq-1:seq-1], e)}
}

func (f *Daemon) now() string {
	return time.Now().UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
}

// startLocked has the live daemon's new agent a begin its work on its first message.
func (f *Daemon) startLocked(a map[string]any) {
	id, _ := a["id"].(string)
	a["status"], a["createdAt"], a["updatedAt"] = "idle", f.now(), f.now()
	time.AfterFunc(50*time.Millisecond, func() {
		f.Write(id, map[string]any{"type": "user_message", "text": "first", "clientMessageId": "client-" + id})
		f.MoveAgent(id, "running")
	})
}
