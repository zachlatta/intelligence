package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const stopTok = "tok_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// childOf is an agent of the fake Paseo that parent started ("" for none).
func childOf(id, parent, workspace, status string) map[string]any {
	a := paseotest.Agent(id, workspace, status)
	a["labels"] = map[string]any{}
	if parent != "" {
		a["labels"] = map[string]any{"paseo.parent-agent-id": parent}
	}
	return a
}

// stopHost is a real host client on a fake Paseo daemon that runs agents.
func stopHost(t *testing.T, agents ...map[string]any) (*paseotest.Daemon, *hostclient.Watcher) {
	t.Helper()
	d := paseotest.New(t, stopTok)
	d.SetWorkspaces(paseotest.Workspace("w-run", "worktree", "running"), paseotest.Workspace("w-side", "worktree", "running"))
	d.SetAgents(agents...)
	w := &hostclient.Watcher{RetryEvery: 20 * time.Millisecond, TurnPoll: 10 * time.Millisecond,
		StopQuiet: 100 * time.Millisecond,
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: stopTok, ClientID: "test"})
		}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	for deadline := time.Now().Add(5 * time.Second); !w.Snapshot().Connected; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the host client never connected to the fake Paseo")
		}
	}
	return d, w
}

// runCommand has the host client run cmd and reports its result to the server.
func runCommand(t *testing.T, b *rawHost, w *hostclient.Watcher, cmd hostclient.Command) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	res, err := w.Execute(ctx, cmd)
	raw, _ := json.Marshal(res)
	u := &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandSucceeded, Result: raw}
	if err != nil {
		u.Status, u.Error = hostclient.CommandFailed, err.Error()
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: u}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

// Canceling a run stops the builder its orchestrator started, not only the orchestrator.
func TestCancelingARunStopsItsWorkingBuilder(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")
	run := startCancelTestRun(t, h, b)
	d, w := stopHost(t, childOf("orch-1", "", "w-run", "running"), childOf("builder-1", "orch-1", "w-run", "running"))
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	runCommand(t, b, w, b.command())
	for _, id := range []string{"orch-1", "builder-1"} {
		if s := d.AgentStatus(id); s != "idle" {
			t.Errorf("%s is %q after the cancel, want its turn stopped", id, s)
		}
	}
	if n := len(d.Requests("archive_agent_request")) + len(d.Requests("archive_workspace_request")); n != 0 {
		t.Errorf("the cancel archived %d things: it only interrupts", n)
	}
	wantStops(t, h, run, "Stopped 2 agents.")
}

// wantStops checks what run's history says of its agents being stopped, oldest first.
func wantStops(t *testing.T, h http.Handler, run string, want ...string) {
	t.Helper()
	_, res := sqlPost(t, h, q(`SELECT text FROM workflow_run_events WHERE kind = 'agents_stopped' AND run_id = '`+run+`' ORDER BY id`))
	var got []string
	for _, row := range res.Rows {
		got = append(got, row[0].(string))
	}
	if len(got) != len(want) {
		t.Fatalf("history says %q, want %q", got, want)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Errorf("history says %q, want %q", got[i], want[i])
		}
	}
}

// takeStop takes the stop of an ended run's agents off its host's stream.
func takeStop(t *testing.T, b *rawHost) {
	t.Helper()
	if c := b.command(); c.Kind != hostclient.StopRunAgentsKind {
		t.Fatalf("command = %s, want stop_run_agents for the run that just ended", c.Kind)
	}
}

func countCommands(t *testing.T, h http.Handler, kind string) float64 {
	t.Helper()
	_, res := sqlPost(t, h, q(`SELECT count(*) FROM commands WHERE kind = '`+kind+`'`))
	return res.Rows[0][0].(float64)
}

func cancelRun(t *testing.T, h http.Handler, run string) int {
	t.Helper()
	return call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch).Code
}

// The orchestrator's own fail and cancel stop its sub-agents, not the turn it is ending itself.
func TestARunsOwnFailAndCancelStopItsSubAgents(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"fail", "cancel"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			h, _ := dbServer(t)
			sendReport(t, h, wfReport())
			key := keyOf(t, h, "host-1")
			b := openStream(t, h, "host-1")
			run := startCancelTestRun(t, h, b)
			if end == "cancel" { // only after a person's word
				if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"cancel this"}`, sameOriginFetch); rec.Code/100 != 2 {
					t.Fatalf("input: %d %s", rec.Code, rec.Body)
				}
				succeed(t, b, b.command(), `{}`)
			}
			d, w := stopHost(t, childOf("orch-1", "", "w-run", "running"), childOf("builder-1", "orch-1", "w-side", "running"))
			if code, msg := move(t, h, key, run, map[string]string{"move": end, "why": "the owner asked"}); code != http.StatusOK {
				t.Fatalf("%s: %d %s", end, code, msg)
			}
			runCommand(t, b, w, b.command())
			if o, c := d.AgentStatus("orch-1"), d.AgentStatus("builder-1"); o != "running" || c != "idle" {
				t.Errorf("orchestrator %q, builder %q: want only the builder stopped", o, c)
			}
			wantStops(t, h, run, "Stopped 1 agent.")
		})
	}
}

// A run canceled while its orchestrator starts: the start's result comes later, to a run that is over.
func TestAnOrchestratorThatStartsAfterTheCancelIsStopped(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "Investigate example.com issue")
	start := b.command()
	if code := cancelRun(t, h, run); code != http.StatusNoContent {
		t.Fatalf("cancel = %d", code)
	}
	if n := countCommands(t, h, hostclient.StopRunAgentsKind); n != 0 {
		t.Fatalf("%v stops queued before any agent was known", n)
	}
	d, w := stopHost(t, childOf("orch-late", "", "w-run", "running"))
	for range 2 { // a host may report a result again
		succeed(t, b, start, `{"workspaceId":"w-run","agentId":"orch-late"}`)
	}
	runCommand(t, b, w, b.command())
	if s := d.AgentStatus("orch-late"); s != "idle" {
		t.Errorf("the late orchestrator is %q", s)
	}
	if n := countCommands(t, h, hostclient.StopRunAgentsKind); n != 1 {
		t.Errorf("%v stops, want 1", n)
	}
	wantStops(t, h, run, "Stopped 1 agent.")
}

// A follow-up goes on with the ended run's orchestrator, so it must not start while the host may
// still be stopping that run's agents, also when the host connects again and is sent the stop again.
func TestAFollowUpWaitsForTheStopOfTheRunItContinues(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(t *testing.T, h http.Handler, run string){
		"canceled from its page": func(t *testing.T, h http.Handler, run string) {
			if code := cancelRun(t, h, run); code != http.StatusNoContent {
				t.Fatalf("cancel = %d", code)
			}
		},
		"failed by its orchestrator": func(t *testing.T, h http.Handler, run string) {
			if code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": "fail", "why": "no way on"}); code != http.StatusOK {
				t.Fatalf("fail = %d %s", code, msg)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, _ := dbServer(t)
			sendReport(t, h, wfReport())
			b := openStream(t, h, "host-1")
			run := startCancelTestRun(t, h, b)
			end(t, h, run)
			stop := b.command()
			if stop.Kind != hostclient.StopRunAgentsKind {
				t.Fatalf("command = %s", stop.Kind)
			}
			if stop.ServerTime.IsZero() {
				t.Error("the stop does not say the server's time")
			}
			if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/follow-up", `{"text":"And the other half?"}`, sameOriginFetch); rec.Code >= 300 {
				t.Fatalf("follow-up = %d %s", rec.Code, rec.Body)
			}
			waiting := func() {
				t.Helper()
				_, res := sqlPost(t, h, q(`SELECT string_agg(status, ',') FROM commands WHERE kind = 'continue_email'`))
				if res.Rows[0][0] != "queued" {
					t.Fatalf("the follow-up's message is %v while the stop is unfinished, want queued", res.Rows[0][0])
				}
			}
			waiting()
			_ = b.conn.CloseNow()
			b = openStream(t, h, "host-1") // the host client restarted
			if again := b.command(); again.ID != stop.ID {
				t.Fatalf("sent %s again, want the stop", again.Kind)
			}
			waiting()
			succeed(t, b, stop, `{"stopRun":{"agents":1,"processes":0}}`)
			if next := b.command(); next.Kind != hostclient.ContinueEmailKind || !strings.Contains(string(next.Args), `"orch-1"`) {
				t.Fatalf("then %s %s, want the follow-up with the same orchestrator", next.Kind, next.Args)
			}
		})
	}
}

func TestCancelingOnAnOlderHostClientStillStopsTheKnownAgents(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	run := startCancelTestRun(t, h, b)
	other := startRun(t, h, createWorkflow(t, h, workflow.Starting), "Another job")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET orchestrator_id = 'orch-2' WHERE id = $1`, other); err != nil {
		t.Fatal(err)
	}
	b.command() // the other run's start
	rep := wfReport()
	rep.Paseo.Workspaces = append(rep.Paseo.Workspaces, hostclient.Workspace{ID: "w-run", Name: "Run", Kind: "worktree", Directory: "/w/run"})
	for _, a := range [][2]string{{"orch-1", ""}, {"builder-1", "orch-1"}, {"grandchild", "builder-1"}, {"person", ""}, {"orch-2", "builder-1"}, {"child-2", "orch-2"}} {
		rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: a[0], ParentID: a[1], WorkspaceID: "w-run", Status: "running"})
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	if code := cancelRun(t, h, run); code != http.StatusNoContent {
		t.Fatalf("cancel = %d", code)
	}
	stop := b.command()
	for range 2 { // reported again
		if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: stop.ID, Status: hostclient.CommandFailed,
			Error: `unknown command kind "stop_run_agents"`}}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
	}
	_, res := sqlPost(t, h, q(`SELECT string_agg(args->>'agentId', ',' ORDER BY args->>'agentId') FROM commands WHERE kind = 'cancel_agent'`))
	if got := res.Rows[0][0]; got != "builder-1,grandchild,orch-1" {
		t.Errorf("told %v to stop, want the run's three", got)
	}
	wantStops(t, h, run, "runs an older client, so only the agents Intelligence knew of were told to stop (3)")
}

func TestCancelingWithTheHostOfflineSaysWhatCameOfIt(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	run := startCancelTestRun(t, h, b)
	_ = b.conn.CloseNow()
	if code := cancelRun(t, h, run); code != http.StatusNoContent {
		t.Fatalf("cancel with the host offline = %d", code)
	}
	if code := cancelRun(t, h, run); code != http.StatusConflict {
		t.Errorf("a second cancel = %d, want 409", code)
	}
	if n := countCommands(t, h, hostclient.StopRunAgentsKind); n != 1 {
		t.Fatalf("%v stops queued, want 1", n)
	}
	var id string
	var expires time.Time
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text, expires_at FROM commands WHERE kind = 'stop_run_agents'`).Scan(&id, &expires); err != nil {
		t.Fatal(err)
	}
	early := workflow.NewEngine(d.Owner, func() time.Time { return expires.Add(-time.Minute) })
	late := workflow.NewEngine(d.Owner, func() time.Time { return expires.Add(time.Minute) })
	for _, e := range []*workflow.Engine{early, late, late} {
		if err := e.ReconcileAgentStops(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	const expired = "Could not stop this run's agents: host-1 did not connect within an hour. They may still be working there"
	wantStops(t, h, run, expired)
	// The host had it after all, and its answer comes late: that is what happened.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE commands SET status = 'succeeded', finished_at = $2,
		result = '{"stopRun":{"agents":2,"processes":3,"leftAlone":["1 detached process (server)"]}}' WHERE id = $1`, id, expires.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	later := workflow.NewEngine(d.Owner, func() time.Time { return expires.Add(2 * time.Minute) })
	for range 2 {
		if err := later.CommandUpdated(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	wantStops(t, h, run, expired, "Stopped 2 agents and 3 processes they left running. Left alone: 1 detached process (server).")
}

// The command ends processes on the word of whoever names the agents, so nobody can queue it.
func TestNobodyCanQueueAnAgentStop(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	rec := call(t, h, http.MethodPost, "/api/hosts/host-1/commands", `{"kind":"stop_run_agents","args":{"runId":"r","agentIds":["a"]}}`, sameOriginFetch)
	if rec.Code != http.StatusBadRequest || countCommands(t, h, hostclient.StopRunAgentsKind) != 0 {
		t.Errorf("= %d %s", rec.Code, rec.Body)
	}
}
