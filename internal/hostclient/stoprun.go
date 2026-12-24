package hostclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// StopRunAgentsArgs stops what an ended V1 run left working on this host: the turn of every live
// agent in AgentIDs (its orchestrator and project finder) and of every agent started from one of
// them, however deep and in any workspace, then the commands those agents left running. It
// interrupts only: nothing is archived. The server names the roots; the host reads the rest from
// its own daemon, so an agent that started as the run ended is found too.
type StopRunAgentsArgs struct {
	RunID    string   `json:"runId"`
	AgentIDs []string `json:"agentIds"`
	// KeepAgent, one of AgentIDs, is not interrupted, nor are its commands: the orchestrator that
	// ended its own run is ending its own turn.
	KeepAgent string `json:"keepAgent,omitempty"`
	// WorkspaceID and KnownAgents (every agent Intelligence listed with the run) stop nothing: being
	// in the run's workspace does not make an agent the run's. A working one that is not provably the
	// run's is named in the result, so a person can look.
	WorkspaceID string   `json:"workspaceId,omitempty"`
	KnownAgents []string `json:"knownAgents,omitempty"`
}

// StopRunResult is what stop_run_agents did. It never holds a command line, an environment value or
// a file's contents: only counts, agents' titles and ids, and processes' short names.
type StopRunResult struct {
	Agents             int      `json:"agents"`    // turns interrupted
	Processes          int      `json:"processes"` // leftover processes ended
	NotStopped         []string `json:"notStopped,omitempty"`
	LeftAlone          []string `json:"leftAlone,omitempty"`
	ProcessesUnchecked bool     `json:"processesUnchecked,omitempty"` // this system's processes cannot be read
}

const (
	// stopQuiet is how long the host goes on looking after the last turn it interrupted: a
	// sub-agent whose creation was in flight (a new worktree takes a while), and a parent that a
	// stopped sub-agent's notice woke.
	stopQuiet = 30 * time.Second
	// stopLimit bounds the whole look, well inside a command's five minutes.
	stopLimit = 2 * time.Minute
	// stopInterrupt bounds one interrupt: the daemon answers once the turn has ended.
	stopInterrupt = 30 * time.Second
	// promptSettles is how long after an agent's start its first prompt may still be recorded: nearly
	// always under two seconds, as measured.
	promptSettles = 5 * time.Second
	// sendSettles is the same for a message to an agent that is there: the daemon records it as it
	// answers.
	sendSettles = time.Second
)

func parseStopRunAgents(decode func(any) error) (any, error) {
	var a StopRunAgentsArgs
	if err := decode(&a); err != nil {
		return nil, err
	}
	if a.RunID == "" || len(a.AgentIDs) == 0 || slices.Contains(a.AgentIDs, "") {
		return nil, errors.New("stop_run_agents needs runId and agentIds")
	}
	if a.KeepAgent != "" && !slices.Contains(a.AgentIDs, a.KeepAgent) {
		return nil, errors.New("stop_run_agents: keepAgent is one of agentIds")
	}
	return a, nil
}

// ownership says whose an agent is, as far as the daemon's own records prove it.
type ownership struct {
	mine bool
	why  string // not mine: why it is left alone
}

// runTree tells a run's agents from everyone else's.
type runTree struct {
	args     StopRunAgentsArgs
	serverID string
	live     map[string]paseo.Agent
	// lookup finds an agent that is not live (an archived parent), nil when the daemon knows none;
	// ok false when the daemon did not answer, which proves nothing.
	lookup func(id string) (ag *paseo.Agent, ok bool)
	// taken: someone wrote to it after the run ended, so it and what it starts are theirs now.
	taken func(paseo.Agent) bool
}

// owner follows ag's parents up to one of the run's roots. An agent belongs to the run only when
// that whole chain is known and none of it is another run's, a bot's, or in someone's use since.
func (t runTree) owner(ag paseo.Agent) ownership {
	seen := map[string]bool{}
	for {
		root := slices.Contains(t.args.AgentIDs, ag.ID)
		switch run := ag.Labels["intelligence.run"]; {
		case t.taken(ag):
			return ownership{why: "it got a new message after the run ended"}
		case root:
			// The server says so. A follow-up run's orchestrator still carries its first run's label.
			return ownership{mine: true}
		case ag.Labels[botLabel] != "" || ag.Labels[botTurnLabel] != "":
			return ownership{why: "it is a bot's"}
		case run != "" && run != t.args.RunID:
			return ownership{why: "it is another run's"}
		}
		parent := ag.ParentAgentID()
		if parent == "" {
			return ownership{why: "this run did not start it"}
		}
		if on := ag.Labels["paseo.parent-server-id"]; on != "" && t.serverID != "" && on != t.serverID {
			return ownership{why: "the agent that started it is on another host"}
		}
		seen[ag.ID] = true
		if seen[parent] {
			return ownership{why: "the agents that started it lead back to itself"}
		}
		next, ok := t.live[parent]
		if !ok {
			p, answered := t.lookup(parent)
			switch {
			case p != nil:
				next = *p
			case !answered || !slices.Contains(t.args.AgentIDs, parent):
				return ownership{why: "the agent that started it is not known"}
			}
			next.ID = parent // archived (a parked run's orchestrator), or a root that is gone
		}
		ag = next
	}
}

// messageSend is this client handing the daemon a message: when that was created on the server, and
// when, on this host's clock, it went out and was answered (to zero: not yet).
type messageSend struct{ created, from, to time.Time }

// noteMessage remembers that agentID has a message created at at, for stop_run_agents: an ended
// run's agent that someone writes to afterwards is in use again, from before the message goes out.
func (w *Watcher) noteMessage(agentID string, at time.Time) {
	if at.IsZero() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.messaged == nil {
		w.messaged, w.sends = map[string]time.Time{}, map[string]*messageSend{}
	}
	maps.DeleteFunc(w.messaged, func(_ string, t time.Time) bool { return at.Sub(t) > 24*time.Hour })
	maps.DeleteFunc(w.sends, func(_ string, m *messageSend) bool { return !m.to.IsZero() && time.Since(m.to) > 24*time.Hour })
	if at.After(w.messaged[agentID]) {
		w.messaged[agentID] = at
	}
}

// sendMessage hands cmd's message to the daemon, and remembers when: the daemon's record of a message
// from then is this one. The time it waited here before (sendQueued) is not part of it, as
// what the daemon records meanwhile is someone else's.
func (w *Watcher) sendMessage(ctx context.Context, c *paseo.Client, cmd Command, agentID, text, during string) error {
	m := &messageSend{created: cmd.CreatedAt, from: time.Now()}
	w.mu.Lock()
	if w.sends != nil {
		w.sends[agentID] = m
	}
	w.mu.Unlock()
	err := c.SendMessage(ctx, agentID, text, cmd.ID, during)
	w.mu.Lock()
	m.to = time.Now()
	w.mu.Unlock()
	return err
}

// writtenToSince reports whether someone wrote to ag after its run ended: at ended on the server's
// clock, endedHere on this host's. The daemon's own record of the last message counts, so it covers
// what was typed in Paseo itself and holds after this client restarts. Only people and Intelligence
// set it: a prompt from another agent, and the notice that a sub-agent finished, do not.
func (w *Watcher) writtenToSince(ag paseo.Agent, ended, endedHere time.Time) bool {
	if ended.IsZero() {
		return false
	}
	w.mu.Lock()
	created := w.messaged[ag.ID]
	var sent messageSend
	if m := w.sends[ag.ID]; m != nil {
		sent = *m
	}
	w.mu.Unlock()
	last := ag.LastUserMessageAt
	switch {
	case created.After(ended):
		return true
	case !last.After(endedHere):
		return false
	case !ag.CreatedAt.IsZero() && last.Before(ag.CreatedAt.Add(promptSettles)):
		return false // its first prompt, in a start the run's end overtook
	case !sent.to.IsZero() && !last.Before(sent.from.Truncate(time.Millisecond)) && last.Before(sent.to.Add(sendSettles)):
		return false // a message from before the run ended that went out only afterwards
	}
	return true // also while such a message is on its way: the next look can tell
}

// agentStop is one stop_run_agents as it runs.
type agentStop struct {
	w                *Watcher
	args             StopRunAgentsArgs
	ended, endedHere time.Time               // when the run ended: on the server's clock, and on this host's
	parents          map[string]*paseo.Agent // archived ones, looked up once each
	ours             map[string]bool         // agents that were the run's at some look, and whether they were at the last
	left             map[string]string       // agents left alone, and why
}

// look asks the daemon which of its live agents are the run's now: those that work, and those that
// rest. Whose an agent is changes whenever someone writes to it, so nothing is stopped on an old
// answer. KeepAgent is in neither.
func (s *agentStop) look(ctx context.Context, c *paseo.Client, server string) (working map[string]paseo.Agent, idle []string, err error) {
	agents, err := c.Agents(ctx)
	if err != nil {
		return nil, nil, err
	}
	tree := runTree{args: s.args, serverID: server, live: make(map[string]paseo.Agent, len(agents)),
		taken: func(ag paseo.Agent) bool { return s.w.writtenToSince(ag, s.ended, s.endedHere) },
		lookup: func(id string) (*paseo.Agent, bool) {
			p, ok := s.parents[id]
			if !ok {
				var err error
				if p, err = c.InspectAgent(ctx, id); err != nil && !strings.Contains(err.Error(), "not found") {
					return nil, false // the next look asks again
				}
				s.parents[id] = p
			}
			return p, true
		}}
	for _, ag := range agents {
		tree.live[ag.ID] = ag
	}
	working = map[string]paseo.Agent{}
	for _, ag := range agents {
		own := tree.owner(ag)
		_, before := s.ours[ag.ID]
		if own.mine || before {
			s.ours[ag.ID] = own.mine
		}
		switch {
		case ag.ID == s.args.KeepAgent:
		case own.mine && busy(ag.Status):
			working[ag.ID] = ag
		case own.mine:
			idle = append(idle, ag.ID)
		case before || busy(ag.Status) && (ag.WorkspaceID != "" && ag.WorkspaceID == s.args.WorkspaceID || slices.Contains(s.args.KnownAgents, ag.ID)):
			s.left[ag.ID] = agentName(ag) + ": " + own.why
		}
		if own.mine {
			delete(s.left, ag.ID)
		}
	}
	return working, idle, nil
}

// stopRunAgents runs stop_run_agents. It looks at the daemon's live agents
// again and again until nothing of the run has worked for stopQuiet: each pass notes the tree's
// commands, interrupts what works, and ends the noted commands of the agents that no longer do.
func (w *Watcher) stopRunAgents(ctx context.Context, cmd Command, a StopRunAgentsArgs) (CommandResult, error) {
	quiet := cmp.Or(w.StopQuiet, stopQuiet)
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(w.StopLimit, stopLimit))
	defer cancel()

	s := &agentStop{w: w, args: a, ended: cmd.CreatedAt, endedHere: cmd.CreatedAt,
		parents: map[string]*paseo.Agent{}, ours: map[string]bool{}, left: map[string]string{}}
	if !cmd.ServerTime.IsZero() { // else an older server: its clock and this host's are taken to agree
		s.endedHere = cmd.received.Add(-cmd.ServerTime.Sub(cmd.CreatedAt))
	}
	interrupted := map[string]bool{}    // agents whose turn an interrupt ended
	working := map[string]paseo.Agent{} // the run's agents still working at the last look, whose interrupt failed
	var procs leftovers
	var listErr error
	listed := false
	last := time.Now()
	for {
		w.mu.Lock()
		c, daemon, server := w.client, w.status.PID, w.info.ServerID
		w.mu.Unlock()
		looked := time.Now()
		var now map[string]paseo.Agent
		var idle []string
		if c == nil {
			listErr = errors.New("not connected to the Paseo daemon")
		} else {
			now, idle, listErr = s.look(ctx, c, server)
		}
		if listErr == nil {
			listed, working = true, now
			// Before any interrupt: what an interrupt orphans looks afterwards like a service someone
			// detached on purpose.
			procs.note(daemon, slices.Concat(idle, slices.Collect(maps.Keys(working))))
			ask := func() []string { // the run's agents that rest now; none when the daemon does not say
				_, resting, err := s.look(ctx, c, server)
				if err != nil {
					return nil
				}
				return resting
			}
			if len(working) > 0 {
				// The commands took a while to read. One that started working since is noted, then
				// interrupted, in the next pass.
				if again, _, err := s.look(ctx, c, server); err == nil {
					maps.DeleteFunc(working, func(id string, _ paseo.Agent) bool { _, ok := again[id]; return !ok })
					w.interruptAll(ctx, c, working, interrupted)
				}
				last = time.Now()
			}
			procs.end(ctx, daemon, idle, ask)
		}
		if len(working) == 0 && looked.Sub(last) >= quiet {
			break
		}
		if sleep(ctx, w.turnPoll()); ctx.Err() != nil {
			break
		}
	}
	if !listed {
		return CommandResult{}, fmt.Errorf("list agents: %w", listErr)
	}
	// The commands of an agent that is someone else's now are theirs too.
	maps.DeleteFunc(procs.stopped, func(id string, _ bool) bool { return !s.ours[id] })
	r := &StopRunResult{Processes: procs.ended, ProcessesUnchecked: procs.unchecked}
	for id := range interrupted {
		if _, still := working[id]; !still {
			r.Agents++
		}
	}
	for _, ag := range working {
		r.NotStopped = append(r.NotStopped, agentName(ag))
	}
	r.NotStopped = append(r.NotStopped, procs.notEnded()...)
	r.LeftAlone = append(slices.Collect(maps.Values(s.left)), procs.leftAlone()...)
	slices.Sort(r.NotStopped)
	slices.Sort(r.LeftAlone)
	return CommandResult{StopRun: r}, nil
}

// interruptAll ends the turn of each working agent, side by side, and moves those that ended to
// interrupted. One that works again at the next look is interrupted again.
func (w *Watcher) interruptAll(ctx context.Context, c *paseo.Client, working map[string]paseo.Agent, interrupted map[string]bool) {
	ctx, cancel := context.WithTimeout(ctx, stopInterrupt)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	done := map[string]bool{}
	for id := range working {
		wg.Go(func() {
			// A refusal is seen at the next look: the agent still works.
			if c.CancelAgent(ctx, id) == nil {
				mu.Lock()
				interrupted[id], done[id] = true, true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	for id := range working {
		if done[id] {
			delete(working, id)
		}
	}
}

// agentName is how a run's history names an agent: its title and the start of its id.
func agentName(ag paseo.Agent) string {
	id := ag.ID
	if len(id) > 8 {
		id = id[:8]
	}
	title := plainName(ag.Title, 60)
	if title == "" {
		return "agent " + id
	}
	return fmt.Sprintf("%q (%s)", title, id)
}

// plainName is s on one line of at most limit characters, without control characters.
func plainName(s string, limit int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)), " ")
	if r := []rune(s); len(r) > limit {
		s = strings.TrimSpace(string(r[:limit])) + "…"
	}
	return s
}
