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
	// lookup finds an agent that is not live (an archived parent); nil when the daemon knows none.
	lookup func(id string) *paseo.Agent
	// taken: someone wrote to it after the run ended, so it and what it starts are theirs now.
	taken func(id string) bool
}

// owner follows ag's parents up to one of the run's roots. An agent belongs to the run only when
// that whole chain is known and none of it is another run's, a bot's, or in someone's use since.
func (t runTree) owner(ag paseo.Agent) ownership {
	seen := map[string]bool{}
	for {
		root := slices.Contains(t.args.AgentIDs, ag.ID)
		switch run := ag.Labels["intelligence.run"]; {
		case t.taken(ag.ID):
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
			if slices.Contains(t.args.AgentIDs, parent) && !t.taken(parent) {
				return ownership{mine: true} // its root is archived (a parked run) or gone
			}
			p := t.lookup(parent)
			if p == nil {
				return ownership{why: "the agent that started it is not known"}
			}
			next = *p
			next.ID = parent
		}
		ag = next
	}
}

// noteMessage remembers that agentID was sent a message created at at, for stop_run_agents: an
// ended run's agent that someone writes to afterwards is in use again.
func (w *Watcher) noteMessage(agentID string, at time.Time) {
	if at.IsZero() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.messaged == nil {
		w.messaged = map[string]time.Time{}
	}
	maps.DeleteFunc(w.messaged, func(_ string, t time.Time) bool { return at.Sub(t) > 24*time.Hour })
	if at.After(w.messaged[agentID]) {
		w.messaged[agentID] = at
	}
}

func (w *Watcher) messagedAfter(agentID string, at time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !at.IsZero() && w.messaged[agentID].After(at)
}

// stopRunAgents runs stop_run_agents. It looks at the daemon's live agents again and again until
// nothing of the run has worked for stopQuiet: each pass notes the tree's commands, interrupts what
// works, and ends the noted commands of the agents that no longer do.
func (w *Watcher) stopRunAgents(ctx context.Context, cmd Command, a StopRunAgentsArgs) (CommandResult, error) {
	quiet := cmp.Or(w.StopQuiet, stopQuiet)
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(w.StopLimit, stopLimit))
	defer cancel()

	parents := map[string]*paseo.Agent{} // looked up once each
	interrupted := map[string]bool{}     // agents whose turn an interrupt ended
	working := map[string]paseo.Agent{}  // the run's agents still working at the last look, whose interrupt failed
	left := map[string]string{}          // agents left alone, and why
	var procs leftovers
	var listErr error
	listed := false
	last := time.Now()
	for {
		w.mu.Lock()
		c, daemon, server := w.client, w.status.PID, w.info.ServerID
		w.mu.Unlock()
		var agents []paseo.Agent
		looked := time.Now()
		if c == nil {
			listErr = errors.New("not connected to the Paseo daemon")
		} else {
			agents, listErr = c.Agents(ctx)
		}
		if listErr == nil {
			listed = true
			tree := runTree{args: a, serverID: server, live: make(map[string]paseo.Agent, len(agents)),
				taken: func(id string) bool { return w.messagedAfter(id, cmd.CreatedAt) },
				lookup: func(id string) *paseo.Agent {
					p, ok := parents[id]
					if !ok {
						var err error
						if p, err = c.InspectAgent(ctx, id); err != nil && !strings.Contains(err.Error(), "not found") {
							return nil // no answer proves nothing; the next look asks again
						}
						parents[id] = p
					}
					return p
				}}
			for _, ag := range agents {
				tree.live[ag.ID] = ag
			}
			clear(working)
			var idle []string
			for _, ag := range agents {
				own := tree.owner(ag)
				if own.mine {
					delete(left, ag.ID)
				}
				switch {
				case ag.ID == a.KeepAgent:
				case own.mine && busy(ag.Status):
					working[ag.ID] = ag
				case own.mine:
					idle = append(idle, ag.ID)
				case busy(ag.Status) && (ag.WorkspaceID != "" && ag.WorkspaceID == a.WorkspaceID || slices.Contains(a.KnownAgents, ag.ID)):
					left[ag.ID] = agentName(ag) + ": " + own.why
				}
			}
			// Before any interrupt: what an interrupt orphans looks afterwards like a service someone
			// detached on purpose.
			procs.note(daemon, slices.Concat(idle, slices.Collect(maps.Keys(working))))
			if len(working) > 0 {
				w.interruptAll(ctx, c, working, interrupted)
				last = time.Now()
			}
			procs.end(ctx, daemon, idle)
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
	r.LeftAlone = append(slices.Collect(maps.Values(left)), procs.leftAlone()...)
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
