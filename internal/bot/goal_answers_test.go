package bot

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// askingGoal checkpoints a question for the owner. A delegated proposal must pause it first.
func (f *engineFixture) askingGoal(b Bot, title, thread, question string) Goal {
	f.t.Helper()
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Title: title, Objective: title, ThreadID: thread})
	if err != nil {
		f.t.Fatal(err)
	}
	f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{GoalID: g.ID, Decision: GoalDecisionNeedsInput, Progress: "Asked", Reason: question}); err != nil {
			f.t.Fatal(err)
		}
	}, "")
	if f.count(`SELECT count(*) FROM workflow_proposal_bot_waits
		WHERE account_id=$1 AND strpos($2, '/workflow-proposals/' || proposal_id)>0`, f.ann, question) > 0 {
		return f.goal(b, g.ID, GoalPaused)
	}
	return f.goal(b, g.ID, GoalNeedsInput)
}

// goal is goal id of b, which must be in status.
func (f *engineFixture) goal(b Bot, id, status string) Goal {
	f.t.Helper()
	g, _, err := f.s.GetGoal(f.ctx, f.ann, b.ID, id)
	if err != nil {
		f.t.Fatal(err)
	}
	if g.Status != status {
		f.t.Fatalf("goal %s is %s, want %s", g.Title, g.Status, status)
	}
	return g
}

// The owner's answer to a waiting goal is that goal's even while another goal of the bot runs: it
// goes on with their words as soon as the other is done, before goals that never started, and
// needs nothing more from them.
func TestAnAnswerWaitsForTheRunningGoalAndIsNotLost(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	f.maxGoals("scout", 1)
	var goals []Goal
	for _, title := range []string{"Sort the photos", "Count the lamps"} { // both older than the goal that asks
		start := false
		g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Title: title, Objective: title, Start: &start})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.PauseGoal(f.ctx, f.ann, owner, b.ID, g.ID, ""); err != nil {
			t.Fatal(err)
		}
		goals = append(goals, g)
	}
	picnic := f.askingGoal(b, "Plan the picnic", "", "Saturday or Sunday?")
	running, err := f.s.ResumeGoal(f.ctx, f.ann, owner, b.ID, goals[0].ID, false)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_goals SET status = 'queued' WHERE id = $1`, goals[1].ID)

	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, picnic.ThreadID, "Sunday, please.")
	if err != nil {
		t.Fatal(err)
	}
	if m.TurnID != "" {
		t.Fatalf("the answer went to turn %s, not to its goal", m.TurnID)
	}
	if g := f.goal(b, picnic.ID, GoalQueued); g.BlockedReason != "" {
		t.Fatalf("an answered goal still asks %q", g.BlockedReason)
	}
	f.goal(b, running.ID, GoalActive)
	var note string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE thread_id = $1 AND role = 'bot' ORDER BY id DESC LIMIT 1`, picnic.ThreadID).Scan(&note); err != nil || !strings.Contains(note, "Sort the photos") {
		t.Fatalf("the thread does not say what the goal waits for: %q (%v)", note, err)
	}

	if _, err := f.s.CancelGoal(f.ctx, f.ann, owner, b.ID, running.ID, ""); err != nil {
		t.Fatal(err)
	}
	f.goal(b, picnic.ID, GoalActive)
	f.pass()
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	args := startArgs(t, starts[len(starts)-1])
	if !strings.Contains(args.TurnPrompt, "New owner message(s) for this goal") || !strings.Contains(args.TurnPrompt, "Sunday, please.") || !strings.Contains(args.TurnPrompt, picnic.ID) {
		t.Fatalf("the goal's next round has not the answer:\n%s", args.TurnPrompt)
	}
	f.goal(b, goals[1].ID, GoalQueued)
}

// Two goals can ask in one thread: an answer names the one it is for. One that no longer waits
// takes it as any other message.
func TestAnAnswerNamesItsGoal(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	first := f.askingGoal(b, "Plan the picnic", b.DefaultThreadID, "Saturday or Sunday?")
	second := f.askingGoal(b, "Order the cake", b.DefaultThreadID, "Lemon or plum?")
	in := NewMessage{Text: "Sunday", ThreadID: b.DefaultThreadID, GoalID: first.ID, ClientID: "a-1"}
	m, created, err := f.s.Post(f.ctx, f.ann, owner, b.ID, in)
	if err != nil || !created {
		t.Fatalf("answer: created %v, %v", created, err)
	}
	f.goal(b, first.ID, GoalActive)
	f.goal(b, second.ID, GoalNeedsInput)
	if turn, err := f.s.GetTurn(f.ctx, f.ann, m.TurnID); err != nil || turn.GoalID == nil || *turn.GoalID != first.ID {
		t.Fatalf("the answer's turn = %+v (%v)", turn, err)
	}
	if again, created, err := f.s.Post(f.ctx, f.ann, owner, b.ID, in); err != nil || created || again.ID != m.ID {
		t.Fatalf("a retry posted again: %+v %v %v", again, created, err)
	}
	// answered already: not an answer to the other one
	if _, _, err := f.s.Post(f.ctx, f.ann, owner, b.ID, NewMessage{Text: "And bring a kite", ThreadID: b.DefaultThreadID, GoalID: first.ID}); err != nil {
		t.Fatal(err)
	}
	f.goal(b, second.ID, GoalNeedsInput)
	// a goal of another thread, or of no one
	other := f.thread("scout", "Side")
	for _, bad := range []NewMessage{{Text: "x", ThreadID: other, GoalID: second.ID}, {Text: "x", GoalID: other}, {Text: "x", GoalID: "nope"}} {
		_, _, err := f.s.Post(f.ctx, f.ann, owner, b.ID, bad)
		wantStatus(t, err, 404)
	}
}

// The owner can write in the thread of a goal that waits without answering it: the message gets a turn
// of its own, and the goal goes on waiting with its question.
func TestAMessageCanLeaveAGoalWaiting(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	g := f.askingGoal(b, "Plan the picnic", "", "Saturday or Sunday?")
	m, _, err := f.s.Post(f.ctx, f.ann, owner, b.ID, NewMessage{Text: "What is the weather?", ThreadID: g.ThreadID, NotAnswer: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.goal(b, g.ID, GoalNeedsInput); got.BlockedReason != "Saturday or Sunday?" {
		t.Fatalf("the question is now %q", got.BlockedReason)
	}
	var answers bool
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT goal_id IS NOT NULL FROM bot_messages WHERE id = $1`, m.ID).Scan(&answers); err != nil || answers {
		t.Fatalf("the message is saved as an answer: %v (%v)", answers, err)
	}
	if turn, err := f.s.GetTurn(f.ctx, f.ann, m.TurnID); err != nil || turn.Kind != "message" || turn.GoalID != nil {
		t.Fatalf("its turn = %+v (%v)", turn, err)
	}
	_, _, err = f.s.Post(f.ctx, f.ann, owner, b.ID, NewMessage{Text: "x", ThreadID: g.ThreadID, GoalID: g.ID, NotAnswer: true})
	wantStatus(t, err, 400)
	// and it can still be answered
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, g.ThreadID, "Sunday"); err != nil {
		t.Fatal(err)
	}
	if got, _, err := f.s.GetGoal(f.ctx, f.ann, b.ID, g.ID); err != nil || got.Status == GoalNeedsInput {
		t.Fatalf("an answered goal still waits: %+v (%v)", got, err)
	}
}

// A goal that asked in its last round has rounds left once it is answered.
func TestAnAnsweredGoalHasRoundsToGoOn(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "scout")
	g := f.askingGoal(b, "Plan the picnic", "", "Saturday or Sunday?")
	f.exec(`UPDATE bot_goals SET max_rounds = round_count WHERE id = $1`, g.ID)
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, g.ThreadID, "Sunday"); err != nil {
		t.Fatal(err)
	}
	if got := f.goal(b, g.ID, GoalActive); got.MaxRounds <= got.RoundCount {
		t.Fatalf("round %d of %d", got.RoundCount, got.MaxRounds)
	}
}
