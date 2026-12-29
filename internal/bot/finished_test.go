package bot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func thought() map[string]any { return map[string]any{"type": "reasoning", "text": "Next, the notes."} }

// background is a command that the agent started and left running.
func background() map[string]any {
	return map[string]any{"type": "tool_call", "name": "Bash", "status": "completed", "detail": map[string]any{
		"type": "shell", "command": "make shed", "output": "Command running in background with ID: b1. Output is being written to: /srv/out"}}
}

// stuckFixture is a goal's first round whose agent hangs: a command never ends, and the agent went on without it.
type stuckFixture struct {
	*engineFixture
	turnID string
}

const stuckAgent = "agent-1"

// newStuck runs the round, or with goal false a chat turn, up to where script's entries (seq 1 on) are written, the agent still running.
func newStuck(t *testing.T, goal bool, script ...map[string]any) *stuckFixture {
	t.Helper()
	f := &stuckFixture{engineFixture: newEngineFixture(t)}
	b := f.bot(f.ann, "example-bot")
	if goal {
		if _, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Objective: "Tidy the shed", MaxRounds: 5}); err != nil {
			t.Fatal(err)
		}
		f.pass()
		var a hostclient.BotTurnStartArgs
		cmds := f.commands(hostclient.BotTurnStartKind)
		if err := json.Unmarshal(cmds[len(cmds)-1].Args, &a); err != nil {
			t.Fatal(err)
		}
		f.turnID = a.TurnID
		f.run(a.TurnID, stuckAgent)
	} else {
		m, _ := f.startChat("example-bot", "Tidy the shed.", stuckAgent)
		f.turnID = m.TurnID
	}
	for i, item := range script {
		f.clock.Add(time.Second)
		f.entry(stuckAgent, i+1, f.clock.Now(), item)
	}
	f.report(stuckAgent, "running", new(f.clock.Now()))
	f.pass()
	return f
}

// told has the turn run for 9 minutes and be told twice to wrap up, the last time now: no more word comes, which would hold it open by itself.
func (f *stuckFixture) told() {
	f.t.Helper()
	f.exec(`UPDATE bot_turns SET running_at = $2::timestamptz - interval '9 minutes', wrap_up_at = $2, wrap_up_tried_at = $2 WHERE id = $1`, f.turnID, f.clock.Now())
}

// silent has d pass without a report of the host, the engine looking all the while.
func (f *stuckFixture) silent(d time.Duration) {
	f.t.Helper()
	f.dead = []string{"host-1"}
	f.quiet(d)
	f.dead = nil
}

// moved: a command that never ends (seq 2), later work that did, and text last.
func moved(text string) []map[string]any {
	return []map[string]any{asked("first"), used("shell", "running"), thought(), used("shell", "completed"), thought(), used("shell", "completed"), said(text)}
}

func (f *stuckFixture) checkpoint() {
	f.t.Helper()
	if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", f.turnID, CheckpointInput{Decision: GoalDecisionContinue, Progress: "Half the shed is tidy"}); err != nil {
		f.t.Fatal(err)
	}
}

// quiet has the host go on reporting for d with nothing new of the agent.
func (f *stuckFixture) quiet(d time.Duration) {
	f.t.Helper()
	for step := 30 * time.Second; d > 0; d -= step {
		f.clock.Add(min(step, d))
		f.pass()
	}
}

func (f *stuckFixture) status() string {
	f.t.Helper()
	turn, _ := f.turn(f.turnID)
	return turn.Status
}

// A round whose agent recorded its checkpoint and said its last word is over, though an old command keeps its agent
// running: after 5 quiet minutes it ends, once, its files are saved, the agent is stopped, and the next round starts
// in a session of its own, which the stop cannot reach.
func TestAFinishedAgentWithAStuckCommandEndsItsTurn(t *testing.T) {
	t.Parallel()
	f := newStuck(t, true, moved(NoReply)...)
	f.checkpoint()
	f.quiet(finishedQuiet - 30*time.Second)
	if got := f.status(); got != TurnRunning {
		t.Fatalf("before 5 quiet minutes the turn is %s", got)
	}
	if texts, _ := f.steers(stuckAgent); len(texts) != 0 {
		t.Fatalf("a finished agent was told to wrap up: %q", texts)
	}
	f.quiet(30 * time.Second)
	turn, row := f.turn(f.turnID)
	if turn.Status != TurnSucceeded || row["timed_out"] != false {
		t.Fatalf("after 5 quiet minutes the turn is %s %q", turn.Status, turn.Error)
	}
	stops := f.commands(hostclient.CancelAgentKind)
	if len(stops) != 1 || !strings.Contains(string(stops[0].Args), stuckAgent) {
		t.Fatalf("stops = %+v, want one of the leftover agent", stops)
	}
	starts := len(f.commands(hostclient.BotTurnStartKind))
	f.quiet(30 * time.Second)
	if n := len(f.commands(hostclient.BotTurnStartKind)); n != starts {
		t.Fatal("the next round started before the files were saved")
	}
	f.reportLeft(f.turnID, map[string]string{"MEMORY.md": "The rake is in the shed."})
	if n := f.count(`SELECT count(*) FROM bot_files WHERE path = 'MEMORY.md' AND content = 'The rake is in the shed.'`); n != 1 {
		t.Error("the edits in its folder were lost")
	}
	f.quiet(time.Minute)
	cmds := f.commands(hostclient.BotTurnStartKind)
	if len(cmds) != starts+1 {
		t.Fatalf("starts = %d, want the next round's", len(cmds)-starts)
	}
	var next hostclient.BotTurnStartArgs
	if err := json.Unmarshal(cmds[len(cmds)-1].Args, &next); err != nil {
		t.Fatal(err)
	}
	if next.ReuseAgentID != "" {
		t.Errorf("the next round goes on in %s, which is being stopped", next.ReuseAgentID)
	}
	if _, row := f.turn(next.TurnID); row["session_break_reason"] != "agent_stopped" {
		t.Errorf("session_break_reason = %v", row["session_break_reason"])
	}
	if n := f.count(`SELECT count(*) FROM commands WHERE kind = $1 AND args->>'turnId' = $2`, hostclient.BotWorkspaceCollectKind, f.turnID); n != 1 {
		t.Errorf("collected %d times, want once", n)
	}
}

// With nothing left open, or a tool that failed, an agent that answered and stays running has ended too. Its last text is posted, once.
func TestAFinishedAgentsAnswerIsPostedOnce(t *testing.T) {
	t.Parallel()
	const answer = "The shed is tidy. The rake is on its hook."
	for name, script := range map[string][]map[string]any{
		"a stuck command": moved(answer),
		"nothing open":    {asked("first"), used("shell", "completed"), used("shell", "failed"), said(answer)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStuck(t, false, script...)
			f.exec(`UPDATE bot_turns SET outcome = 'notified' WHERE id = $1`, f.turnID)
			f.quiet(finishedQuiet)
			if got := f.status(); got != TurnSucceeded {
				t.Fatalf("the turn is %s", got)
			}
			// the stop reaches the agent, which writes its end, and its host says that this is all
			f.entry(stuckAgent, 2, f.clock.Now(), used("shell", "canceled"))
			f.report(stuckAgent, "idle", new(f.clock.Now()))
			f.synced(stuckAgent)
			f.quiet(3 * time.Minute)
			if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND body = $2`, f.turnID, answer); n != 1 {
				t.Errorf("the answer was posted %d times, want once", n)
			}
		})
	}
}

// Any doubt leaves the turn as it is.
func TestATurnInDoubtIsNotEndedEarly(t *testing.T) {
	t.Parallel()
	const answer = "The shed is tidy."
	recorded := func(f *stuckFixture) { f.exec(`UPDATE bot_turns SET outcome = 'notified' WHERE id = $1`, f.turnID) }
	for name, c := range map[string]struct {
		script []map[string]any
		change func(f *stuckFixture)
		ends   bool
	}{
		"no doubt":                        {moved(answer), recorded, true}, // so each of the others is left alone for its own doubt, and no other
		"a tool call after the text":      {append(moved(answer), used("shell", "running")), recorded, false},
		"it thinks after the text":        {append(moved(answer), thought()), recorded, false},
		"no later work than the command":  {[]map[string]any{asked("first"), thought(), used("shell", "running"), said(answer)}, recorded, false},
		"called at once with the command": {[]map[string]any{asked("first"), used("shell", "running"), used("read", "completed"), said(answer)}, recorded, false},
		"a second command after the work": {[]map[string]any{asked("first"), used("shell", "running"), thought(), used("shell", "completed"), thought(), used("shell", "running"), said(answer)}, recorded, false},
		"it waits for the command":        {moved("The build still runs. I am waiting for it."), recorded, false},
		"it will come back":               {moved("Tidied. I'll report back when the paint is dry."), recorded, false},
		"it says what it does next":       {moved("Checking the calendar first."), recorded, false},
		"work in the background":          {[]map[string]any{asked("first"), background(), said(answer)}, recorded, false},
		"nothing recorded":                {moved(answer), func(*stuckFixture) {}, false},
		"a reply sent back to be shortened": {moved(answer), func(f *stuckFixture) {
			f.exec(`UPDATE bot_turns SET held_reply = 'long', reply_held_at = $2 WHERE id = $1`, f.turnID, f.clock.Now())
		}, false},
		"a part of the transcript missing": {moved(answer), func(f *stuckFixture) {
			recorded(f)
			f.exec(`DELETE FROM transcript_entries WHERE seq_start = 5`)
		}, false},
		"the agent did more since": {moved(answer), func(f *stuckFixture) {
			recorded(f)
			f.report(stuckAgent, "running", new(f.clock.Now().Add(20*time.Second)))
		}, false},
		"its status has no time": {moved(answer), func(f *stuckFixture) {
			recorded(f)
			f.report(stuckAgent, "running", nil)
		}, false},
		"a message that it has not taken up": {moved(answer), func(f *stuckFixture) {
			if m, err := f.s.PostMessage(f.ctx, f.ann, owner, "example-bot", "", "And the attic?"); err != nil || m.TurnID != f.turnID {
				f.t.Fatalf("not steered: %+v (%v)", m, err)
			}
			_, ids := f.steers(stuckAgent)
			f.finish(ids[len(ids)-1], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
			recorded(f)
		}, false},
		"its agent is loaded again": {moved(answer), func(f *stuckFixture) {
			recorded(f)
			f.exec(`UPDATE agents SET status = 'initializing' WHERE id = $1`, stuckAgent)
		}, false},
		"a provider's error": {moved("API Error: Connection lost mid-response. The response above may be incomplete."), recorded, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStuck(t, false, c.script...)
			c.change(f)
			f.told()
			f.quiet(finishedQuiet + 2*time.Minute)
			if got := f.status(); (got == TurnSucceeded) != c.ends || !c.ends && got != TurnRunning {
				t.Errorf("the turn is %s, want it ended: %v", got, c.ends)
			}
			if n := len(f.commands(hostclient.CancelAgentKind)); (n == 1) != c.ends {
				t.Errorf("its agent was stopped %d times", n)
			}
		})
	}
}

// A round without a checkpoint has not recorded what it did, whatever else it sent.
func TestARoundWithoutACheckpointIsNotEndedEarly(t *testing.T) {
	t.Parallel()
	for _, checkpoint := range []bool{false, true} {
		f := newStuck(t, true, moved("The shed is tidy.")...)
		if checkpoint {
			f.checkpoint()
		}
		f.exec(`UPDATE bot_turns SET outcome = 'notified' WHERE id = $1`, f.turnID)
		f.told()
		f.quiet(finishedQuiet + time.Minute)
		if got := f.status(); (got == TurnSucceeded) != checkpoint || !checkpoint && got != TurnRunning {
			t.Errorf("checkpoint %v: the turn is %s", checkpoint, got)
		}
	}
}

// The 5 minutes count only while the host reports, with its Paseo daemon and the agent: after any break they start again. As
// long as this engine has seen, so a new one counts from its own first look.
func TestTheQuietMinutesStartAgainAfterABreak(t *testing.T) {
	t.Parallel()
	daemonless := func(f *stuckFixture, d time.Duration) {
		f.exec(`UPDATE hosts SET disconnected_since = $1`, f.clock.Now())
		f.quiet(d)
		f.exec(`UPDATE hosts SET disconnected_since = NULL`)
	}
	for name, c := range map[string]struct {
		away  func(f *stuckFixture)
		again bool
	}{
		"no reports for 6 minutes":     {func(f *stuckFixture) { f.silent(6 * time.Minute) }, true},
		"no reports for over a minute": {func(f *stuckFixture) { f.silent(finishedFresh + time.Second) }, true},
		"nor did the engine look":      {func(f *stuckFixture) { f.clock.Add(6 * time.Minute) }, true},
		"no daemon for 6 minutes":      {func(f *stuckFixture) { daemonless(f, 6*time.Minute) }, true},
		"no daemon for a moment":       {func(f *stuckFixture) { daemonless(f, 15*time.Second) }, true},
		"its agent not in the reports": {func(f *stuckFixture) {
			var updated time.Time
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT updated_at FROM agents WHERE id = $1`, stuckAgent).Scan(&updated); err != nil {
				f.t.Fatal(err)
			}
			f.exec(`DELETE FROM agents WHERE id = $1`, stuckAgent)
			f.quiet(4 * time.Minute)
			f.report(stuckAgent, "running", &updated)
		}, true},
		"the server started again": {func(f *stuckFixture) {
			f.e = NewEngine(f.s)
			f.e.Logf = f.t.Logf
		}, true},
		"reports a minute apart": {func(f *stuckFixture) { f.silent(finishedFresh - 30*time.Second) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStuck(t, true, moved(NoReply)...)
			f.checkpoint()
			f.quiet(3 * time.Minute)
			c.away(f)
			left := finishedQuiet - 3*time.Minute - finishedFresh // for a break that does not count, from the next report
			if c.again {
				left = finishedQuiet
			}
			f.quiet(30 * time.Second) // its first report since
			f.quiet(left - 30*time.Second)
			if got := f.status(); got != TurnRunning {
				t.Fatalf("too soon the turn is %s", got)
			}
			if texts, _ := f.steers(stuckAgent); len(texts) != 0 {
				t.Fatalf("a finished agent was told to wrap up, which holds its turn open: %q", texts)
			}
			f.quiet(30 * time.Second)
			if got := f.status(); got != TurnSucceeded {
				t.Fatalf("after 5 quiet minutes reported in a row the turn is %s", got)
			}
		})
	}
}

// A report from a while ago is no word of how the agent is now, however long it was quiet before.
func TestAnOldReportDoesNotEndATurn(t *testing.T) {
	t.Parallel()
	for _, reports := range []bool{false, true} {
		f := newStuck(t, true, moved(NoReply)...)
		f.told()
		f.quiet(finishedQuiet + time.Minute) // quiet for long enough, and only its checkpoint is not there yet
		if !reports {
			f.dead = []string{"host-1"}
		}
		f.clock.Add(finishedFresh + time.Second)
		f.checkpoint()
		if reports { // in time: a report on the way
			f.exec(`UPDATE hosts SET report_received_at = $1`, f.clock.Now().Add(-2*time.Second))
			f.dead = []string{"host-1"}
		}
		f.pass()
		if got := f.status(); (got == TurnSucceeded) != reports {
			t.Errorf("host reports %v: the turn is %s", reports, got)
		}
	}
}

// A message on its way to the agent, or one that it has not taken up for 5 minutes, holds the turn; an answer that comes late
// starts the 5 minutes again and is the one posted.
func TestALateAnswerIsTheOnePosted(t *testing.T) {
	t.Parallel()
	const answer, more = "The shed is tidy.", "The shed is tidy, and so is the attic."
	f := newStuck(t, false, moved(answer)...)
	f.quiet(finishedQuiet - time.Minute) // with nothing recorded yet, so that a follow-up joins it
	if m, err := f.s.PostMessage(f.ctx, f.ann, owner, "example-bot", "", "And the attic?"); err != nil || m.TurnID != f.turnID {
		t.Fatalf("not steered: %+v (%v)", m, err)
	}
	_, ids := f.steers(stuckAgent)
	f.exec(`UPDATE bot_turns SET outcome = 'notified' WHERE id = $1`, f.turnID)
	f.quiet(90 * time.Second)
	if got := f.status(); got != TurnRunning {
		t.Fatalf("with a message on its way the turn is %s", got)
	}
	send := ids[len(ids)-1]
	f.finish(send, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	f.entry(stuckAgent, 8, f.clock.Now(), asked(send))
	f.entry(stuckAgent, 9, f.clock.Now(), said(more))
	f.report(stuckAgent, "running", new(f.clock.Now()))
	f.quiet(finishedQuiet - 30*time.Second)
	if got := f.status(); got != TurnRunning {
		t.Fatalf("5 minutes did not start again: %s", got)
	}
	f.quiet(30 * time.Second)
	if got := f.status(); got != TurnSucceeded {
		t.Fatalf("the turn is %s", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND body = $2`, f.turnID, more); n != 1 {
		t.Errorf("the late answer was posted %d times, want once", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND body = $2`, f.turnID, answer); n != 0 {
		t.Errorf("the words before it were posted")
	}
}

// What the engine read may have changed by the time it ends the turn: it looks again, with the turn locked.
func TestAFinishedAgentIsLookedAtAgainBeforeItsTurnEnds(t *testing.T) {
	t.Parallel()
	f := newStuck(t, true, moved(NoReply)...)
	f.checkpoint()
	f.quiet(finishedQuiet - 30*time.Second)
	f.clock.Add(time.Minute)
	f.exec(`UPDATE hosts SET report_received_at = $1`, f.clock.Now())
	f.entry(stuckAgent, 8, f.clock.Now(), used("shell", "running"))
	if err := f.e.finalize(f.ctx, f.ann, f.turnID); err != nil {
		t.Fatal(err)
	}
	if got := f.status(); got != TurnRunning {
		t.Errorf("the turn is %s", got)
	}
}

// A turn stopped at its limit has its files saved as any other, before the next turn's start writes in the folder.
func TestATurnStoppedAtItsLimitKeepsItsFiles(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"message", "goal", "reflect"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "example-bot")
			m, _ := f.startChat("example-bot", "Tidy the shed.", stuckAgent)
			f.exec(`UPDATE bot_turns SET kind = $1`, kind)
			f.agent(stuckAgent, "running", 1, "")
			f.clock.Add(reflectTurnLimit + time.Minute)
			f.agent(stuckAgent, "running", 1, "")
			f.pass()
			if turn, _ := f.turn(m.TurnID); turn.Status != TurnFailed || !turn.TimedOut {
				t.Fatalf("turn = %s, timed out %v", turn.Status, turn.TimedOut)
			}
			f.say("example-bot", "", "And now?")
			starts := len(f.commands(hostclient.BotTurnStartKind))
			f.pass()
			if n := len(f.commands(hostclient.BotTurnStartKind)); n != starts {
				t.Fatal("the next turn started before the files were saved")
			}
			f.reportLeft(m.TurnID, map[string]string{"MEMORY.md": "The rake is in the shed."})
			if n := f.count(`SELECT count(*) FROM bot_files WHERE path = 'MEMORY.md' AND content = 'The rake is in the shed.'`); n != 1 {
				t.Error("the edits in its folder were lost")
			}
		})
	}
}

// Stopping an agent dates its idle a few milliseconds before the command it cut: one stop, so the turn ends without
// staleGrace. An idle older than work of another sort, or than work much later, stays in doubt.
func TestAnIdleOfTheSameStopIsBelieved(t *testing.T) {
	t.Parallel()
	const answer = "The shed is tidy."
	for name, c := range map[string]struct {
		status string
		gap    time.Duration
		soon   bool
	}{
		"cut by the stop":        {"canceled", 23 * time.Millisecond, true},
		"failed by the stop":     {"failed", 23 * time.Millisecond, true},
		"a command that worked":  {"completed", 23 * time.Millisecond, false},
		"a command that runs":    {"running", 23 * time.Millisecond, false},
		"one cut a second later": {"canceled", time.Second, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStuck(t, false, moved(answer)...)
			f.clock.Add(time.Minute)
			idle := f.clock.Now().Add(-2 * time.Second)
			f.entry(stuckAgent, 2, idle.Add(c.gap), used("shell", c.status))
			f.report(stuckAgent, "idle", &idle)
			f.synced(stuckAgent)
			f.quiet(sameStopSeen + lateGrace + 30*time.Second)
			if got := f.status(); (got == TurnSucceeded) != c.soon {
				t.Errorf("after %s the turn is %s", sameStopSeen+lateGrace+30*time.Second, got)
			}
			f.quiet(staleGrace)
			if got := f.status(); got != TurnSucceeded {
				t.Errorf("later the turn is %s", got)
			}
		})
	}
}
