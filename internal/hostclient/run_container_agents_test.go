package hostclient

import (
	"context"
	"encoding/json"
	"errors"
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
	checkTTL(t, d, "1h")
	scheduled := strings.Replace(ws, `"labels":{`, `"labels":{"intelligence.singleStepSchedule":"true",`, 1)
	if _, err := w.Execute(t.Context(), Command{ID: "scheduled", Kind: CreateWorkspaceKind, Args: json.RawMessage(scheduled)}); err != nil {
		t.Fatal(err)
	}
	checkTTL(t, d, "5m")
	finder := `{"runContainer":"` + rcRun + `","cwd":"/work/home","provider":"claude","mode":"bypassPermissions","title":"Find the project",
		"prompt":"pick","labels":{"intelligence.run":"` + rcRun + `","intelligence.role":"project"}}`
	fres, err := w.Execute(t.Context(), Command{ID: "c2", Kind: CreateAgentKind, Args: json.RawMessage(finder)})
	if err != nil || fres.AgentID == "" {
		t.Fatalf("create_agent in the run's container: %+v %v", fres, err)
	}
	checkTTL(t, d, "5m")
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
}

func TestRunContainerRefreshAgentSkipsBusyAgentAndSerializesWithSend(t *testing.T) {
	t.Parallel()
	d := paseotest.New(t, paseoTestToken)
	rc := &paseoRunContainers{daemons: map[string]*paseotest.Daemon{rcRun: d}, clients: map[string]*paseo.Client{}}
	t.Cleanup(func() {
		for _, c := range rc.clients {
			c.Close()
		}
	})
	d.SetAgents(
		map[string]any{"id": "rc-run", "workspaceId": "w1", "provider": "antigravity", "status": "running"},
		map[string]any{"id": "rc-init", "workspaceId": "w1", "provider": "antigravity", "status": "initializing"},
		map[string]any{"id": "rc-idle", "workspaceId": "w1", "provider": "antigravity", "status": "idle"},
	)
	w := &Watcher{RunContainers: rc}

	for _, id := range []string{"rc-run", "rc-init"} {
		args := `{"runContainer":"` + rcRun + `","agentId":"` + id + `"}`
		res, err := w.Execute(t.Context(), Command{ID: "ref-" + id, Kind: RefreshAgentKind, Args: json.RawMessage(args)})
		if err != nil {
			t.Fatalf("refresh_agent(%s) in run container failed: %v", id, err)
		}
		if res.AgentID != id || res.WorkspaceID != "w1" {
			t.Fatalf("refresh_agent(%s) = %+v, want AgentID=%s WorkspaceID=w1", id, res, id)
		}
	}
	if got := d.Requests("refresh_agent_request"); len(got) != 0 {
		t.Fatalf("run-container refresh_agent reloaded busy agent(s): %v", got)
	}

	// Concurrent send_message and refresh_agent on an idle run-container agent must serialize so
	// refresh never kills a turn that send_message already started (and send never runs mid-refresh).
	d.Delay("refresh_agent_request", 50*time.Millisecond)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		args := `{"runContainer":"` + rcRun + `","agentId":"rc-idle","text":"go"}`
		_, err := w.Execute(t.Context(), Command{ID: "rc-send", Kind: SendMessageKind, Args: json.RawMessage(args)})
		errs <- err
	}()
	go func() {
		defer wg.Done()
		args := `{"runContainer":"` + rcRun + `","agentId":"rc-idle"}`
		_, err := w.Execute(t.Context(), Command{ID: "rc-ref", Kind: RefreshAgentKind, Args: json.RawMessage(args)})
		errs <- err
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent run-container command failed: %v", err)
		}
	}
	refreshes := d.Requests("refresh_agent_request")
	sends := d.Requests("send_agent_message_request")
	if len(sends) != 1 {
		t.Fatalf("send_agent_message_request = %d, want 1", len(sends))
	}
	// Either send ran first (making agent running -> 0 reloads) or refresh ran strictly before send.
	if len(refreshes) > 1 {
		t.Fatalf("refreshes = %d, want 0 or 1", len(refreshes))
	}
	if len(refreshes) == 1 && reqSeq(t, refreshes[0]) >= reqSeq(t, sends[0]) {
		t.Fatalf("refresh (%v) ran after send_message (%v)", refreshes[0]["requestId"], sends[0]["requestId"])
	}
}
