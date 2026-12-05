package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
)

// paseoRunContainers is fakeRunContainers whose runs' Paseo daemons are test daemons.
type paseoRunContainers struct {
	fakeRunContainers
	daemons map[string]*paseotest.Daemon
	clients map[string]*paseo.Client
}

func (p *paseoRunContainers) Paseo(ctx context.Context, runID string) (*paseo.Client, error) {
	if c := p.clients[runID]; c != nil {
		return c, nil
	}
	d := p.daemons[runID]
	if d == nil {
		return nil, runner.ErrNoRun
	}
	c, err := paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: paseoTestToken, ClientID: "host"})
	if err != nil {
		return nil, err
	}
	p.clients[runID] = c
	return c, nil
}

const paseoTestToken = "tok_dddddddddddddddddddddddddddddddddddddddddd"

// sessionRunContainers is paseoRunContainers whose runs are Grimm session containers.
type sessionRunContainers struct {
	*paseoRunContainers
	mu       sync.Mutex
	sessions []string
}

func (s *sessionRunContainers) SessionRuns() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sessions)
}

// A Grimm session container's agents (its manager and workers) are reported with the host's own,
// naming their container, and follow its daemon: their status as it changes, their timelines read
// from it (never from the host's daemon), and none once the container is gone. So the server
// follows a container session's manager and workers as it follows a V1 session's.
func TestASessionContainersAgentsAreReportedWithTheHosts(t *testing.T) {
	host := daemon(t) // the host's own a1 and a2
	box := paseotest.New(t, paseoTestToken)
	rc := &sessionRunContainers{paseoRunContainers: &paseoRunContainers{daemons: map[string]*paseotest.Daemon{rcRun: box},
		clients: map[string]*paseo.Client{}}, sessions: []string{rcRun}}
	t.Cleanup(func() {
		for _, c := range rc.clients {
			c.Close()
		}
	})
	w := &Watcher{
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: host.URL(), Token: tok, ClientID: "test"})
		},
		RetryEvery: 50 * time.Millisecond, TurnPoll: 20 * time.Millisecond, RunContainers: rc,
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	eventually(t, w, "the host's agents", func(s PaseoStatus) bool { return len(s.Agents) == 2 })

	// The session's manager starts in its container, and is reported at once.
	ws := `{"runContainer":"` + rcRun + `","cwd":"/work/app","title":"Grimm: app","agent":{"provider":"claude","model":"claude-opus-5-5",
		"mode":"bypassPermissions","title":"Grimm manager","prompt":"go","labels":{"intelligence.grimm.session":"` + rcRun + `"}}}`
	res, err := w.Execute(t.Context(), Command{ID: "c1", Kind: CreateWorkspaceKind, Args: json.RawMessage(ws)})
	if err != nil || res.AgentID == "" {
		t.Fatalf("create_workspace in the session's container: %+v %v", res, err)
	}
	find := func(s PaseoStatus, id string) (Agent, bool) {
		for _, a := range s.Agents {
			if a.ID == id {
				return a, true
			}
		}
		return Agent{}, false
	}
	s := w.Snapshot()
	mgr, ok := find(s, res.AgentID)
	if !ok || mgr.Container != rcRun || mgr.WorkspaceID != res.WorkspaceID || len(s.Agents) != 3 {
		t.Fatalf("the manager in the container is not reported: %+v", s.Agents)
	}
	for _, id := range []string{"a1", "a2"} {
		if a, ok := find(s, id); !ok || a.Container != "" {
			t.Fatalf("the host's own %s: %+v", id, s.Agents)
		}
	}

	// Its status follows the container's daemon, and a change is signalled.
	box.SetAgents(paseotest.Agent(res.AgentID, res.WorkspaceID, "idle"))
	select { // drain an earlier signal
	case <-w.Changed():
	default:
	}
	w.RefreshContainerAgents(t.Context())
	select {
	case <-w.Changed():
	case <-time.After(time.Second):
		t.Fatal("a container agent's new status was not signalled")
	}
	if a, _ := find(w.Snapshot(), res.AgentID); a.Status != "idle" {
		t.Fatalf("status %+v", a)
	}

	// Its timeline comes from the container's daemon.
	box.SetTimeline(res.AgentID, "e1", paseotest.Entry(1, 1, paseotest.Message("assistant_message", "Parser done.")))
	tl, err := w.Timeline(t.Context(), res.AgentID, nil)
	if err != nil || len(tl.Entries) != 1 {
		t.Fatalf("timeline %+v %v", tl, err)
	}
	for _, q := range host.Requests("fetch_agent_timeline_request") {
		if q["agentId"] == res.AgentID {
			t.Fatal("the host's daemon was asked for a container agent's timeline")
		}
	}

	// A daemon that cannot answer keeps the container's last agents; a container that is gone has none.
	box.FailRequest("fetch_agents_request", "busy")
	w.RefreshContainerAgents(t.Context())
	if _, ok := find(w.Snapshot(), res.AgentID); !ok {
		t.Fatal("a failed read dropped the container's agents")
	}
	rc.mu.Lock()
	rc.sessions = nil
	rc.mu.Unlock()
	w.RefreshContainerAgents(t.Context())
	if s := w.Snapshot(); len(s.Agents) != 2 {
		t.Fatalf("agents of a container that is gone: %+v", s.Agents)
	}
}

// A V2 run's agent commands carry runContainer: the host starts the agent (and its workspace) in
// that run's own Paseo daemon, over the run's socket, not in its own; with no login lease and no
// worktree of a host checkout, since the container already has the run's checkout on its branch.
func TestAgentCommandsRunInTheRunsContainer(t *testing.T) {
	d := paseotest.New(t, paseoTestToken)
	rc := &paseoRunContainers{daemons: map[string]*paseotest.Daemon{rcRun: d}, clients: map[string]*paseo.Client{}}
	t.Cleanup(func() {
		for _, c := range rc.clients {
			c.Close()
		}
	})
	w := &Watcher{RunContainers: rc} // no host daemon at all: every call must go to the run's
	ws := `{"runContainer":"` + rcRun + `","cwd":"/work/app","title":"Run","agent":{"provider":"claude","model":"claude-opus-5-5","mode":"bypassPermissions",
		"title":"Orchestrator","prompt":"go","labels":{"intelligence.run":"` + rcRun + `","intelligence.role":"orchestrator"}}}`
	res, err := w.Execute(t.Context(), Command{ID: "c1", Kind: CreateWorkspaceKind, Args: json.RawMessage(ws)})
	if err != nil || res.WorkspaceID == "" || res.AgentID == "" {
		t.Fatalf("create_workspace in the run's container: %+v %v", res, err)
	}
	if got := d.AgentStatus(res.AgentID); got == "" {
		t.Fatal("the orchestrator is not in the run's daemon")
	}
	finder := `{"runContainer":"` + rcRun + `","cwd":"/work/home","provider":"claude","mode":"bypassPermissions","title":"Find the project",
		"prompt":"pick","labels":{"intelligence.run":"` + rcRun + `","intelligence.role":"project"}}`
	fres, err := w.Execute(t.Context(), Command{ID: "c2", Kind: CreateAgentKind, Args: json.RawMessage(finder)})
	if err != nil || fres.AgentID == "" {
		t.Fatalf("create_agent in the run's container: %+v %v", fres, err)
	}
	send := `{"runContainer":"` + rcRun + `","agentId":"` + res.AgentID + `","text":"Zach answered"}`
	if _, err := w.Execute(t.Context(), Command{ID: "c3", Kind: SendMessageKind, Args: json.RawMessage(send)}); err != nil {
		t.Fatalf("send_message in the run's container: %v", err)
	}
	archive := `{"runContainer":"` + rcRun + `","agentId":"` + fres.AgentID + `"}`
	if _, err := w.Execute(t.Context(), Command{ID: "c4", Kind: ArchiveAgentKind, Args: json.RawMessage(archive)}); err != nil {
		t.Fatalf("archive_agent in the run's container: %v", err)
	}

	// A run with no container on this host, a host without the runner, a malformed run id, and a
	// kind that never runs in a container are refused.
	other := strings.Replace(ws, rcRun, "0123abcd-0000-4000-8000-000000000009", 1)
	if _, err := w.Execute(t.Context(), Command{ID: "c5", Kind: CreateWorkspaceKind, Args: json.RawMessage(other)}); !errors.Is(err, runner.ErrNoRun) {
		t.Fatalf("a run with no container here: %v", err)
	}
	if _, err := (&Watcher{}).Execute(t.Context(), Command{ID: "c6", Kind: CreateWorkspaceKind, Args: json.RawMessage(ws)}); err == nil || !strings.Contains(err.Error(), "HOST_RUNNER") {
		t.Fatalf("a host without the runner: %v", err)
	}
	if _, err := ParseCommand(CreateAgentKind, json.RawMessage(`{"runContainer":"nope","cwd":"/work/home","provider":"claude"}`)); err == nil {
		t.Fatal("a malformed runContainer was accepted")
	}
	if _, err := ParseCommand(ReadFileKind, json.RawMessage(`{"runContainer":"`+rcRun+`","path":"/etc/hosts"}`)); err == nil {
		t.Fatal("runContainer on read_file was accepted")
	}
}
