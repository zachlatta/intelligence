package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// collects is how many removals of turn's container are queued, none of which keeps its session unless keeps.
func (f *boxFixture) collects(turn string, keeps bool) int {
	f.t.Helper()
	n := 0
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		if strings.Contains(string(c.Args), turn) {
			if n++; strings.Contains(string(c.Args), "keepSession") != keeps {
				f.t.Errorf("collect = %s, want its session kept: %v", c.Args, keeps)
			}
		}
	}
	return n
}

// A container turn stopped at its limit failed: its container goes once, its session is not kept, nor is the one it went on with, a
// finish that comes after posts nothing, and the next turn starts anew. So it is too when it was at work before its start's result.
func TestAContainerTurnStoppedAtItsLimitLeavesNoSession(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		first, replies bool // it goes on with a session; it replied before its start's result, which comes only after the limit
	}{
		"the lane's first turn":      {false, false},
		"gone on with a session":     {true, false},
		"no start's result":          {false, true},
		"gone on, no start's result": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBoxFixture(t)
			if tc.first {
				f.first("")
			}
			turn, host, a := f.says("", "Tidy the shed.")
			if a.Container.Resumes() != tc.first {
				t.Fatalf("it goes on: %v", !tc.first)
			}
			answers := 0
			if tc.replies {
				if _, err := f.s.Reply(f.ctx, f.ann, host, turn, "On it."); err != nil {
					t.Fatal(err)
				}
				answers = 1
			} else {
				f.runs(turn, a)
			}
			f.clock.Add(chatTurnLimit + time.Second)
			f.settles()
			if got, _ := f.turn(turn); got.Status != TurnFailed || !got.TimedOut {
				t.Fatalf("at its limit it is %s, timed out %v", got.Status, got.TimedOut)
			}
			if _, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Answer: "Done.", Session: fine}); err == nil {
				t.Error("a finish after its limit is taken")
			}
			next, err := f.s.PostMessage(f.ctx, f.ann, owner, f.b.ID, "", "And now?")
			if err != nil {
				t.Fatal(err)
			}
			if tc.replies {
				f.runs(turn, a)
			}
			f.settles()
			if n := f.collects(turn, false); n != 1 || f.answers(turn) != answers || f.column(next.TurnID, "status") != TurnQueued {
				t.Fatalf("%d collects, %d answers, the next is %s", n, f.answers(turn), f.column(next.TurnID, "status"))
			}
			f.collected(turn, nil)
			_, b := f.starts(next.TurnID)
			if why := f.column(next.TurnID, "session_break_reason"); b.Container.Resumes() || why != breakPrevTurnFailed {
				t.Errorf("the next turn = %+v (%s)", b.Container.Session, why)
			}
		})
	}
}

// A turn that answered just before its limit is over: neither the limit nor the end of a finished agent touches it while it waits for
// its start's result, which holds its lane two minutes at most.
func TestTheLimitLeavesAnEndedContainerTurnAlone(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]bool{"its start's result comes": true, "its start's result is lost": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBoxFixture(t)
			turn, host, a := f.says("", "One")
			reply, err := f.s.Reply(f.ctx, f.ann, host, turn, "On it.")
			if err != nil {
				t.Fatal(err)
			}
			f.clock.Add(chatTurnLimit - 30*time.Second)
			f.pass()
			if _, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Answer: "Fine.", ReplyIDs: []int64{reply.ID}, RepliesBefore: 1, Session: fine}); err != nil {
				t.Fatal(err)
			}
			next, err := f.s.PostMessage(f.ctx, f.ann, owner, f.b.ID, "", "Two")
			if err != nil {
				t.Fatal(err)
			}
			f.clock.Add(time.Minute) // past the limit
			f.pass()
			if got, _ := f.turn(turn); got.Status != TurnSucceeded || got.TimedOut || f.collects(turn, true) != 0 || f.column(next.TurnID, "status") != TurnQueued {
				t.Fatalf("past its limit it is %s, timed out %v, the next %s", got.Status, got.TimedOut, f.column(next.TurnID, "status"))
			}
			if late {
				f.runs(turn, a)
			} else {
				f.clock.Add(doneWaitMax - time.Minute)
			}
			f.settles()
			f.clock.Add(finishedQuiet)
			f.settles()
			if got, _ := f.turn(turn); got.Status != TurnSucceeded || got.TimedOut || f.collects(turn, true) != 1 || f.answers(turn) != 2 {
				t.Fatalf("it is %s, timed out %v, with %d collects and %d answers", got.Status, got.TimedOut, f.collects(turn, true), f.answers(turn))
			}
			if n := len(f.commands(hostclient.CancelAgentKind)); n != 0 {
				t.Errorf("%d agents stopped on the host", n)
			}
			f.collected(turn, &hostclient.BotSessionKept{Kept: true})
			if _, b := f.starts(next.TurnID); b.Container.Resumes() != late {
				t.Errorf("the next turn = %+v (%s)", b.Container.Session, f.column(next.TurnID, "session_break_reason"))
			}
		})
	}
}

// A server that stopped between posting a turn's answer and ending the turn leaves it to its limit: one answer, one collect.
func TestAnAnsweredContainerTurnThatNeverEndedIsCollectedOnce(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	turn, host, a := f.says("", "One")
	if _, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Answer: "Fine.", Session: fine}); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_turns SET status = 'running', finished_at = NULL WHERE id = $1`, turn)
	f.clock.Add(chatTurnLimit + time.Second)
	f.settles()
	f.runs(turn, a)
	f.settles()
	if got, _ := f.turn(turn); got.Status != TurnFailed || f.answers(turn) != 1 || f.collects(turn, false) != 1 {
		t.Errorf("it is %s, with %d answers and %d collects", got.Status, f.answers(turn), f.collects(turn, false))
	}
}
