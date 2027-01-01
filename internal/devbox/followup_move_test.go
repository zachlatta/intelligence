package devbox_test

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// returned is the one value that a change returns.
func (f *fixture) returned(sql string, args ...any) (v string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(f.t.Context(), sql, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// followsUp makes run one that goes on with the agent of an earlier run, whose first prompt, command
// prompt, the box has not said the end of.
func (f *fixture) followsUp(run string, at time.Time) (prompt string) {
	f.t.Helper()
	host := f.str(`SELECT host FROM workflow_runs WHERE id = $1`, run)
	earlier := f.insertRun(host, "succeeded", at)
	prompt = f.returned(`INSERT INTO commands (host, kind, run_id, args, status, created_at, sent_at, expires_at)
		VALUES ($1, 'continue_email', $2::text::uuid, jsonb_build_object('runId', $2::text, 'agentId', 'orch-1', 'text', 'Go on.'), 'sent', $3, $3, $3::timestamptz + interval '1 day')
		RETURNING id::text`, host, run, at)
	f.exec(`UPDATE workflow_runs SET continued_run_id = $2, pending_command = $3 WHERE id = $1`, run, earlier, prompt)
	f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text) SELECT id, account_id, $2, 'started', input FROM workflow_runs WHERE id = $1`, run, at)
	return prompt
}

// agentGone has host say of the last message to agent that there is no such agent.
func (f *fixture) agentGone(eng *workflow.Engine, agent string, at time.Time) {
	f.t.Helper()
	id := f.returned(`UPDATE commands SET status = 'failed', error = 'Agent not found: ' || $1::text, sent_at = $2, finished_at = $2
		WHERE id = (SELECT id FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1 ORDER BY created_at DESC, id LIMIT 1) RETURNING id::text`, agent, at)
	if err := eng.CommandUpdated(f.t.Context(), id); err != nil {
		f.t.Fatal(err)
	}
}

// The inputs behind a follow-up's first prompt go to the agent at home when the run leaves its box, not
// to the one there, which does nothing more.
func TestAFollowUpLeavingItsBoxGetsItsInputsAtHome(t *testing.T) {
	t.Parallel()
	for name, m := range leaves {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			f.allow("example/app")
			f.landAfter("land")
			run := f.running("/w/app")
			prompt := f.followsUp(run, f.now)
			if _, err := f.eng.AddInput(t.Context(), f.accountID, run, "Use the blue button."); err != nil {
				t.Fatal(err)
			}
			if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, m); err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE commands SET status = 'succeeded', finished_at = $2 WHERE id = $1`, prompt, f.now)
			if err := f.eng.CommandUpdated(t.Context(), prompt); err != nil {
				t.Fatal(err)
			}
			if n := f.str(`SELECT count(*) FROM commands WHERE host = $1 AND kind = 'send_message' AND status = 'queued'`, loginsBox); n != "0" {
				t.Errorf("%s messages go to the agent that does nothing more", n)
			}
			f.arrives(run)
			step := 1
			if m.Move == "next" {
				step = 2
			}
			f.toldOnce(f.told(f.startsAtHomeAt(run, step), "seed-host", "agent-home"), "Use the blue button.")
		})
	}
}

// A run on a box whose agent is gone is replaced there, or at home when the box ends first, and then
// goes on from the work the lost agent left, with what it was told.
func TestARunWithoutItsAgentTakesItsWorkHome(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.followsUp(r.run, r.now)
	r.exec(`INSERT INTO workspaces (host, id, branch) VALUES ($1, 'ws-1', 'wf-work')`, r.inst.HostName)
	if _, err := r.eng.AddInput(t.Context(), r.accountID, r.run, "Use the blue button."); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE workflow_runs SET pending_command = NULL WHERE id = $1`, r.run)
	r.agentGone(r.eng, "orch-1", r.now)
	r.want("queued on "+r.inst.HostName, "ready")

	r.atHome("")
	r.start()
	r.now = r.now.Add(time.Minute)
	ws := r.startArgs()
	if ws.Handover == nil || ws.Handover.Head != savedHead {
		t.Fatalf("it starts at home from %q, %+v, want the saved work", ws.Base, ws.Handover)
	}
	r.wantIn("the prompt", ws.Agent.Prompt, "Resumed after host move", "never repeat")
	r.answer("succeeded", "", hostclient.CommandResult{WorkspaceID: "ws-2", AgentID: "orch-2", HandoverHead: savedHead})
	r.want("running on seed-host", "deleted")
	r.toldOnce(r.told(ws.Agent.Prompt, "seed-host", "orch-2"), "Use the blue button.")
}

// The agent of a run that came home can be gone later too: the next one starts there, where the work is.
func TestARunThatCameHomeReplacesALostAgent(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.followsUp(r.run, r.now)
	r.exec(`UPDATE workflow_runs SET pending_command = NULL WHERE id = $1`, r.run)
	r.atHome("")
	r.start()
	r.now = r.now.Add(time.Minute)
	r.answer("succeeded", "", hostclient.CommandResult{WorkspaceID: "ws-2", AgentID: "orch-2", HandoverHead: savedHead})
	r.want("running on seed-host", "deleted")

	if _, err := r.eng.AddInput(t.Context(), r.accountID, r.run, "Use the blue button."); err != nil {
		t.Fatal(err)
	}
	r.agentGone(r.eng, "orch-2", r.now)
	r.start()
	r.now = r.now.Add(time.Minute)
	r.want("starting on seed-host", "deleted")
	ws := r.startArgs()
	if ws.Handover != nil || ws.Base != "" || ws.Branch != "wf-work" {
		t.Errorf("it starts on %q from %q, %+v, want its branch as it is there", ws.Branch, ws.Base, ws.Handover)
	}
	r.answer("succeeded", "", hostclient.CommandResult{WorkspaceID: "ws-3", AgentID: "orch-3"})
	r.want("running on seed-host", "deleted")
	r.toldOnce(r.told(ws.Agent.Prompt, "seed-host", "orch-3"), "Use the blue button.")
	if strings.Contains(ws.Agent.Prompt, "Resumed after host move") {
		t.Error("the agent is told of the earlier move, not of the agent it replaces")
	}
}
