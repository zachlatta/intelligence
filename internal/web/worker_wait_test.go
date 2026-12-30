package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A restart loses the shell waiting on the worker. The returning report may
// have the worker before its parent link. Never spend a retry while it works.
func TestWorkerWaitSurvivesPaseoRestart(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	for _, status := range []string{"closed", "idle", "error"} {
		t.Run(status, func(t *testing.T) {
			b := f.reset(t)
			id := startRun(t, f.h, fixedWorkflow(t, f.h), "Resume safely")
			succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch"}`)
			rep := wfReport()
			rep.Paseo.Agents = []hostclient.Agent{
				{ID: "orch", WorkspaceID: "w-run", Status: status},
				{ID: "child", WorkspaceID: "w-run", Status: "running"},
			}
			check := func(after time.Duration, want int) {
				t.Helper()
				f.clock.Add(after)
				if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
					t.Fatal(ack.Error)
				}
				if err := workflow.NewEngine(f.d.Owner, f.clock.Now).ReconcileStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
				if n := countRows(t, f.d, "SELECT count(*) FROM workflow_run_continuations WHERE run_id=$1", id); n != want {
					t.Fatalf("worker %s: %d continuations, want %d", rep.Paseo.Agents[1].Status, n, want)
				}
			}
			rep.Paseo.Connected = false
			check(0, 0)
			rep.Paseo.Connected = true
			check(time.Minute, 0)
			check(3*time.Minute, 0)
			rep.Paseo.Agents[1].Status = "unknown"
			check(time.Minute, 0)
			check(3*time.Minute, 0)
			rep.Paseo.Agents[1].Status = "idle"
			check(time.Minute, 0)
			check(119*time.Second, 0)
			check(time.Second, 1)
			c := b.command()
			var msg hostclient.AgentArgs
			if err := json.Unmarshal(c.Args, &msg); err != nil {
				t.Fatal(err)
			}
			if c.Kind != hostclient.SendMessageKind || msg.AgentID != "orch" || msg.Behavior != hostclient.Queue ||
				!strings.Contains(msg.Text, "Inspect worker outcomes") || !strings.Contains(msg.Text, "paseo inspect") || !strings.Contains(msg.Text, "subscribe_agent") {
				t.Fatalf("wrong wake: %s %s %.160s", c.Kind, msg.AgentID, msg.Text)
			}
			succeed(t, b, c, `{}`)
			check(time.Second, 1)
		})
	}
}
