package web

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	contStanding = "Standing rule: use metric units"
	contMessage  = "Please add the subtotal"
	contInput    = "Keep the table short"
	contQuestion = "Which registry account should publish this?"
	contAnswer   = "Publish from the shared account"
)

// continuation is a follow-up run whose host has been sent continue_email for its earlier
// orchestrator, orch-1, and has not reported what came of it.
type continuation struct {
	t        *testing.T
	d        dbtest.DB
	h        *testServer
	b        *rawHost
	e        *workflow.Engine
	clock    *fakeClock
	key, run string
	sent     hostclient.Command
}

func newContinuation(t *testing.T) *continuation {
	t.Helper()
	d := dbtest.New(t)
	clock := &fakeClock{t: t0}
	h := newStallServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.SecretBox = testSecretBox(t) })
	h.local.wf.SecretBox = h.local.cfg.SecretBox
	c := &continuation{t: t, d: d, h: h, e: h.local.wf, clock: clock, b: stallReport(t, h, wfReport())}
	c.key = keyOf(t, h, "host-1")
	def := workflow.Starting
	def.Trigger = workflow.TriggerManual
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Build the image."},
		{ID: "check", Kind: workflow.KindStep, Title: "Check the work", Instructions: "Check it."},
		{ID: "publish", Kind: workflow.KindStep, Title: "Publish the image", Instructions: "Push it to the registry."},
	}
	old := startRun(t, h, createWorkflow(t, h, def), "Build the image")
	succeed(t, c.b, c.b.command(), `{"workspaceId":"ws-1","agentId":"orch-1"}`)
	c.move(old, map[string]any{"move": "done", "summary": "Built"})
	if rec := call(t, h, http.MethodPost, "/api/workflow-standing-inputs", `{"text":"`+contStanding+`","expires":"7d"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("standing input: %d %s", rec.Code, rec.Body)
	}
	for _, cmd := range c.claim() {
		succeed(t, c.b, cmd, `{"workspaceId":"ws-1"}`)
	}
	c.clock.Add(time.Second)
	if err := pgx.BeginFunc(t.Context(), d.Owner, func(tx pgx.Tx) error {
		var ok bool
		var err error
		c.run, ok, err = c.e.ContinueEmailTx(t.Context(), tx, h.acct.ID, old, "And publish it", clock.Now())
		if err == nil && !ok {
			t.Fatal("the earlier orchestrator was not continued")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c.sent = c.b.command()
	if c.sent.Kind != hostclient.ContinueEmailKind {
		t.Fatalf("sent %s, want continue_email", c.sent.Kind)
	}
	return c
}

// move is what `intelligence workflow` sends. The run's workspace holds no code, as the CLI would say
// of it when the move may end the run.
func (c *continuation) move(run string, m map[string]any) string {
	c.t.Helper()
	c.clock.Add(time.Second)
	switch m["move"] {
	case "done", "next", "skip", "steer":
		m = maps.Clone(m)
		m["finish"] = map[string]bool{"noCode": true}
	}
	code, msg := moveAny(c.t, c.h, c.key, run, m)
	if code != http.StatusOK {
		c.t.Fatalf("%v: %d %s", m["move"], code, msg)
	}
	return msg
}

// claim is every command the host is sent now, none being an error.
func (c *continuation) claim() []hostclient.Command {
	c.t.Helper()
	c.clock.Add(time.Second)
	cmds, err := c.b.local.reg.Claim(c.t.Context(), "host-1", fleet.ClaimOptions{StreamID: c.b.streamID, RetryReady: true}, c.clock.Now())
	if err != nil {
		c.t.Fatal(err)
	}
	out := c.b.Commands
	c.b.Commands = nil
	for _, cmd := range cmds {
		out = append(out, cmd.Wire())
	}
	return out
}

// messages claims what the host is sent now, succeeds it, and returns the texts sent to agent.
func (c *continuation) messages(agent string) string {
	c.t.Helper()
	var texts []string
	for _, cmd := range c.claim() {
		switch cmd.Kind {
		case hostclient.CreateWorkspaceKind, hostclient.ContinueEmailKind:
			c.t.Fatalf("started a competing agent, or sent the email again: %s %s", cmd.Kind, cmd.Args)
		case hostclient.SendMessageKind:
			var a hostclient.AgentArgs
			if err := json.Unmarshal(cmd.Args, &a); err != nil {
				c.t.Fatal(err)
			}
			if a.AgentID != agent {
				c.t.Fatalf("message to %q, want %q", a.AgentID, agent)
			}
			texts = append(texts, a.Text)
		}
		succeed(c.t, c.b, cmd, `{}`)
	}
	return strings.Join(texts, "\n\n")
}

// replacement claims the one new orchestrator started for the run, and returns its prompt.
func (c *continuation) replacement() string {
	c.t.Helper()
	if err := c.e.StartQueued(c.t.Context()); err != nil {
		c.t.Fatal(err)
	}
	var prompts []string
	for _, cmd := range c.claim() {
		if cmd.Kind == hostclient.SendMessageKind || cmd.Kind == hostclient.ContinueEmailKind {
			c.t.Fatalf("sent to the lost agent: %s %s", cmd.Kind, cmd.Args)
		}
		if cmd.Kind == hostclient.CreateWorkspaceKind {
			var a hostclient.CreateWorkspaceArgs
			if err := json.Unmarshal(cmd.Args, &a); err != nil || a.Agent == nil {
				c.t.Fatalf("create: %v %s", err, cmd.Args)
			}
			prompts = append(prompts, a.Agent.Prompt)
			succeed(c.t, c.b, cmd, `{"workspaceId":"ws-2","agentId":"orch-2"}`)
		}
	}
	if len(prompts) != 1 {
		c.t.Fatalf("started %d orchestrators, want 1 (run %v)", len(prompts), readRun(c.t, c.h, c.run))
	}
	return prompts[0]
}

// otherRun starts another run on the host, with orchestrator orch-9.
func (c *continuation) otherRun() string {
	c.t.Helper()
	other := startRun(c.t, c.h, fixedWorkflow(c.t, c.h), "Another change")
	for range 2 { // its start, then its standing input
		for _, cmd := range c.claim() {
			succeed(c.t, c.b, cmd, `{"workspaceId":"ws-9","agentId":"orch-9"}`)
		}
	}
	return other
}

// capRuns lets n runs go at once on the host.
func (c *continuation) capRuns(n int) {
	c.t.Helper()
	ownerExec(c.t, c.d, `INSERT INTO host_admission_overrides(host,max_concurrent_runs) VALUES('host-1',$1)
		ON CONFLICT(host) DO UPDATE SET max_concurrent_runs=excluded.max_concurrent_runs`, n)
}

// report has the host report agents, and no other, as live: archived ones are not among them.
func (c *continuation) report(agents ...hostclient.Agent) {
	c.t.Helper()
	rep := wfReport()
	rep.Paseo.Agents = agents
	if ack := c.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		c.t.Fatal(ack.Error)
	}
}

// resent claims the continue_email that resumes a stalled run, all the host is sent, and its text.
func (c *continuation) resent() (hostclient.Command, string) {
	c.t.Helper()
	cmds := c.claim()
	if len(cmds) != 1 || cmds[0].Kind != hostclient.ContinueEmailKind {
		c.t.Fatalf("sent %+v, want one continue_email", cmds)
	}
	var a hostclient.ContinueEmailArgs
	if err := json.Unmarshal(cmds[0].Args, &a); err != nil || a.AgentID != "orch-1" || a.RunID != c.run {
		c.t.Fatalf("continue_email: %v %+v", err, a)
	}
	return cmds[0], a.Text
}

func (c *continuation) message(text string) {
	c.t.Helper()
	c.clock.Add(time.Second)
	if err := pgx.BeginFunc(c.t.Context(), c.d.Owner, func(tx pgx.Tx) error {
		return c.e.MessageTx(c.t.Context(), tx, c.h.acct.ID, c.run, "Another email in the thread", text)
	}); err != nil {
		c.t.Fatal(err)
	}
}

func (c *continuation) input(text string) {
	c.t.Helper()
	c.clock.Add(time.Second)
	if _, err := c.e.AddInput(c.t.Context(), c.h.acct.ID, c.run, text); err != nil {
		c.t.Fatal(err)
	}
}

func (c *continuation) ask(ahead bool) {
	c.t.Helper()
	m := map[string]any{"move": "ask", "note": contQuestion, "blockedBy": "credential",
		"secrets": []map[string]string{{"name": "Registry token", "purpose": "Publish the image"}}}
	if ahead {
		m["forStep"] = "publish"
	}
	c.move(c.run, m)
}

func (c *continuation) answer() {
	c.t.Helper()
	c.clock.Add(time.Second)
	for i, want := range []int{http.StatusNoContent, http.StatusConflict} { // answerable once
		if rec := call(c.t, c.h, http.MethodPost, "/api/workflow-runs/"+c.run+"/reply", `{"text":"`+contAnswer+`"}`, sameOriginFetch); rec.Code != want {
			c.t.Fatalf("answer %d: %d %s, want %d", i+1, rec.Code, rec.Body, want)
		}
	}
}

// result reports what came of cmd, twice, as a host that resends its results does.
func (c *continuation) result(cmd hostclient.Command, outcome string) {
	c.t.Helper()
	u := hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandFailed}
	switch outcome {
	case "expired":
		c.clock.Add(24*time.Hour + time.Minute)
		if err := c.e.RetryStarts(c.t.Context()); err != nil {
			c.t.Fatal(err)
		}
		if err := c.e.CommandUpdated(c.t.Context(), cmd.ID); err != nil {
			c.t.Fatal(err)
		}
		return
	case "succeeded":
		u.Status, u.Result = hostclient.CommandSucceeded, json.RawMessage(`{"workspaceId":"ws-1","agentId":"orch-1"}`)
	case "not delivered":
		u.Error, u.Result = "not connected to the Paseo daemon", json.RawMessage(`{"agentId":"orch-1","notDelivered":true,"failureStage":"connect"}`)
	case "unrecoverable":
		u.Error, u.Result = "workspace cannot be recovered (directory_missing): it is gone", json.RawMessage(`{"agentId":"orch-1","notDelivered":true,"failureStage":"inspect_workspace"}`)
	case "uncertain":
		u.Error, u.Result = "connection lost", json.RawMessage(`{"agentId":"orch-1","failureStage":"send_message"}`)
	case "gone":
		u.Error, u.Result = "Agent not found: orch-1", json.RawMessage(`{"agentId":"orch-1","notDelivered":true,"agentGone":true,"failureStage":"inspect_agent"}`)
	default:
		c.t.Fatalf("no outcome %q", outcome)
	}
	for range 2 {
		c.clock.Add(time.Second)
		if ack := c.b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &u}); ack.Error != "" {
			c.t.Fatal(ack.Error)
		}
		if err := c.e.CommandUpdated(c.t.Context(), cmd.ID); err != nil {
			c.t.Fatal(err)
		}
	}
}

// decisionStands checks that the question is on show, with its reason, its secret request and who
// may answer it, in status.
func (c *continuation) decisionStands(status string) {
	c.t.Helper()
	r := readContinuityRun(c.t, c.h, c.run)
	if r["status"] != status || !strings.Contains(r["note"].(string), contQuestion) || r["ask_blocked_by"] != "credential" || r["error"] != "" || r["finished_at"] != nil {
		c.t.Fatalf("the question is gone: status %v (want %s), note %q, blocked by %v, error %q", r["status"], status, r["note"], r["ask_blocked_by"], r["error"])
	}
	target, err := workflow.EvaluateRunWaitTarget(c.t.Context(), c.d.Owner, c.run, c.clock.Now())
	if err != nil || !target.NeedsOwner {
		c.t.Fatalf("the question is not the owner's: %+v %v", target, err)
	}
	c.count(1, `SELECT count(*) FROM workflow_run_secrets WHERE run_id=$1 AND status='pending' AND NOT inferred`)
	c.count(0, `SELECT count(*) FROM notices WHERE kind IN ('run.failed', 'run.stalled') AND run_id=$1`)
}

func (c *continuation) count(want int, sql string) {
	c.t.Helper()
	var n int
	if err := c.d.Owner.QueryRow(c.t.Context(), sql, c.run).Scan(&n); err != nil || n != want {
		c.t.Fatalf("%s = %d (%v), want %d", sql, n, err, want)
	}
}

// onceInOrder checks that text has each of wants exactly once, in their order.
func onceInOrder(t *testing.T, text string, wants ...string) {
	t.Helper()
	last := -1
	for _, w := range wants {
		if n := strings.Count(text, w); n != 1 {
			t.Fatalf("%q is there %d times, want once:\n%s", w, n, text)
		}
		if at := strings.Index(text, w); at < last {
			t.Fatalf("%q is out of order:\n%s", w, text)
		} else {
			last = at
		}
	}
}

// settled checks that every input of the run is recorded as delivered, and that nothing more goes.
func (c *continuation) settled(agent string) {
	c.t.Helper()
	c.count(0, `SELECT count(*) FROM workflow_run_inputs WHERE run_id=$1 AND NOT delivered`)
	c.input("One more thing")
	if text := c.messages(agent); !strings.Contains(text, "One more thing") || strings.Contains(text, contStanding) || strings.Contains(text, contMessage) ||
		strings.Contains(text, contInput) || strings.Contains(text, contAnswer) {
		c.t.Fatalf("inputs went again:\n%s", text)
	}
}

func TestLateContinuationResultKeepsTheOwnersQuestion(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"expired", "not delivered", "uncertain", "succeeded"} {
		t.Run("waiting/"+outcome, func(t *testing.T) {
			t.Parallel()
			c := newContinuation(t)
			c.message(contMessage)
			c.input(contInput)
			c.ask(false)
			c.message("Sent while waiting")
			c.decisionStands(workflow.Waiting)
			c.result(c.sent, outcome)
			c.decisionStands(workflow.Waiting)
			if text := c.messages("orch-1"); text != "" { // parked until the answer
				t.Fatalf("woke the waiting orchestrator:\n%s", text)
			}
			c.answer()
			onceInOrder(t, c.messages("orch-1"), contStanding, contMessage, contInput, contAnswer, "Sent while waiting")
			c.count(1, `SELECT count(*) FROM workflow_run_events WHERE run_id=$1 AND kind='reply'`)
			c.settled("orch-1")
		})
		t.Run("ahead/"+outcome, func(t *testing.T) {
			t.Parallel()
			c := newContinuation(t)
			c.message(contMessage)
			c.input(contInput)
			c.ask(true)
			onceInOrder(t, c.messages("orch-1"), contStanding, contMessage, contInput) // it asked, so it is there
			c.result(c.sent, outcome)
			c.decisionStands(workflow.Running)
			c.answer()
			onceInOrder(t, c.messages("orch-1"), contAnswer)
			c.settled("orch-1")
		})
		t.Run("answered first/"+outcome, func(t *testing.T) {
			t.Parallel()
			c := newContinuation(t)
			c.message(contMessage)
			c.ask(false)
			c.answer()
			text := c.messages("orch-1")
			c.result(c.sent, outcome)
			if got := runField(t, c.h, c.run, "status"); got != workflow.Running {
				t.Fatalf("status = %v, want running", got)
			}
			onceInOrder(t, text+c.messages("orch-1"), contStanding, contMessage, contAnswer)
			c.settled("orch-1")
		})
	}
}

// An agent that is gone cannot compete: a new one starts, with the question and its answer.
func TestLostContinuedOrchestratorResumesWithTheQuestionAndAnswer(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, c *continuation, prompt string) {
		t.Helper()
		onceInOrder(t, prompt, contQuestion, contAnswer)
		for _, want := range []string{contStanding, contMessage, contInput} {
			onceInOrder(t, prompt, want)
		}
		if !strings.Contains(prompt, "never repeat") {
			t.Fatalf("the prompt does not warn of what was already done:\n%s", prompt)
		}
		r := readRun(t, c.h, c.run)
		if r["status"] != workflow.Running || r["orchestrator_id"] != "orch-2" {
			t.Fatalf("not resumed: %v", r)
		}
		c.settled("orch-2")
	}
	for _, ahead := range []bool{false, true} {
		name := map[bool]string{false: "waiting", true: "ahead"}[ahead]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newContinuation(t)
			c.message(contMessage)
			c.input(contInput)
			c.ask(ahead) // the ask ahead's inputs are still queued to it when it is found gone
			c.result(c.sent, "gone")
			c.decisionStands(workflow.Waiting)
			if err := c.e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if text := c.messages("orch-1"); text != "" {
				t.Fatalf("sent to an agent that is gone:\n%s", text)
			}
			c.answer()
			check(t, c, c.replacement())
		})
	}
	t.Run("answered first", func(t *testing.T) {
		t.Parallel()
		c := newContinuation(t)
		c.message(contMessage)
		c.input(contInput)
		c.ask(false)
		c.answer()
		c.result(c.sent, "gone")
		check(t, c, c.replacement())
	})
	t.Run("found gone by the answer", func(t *testing.T) {
		t.Parallel()
		c := newContinuation(t)
		c.message(contMessage)
		c.input(contInput)
		c.ask(false)
		c.result(c.sent, "expired")
		c.answer()
		for _, cmd := range c.claim() {
			if cmd.Kind == hostclient.SendMessageKind {
				failCommand(t, c.b, cmd, "Request failed: Agent not found: orch-1")
			}
		}
		check(t, c, c.replacement())
	})
}

// The replacement's own start can fail: its retry has the question, the answer and the inputs, once.
func TestReplacementOrchestratorStartRetryKeepsTheAnswer(t *testing.T) {
	t.Parallel()
	c := newContinuation(t)
	c.clock.Add(time.Since(c.clock.Now())) // host_status reads the database's clock
	c.message(contMessage)
	c.input(contInput)
	c.ask(false)
	c.result(c.sent, "gone")
	c.answer()
	if err := c.e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range c.claim() {
		if cmd.Kind == hostclient.CreateWorkspaceKind {
			failCommand(t, c.b, cmd, "temporary failure")
		}
	}
	c.clock.Add(20 * time.Second)
	rep := wfReport()
	if ack := c.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	if err := c.e.RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}
	onceInOrder(t, c.replacement(), contMessage, contStanding, contInput, contQuestion, contAnswer)
	c.settled("orch-2")
}

// A run that asked while an earlier server still held its continuation pending keeps its question
// too, and is answered with what was queued behind that continuation.
func TestContinuationPendingWhenItsRunAskedIsSettled(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"result", "answer"} {
		t.Run(first, func(t *testing.T) {
			t.Parallel()
			c := newContinuation(t)
			c.ask(false)
			if _, err := c.d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET pending_command=$2 WHERE id=$1", c.run, c.sent.ID); err != nil {
				t.Fatal(err)
			}
			if first == "result" {
				c.result(c.sent, "not delivered")
				c.decisionStands(workflow.Waiting)
			}
			c.answer()
			onceInOrder(t, c.messages("orch-1"), contStanding, contAnswer)
			c.result(c.sent, "expired")
			if got := runField(t, c.h, c.run, "status"); got != workflow.Running {
				t.Fatalf("status = %v, want running", got)
			}
			c.settled("orch-1")
		})
	}
}

// Only the owner answers for a credential, before and after the late result.
func TestLateContinuationResultLeavesTheAnswerToTheOwner(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"expired", "gone"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			c := newContinuation(t)
			c.ask(false)
			c.result(c.sent, outcome)
			rec := call(t, anon(c.h), http.MethodPost, "/api/workflow-runs/"+c.run+"/reply", `{"text":"Go ahead"}`,
				map[string]string{"Authorization": "Bearer " + c.key, "Content-Type": "application/json"})
			if rec.Code < 400 {
				t.Fatalf("an agent's host key answered the owner's question: %d", rec.Code)
			}
			c.decisionStands(workflow.Waiting)
		})
	}
}

// Whether the prompt arrived is unknown: no second agent starts, and the run waits, on show, for
// its orchestrator to go on or for someone to resume it.
func TestUncertainContinuationWaitsForItsOrchestrator(t *testing.T) {
	t.Parallel()
	const email = "And publish it"
	const starts = `SELECT count(*) FROM commands WHERE kind='create_workspace' AND args->'agent'->'labels'->>'intelligence.run'=$1`
	for _, outcome := range []string{"expired", "uncertain"} {
		stalled := func(t *testing.T) *continuation {
			t.Helper()
			c := newContinuation(t)
			c.message(contMessage)
			c.input(contInput)
			c.result(c.sent, outcome)
			r := readContinuityRun(t, c.h, c.run)
			if r["status"] != workflow.Stalled || r["finished_at"] != nil || r["error"] == "" || r["orchestrator_id"] != "orch-1" {
				t.Fatalf("not a visible, recoverable wait: %v %v", r["status"], r["error"])
			}
			c.count(1, `SELECT count(*) FROM notices WHERE kind IN ('run.failed', 'run.stalled') AND run_id=$1`)
			if text := c.messages("orch-1"); text != "" {
				t.Fatalf("sent something by itself:\n%s", text)
			}
			c.report() // the host is there again, so the run can take room
			return c
		}
		// The host does not report an archived agent: only continue_email restores it and its workspace.
		for _, how := range []string{"resume", "message", "input", "reply"} {
			t.Run("archived/"+how+"/"+outcome, func(t *testing.T) {
				t.Parallel()
				c := stalled(t)
				c.report()
				var want []string
				switch how {
				case "resume":
					if err := c.e.Resume(t.Context(), c.h.acct.ID, c.run); err != nil {
						t.Fatal(err)
					}
				case "message":
					c.message("Please go on")
					want = append(want, "Please go on")
				case "input":
					c.input("Please go on")
					want = append(want, "Please go on")
				case "reply":
					c.answer()
					want = append(want, contAnswer)
				}
				first, text := c.resent()
				onceInOrder(t, text, append([]string{contStanding, contInput}, want...)...)
				if !strings.Contains(text, email) || !strings.Contains(text, contMessage) {
					t.Fatalf("the prompt or a message is missing:\n%s", text)
				}
				c.message("While it is restored")
				// It fails before sending, which says nothing of the first send: a visible wait again.
				c.result(first, "not delivered")
				if r := readRun(t, c.h, c.run); r["status"] != workflow.Stalled || r["error"] == "" {
					t.Fatalf("a failed restore left the run hanging: %v", r)
				}
				if text := c.messages("orch-1"); text != "" {
					t.Fatalf("sent something by itself:\n%s", text)
				}
				if err := c.e.Resume(t.Context(), c.h.acct.ID, c.run); err != nil {
					t.Fatal(err)
				}
				again, text := c.resent()
				onceInOrder(t, text, append([]string{contStanding, contInput}, append(want, "While it is restored")...)...)
				c.result(again, "succeeded")
				if got := runField(t, c.h, c.run, "status"); got != workflow.Running {
					t.Fatalf("status = %v, want running", got)
				}
				c.settled("orch-1")
			})
		}
		// A reported one is resumed when it is idle or has stopped, and never while it is at work.
		for _, status := range []string{"idle", "closed", "error", "running", "initializing"} {
			t.Run("reported "+status+"/"+outcome, func(t *testing.T) {
				t.Parallel()
				c := stalled(t)
				c.report(hostclient.Agent{ID: "orch-1", WorkspaceID: "ws-1", Status: status})
				err := c.e.Resume(t.Context(), c.h.acct.ID, c.run)
				if status == "running" || status == "initializing" {
					if err == nil || runField(t, c.h, c.run, "status") != workflow.Stalled {
						t.Fatalf("resumed an orchestrator at work: %v", err)
					}
					c.count(1, `SELECT count(*) FROM commands WHERE kind='continue_email' AND args->>'runId'=$1`)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				cmd, text := c.resent()
				onceInOrder(t, text, contStanding, contInput)
				c.result(cmd, "succeeded")
				if got := runField(t, c.h, c.run, "status"); got != workflow.Running {
					t.Fatalf("status = %v, want running", got)
				}
			})
		}
		t.Run("cannot be restored/"+outcome, func(t *testing.T) {
			t.Parallel()
			c := stalled(t)
			c.input("Please go on")
			cmd, _ := c.resent()
			c.report() // its host does not report it: it cannot be at work
			c.result(cmd, "unrecoverable")
			prompt := c.replacement()
			c.count(1, starts)
			onceInOrder(t, prompt, email, contMessage)
			onceInOrder(t, prompt, contStanding, contInput, "Please go on")
			if !strings.Contains(prompt, "never repeat") {
				t.Fatalf("the replacement is not warned:\n%s", prompt)
			}
			c.settled("orch-2")
		})
		// The same result, but the host still reports the agent, which may be at work on the first prompt.
		t.Run("cannot be restored but reported/"+outcome, func(t *testing.T) {
			t.Parallel()
			c := stalled(t)
			c.input("Please go on")
			cmd, _ := c.resent()
			live := hostclient.Agent{ID: "orch-1", WorkspaceID: "ws-1", Status: "idle"}
			c.report(live)
			c.result(cmd, "unrecoverable")
			if err := c.e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if r := readRun(t, c.h, c.run); r["status"] != workflow.Stalled || r["error"] == "" || r["orchestrator_id"] != "orch-1" {
				t.Fatalf("not a visible wait for the agent that is there: %v", r)
			}
			if text := c.messages("orch-1"); text != "" { // fails on a start command too
				t.Fatalf("sent something by itself:\n%s", text)
			}
			c.count(0, starts)
			// What it may not have had is kept, and goes with the next Resume.
			c.report(live)
			if err := c.e.Resume(t.Context(), c.h.acct.ID, c.run); err != nil {
				t.Fatal(err)
			}
			again, text := c.resent()
			onceInOrder(t, text, contStanding, contInput, "Please go on")
			if !strings.Contains(text, email) || !strings.Contains(text, contMessage) {
				t.Fatalf("the prompt or a message is missing:\n%s", text)
			}
			c.result(again, "succeeded")
			c.settled("orch-1")
		})
		t.Run("moves while it is sent again/"+outcome, func(t *testing.T) {
			t.Parallel()
			c := stalled(t)
			c.input("Please go on")
			c.move(c.run, map[string]any{"move": "next", "summary": "Built"}) // it had the first one
			text := c.messages("orch-1")
			onceInOrder(t, text, contStanding, contMessage, contInput, "Please go on")
			if strings.Contains(text, email) {
				t.Fatalf("an email it has was sent again:\n%s", text)
			}
			c.settled("orch-1")
		})
		// Every run on the repository is told of a land: that is nobody's word to go on.
		t.Run("a land notice waits/"+outcome, func(t *testing.T) {
			t.Parallel()
			c := stalled(t)
			before := runField(t, c.h, c.run, "error")
			other := c.otherRun()
			if msg := c.move(other, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}}); !strings.Contains(msg, "Told 1 other live run") {
				t.Fatalf("landed: %s", msg)
			}
			if r := readRun(t, c.h, c.run); r["status"] != workflow.Stalled || r["error"] != before {
				t.Fatalf("a land notice resumed the run: %v", r)
			}
			if text := c.messages("orch-1"); text != "" {
				t.Fatalf("a land notice sent something:\n%s", text)
			}
			c.input("Please go on")
			cmd, text := c.resent()
			onceInOrder(t, text, contStanding, contInput, "Another run landed on this repository's main:", "Please go on")
			c.result(cmd, "succeeded")
			c.settled("orch-1")
		})
		t.Run("resumed/"+outcome, func(t *testing.T) {
			t.Parallel()
			c := stalled(t)
			c.report(hostclient.Agent{ID: "orch-1", WorkspaceID: "ws-1", Status: "idle"})
			if err := c.e.Resume(t.Context(), c.h.acct.ID, c.run); err != nil {
				t.Fatal(err)
			}
			cmd, text := c.resent()
			c.result(cmd, "succeeded")
			onceInOrder(t, text, contStanding, contInput, "Continue this workflow")
			if !strings.Contains(text, email) || !strings.Contains(text, contMessage) || !strings.Contains(text, "do not do it again") {
				t.Fatalf("resumed without the email, or without the warning:\n%s", text)
			}
			c.settled("orch-1")
		})
		t.Run("went on by itself/"+outcome, func(t *testing.T) {
			t.Parallel()
			c := stalled(t)
			c.move(c.run, map[string]any{"move": "next", "summary": "Built"})
			text := c.messages("orch-1")
			onceInOrder(t, text, contStanding, contMessage, contInput)
			if strings.Contains(text, email) {
				t.Fatalf("an email it has was sent again:\n%s", text)
			}
			c.settled("orch-1")
		})
	}
	t.Run("late success", func(t *testing.T) {
		t.Parallel()
		c := newContinuation(t)
		c.message(contMessage)
		c.result(c.sent, "expired")
		c.result(c.sent, "succeeded")
		if r := readRun(t, c.h, c.run); r["status"] != workflow.Running || r["error"] != "" {
			t.Fatalf("a confirmed delivery left the run stalled: %v", r)
		}
		onceInOrder(t, c.messages("orch-1"), contStanding, contMessage)
		c.count(1, `SELECT count(*) FROM workflow_run_events WHERE run_id=$1 AND kind='email_continued'`)
		c.settled("orch-1")
	})
	// A second try that failed before sending says nothing about the first.
	t.Run("sent twice", func(t *testing.T) {
		t.Parallel()
		c := newContinuation(t)
		if _, err := c.d.Owner.Exec(t.Context(), "UPDATE commands SET attempts=2 WHERE id=$1", c.sent.ID); err != nil {
			t.Fatal(err)
		}
		c.result(c.sent, "not delivered")
		if got := runField(t, c.h, c.run, "status"); got != workflow.Stalled {
			t.Fatalf("status = %v, want stalled", got)
		}
		if text := c.messages("orch-1"); text != "" {
			t.Fatalf("sent something by itself:\n%s", text)
		}
	})
}

// A stalled run gives its place back, so whoever resumes it takes room first. On a full host it waits
// in the queue, and what the queue then sends still restores the agent, with all it has not had, once.
func TestStalledContinuationTakesRoomBeforeItIsRestored(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"resume", "message", "input", "reply"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			c := newContinuation(t)
			c.message(contMessage)
			c.input(contInput)
			c.otherRun()
			c.result(c.sent, "expired")
			busy := hostclient.Agent{ID: "orch-9", WorkspaceID: "ws-9", Status: "running"}
			c.report(busy)
			c.capRuns(1)
			want := []string{contStanding, contInput}
			switch how {
			case "resume":
				if err := c.e.Resume(t.Context(), c.h.acct.ID, c.run); err != nil {
					t.Fatal(err)
				}
			case "message":
				c.message("Please go on")
				want = append(want, "Please go on")
			case "input":
				c.input("Please go on")
				want = append(want, "Please go on")
			case "reply":
				c.answer()
				want = append(want, contAnswer)
			}
			if got := runField(t, c.h, c.run, "status"); got != workflow.Queued {
				t.Fatalf("status = %v on a full host, want queued", got)
			}
			if cmds := c.claim(); len(cmds) != 0 {
				t.Fatalf("sent without room: %+v", cmds)
			}
			c.capRuns(5)
			c.report(busy)
			if err := c.e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			cmd, text := c.resent()
			onceInOrder(t, text, want...)
			if !strings.Contains(text, "And publish it") || !strings.Contains(text, contMessage) {
				t.Fatalf("the prompt or a message is missing:\n%s", text)
			}
			// The run waits on that command: a restore that fails is on show again.
			c.result(cmd, "not delivered")
			if r := readRun(t, c.h, c.run); r["status"] != workflow.Stalled || r["error"] == "" {
				t.Fatalf("a failed restore left the run hanging: %v", r)
			}
			if err := c.e.Resume(t.Context(), c.h.acct.ID, c.run); err != nil {
				t.Fatal(err)
			}
			cmd, _ = c.resent()
			c.result(cmd, "succeeded")
			c.settled("orch-1")
		})
	}
}

// Someone's chat with the orchestrator itself resumes the run too. Its next move shows that it had the
// prompt, which does not go again, and it gets the rest.
func TestChatWithAStalledContinuationSendsWhatWasHeld(t *testing.T) {
	t.Parallel()
	c := newContinuation(t)
	c.message(contMessage)
	c.input(contInput)
	c.result(c.sent, "expired")
	c.report(hostclient.Agent{ID: "orch-1", WorkspaceID: "ws-1", Status: "idle"})
	if err := pgx.BeginFunc(t.Context(), c.d.Owner, func(tx pgx.Tx) error {
		held, err := c.e.AdmitChat(t.Context(), tx, "host-1", "orch-1")
		if err == nil && held != "" {
			t.Errorf("the chat was held for run %s on a host with room", held)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c.move(c.run, map[string]any{"move": "next", "summary": "Built"})
	text := c.messages("orch-1")
	onceInOrder(t, text, contStanding, contMessage, contInput)
	if strings.Contains(text, "And publish it") {
		t.Fatalf("an email it has was sent again:\n%s", text)
	}
	c.settled("orch-1")
}

// The orchestrator had its question answered, but the answer finds it archived with no workspace: the
// run does not go on as if it had been told.
func TestAnswerThatCannotReachItsOrchestratorStallsTheRun(t *testing.T) {
	t.Parallel()
	c := newContinuation(t)
	c.ask(false)
	c.report()
	c.answer()
	for range 3 { // the watchdog wakes it once more, then stalls the run
		for _, cmd := range c.claim() {
			if cmd.Kind == hostclient.SendMessageKind {
				failCommand(t, c.b, cmd, "refresh parked agent orch-1: Workspace directory is missing")
			} else {
				succeed(t, c.b, cmd, `{}`)
			}
		}
		for range 2 {
			c.clock.Add(2 * time.Minute)
			c.report()
			if err := c.e.ReconcileStalls(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if r := readRun(t, c.h, c.run); r["status"] != workflow.Stalled || r["error"] == "" {
		t.Fatalf("the run hangs: %v", r)
	}
	if err := c.e.Resume(t.Context(), c.h.acct.ID, c.run); err != nil {
		t.Fatal(err)
	}
	cmd, text := c.resent()
	onceInOrder(t, text, contStanding, contAnswer)
	c.result(cmd, "succeeded")
	c.settled("orch-1")
}

// An orchestrator that must be restored is sent the options its wake had: the sub-agents parked with
// it, how the message treats a running turn, and the command it waits for.
func TestRestoredOrchestratorKeepsItsWakeOptions(t *testing.T) {
	t.Parallel()
	stalled := func(t *testing.T) *continuation {
		t.Helper()
		c := newContinuation(t)
		c.ask(false)
		parked := false
		for _, cmd := range c.claim() {
			if cmd.Kind == hostclient.ParkAgentsKind {
				parked = true
				succeed(t, c.b, cmd, `{"workspaceId":"ws-1","agentId":"orch-1","archivedAgents":2,"parkedAgents":["orch-1","helper-1"]}`)
			}
		}
		if !parked {
			t.Fatal("the ask parked nobody")
		}
		c.report()
		c.answer()
		for range 3 { // the watchdog wakes it once more, then stalls the run
			for _, cmd := range c.claim() {
				if cmd.Kind == hostclient.SendMessageKind {
					failCommand(t, c.b, cmd, "refresh parked agent orch-1: Workspace directory is missing")
				} else {
					succeed(t, c.b, cmd, `{}`)
				}
			}
			for range 2 {
				c.clock.Add(2 * time.Minute)
				c.report()
				if err := c.e.ReconcileStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := runField(t, c.h, c.run, "status"); got != workflow.Stalled {
			t.Fatalf("status = %v, want stalled", got)
		}
		return c
	}
	options := func(t *testing.T, cmd hostclient.Command) hostclient.ContinueEmailArgs {
		t.Helper()
		var a hostclient.ContinueEmailArgs
		if err := json.Unmarshal(cmd.Args, &a); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.UnparkAgents, []string{"helper-1"}) {
			t.Fatalf("unparkAgents = %v, want [helper-1]", a.UnparkAgents)
		}
		return a
	}
	resume := func(t *testing.T, c *continuation) {
		t.Helper()
		if err := c.e.Resume(t.Context(), c.h.acct.ID, c.run); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("with room", func(t *testing.T) {
		t.Parallel()
		c := stalled(t)
		resume(t, c)
		cmd, _ := c.resent()
		if a := options(t, cmd); a.Behavior != "" || a.AfterCommand != nil {
			t.Fatalf("Resume made up options: %+v", a)
		}
		// A restore that fails loses nothing: the next Resume has them too.
		c.result(cmd, "not delivered")
		resume(t, c)
		cmd, text := c.resent()
		options(t, cmd)
		onceInOrder(t, text, contStanding, contAnswer)
		c.result(cmd, "succeeded")
		c.settled("orch-1")
	})
	for _, prior := range []string{hostclient.CommandSucceeded, hostclient.CommandFailed} {
		t.Run("queued/"+prior, func(t *testing.T) {
			t.Parallel()
			c := stalled(t)
			c.otherRun()
			busy := hostclient.Agent{ID: "orch-9", WorkspaceID: "ws-9", Status: "running"}
			c.report(busy)
			c.capRuns(1)
			resume(t, c)
			if got := runField(t, c.h, c.run, "status"); got != workflow.Queued {
				t.Fatalf("status = %v on a full host, want queued", got)
			}
			if got := runField(t, c.h, c.run, "resume_options->'unparkAgents'->>0"); got != "helper-1" {
				t.Fatalf("queued helper = %v", got)
			}
			// Another wake can wait with the other two options as well.
			var after string
			if err := c.d.Owner.QueryRow(t.Context(), `INSERT INTO commands (host, kind, args, status, created_at, expires_at)
				VALUES ('host-1', 'park_agents', '{"agentId":"orch-1"}', 'running', $1, $2) RETURNING id::text`, c.clock.Now(), c.clock.Now().Add(time.Hour)).Scan(&after); err != nil {
				t.Fatal(err)
			}
			ownerExec(t, c.d, `UPDATE workflow_runs SET resume_options = resume_options || jsonb_build_object('behavior', 'queue', 'afterCommand', $2::text) WHERE id=$1`, c.run, after)
			c.capRuns(5)
			c.report(busy)
			if err := c.e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := runField(t, c.h, c.run, "resume_options"); got != nil {
				t.Fatalf("admission left wake options: %v", got)
			}
			if cmds := c.claim(); len(cmds) != 0 {
				t.Fatalf("sent before the command it waits for ended: %+v", cmds)
			}
			// A restore also goes on after a command that failed: it need not have worked.
			ownerExec(t, c.d, `UPDATE commands SET status=$2, finished_at=$3 WHERE id=$1`, after, prior, c.clock.Now())
			cmd, text := c.resent()
			if a := options(t, cmd); a.Behavior != hostclient.Queue || a.AfterCommand == nil || *a.AfterCommand != after {
				t.Fatalf("restore = %+v, want behavior queue after %s", a, after)
			}
			onceInOrder(t, text, contStanding, contAnswer)
			c.result(cmd, "succeeded")
			c.settled("orch-1")
		})
	}
}

// A continuation that no host ever took was not delivered: a new orchestrator starts.
func TestContinuationNeverSentStartsCold(t *testing.T) {
	t.Parallel()
	c := newContinuation(t)
	c.message(contMessage)
	if _, err := c.d.Owner.Exec(t.Context(), "UPDATE commands SET status='queued', sent_at=NULL, attempts=0 WHERE id=$1", c.sent.ID); err != nil {
		t.Fatal(err)
	}
	c.result(c.sent, "expired")
	onceInOrder(t, c.replacement(), contMessage)
	onceInOrder(t, c.messages("orch-2"), contStanding)
	c.count(0, `SELECT count(*) FROM notices WHERE kind IN ('run.failed', 'run.stalled') AND run_id=$1`)
	c.settled("orch-2")
}

// A stall alert says what can be done with a stalled run, and does not stand for a later failure.
func TestStalledContinuationAlertsAsAStall(t *testing.T) {
	t.Parallel()
	c := newContinuation(t)
	rec := &noticeRecorder{}
	c.e.Notify, c.e.NotifyAccount = rec, c.h.acct.Username
	c.result(c.sent, "expired")
	if err := c.e.SendFailureAlerts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(rec.notices) != 1 {
		t.Fatalf("alerts = %+v, want one", rec.notices)
	}
	for _, not := range []string{"failed", "retry", "Retry", "Fix the workflow"} {
		if strings.Contains(rec.notices[0].Title+rec.notices[0].Body, not) {
			t.Errorf("a stall's alert says %q: %+v", not, rec.notices[0])
		}
	}
	if !strings.Contains(rec.notices[0].Title, "stalled") || !strings.Contains(rec.notices[0].Body, "resume it") {
		t.Errorf("alert = %+v", rec.notices[0])
	}
	c.count(1, `SELECT count(*) FROM notices WHERE conversation='workflow-'||$1::text AND title LIKE 'Workflow run stalled%'`)

	c.move(c.run, map[string]any{"move": "status", "now": "Publishing"})
	for _, cmd := range c.claim() {
		succeed(t, c.b, cmd, `{}`)
	}
	if _, err := c.e.MoveRun(t.Context(), "host-1", c.run, workflow.Move{Move: "fail", Why: "The registry rejected the image"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.e.SendFailureAlerts(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.notices) != 2 || !strings.Contains(rec.notices[1].Title, "failed") || !strings.Contains(rec.notices[1].Body, "The registry rejected the image") {
		t.Fatalf("the failure did not alert with its own reason, once: %+v", rec.notices)
	}
	c.count(1, `SELECT count(*) FROM notices WHERE kind IN ('run.failed', 'run.stalled') AND run_id=$1 AND data->>'error'='The registry rejected the image'`)
}

// A stall that is over before its alert could go out sends none.
func TestStallThatIsOverSendsNoAlert(t *testing.T) {
	t.Parallel()
	c := newContinuation(t)
	c.result(c.sent, "expired")
	c.move(c.run, map[string]any{"move": "status", "now": "Publishing"})
	rec := &noticeRecorder{}
	c.e.Notify = rec
	if _, err := c.d.Owner.Exec(t.Context(), "UPDATE notices SET status='held' WHERE kind='run.stalled'"); err != nil {
		t.Fatal(err)
	}
	if err := c.e.SendFailureAlerts(t.Context()); err != nil || len(rec.notices) != 0 {
		t.Fatalf("alerts = %+v (%v), want none", rec.notices, err)
	}
}

// A move that would end the run hands over what its orchestrator has not been sent instead, once.
func TestFinishingFirstMoveGetsTheHeldInputs(t *testing.T) {
	t.Parallel()
	for name, base := range map[string]map[string]any{
		"done":  {"move": "done", "summary": "Published"},
		"fail":  {"move": "fail", "why": "The registry is down"},
		"steer": {"move": "steer", "note": "The same request"},
	} {
		for _, stalled := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: "/stalled"}[stalled], func(t *testing.T) {
				t.Parallel()
				c, m := newContinuation(t), maps.Clone(base)
				if name == "steer" {
					m["into"] = startRun(t, c.h, fixedWorkflow(t, c.h), "Another run")
					for range 2 { // its start, then its standing input
						for _, cmd := range c.claim() {
							succeed(t, c.b, cmd, `{"workspaceId":"ws-9","agentId":"orch-9"}`)
						}
					}
				}
				c.message(contMessage)
				c.input(contInput)
				if stalled {
					c.result(c.sent, "expired")
				}
				msg := c.move(c.run, m)
				onceInOrder(t, msg, contStanding, contMessage, contInput)
				if !strings.Contains(msg, "still running") || strings.Contains(msg, "And publish it") {
					t.Fatalf("move: %s", msg)
				}
				if got := runField(t, c.h, c.run, "status"); got != workflow.Running {
					t.Fatalf("status = %v, want running", got)
				}
				c.count(0, `SELECT count(*) FROM workflow_run_inputs WHERE run_id=$1 AND NOT delivered`)
				if text := c.messages("orch-1"); text != "" {
					t.Fatalf("what the move handed over went again:\n%s", text)
				}
				c.move(c.run, m)
				if got := runField(t, c.h, c.run, "status"); got == workflow.Running {
					t.Fatalf("%s did not end the run", name)
				}
				c.result(c.sent, "succeeded")
				for _, cmd := range c.claim() {
					if cmd.Kind == hostclient.SendMessageKind && strings.Contains(string(cmd.Args), `"orch-1"`) {
						t.Fatalf("sent to an ended run: %s", cmd.Args)
					}
				}
			})
		}
	}
}

// A cold start has the later emails in its input, and gets the other inputs once it has started.
func TestColdStartAfterContinuationSendsEachInputOnce(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"gone", "not delivered"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			c := newContinuation(t)
			c.message(contMessage)
			c.input(contInput)
			c.result(c.sent, outcome)
			onceInOrder(t, c.replacement(), contMessage)
			text := c.messages("orch-2")
			onceInOrder(t, text, contStanding, contInput)
			if strings.Contains(text, contMessage) {
				t.Fatalf("an email in the first prompt went again:\n%s", text)
			}
			c.settled("orch-2")
		})
	}
}

func TestContinuationThatArrivedSendsItsInputsInOrder(t *testing.T) {
	t.Parallel()
	c := newContinuation(t)
	c.message(contMessage)
	c.input(contInput)
	if text := c.messages("orch-1"); text != "" { // not ahead of the email they follow
		t.Fatalf("sent before the continuation arrived:\n%s", text)
	}
	c.result(c.sent, "succeeded")
	onceInOrder(t, c.messages("orch-1"), contStanding, contMessage, contInput)
	c.settled("orch-1")
}
