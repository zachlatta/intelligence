package devbox_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// chat sends agent on host a message from its transcript, as the page does, and returns the command.
func (f *fixture) chat(eng *workflow.Engine, host, agent, text string, now time.Time) string {
	f.t.Helper()
	args, err := json.Marshal(hostclient.AgentArgs{AgentID: agent, Text: text})
	if err != nil {
		f.t.Fatal(err)
	}
	c, err := fleet.New(f.d.Owner).EnqueueWithAdmission(f.t.Context(), host, hostclient.SendMessageKind, args, 10*time.Minute, now, eng.AdmitChat)
	if err != nil {
		f.t.Fatal(err)
	}
	return c.ID
}

func (f *fixture) held() string { return f.str(`SELECT count(*) FROM workflow_run_held_commands`) }

// image is an attachment of the account's, as its reference in a text.
func (f *fixture) image(name string) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.t.Context(), `INSERT INTO attachments (account_id, name, media_type, data)
		VALUES ($1, $2, 'image/png', 'png') RETURNING id::text`, f.accountID, name).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return "[attachment:" + id + "]"
}

// told is all that agent on host is started with (prompt) or sent.
func (f *fixture) told(prompt, host, agent string) string {
	return prompt + "\n" + f.str(`SELECT string_agg(args->>'text', E'\n' ORDER BY created_at, id) FROM commands
		WHERE host = $1 AND kind = $2 AND args->>'agentId' = $3`, host, hostclient.SendMessageKind, agent)
}

func (f *fixture) toldOnce(told string, texts ...string) {
	f.t.Helper()
	for _, text := range texts {
		if n := strings.Count(told, text); n != 1 {
			f.t.Errorf("the agent at home is told %q %d times, want once", text, n)
		}
	}
}

// Whatever was on its way to a run's agents as it leaves its box goes home with it, once, though the box
// and all it was sent are gone by the time the run starts there: messages held until the run had room,
// for a worker too, with their files; messages the box had not taken; and inputs and notices that never
// arrived. What the agent there had read is not sent again.
func TestAMovedRunLosesNoMessage(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	ctx := t.Context()
	r.exec(`INSERT INTO workspaces (host, id) VALUES ($1, 'ws-1')`, r.inst.HostName)
	r.exec(`INSERT INTO agents (host, id, workspace_id, parent_id, title, provider, status) VALUES
		($1, 'orch-1', 'ws-1', '', 'Orchestrator', 'claude', 'idle'), ($1, 'worker-1', 'ws-1', 'orch-1', 'Painter', 'claude', 'idle')`, r.inst.HostName)
	finish := func(text, status string) {
		t.Helper()
		tag, err := r.d.Owner.Exec(ctx, `UPDATE commands SET status = $2, sent_at = $3, finished_at = $3 WHERE args->>'text' LIKE '%' || $1 || '%'`, text, status, r.now)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("%d commands carry %q (%v), want one", tag.RowsAffected(), text, err)
		}
	}
	for _, text := range []string{"Read long ago.", "Use the blue button.", "And a larger font."} {
		if _, err := r.eng.AddInput(ctx, r.accountID, r.run, text); err != nil {
			t.Fatal(err)
		}
		switch text {
		case "Read long ago.":
			finish(text, "succeeded")
		case "And a larger font.":
			finish(text, "failed")
		}
	}
	if err := pgx.BeginFunc(ctx, r.d.Owner, func(tx pgx.Tx) error {
		return r.eng.MessageTx(ctx, tx, r.accountID, r.run, "Another run landed", "It changed the menu.")
	}); err != nil {
		t.Fatal(err)
	}
	unsent := r.chat(r.eng, r.inst.HostName, "orch-1", "Keep the old logo.", r.now)
	if n := r.held(); n != "0" {
		t.Fatalf("%s messages held for a run at work", n)
	}
	r.exec(`UPDATE workflow_runs SET status = 'queued', resume_queued_at = $2, queue_reason = 'full' WHERE id = $1`, r.run, r.now)
	chats := []string{unsent,
		r.chat(r.eng, r.inst.HostName, "orch-1", "Like this sketch:\n"+r.image("sketch.png"), r.now.Add(time.Second)),
		r.chat(r.eng, r.inst.HostName, "worker-1", "Paint the door.", r.now.Add(2*time.Second)),
		r.chat(r.eng, r.inst.HostName, "orch-1", "And this photo:\n"+r.image("photo.png"), r.now.Add(3*time.Second)),
	}
	if n := r.held(); n != "3" {
		t.Fatalf("%s messages held for the queued run, want 3", n)
	}

	r.atHome("")
	for _, id := range chats {
		if s := r.str(`SELECT status || ' ' || coalesce(result->>'runId', '') || error FROM commands WHERE id = $1`, id); s != "succeeded "+r.run {
			t.Errorf("its sender reads %q, want that the run has it", s)
		}
	}
	if n := r.held(); n != "0" {
		t.Errorf("%s messages are still held", n)
	}
	r.exec(`DELETE FROM commands WHERE host = $1`, r.inst.HostName)
	r.start()
	r.now = r.now.Add(time.Minute)
	r.answer("succeeded", "", hostclient.CommandResult{WorkspaceID: "ws-2", AgentID: "orch-2", HandoverHead: savedHead})
	r.want("running on seed-host", "deleted")
	told := r.told(r.startArgs().Agent.Prompt, "seed-host", "orch-2")
	r.toldOnce(told, "Use the blue button.", "And a larger font.", "It changed the menu.", "Keep the old logo.", "Like this sketch:", "Paint the door.", "Painter", "And this photo:")
	if strings.Contains(told, "Read long ago.") {
		t.Error("the agent at home is sent what the one on the box had read")
	}
	if n := r.str(`SELECT count(*) FROM commands c, jsonb_array_elements(c.args->'attachments') a
		WHERE c.host = 'seed-host' AND c.args->>'agentId' = 'orch-2' AND a->>'data' = 'cG5n' AND c.args->>'text' LIKE '%' || (a->>'id') || '%'`); n != "2" {
		t.Errorf("%s files came along, want both", n)
	}
	r.exec(`UPDATE commands SET status = 'succeeded', finished_at = $1 WHERE host = 'seed-host'`, r.now)
	if n := r.str(`SELECT count(*) FROM workflow_run_inputs WHERE run_id = $1 AND NOT delivered`, r.run); n != "0" {
		t.Errorf("%s inputs count as undelivered once the agent at home has them all", n)
	}
}

// Files of several messages may be more than one message can take: each message with files goes to the
// agent at home by itself.
func TestAMovedRunsFilesNeedNotFitInOneMessage(t *testing.T) {
	t.Parallel()
	r := newCapRig(t)
	r.exec(`UPDATE workflow_runs SET status = 'queued', resume_queued_at = $2, queue_reason = 'full' WHERE id = $1`, r.run, r.now)
	for n, text := range []string{"The front:", "The back:"} {
		for range 6 {
			text += "\n" + r.image("side.png")
		}
		r.chat(r.eng, r.inst.HostName, "orch-1", text, r.now.Add(time.Duration(n)*time.Second))
	}
	r.atHome("")
	r.start()
	r.answer("succeeded", "", hostclient.CommandResult{WorkspaceID: "ws-2", AgentID: "orch-2", HandoverHead: savedHead})
	r.want("running on seed-host", "deleted")
	r.toldOnce(r.told("", "seed-host", "orch-2"), "The front:", "The back:")
	if n := r.str(`SELECT sum(jsonb_array_length(args->'attachments')) FROM commands WHERE host = 'seed-host' AND args->>'agentId' = 'orch-2'`); n != "12" {
		t.Errorf("%s files came along, want 12", n)
	}
	if n := r.str(`SELECT count(*) FROM commands c JOIN commands before ON before.id::text = c.args->>'afterCommand'
		WHERE c.args->>'text' LIKE '%The back:%' AND before.args->>'text' LIKE '%The front:%'`); n != "1" {
		t.Error("the second message does not wait for the first")
	}
}

// The agent of a run that is leaving its box does nothing more there, so a message to it waits, however
// long the run does, and goes home with it.
func TestAMessageToARunLeavingItsBoxGoesHomeWithIt(t *testing.T) {
	t.Parallel()
	for name, m := range leaves {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newLeavingRig(t, m)
			r.after(time.Minute)
			if m.Move == "next" { // one that waits on another run is not queued on the box either
				r.exec(`UPDATE workflow_runs SET activity_waiting_on = $2 WHERE id = $1`, r.run, r.queued("seed-host", "/w/app"))
			}
			id := r.chat(r.eng, loginsBox, "orch-1", "Use the blue button.", r.now)
			r.after(20 * time.Minute)
			if err := fleet.New(r.d.Owner).ExpireCommands(t.Context(), []string{id}, r.now); err != nil {
				t.Fatal(err)
			}
			if s := r.str(`SELECT c.status || ' ' || r.status || ' on ' || r.host FROM commands c JOIN workflow_run_held_commands h ON h.command_id = c.id
				JOIN workflow_runs r ON r.id = h.run_id WHERE c.id = $1`, id); s != "queued running on "+loginsBox {
				t.Fatalf("message and run are %q, want both waiting", s)
			}
			r.updates()
			r.after(0)
			r.arrives(r.run)
			step := 1
			if m.Move == "next" {
				step = 2
			}
			prompt := r.startsAtHomeAt(r.run, step)
			r.toldOnce(r.told(prompt, "seed-host", "agent-home"), "Use the blue button.")
			if s := r.str(`SELECT status FROM commands WHERE id = $1`, id); s != "succeeded" {
				t.Errorf("its sender reads %q, want succeeded", s)
			}
		})
	}
}

// A message that waits to go home with a run fails when the run ends first, and says why.
func TestAMessageFailsWithARunThatEndsLeavingItsBox(t *testing.T) {
	t.Parallel()
	r := newLeavingRig(t, leaves["landing"])
	id := r.chat(r.eng, loginsBox, "orch-1", "Use the blue button.", r.now)
	if err := r.eng.Cancel(t.Context(), r.accountID, r.run); err != nil {
		t.Fatal(err)
	}
	if s := r.str(`SELECT status || ': ' || error FROM commands WHERE id = $1`, id); s != "failed: Run canceled before the queued message could be sent" {
		t.Errorf("its sender reads %q", s)
	}
	if n := r.held(); n != "0" {
		t.Errorf("%s messages are still held", n)
	}
}
