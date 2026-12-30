package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// startBot runs a bot_turn_start that must fail, with a deadline of its own.
func startBot(t *testing.T, w *Watcher, id string, limit time.Duration, extra map[string]any) CommandResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	res, err := w.Execute(ctx, Command{ID: id, Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil, extra))})
	if err == nil {
		t.Fatalf("the start succeeded: %+v", res)
	}
	return res
}

// A failed bot_turn_start says notStarted only when no agent can have had the turn, so the server
// may start it again without ever running it twice.
func TestBotTurnStartSaysWhenNothingStarted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(d *paseotest.Daemon, w *Watcher)
		want  bool
	}{
		{"an agent env the host refuses", func(_ *paseotest.Daemon, w *Watcher) {
			w.AgentEnv = map[string]string{"ANTHROPIC_AUTH_TOKEN": "x"}
		}, true},
		{"no workspace", func(d *paseotest.Daemon, _ *Watcher) {
			d.FailRequest("workspace.create.request", "disk full")
		}, true},
		{"Paseo refuses the agent", func(d *paseotest.Daemon, _ *Watcher) {
			d.RefuseCreateAgent(func(map[string]any) string { return "provider unavailable" })
		}, true},
		{"Paseo refuses, and no list proves that no agent exists", func(d *paseotest.Daemon, _ *Watcher) {
			d.RefuseCreateAgent(func(map[string]any) string { return "provider unavailable" })
			d.FailRequest("fetch_agents_request", "daemon busy")
		}, false},
		{"Paseo refuses, but the command's agent exists", func(d *paseotest.Daemon, _ *Watcher) {
			ag := paseotest.Agent("a7", "w1", "idle")
			ag["labels"] = map[string]any{"intelligence.command": "start"}
			d.SetAgents(ag)
			d.RefuseCreateAgent(func(map[string]any) string { return "initial prompt failed" })
		}, false},
		{"no answer to the creation", func(d *paseotest.Daemon, _ *Watcher) {
			d.Delay("agent.create.request", 5*time.Second)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := daemon(t)
			w := botWatcher(t, d)
			tc.setup(d, w)
			if res := startBot(t, w, "start", 1500*time.Millisecond, nil); res.NotStarted != tc.want {
				t.Fatalf("notStarted = %v, want %v (%+v)", res.NotStarted, tc.want, res)
			}
		})
	}
}

// A message whose delivery to the warm agent is unknown must not also start a fresh agent.
func TestBotTurnStartNeverStartsASecondAgentAfterAnUnknownSend(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	d.Delay("send_agent_message_request", 5*time.Second)
	res := startBot(t, w, "turn-2", 700*time.Millisecond, map[string]any{"reuseAgentId": first.AgentID})
	if res.NotStarted {
		t.Fatalf("notStarted after an unanswered send: %+v", res)
	}
	if n := len(d.Requests("agent.create.request")); n != 1 {
		t.Fatalf("agent creates = %d, want only the first", n)
	}
}

func TestBotTurnStartArgsThatDoNotParseStartedNothing(t *testing.T) {
	t.Parallel()
	w := &Watcher{}
	res, err := w.Execute(t.Context(), Command{ID: "x", Kind: BotTurnStartKind, Args: json.RawMessage(`{"fromTheFuture":1}`)})
	if err == nil || !res.NotStarted {
		t.Fatalf("res = %+v (%v), want notStarted", res, err)
	}
}

func TestRunnerSaysAnExpiredBotTurnStartStartedNothing(t *testing.T) {
	t.Parallel()
	u := &updates{}
	r := &Runner{Report: u.report, Now: func() time.Time { return t0 }}
	r.Handle(t.Context(), Command{ID: "c1", Kind: BotTurnStartKind, ExpiresAt: t0.Add(-time.Second)})
	r.Handle(t.Context(), Command{ID: "c2", Kind: SendMessageKind, ExpiresAt: t0.Add(-time.Second)})
	r.Wait()
	got := map[string]string{}
	for _, up := range u.got {
		got[up.ID] = string(up.Result)
	}
	if got["c1"] != `{"notStarted":true}` || got["c2"] != "" {
		t.Fatalf("results = %v", got)
	}
}

type fakeBotContainers struct {
	fakeRunContainers
	dir      string
	paseoErr error
}

func (f *fakeBotContainers) BotDir(string) (string, error) { return f.dir, nil }

func (f *fakeBotContainers) FinishBotTurn(context.Context, string, BotContainerFinish) error {
	return nil
}

func (f *fakeBotContainers) Paseo(context.Context, string) (*paseo.Client, error) {
	return nil, f.paseoErr
}

// A container turn's start that failed before its agent says so, and a later start of the same
// turn runs in a container generation of its own: the earlier one's credential stays revoked.
func TestBotContainerStartThatFailsBeforeItsAgent(t *testing.T) {
	t.Parallel()
	f := &fakeBotContainers{dir: t.TempDir(), paseoErr: errors.New("daemon never came up")}
	w := &Watcher{RunContainers: f}
	res := startBot(t, w, "start", time.Second, map[string]any{"container": map[string]any{
		"image": "ghcr.io/acme/runtime@sha256:x", "generation": 2}})
	if !res.NotStarted {
		t.Fatalf("res = %+v, want notStarted", res)
	}
	if len(f.created) != 1 || f.created[0].Generation != 2 || len(f.removed) != 1 {
		t.Fatalf("created %+v, removed %v", f.created, f.removed)
	}
	if res.BotStart == nil {
		t.Fatal("missing timings for failed container start")
	}
}

var _ BotContainers = (*fakeBotContainers)(nil)

var _ RunContainers = (*fakeBotContainers)(nil)
