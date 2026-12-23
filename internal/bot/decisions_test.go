package bot

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func (f *engineFixture) tell(botID, turnID, text string) {
	f.t.Helper()
	if err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error { return f.s.TellDecisionTx(f.ctx, tx, f.ann, botID, turnID, text) }); err != nil {
		f.t.Fatal(err)
	}
}

// A goal that waits for the owner after a round that asked for something goes on when it is decided,
// with the decision as what it is told; the bot knows it is not the owner's own words.
func TestAGoalGoesOnWithADecision(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Objective: "Print the signs"})
	if err != nil {
		t.Fatal(err)
	}
	turn := f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID: g.ID, Decision: GoalDecisionNeedsInput, Progress: "Asked to start the printer", Reason: "Please approve the run.",
		}); err != nil {
			t.Fatal(err)
		}
	}, "")
	f.tell(b.ID, turn.ID, "Zach approved your proposal")
	got, _, err := f.s.GetGoal(f.ctx, f.ann, b.ID, g.ID)
	if err != nil || got.Status != GoalActive || got.BlockedReason != "" {
		t.Fatalf("goal = %+v (%v), want it to go on", got, err)
	}
	f.pass()
	cmds := f.commands(hostclient.BotTurnStartKind)
	prompt := startArgs(t, cmds[len(cmds)-1]).TurnPrompt
	if !strings.Contains(prompt, "Active Goal") || !strings.Contains(prompt, "[system (intelligence)") || !strings.Contains(prompt, "Zach approved your proposal") {
		t.Fatalf("the next round does not hear it:\n%s", prompt)
	}
}

// A decision reaches the bot in the thread it asked from; one it asked for in a thread that is gone,
// or that is not known, in its main chat; and a deleted bot is told nothing.
func TestADecisionReachesTheThreadThatAsked(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	side, err := f.s.CreateThread(f.ctx, f.ann, owner, b.ID, "Signs")
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, side.ID, "Print the signs.")
	if err != nil {
		t.Fatal(err)
	}
	heard := func(thread, text string) int {
		return f.count(`SELECT count(*) FROM bot_messages WHERE thread_id = $1 AND body = $2 AND origin_class = 'system' AND turn_id IS NOT NULL`, thread, text)
	}
	f.tell(b.ID, m.TurnID, "one")
	if heard(side.ID, "one") != 1 {
		t.Fatal("not told where it asked")
	}
	f.tell(b.ID, "", "two")
	f.exec(`UPDATE bot_threads SET archived_at = now() WHERE id = $1`, side.ID)
	f.tell(b.ID, m.TurnID, "three")
	if heard(b.DefaultThreadID, "two") != 1 || heard(b.DefaultThreadID, "three") != 1 {
		t.Fatal("not told in its main chat")
	}
	if err := f.s.Delete(f.ctx, f.ann, owner, b.ID); err != nil {
		t.Fatal(err)
	}
	f.tell(b.ID, m.TurnID, "four")
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE body = 'four'`); n != 0 {
		t.Fatal("a deleted bot was told")
	}
}
