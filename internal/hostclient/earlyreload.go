package hostclient

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Early reloads. An Antigravity agent reads its login once, so when the login rotates a warm one is
// reloaded before its next message (continueBotAgent), which may take most of a minute. The host
// does that ahead of the message for the agents a bot would go on with: at each rotation, and, when
// the login rotated during a turn, once that turn ended. One at a time.
const (
	// earlyReloadWindow is how long after its last turn's end an agent is still reloaded ahead of
	// time. A reload is no turn: Paseo's own hour until it closes an idle agent starts again with one,
	// so without this an agent reloaded at every rotation would stay loaded for good.
	earlyReloadWindow = 60 * time.Minute
	// EarlyReloadGrace is how long an agent is left alone after a turn. The server ends the turn, and
	// posts its answer, only while the agent is idle, and may wait for its transcript first
	// (bot.lateGrace); a turn already waiting there then gets here within seconds, and goes first.
	EarlyReloadGrace = 45 * time.Second
	// earlyReloadTimeout is what a command that reloads an agent itself has (Runner.Timeout).
	earlyReloadTimeout = 5 * time.Minute
)

// earlyReload is one under way; failed (under Watcher.mu) once the daemon could not do it.
type earlyReload struct{ failed bool }

// metEarlyReload is the early reload a turn's start found under way, and the login's rotation count
// then.
type metEarlyReload struct {
	reload *earlyReload
	gen    uint64
}

var errEarlyReloadFailed = errors.New("the reload this turn waited for failed")

// noteBotStart says that a bot turn's start with agent as its warm agent is under way, until the
// returned func is called: no early reload of it begins meanwhile. A turn that comes during one waits
// for the agent's lock and takes that reload as its own (staleForTurn, metFailedEarlyReload), so it
// never waits for longer than a reload of its own takes.
func (w *Watcher) noteBotStart(agent string) func() {
	if agent == "" {
		return func() {}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.botStarts == nil {
		w.botStarts = map[string]int{}
	}
	w.botStarts[agent]++
	if e := w.early[agent]; e != nil {
		if w.earlyMet == nil {
			w.earlyMet = map[string]metEarlyReload{}
		}
		w.earlyMet[agent] = metEarlyReload{e, w.agyLeaseGen}
	}
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.botStarts[agent]--; w.botStarts[agent] == 0 {
			delete(w.botStarts, agent)
			delete(w.earlyMet, agent)
		}
	}
}

// staleForTurn is antigravityAgentStale for a turn's start: one that met an early reload does not
// reload the agent again for a rotation since.
func (w *Watcher) staleForTurn(agent string) bool {
	w.mu.Lock()
	met, ok := w.earlyMet[agent]
	stale := w.agyAgentGen[agent] < met.gen
	w.mu.Unlock()
	if ok {
		return stale
	}
	return w.antigravityAgentStale(agent)
}

// metFailedEarlyReload reports whether the start under way for agent waited for an early reload that
// failed. It is not tried a second time: the turn goes to a new agent, as when its own reload fails.
func (w *Watcher) metFailedEarlyReload(agent string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	met, ok := w.earlyMet[agent]
	return ok && met.reload.failed
}

// queueEarlyReloadsLocked queues every agent worth reloading, the one used last first. Called with
// w.mu held.
func (w *Watcher) queueEarlyReloadsLocked() {
	var ags []paseo.Agent
	for _, ag := range w.agents {
		if w.wantsEarlyReloadLocked(ag) {
			ags = append(ags, ag)
		}
	}
	slices.SortFunc(ags, func(a, b paseo.Agent) int {
		return cmp.Or(lastUsed(b).Compare(lastUsed(a)), cmp.Compare(a.ID, b.ID))
	})
	for _, ag := range ags {
		w.queueEarlyReloadLocked(ag.ID)
	}
}

// queueEarlyReloadLocked queues agent's early reload, for when earlyReloadInLocked says. Called with
// w.mu held.
func (w *Watcher) queueEarlyReloadLocked(agent string) {
	if slices.Contains(w.earlyQueue, agent) {
		return
	}
	w.earlyQueue = append(w.earlyQueue, agent)
	select {
	case w.earlyWake <- struct{}{}:
	default:
	}
}

// earlyReloadInLocked is how long ag is still to be left alone: until EarlyReloadGrace after its last
// turn's end, as known now. It is never kept, since another turn may come and go meanwhile. Called with
// w.mu held.
func (w *Watcher) earlyReloadInLocked(ag *paseo.Agent) time.Duration {
	end, from := w.lastTurnEndLocked(ag)
	if from == IdleFromLastMessage && w.earlyConnected.After(end) {
		// Leave the server time to settle a turn that ended while disconnected.
		end = w.earlyConnected
	}
	return end.Add(cmp.Or(w.earlyGrace, EarlyReloadGrace)).Sub(w.now())
}

// lastUsed is when ag was last given a turn.
func lastUsed(ag paseo.Agent) time.Time {
	if ag.LastUserMessageAt.After(ag.CreatedAt) {
		return ag.LastUserMessageAt
	}
	return ag.CreatedAt
}

// wantsEarlyReloadLocked reports whether ag is an idle Antigravity agent, loaded before the login
// last rotated, whose bot would go on with it: the newest of a chat's or a goal's agents in the
// folder it was started in, with the environment a turn there gets now, whose last turn ended less
// than earlyReloadWindow ago. Called with w.mu held.
func (w *Watcher) wantsEarlyReloadLocked(ag paseo.Agent) bool {
	if ag.Provider != "antigravity" || ag.Status != "idle" || !ag.ArchivedAt.IsZero() || w.agyAgentGen[ag.ID] >= w.agyLeaseGen {
		return false
	}
	// A turn's kind the server does not name (an older one) may be one that no turn goes on from.
	chat := func(ag paseo.Agent) bool {
		kind := ag.Labels[BotTurnKindLabel]
		return kind == "message" || kind == "goal"
	}
	lane := botLane{ag.Labels[botLabel], ag.Labels[botLaneLabel]}
	if !chat(ag) || ag.Labels[botIsolatedLabel] != "" || !botUUIDRe.MatchString(lane.bot) || lane.lane != "" && !botUUIDRe.MatchString(lane.lane) {
		return false
	}
	root, err := w.botsDir()
	if err != nil {
		return false
	}
	dir := filepath.Join(root, lane.bot)
	if lane.lane != "" {
		dir = filepath.Join(dir, botLanesDir, lane.lane)
	}
	env := w.botTurnEnv(BotTurnStartArgs{BotID: lane.bot, LaneID: lane.lane, Provider: ag.Provider}, lane, dir)
	if filepath.Clean(ag.Cwd) != dir || ag.Labels[botEnvHashLabel] != botEnvFingerprint(env) {
		return false
	}
	end, _ := w.lastTurnEndLocked(&ag)
	if end.IsZero() || w.now().Sub(end) >= earlyReloadWindow {
		return false
	}
	for _, other := range w.agents {
		if other.ID != ag.ID && other.Cwd == ag.Cwd && chat(other) && lastUsed(other).After(lastUsed(ag)) {
			return false
		}
	}
	return true
}

// runEarlyReloads does the queued early reloads, one after another, until ctx ends.
func (w *Watcher) runEarlyReloads(ctx context.Context) {
	for ctx.Err() == nil {
		agent, wait := w.nextEarlyReload()
		if agent != "" {
			w.reloadEarly(ctx, agent)
			continue
		}
		var timer <-chan time.Time
		if wait > 0 {
			timer = time.After(wait)
		}
		select {
		case <-ctx.Done():
		case <-w.earlyWake:
		case <-timer:
		}
	}
}

// nextEarlyReload takes the first queued agent that is due, or says how long until one is (0: none
// is queued).
func (w *Watcher) nextEarlyReload() (agent string, wait time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, id := range w.earlyQueue {
		ag := w.agents[id]
		left := w.earlyReloadInLocked(&ag)
		if left <= 0 { // also one in a turn, which reloadEarly leaves to that turn's end
			w.earlyQueue = slices.Delete(w.earlyQueue, i, i+1)
			return id, 0
		}
		if wait == 0 || left < wait {
			wait = left
		}
	}
	return "", wait
}

// reloadEarly reloads agent if it is still worth it and nothing is about to use it. Like
// refreshLeasedAntigravityBeforeSend it decides from the daemon's live state, under the agent's lock,
// so it never reloads an agent in a turn.
func (w *Watcher) reloadEarly(ctx context.Context, agent string) {
	ctx, cancel := context.WithTimeout(ctx, earlyReloadTimeout)
	defer cancel()
	w.mu.Lock()
	c, ag := w.client, w.agents[agent]
	// A held lock is a message on its way, or another reload.
	if c == nil || w.agentLocks[agent] != nil || w.botStarts[agent] > 0 || len(w.queues[agent]) > 0 || !w.wantsEarlyReloadLocked(ag) {
		w.mu.Unlock()
		return
	}
	mine := &earlyReload{}
	if w.early == nil {
		w.early = map[string]*earlyReload{}
	}
	w.early[agent] = mine
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.early, agent)
		w.mu.Unlock()
	}()
	unlock, err := w.lockAgent(ctx, agent)
	if err != nil {
		return
	}
	defer unlock()
	live, err := c.InspectAgent(ctx, agent)
	if err != nil || live == nil {
		return
	}
	gen := w.antigravityLeaseGen()
	w.mu.Lock()
	// Whoever came for the agent since goes first: it reloads the agent itself if it has to.
	lock := w.agentLocks[agent]
	skip := !w.wantsEarlyReloadLocked(*live) || w.botStarts[agent] > 0 || len(w.queues[agent]) > 0 || lock != nil && lock.refs > 1
	// A turn may have come since the agent was taken from the queue. One that runs queues it at its end.
	if known, ok := w.agents[agent]; !skip && (!ok || busy(known.Status)) {
		skip = true
	} else if !skip && w.earlyReloadInLocked(live) > 0 {
		skip = true
		if live.LastUserMessageAt.After(known.LastUserMessageAt) { // the daemon's word of it is still to come
			w.agents[agent] = *live
		}
		w.queueEarlyReloadLocked(agent)
	}
	w.mu.Unlock()
	if skip {
		return
	}
	began := time.Now()
	if err := c.RefreshAgent(ctx, agent); err != nil {
		w.mu.Lock()
		mine.failed = true
		w.mu.Unlock()
		w.log("bot %s: reloading its agent %s after a login rotation: %v", live.Labels[botLabel], agent, err)
		return
	}
	w.noteAntigravityAgentFresh(agent, gen)
	w.log("bot %s: reloaded its agent %s after a login rotation, in %d ms", live.Labels[botLabel], agent, time.Since(began).Milliseconds())
}
