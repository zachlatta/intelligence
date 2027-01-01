package webtest

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

// ContainerRunDemo is a V2 run at work whose container's agents host-1 sends, and one that ended before its host
// could. Every value is invented.
type ContainerRunDemo struct {
	Live, Before string // the runs
	Orchestrator string
	Builder      string
	Reviewer     string
	t            *testing.T
	d            dbtest.DB
	account      int64
	seq          map[string]int
}

const demoContainer = "ir-demo-g0"

// SeedContainerRun seeds h's account with a ContainerRunDemo.
func SeedContainerRun(t *testing.T, d dbtest.DB, h http.Handler) *ContainerRunDemo {
	t.Helper()
	runs := SeedRunPageDemo(t, d, h)
	demo := &ContainerRunDemo{Live: runs.Live, Before: runs.Ask, Orchestrator: "orch-inside", Builder: "build-inside", Reviewer: "review-inside",
		t: t, d: d, account: serverOf(t, h).Account.ID, seq: map[string]int{}}
	demo.exec(`DELETE FROM workflow_run_agents`)
	demo.exec(`UPDATE hosts SET run_transcripts_since = now() - interval '1 hour' WHERE name = 'host-1'`)
	demo.exec(`UPDATE workflow_runs SET runtime = 'container', workspace_id = '', orchestrator_id = $2 WHERE id = $1`, demo.Live, demo.Orchestrator)
	demo.exec(`UPDATE workflow_runs SET runtime = 'container', workspace_id = '', orchestrator_id = 'gone-inside', status = 'succeeded', note = '',
		created_at = now() - interval '2 days', updated_at = now() - interval '1 day', finished_at = now() - interval '1 day' WHERE id = $1`, demo.Before)
	demo.exec(`INSERT INTO containers (kind, current, run_id, account_id, host, container_id, status, ready_at, removed_at)
		SELECT 'run', true, id, account_id, host, $1, CASE WHEN finished_at IS NULL THEN 'ready' ELSE 'removed' END, created_at, finished_at FROM workflow_runs WHERE runtime = 'container'`,
		demoContainer)
	demo.Agents("running", "running", "idle")
	demo.Say(demo.Orchestrator, DemoText("user_message", "You are the orchestrator of this run."), DemoText("assistant_message", "The plan is written. A builder makes the change."),
		DemoTool("Agent", "completed", map[string]any{"type": "sub_agent", "subAgentType": "Builder", "description": "Make the change test-first."}))
	demo.Say(demo.Builder, DemoText("user_message", "Make the change test-first."),
		DemoTool("Bash", "completed", map[string]any{"type": "shell", "command": "go test ./internal/payments/", "output": "--- FAIL: TestChargeRetries\n    calls = 1, want 3", "exitCode": 1}),
		DemoText("assistant_message", "The test fails as it should. Now the retry loop."))
	demo.Say(demo.Reviewer, DemoText("user_message", "Review the diff against main."), DemoText("assistant_message", "No blocking findings."))
	demo.exec(`INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id, log_tail)
		SELECT account_id, id, 2, repeat('a', 40), 'review', 'review', 'pass', $2, 'No blocking findings.' FROM workflow_runs WHERE id = $1`, demo.Live, demo.Reviewer)
	return demo
}

func (c *ContainerRunDemo) exec(q string, args ...any) {
	c.t.Helper()
	if _, err := c.d.Owner.Exec(c.t.Context(), q, args...); err != nil {
		c.t.Fatalf("%s: %v", q, err)
	}
}

func (c *ContainerRunDemo) send(in runner.RunTranscript) {
	c.t.Helper()
	in.ContainerID = demoContainer
	if _, err := fleet.New(c.d.Owner).StoreRunTranscript(c.t.Context(), c.account, "host-1", c.Live, "", in, time.Now()); err != nil {
		c.t.Fatal(err)
	}
}

// Agents sends the container's agents, with the statuses of the orchestrator, the builder and the reviewer.
func (c *ContainerRunDemo) Agents(orchestrator, builder, reviewer string) {
	c.t.Helper()
	at := time.Now().Add(-40 * time.Minute)
	one := func(id, parent, title, provider, model, status string) runner.RunTranscriptAgent {
		at = at.Add(time.Minute)
		return runner.RunTranscriptAgent{ID: id, Parent: parent, Title: title, Provider: provider, Model: model, Status: status, CreatedAt: at}
	}
	c.send(runner.RunTranscript{Agents: []runner.RunTranscriptAgent{
		one(c.Orchestrator, "", "Orchestrator · Retry failed checkout payments", "claude", "claude-opus-5-5", orchestrator),
		one(c.Builder, c.Orchestrator, "Builder · step 2", "claude", "claude-opus-5-5", builder),
		one(c.Reviewer, c.Orchestrator, "Reviewer · step 3", "codex", "gpt-6.2-sol", reviewer)}})
}

// Say adds items to agent's transcript, as the run's host sends them.
func (c *ContainerRunDemo) Say(agent string, items ...string) {
	c.t.Helper()
	s := runner.BotTranscript{AgentID: agent, Epoch: "ep"}
	first := c.seq[agent] == 0
	for _, it := range items {
		c.seq[agent]++
		s.Entries = append(s.Entries, paseo.TimelineEntry{SeqStart: c.seq[agent], SeqEnd: c.seq[agent], Provider: "claude", Timestamp: time.Now(), Item: json.RawMessage(it)})
	}
	c.send(runner.RunTranscript{Transcript: &s, Append: !first})
}

// End ends the live run and has its container removed.
func (c *ContainerRunDemo) End() {
	c.t.Helper()
	c.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now(), updated_at = now() WHERE id = $1`, c.Live)
	c.exec(`UPDATE containers SET status = 'removed', removed_at = now() WHERE run_id = $1`, c.Live)
	if _, err := c.d.Owner.Exec(c.t.Context(), fleet.NotifySQL, fleet.WorkflowRunTopic(c.Live)); err != nil {
		c.t.Fatal(err)
	}
}
