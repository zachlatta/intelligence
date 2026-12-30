package hostclient

import (
	"fmt"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// defaultSlowBotStart is how long a bot turn's start may take before the host logs its steps.
const defaultSlowBotStart = 5 * time.Second

// ReloadError is the reason of a start whose warm agent was in Paseo's error state: it was not
// reloaded, but a new agent started instead.
const ReloadError = "error"

// BotStartTimes is how long each step of a bot_turn_start took, in milliseconds, and what made it
// slow. It holds no text of the turn.
type BotStartTimes struct {
	PickupMs    int64 `json:"pickupMs"`    // receipt to runner, before TotalMs
	ProgressMs  int64 `json:"progressMs"`  // running update round trip, before TotalMs
	FilesMs     int64 `json:"filesMs"`     // the bot's files written
	ConnectMs   int64 `json:"connectMs"`   // waiting for the connection to the Paseo daemon
	LockMs      int64 `json:"lockMs"`      // waiting for the warm agent's lock
	InspectMs   int64 `json:"inspectMs"`   // reading the warm agent's state, again after a reload
	ReloadMs    int64 `json:"reloadMs"`    // reloading it
	SendMs      int64 `json:"sendMs"`      // giving it the turn
	WorkspaceMs int64 `json:"workspaceMs"` // a new agent's workspace, and checking its provider
	CreateMs    int64 `json:"createMs"`    // a new agent
	TotalMs     int64 `json:"totalMs"`

	ReloadReason string `json:"reloadReason"`
	// IdleMs is how long the warm agent had been idle when the start began, counted from IdleFrom.
	// Absent for a new agent, one still in a turn and one whose last turn is not known.
	IdleMs    *int64             `json:"idleMs,omitempty"`
	IdleFrom  string             `json:"idleFrom,omitempty"`
	Container *BotContainerTimes `json:"container,omitempty"`
}

// BotContainerTimes splits the steps specific to container turns. The wall times
// line up with the server's dispatch and gateway records. Durations use the host's
// monotonic clock. Handoff is when we ask Paseo to send or create, before its reply.
type BotContainerTimes struct {
	StartedUnixMs   int64 `json:"startedUnixMs"`
	RunEndedUnixMs  int64 `json:"runEndedUnixMs,omitempty"`
	HandoffUnixMs   int64 `json:"handoffUnixMs,omitempty"`
	PrepareMs       int64 `json:"prepareMs"`
	StandbyMs       int64 `json:"standbyMs,omitempty"`
	RunMs           int64 `json:"runMs"`
	DaemonMs        int64 `json:"daemonMs"`
	SessionWriteMs  int64 `json:"sessionWriteMs"`
	SessionImportMs int64 `json:"sessionImportMs"`
	HistoryMs       int64 `json:"historyMs"`
	SettingsMs      int64 `json:"settingsMs"`
}

// botStartClock times a start's steps: each lap is the time since the one before it.
type botStartClock struct {
	start, last time.Time
	times       BotStartTimes
}

func newBotStartClock() *botStartClock {
	now := time.Now()
	return &botStartClock{start: now, last: now, times: BotStartTimes{ReloadReason: ReloadNone}}
}

func (c *botStartClock) lap(step *int64) {
	c.lapAt(step, time.Now())
}

func (c *botStartClock) lapAt(step *int64, now time.Time) {
	*step += now.Sub(c.last).Milliseconds()
	c.last = now
}

func (c *botStartClock) done() *BotStartTimes {
	c.times.TotalMs = time.Since(c.start).Milliseconds()
	return &c.times
}

func (t BotStartTimes) String() string {
	var b strings.Builder
	for _, s := range []struct {
		name string
		ms   int64
	}{
		{"files", t.FilesMs}, {"connect", t.ConnectMs}, {"lock", t.LockMs}, {"inspect", t.InspectMs}, {"reload", t.ReloadMs},
		{"send", t.SendMs}, {"workspace", t.WorkspaceMs}, {"create", t.CreateMs},
	} {
		if s.ms > 0 {
			fmt.Fprintf(&b, "%s %d ms, ", s.name, s.ms)
		}
	}
	b.WriteString("reload " + t.ReloadReason)
	if t.IdleMs != nil {
		fmt.Fprintf(&b, ", idle %s from its %s", (time.Duration(*t.IdleMs) * time.Millisecond).Round(time.Second), strings.ReplaceAll(t.IdleFrom, "_", " "))
	}
	return b.String()
}

// logSlowBotStart logs a start that took longer than slowBotStart. It names ids only.
func (w *Watcher) logSlowBotStart(a BotTurnStartArgs, t *BotStartTimes) {
	limit := w.slowBotStart
	if limit <= 0 {
		limit = defaultSlowBotStart
	}
	if t.TotalMs <= limit.Milliseconds() {
		return
	}
	w.log("bot %s: starting turn %s took %d ms (%s)", a.BotID, a.TurnID, t.TotalMs, t)
}

// lastTurnEnd is lastTurnEndLocked for a caller without w.mu.
func (w *Watcher) lastTurnEnd(ag *paseo.Agent) (at time.Time, from string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastTurnEndLocked(ag)
}
