package hostclient

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/zachlatta/intelligence/internal/sandbox"
)

// WorkspaceDir is the folder of the Paseo workspace id, for ReleaseMember.
func (w *Watcher) WorkspaceDir(_ context.Context, id string) (string, error) {
	w.init()
	w.mu.Lock()
	defer w.mu.Unlock()
	if ws, ok := w.workspaces[id]; ok && ws.Directory != "" {
		return ws.Directory, nil
	}
	return "", errors.New("no such workspace here")
}

// RunWorkspaces are the Paseo workspaces that hold a workflow run's agents: the workspace of each
// live agent labelled with its run (intelligence.run), and of each live agent started from one of
// those (paseo.parent-agent-id), however deep. Sorted.
func (w *Watcher) RunWorkspaces() []string {
	w.init()
	w.mu.Lock()
	defer w.mu.Unlock()
	inRun := map[string]bool{}
	var walk func(id string, seen int) bool
	walk = func(id string, seen int) bool {
		if v, ok := inRun[id]; ok {
			return v
		}
		a, ok := w.agents[id]
		if !ok || seen > len(w.agents) { // unknown, or a cycle
			return false
		}
		v := a.Labels["intelligence.run"] != ""
		if !v {
			if parent := a.ParentAgentID(); parent != "" && parent != id {
				v = walk(parent, seen+1)
			}
		}
		inRun[id] = v
		return v
	}
	var out []string
	for id, a := range w.agents {
		if a.ArchivedAt.IsZero() && a.WorkspaceID != "" && walk(id, 0) && !slices.Contains(out, a.WorkspaceID) {
			out = append(out, a.WorkspaceID)
		}
	}
	slices.Sort(out)
	return out
}

// BotWorkspaces maps each Paseo workspace holding a live bot agent (intelligence.bot label) to the
// UUID its turn's gateway token is kept under, its lane's, else its bot's, so the provider wrapper
// routes the turn's Claude and Codex agents through the relay's path for it (/bot/<id>/...).
func (w *Watcher) BotWorkspaces() map[string]string {
	w.init()
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]string{}
	for _, a := range w.agents {
		if a.ArchivedAt.IsZero() && a.WorkspaceID != "" {
			if l := (botLane{a.Labels[botLabel], a.Labels[botLaneLabel]}); botUUIDRe.MatchString(l.bot) && botUUIDRe.MatchString(l.key()) {
				out[a.WorkspaceID] = l.key()
			}
		}
	}
	return out
}

// RunAgentsSync keeps the provider wrapper's note (sandbox.RunAgents) current, so `intelligence
// sandbox exec` points every agent in a workflow run's workspace, the orchestrator's `paseo run`
// sub-agents included, at the gateway relay in gateway mode. With no Env (gateway mode off, or
// HOST_GATEWAY_AGENTS=off) the note routes nothing.
type RunAgentsSync struct {
	Path          string
	Workspaces    func() []string
	BotWorkspaces func() map[string]string
	Env           map[string]string // gateway mode's agent env (GatewayAgentEnv); never a token
	Relay         string
	Providers     []string
	BotProviders  []string      // the providers the relay takes on a bot's routes
	Every         time.Duration // default 5s, well inside sandbox.RunAgentsMaxAge
	Now           func() time.Time
	Logf          func(format string, args ...any)
}

// WriteOnce replaces the note, stamped now: the wrapper ignores one older than
// sandbox.RunAgentsMaxAge, so a stopped host client stops routing within that.
func (s *RunAgentsSync) WriteOnce() error {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	ra := sandbox.RunAgents{UpdatedAt: now().UTC(), Workspaces: []string{}}
	if s.Workspaces != nil {
		ra.Workspaces = append(ra.Workspaces, s.Workspaces()...)
	}
	if s.BotWorkspaces != nil {
		if bw := s.BotWorkspaces(); len(bw) > 0 {
			ra.BotWorkspaces = bw
		}
	}
	if len(s.Env) > 0 {
		ra.Env, ra.Relay, ra.Providers, ra.BotProviders = s.Env, s.Relay, s.Providers, s.BotProviders
	}
	return sandbox.WriteRunAgents(s.Path, ra)
}

// Run writes the note at once and then every Every until ctx ends.
func (s *RunAgentsSync) Run(ctx context.Context) {
	every := s.Every
	if every <= 0 {
		every = 5 * time.Second
	}
	logf := s.Logf
	if logf == nil {
		logf = log.Printf
	}
	lastErr := ""
	for {
		if err := s.WriteOnce(); err != nil {
			if msg := err.Error(); msg != lastErr {
				logf("run-agents note: %v", err)
				lastErr = msg
			}
		} else {
			lastErr = ""
		}
		if ctx.Err() != nil {
			return
		}
		sleep(ctx, every)
	}
}
