package hostclient

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// runAgent is an agent of the fake Paseo with exactly these labels.
func runAgent(id, workspace, status string, labels ...string) map[string]any {
	a := paseotest.Agent(id, workspace, status)
	l := map[string]any{}
	for i := 0; i+1 < len(labels); i += 2 {
		l[labels[i]] = labels[i+1]
	}
	a["labels"] = l
	return a
}

const parentLabel = "paseo.parent-agent-id"

// stopAt is when the run in these tests ended.
var stopAt = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

func stopWatcher(t *testing.T, d *paseotest.Daemon) *Watcher {
	t.Helper()
	w := watcher(t, d)
	w.StopQuiet = 150 * time.Millisecond
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	return w
}

func stopRun(t *testing.T, w *Watcher, args string) StopRunResult {
	t.Helper()
	res, err := w.Execute(t.Context(), Command{ID: "stop-1", Kind: StopRunAgentsKind, Args: json.RawMessage(args), CreatedAt: stopAt})
	if err != nil || res.StopRun == nil {
		t.Fatalf("stop_run_agents = %+v, %v", res, err)
	}
	return *res.StopRun
}

func interrupts(d *paseotest.Daemon) []string {
	var ids []string
	for _, r := range d.Requests("cancel_agent_request") {
		if id, _ := r["agentId"].(string); !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

const stopArgs = `{"runId":"run-1","agentIds":["orch"],"workspaceId":"w1"}`

func TestStopRunAgentsInterruptsTheWholeTreeAndNothingElse(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(
		runAgent("orch", "w1", "running", "intelligence.run", "run-1", "intelligence.role", "orchestrator"),
		runAgent("builder", "w1", "running", parentLabel, "orch"),
		runAgent("grandchild", "w2", "running", parentLabel, "builder"), // another workspace
		runAgent("resting", "w1", "idle", parentLabel, "orch"),
		runAgent("person", "w1", "running"), // someone's own session in the run's workspace
		runAgent("other-orch", "w2", "running", "intelligence.run", "run-2", "intelligence.role", "orchestrator"),
		runAgent("other-child", "w2", "running", parentLabel, "other-orch"),
		// a run this one launched, even were it recorded as started by this run's agent
		runAgent("launched-orch", "w2", "running", "intelligence.run", "run-3", parentLabel, "builder"),
		runAgent("launched-child", "w2", "running", parentLabel, "launched-orch"),
		runAgent("bot", "w2", "running", "intelligence.bot", "b1", "intelligence.bot-turn", "t1", parentLabel, "builder"),
	)
	r := stopRun(t, stopWatcher(t, d), stopArgs)
	if got := interrupts(d); !slices.Equal(got, []string{"builder", "grandchild", "orch"}) {
		t.Errorf("interrupted %v, want only the run's working agents", got)
	}
	if r.Agents != 3 || len(r.NotStopped) != 0 {
		t.Errorf("result = %+v, want 3 agents stopped", r)
	}
	if len(r.LeftAlone) != 1 || !strings.Contains(r.LeftAlone[0], `"Agent person"`) || !strings.Contains(r.LeftAlone[0], "did not start it") {
		t.Errorf("left alone = %q, want the person's session in the run's workspace named", r.LeftAlone)
	}
	if n := len(d.Requests("archive_agent_request")) + len(d.Requests("archive_workspace_request")); n != 0 {
		t.Errorf("archived %d things: a stop only interrupts", n)
	}
}

func TestStopRunAgentsLeavesUnclearOwnersAloneAndNamesThem(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(
		runAgent("orch", "w1", "running"),
		runAgent("orphan", "w1", "running", parentLabel, "gone"),
		runAgent("far-orphan", "w2", "running", parentLabel, "gone"), // Intelligence listed it with the run
		runAgent("strange", "w2", "running", parentLabel, "gone"),    // nothing ties it to the run: not named
		runAgent("loop-a", "w1", "running", parentLabel, "loop-b"),
		runAgent("loop-b", "w1", "running", parentLabel, "loop-a"),
		runAgent("self", "w1", "running", parentLabel, "self"),
		runAgent("abroad", "w1", "running", parentLabel, "orch", "paseo.parent-server-id", "another-server"),
	)
	r := stopRun(t, stopWatcher(t, d), `{"runId":"run-1","agentIds":["orch"],"workspaceId":"w1","knownAgents":["orch","far-orphan"]}`)
	if got := interrupts(d); !slices.Equal(got, []string{"orch"}) {
		t.Errorf("interrupted %v, want only orch", got)
	}
	all := strings.Join(r.LeftAlone, "\n")
	for _, id := range []string{"orphan", "far-orphan", "loop-a", "loop-b", "self", "abroad"} {
		if !strings.Contains(all, `"Agent `+id+`"`) {
			t.Errorf("%s is not named in %q", id, all)
		}
	}
	if len(r.LeftAlone) != 6 || strings.Contains(all, "strange") {
		t.Errorf("left alone = %q", r.LeftAlone)
	}
}

func TestStopRunAgentsFollowsAnArchivedParent(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "idle"), runAgent("middle", "w1", "idle", parentLabel, "orch"),
		runAgent("leaf", "w2", "running", parentLabel, "middle"))
	w := stopWatcher(t, d)
	for _, id := range []string{"middle", "orch"} { // a parked run's agents are archived
		if _, err := execute(t, w, ArchiveAgentKind, `{"agentId":"`+id+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	if r := stopRun(t, w, stopArgs); r.Agents != 1 || d.AgentStatus("leaf") != "idle" {
		t.Errorf("result = %+v, leaf %q: want it stopped", r, d.AgentStatus("leaf"))
	}
}

func TestStopRunAgentsCatchesABuilderThatStartsAfterIt(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "running"))
	w := stopWatcher(t, d)
	w.StopQuiet = 500 * time.Millisecond
	time.AfterFunc(200*time.Millisecond, func() { d.AddAgent(runAgent("late", "w2", "running", parentLabel, "orch")) })
	if r := stopRun(t, w, stopArgs); r.Agents != 2 || d.AgentStatus("late") != "idle" {
		t.Errorf("result = %+v, late %q: want both stopped", r, d.AgentStatus("late"))
	}
}

// A stopped sub-agent's notice can start a new turn of the agent that started it.
func TestStopRunAgentsStopsAParentItsChildWoke(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "running"), runAgent("builder", "w1", "running", parentLabel, "orch"))
	woken := false
	d.OnCancel(func(id string) bool {
		if id == "builder" && !woken {
			woken = true
			time.AfterFunc(40*time.Millisecond, func() { d.MoveAgent("orch", "running") })
		}
		return true
	})
	if r := stopRun(t, stopWatcher(t, d), stopArgs); r.Agents != 2 || d.AgentStatus("orch") != "idle" {
		t.Errorf("result = %+v, orch %q", r, d.AgentStatus("orch"))
	}
}

func TestStopRunAgentsKeepsTheOrchestratorThatEndedItsOwnRun(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "running"), runAgent("builder", "w2", "running", parentLabel, "orch"))
	r := stopRun(t, stopWatcher(t, d), `{"runId":"run-1","agentIds":["orch"],"keepAgent":"orch","workspaceId":"w1"}`)
	if got := interrupts(d); !slices.Equal(got, []string{"builder"}) || r.Agents != 1 || len(r.LeftAlone) != 0 {
		t.Errorf("interrupted %v, result %+v: want the builder only", got, r)
	}
}

// Someone who writes to an ended run's agent uses it again: a stop that was waiting for its host
// must not cut that off, nor what the agent starts for them.
func TestStopRunAgentsLeavesAnAgentWrittenToSinceAlone(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "idle"), runAgent("new-child", "w1", "running", parentLabel, "orch"),
		runAgent("builder", "w1", "idle"))
	w := stopWatcher(t, d)
	for id, at := range map[string]time.Time{"orch": stopAt.Add(time.Second), "builder": stopAt.Add(-time.Second)} {
		if _, err := w.Execute(t.Context(), Command{ID: "m-" + id, Kind: SendMessageKind, CreatedAt: at,
			Args: json.RawMessage(`{"agentId":"` + id + `","text":"go on"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	d.MoveAgent("orch", "running")
	d.MoveAgent("builder", "running")
	r := stopRun(t, w, `{"runId":"run-1","agentIds":["orch","builder"],"workspaceId":"w1"}`)
	if got := interrupts(d); !slices.Equal(got, []string{"builder"}) {
		t.Errorf("interrupted %v, want only the one written to before the run ended", got)
	}
	if len(r.LeftAlone) != 2 || !strings.Contains(r.LeftAlone[0], "new message") {
		t.Errorf("left alone = %q", r.LeftAlone)
	}
}

// The host client may restart (an update) before it reports a stop, and is then sent it again. What
// tells a follow-up run's agents from the ended run's must not be lost with it. The follow-up works
// with the same orchestrator, also when that one ended its own run (keepAgent).
func TestStopRunAgentsSentAgainAfterARestartLeavesAFollowUpAlone(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]string{
		"canceled by someone":   stopArgs,
		"ended by its own hand": `{"runId":"run-1","agentIds":["orch"],"keepAgent":"orch","workspaceId":"w1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := daemon(t)
			d.SetAgents(runAgent("orch", "w1", "idle", "intelligence.run", "run-1"))
			if _, err := stopWatcher(t, d).Execute(t.Context(), Command{ID: "m", Kind: SendMessageKind, CreatedAt: stopAt.Add(time.Second),
				Args: json.RawMessage(`{"agentId":"orch","text":"continue in run-2"}`)}); err != nil {
				t.Fatal(err)
			}
			d.AddAgent(runAgent("run2-builder", "w1", "running", parentLabel, "orch"))
			r := stopRun(t, stopWatcher(t, d), args) // a fresh client
			if got := interrupts(d); len(got) != 0 || r.Agents != 0 {
				t.Errorf("interrupted %v (%+v): they are the follow-up's", got, r)
			}
			if got := strings.Join(r.LeftAlone, "\n"); !strings.Contains(got, `"Agent run2-builder"`) {
				t.Errorf("left alone = %q, want the follow-up's builder named", got)
			}
		})
	}
}

// What someone types in Paseo itself is no command of ours. The daemon knows when it came.
func TestStopRunAgentsLeavesAnAgentWrittenToInPaseoAlone(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "idle"), runAgent("builder", "w1", "running", parentLabel, "orch"),
		runAgent("child", "w1", "running", parentLabel, "builder"), runAgent("checker", "w1", "idle", parentLabel, "orch"))
	d.WriteTo("orch", stopAt.Add(-time.Second)) // before the run ended: still the run's
	d.WriteTo("checker", stopAt.Add(-time.Hour))
	d.WriteTo("builder", stopAt.Add(time.Second))
	r := stopRun(t, stopWatcher(t, d), stopArgs)
	if got := interrupts(d); !slices.Equal(got, []string{"checker", "orch"}) {
		t.Errorf("interrupted %v, want all but the one written to since, and what it started", got)
	}
	if got := strings.Join(r.LeftAlone, "\n"); len(r.LeftAlone) != 2 || !strings.Contains(got, `"Agent builder"`) || !strings.Contains(got, `"Agent child"`) {
		t.Errorf("left alone = %q", got)
	}
}

// The daemon's times are this host's, and the run's end is the server's: a clock that is off must
// neither spare the run's agents nor claim someone's.
func TestStopRunAgentsAllowsForTheHostsClock(t *testing.T) {
	t.Parallel()
	for name, off := range map[string]time.Duration{"ahead": 10 * time.Minute, "behind": -10 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ended := time.Now().Add(-time.Minute) // on this host's clock
			d := daemon(t)
			d.SetAgents(runAgent("orch", "w1", "idle"), runAgent("before", "w1", "idle", parentLabel, "orch"),
				runAgent("since", "w1", "idle", parentLabel, "orch"))
			d.WriteTo("before", ended.Add(-20*time.Second))
			d.WriteTo("since", ended.Add(20*time.Second))
			w := stopWatcher(t, d)
			if _, err := w.Execute(t.Context(), Command{ID: "s", Kind: StopRunAgentsKind, Args: json.RawMessage(stopArgs),
				CreatedAt: ended.Add(-off), ServerTime: time.Now().Add(-off)}); err != nil {
				t.Fatal(err)
			}
			if got := interrupts(d); !slices.Equal(got, []string{"before"}) {
				t.Errorf("interrupted %v, want only the one written to before the run ended", got)
			}
		})
	}
}

// The time the server takes to acknowledge that the command runs is no part of its journey here: what
// someone writes meanwhile, or wrote after the run ended, stays after it.
func TestStopRunAgentsCountsFromTheCommandsArrival(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "idle"))
	w := stopWatcher(t, d)
	ended := time.Now().Add(-300 * time.Millisecond)
	d.WriteTo("orch", ended.Add(200*time.Millisecond))
	u := &updates{}
	r := &Runner{Exec: w.Execute, Report: func(ctx context.Context, up CommandUpdate) error {
		if up.Status == CommandRunning {
			time.Sleep(time.Second) // a slow acknowledgment
		}
		return u.report(ctx, up)
	}}
	r.Handle(t.Context(), Command{ID: "s", Kind: StopRunAgentsKind, CreatedAt: ended, ServerTime: time.Now(), Args: json.RawMessage(stopArgs)})
	r.Wait()
	if got := interrupts(d); len(got) != 0 || !slices.Equal(u.statuses(), []string{"s:running", "s:succeeded"}) {
		t.Errorf("interrupted %v (%v): it was written to after the run ended", got, u.statuses())
	}
}

// A message from before the run ended that waits for the turn, or is on its way, is not what someone
// typed in Paseo since. Once it has gone out it is itself, and starts a turn of the ended run.
func TestStopRunAgentsTellsAWaitingMessageFromWhatSomeoneTyped(t *testing.T) {
	t.Parallel()
	queued := func(t *testing.T, w *Watcher) (gone func()) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = w.Execute(ctx, Command{ID: "q", Kind: SendMessageKind, CreatedAt: time.Now().Add(-time.Second),
				Args: json.RawMessage(`{"agentId":"orch","text":"later","behavior":"queue"}`)})
		}()
		return func() { cancel(); <-done }
	}
	t.Run("someone typed while it waits", func(t *testing.T) {
		t.Parallel()
		d := daemon(t)
		d.SetAgents(runAgent("orch", "w1", "running"))
		w := stopWatcher(t, d)
		defer queued(t, w)()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			w.mu.Lock()
			waits := len(w.queues["orch"]) == 1
			w.mu.Unlock()
			if waits {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the message never waited")
			}
		}
		ended := time.Now()
		d.WriteTo("orch", ended.Add(50*time.Millisecond))
		if _, err := w.Execute(t.Context(), Command{ID: "s", Kind: StopRunAgentsKind, CreatedAt: ended, ServerTime: time.Now(), Args: json.RawMessage(stopArgs)}); err != nil {
			t.Fatal(err)
		}
		if got := interrupts(d); len(got) != 0 || len(d.Requests("send_agent_message_request")) != 0 {
			t.Errorf("interrupted %v: someone had typed to it since", got)
		}
	})
	t.Run("it went out after the run ended", func(t *testing.T) {
		t.Parallel()
		d := daemon(t)
		d.SetAgents(runAgent("orch", "w1", "idle"))
		w := stopWatcher(t, d)
		eventually(t, w, "orch", func(s PaseoStatus) bool { return len(s.Agents) == 1 })
		ended := time.Now()
		defer queued(t, w)()
		for deadline := time.Now().Add(5 * time.Second); len(d.Requests("send_agent_message_request")) == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the message never went out")
			}
		}
		if _, err := w.Execute(t.Context(), Command{ID: "s", Kind: StopRunAgentsKind, CreatedAt: ended, ServerTime: time.Now(), Args: json.RawMessage(stopArgs)}); err != nil {
			t.Fatal(err)
		}
		if got := interrupts(d); !slices.Equal(got, []string{"orch"}) {
			t.Errorf("interrupted %v, want the turn the ended run's own message started", got)
		}
	})
}

// An agent's first prompt is recorded a moment after it starts: that is no one using it again.
func TestStopRunAgentsStopsAnOrchestratorWhoseFirstPromptCameAfterTheRunEnded(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	late := runAgent("orch", "w1", "running")
	late["createdAt"] = stopAt.Add(-time.Second).Format(time.RFC3339Nano)
	late["lastUserMessageAt"] = stopAt.Add(time.Second).Format(time.RFC3339Nano)
	d.SetAgents(late)
	if r := stopRun(t, stopWatcher(t, d), stopArgs); r.Agents != 1 {
		t.Errorf("result = %+v, want the late orchestrator stopped", r)
	}
}

func TestStopRunAgentsSaysWhichAgentWouldNotStop(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "running"), runAgent("stuck", "w1", "running", parentLabel, "orch"))
	d.OnCancel(func(id string) bool { return id != "stuck" })
	w := stopWatcher(t, d)
	w.StopLimit = 3 * time.Second
	if r := stopRun(t, w, stopArgs); r.Agents != 1 || len(r.NotStopped) != 1 || !strings.Contains(r.NotStopped[0], "Agent stuck") {
		t.Errorf("result = %+v, want stuck named as not stopped", r)
	}
}

func TestStopRunAgentsTwiceDoesNothingMore(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetAgents(runAgent("orch", "w1", "running"))
	w := stopWatcher(t, d)
	stopRun(t, w, stopArgs)
	if r := stopRun(t, w, stopArgs); r.Agents != 0 || len(d.Requests("cancel_agent_request")) != 1 {
		t.Errorf("second stop = %+v after %d interrupts", r, len(d.Requests("cancel_agent_request")))
	}
}

func TestStopRunAgentsArgs(t *testing.T) {
	t.Parallel()
	for args, ok := range map[string]bool{
		stopArgs:                                         true,
		`{"runId":"run-1"}`:                              false,
		`{"agentIds":["a"]}`:                             false,
		`{"runId":"run-1","agentIds":[""]}`:              false,
		`{"runId":"r","agentIds":["a"],"x":1}`:           false,
		`{"runId":"r","agentIds":["a"],"keepAgent":"b"}`: false,
	} {
		if _, err := ParseCommand(StopRunAgentsKind, json.RawMessage(args)); (err == nil) != ok {
			t.Errorf("%s: %v", args, err)
		}
	}
}
