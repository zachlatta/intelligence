package bot

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The owner asked Chief, whose chat answered them and handed work on; that work cannot start.

const (
	notAnswered = "Your message was not answered"
	workBehind  = "Your message was answered, but the work behind it could not start."
)

// cannotStart has the start of turn id fail at once and for good: its host took it and never said how it went.
func (f *engineFixture) cannotStart(id string) {
	f.t.Helper()
	c, _, ok := f.started(id)
	if !ok {
		f.pass()
		if c, _, ok = f.started(id); !ok {
			f.t.Fatalf("turn %s has not started", id)
		}
	}
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, c.ID, f.clock.Now())
	f.finish(c.ID, hostclient.CommandFailed, nil, "deadline exceeded")
	if turn, _ := f.turn(id); turn.Status != TurnFailed || !turn.StartFailed {
		f.t.Fatalf("the turn is %s (%s), want its start failed", turn.Status, turn.Error)
	}
	f.clock.Add(2 * time.Second)
	f.pass()
}

// notices is every notice the owner got but those of a chat's own answers, oldest first.
func (f *engineFixture) notices() []string {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT body FROM notification_events WHERE kind <> 'bot_reply' ORDER BY id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (f *engineFixture) wantTold(when string, n int) string {
	f.t.Helper()
	got := f.notices()
	if len(got) != n {
		f.t.Fatalf("%s: the owner was told %d times, want %d: %q", when, len(got), n, got)
	}
	if n == 0 {
		return ""
	}
	hasNot(f.t, when, got[n-1], notAnswered)
	return got[n-1]
}

// The bot they asked hears of it first and tells them itself, whether or not it wanted an answer to what it handed on.
func TestTheBotAskedHearsFirstOfWorkThatCannotStart(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string]DelegateOptions{"it waits for an answer": {}, "it wants no answer": {NoAnswer: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAskedFixture(t)
			f.cannotStart(f.hand(opts))
			f.wantTold("as the work could not start", 0)
			a := f.does(f.heard(), "agent-a-bg", "I could not check the platform: Scout did not start.")
			has(t, "what Chief hears", a.TurnPrompt, "could not start", "deadline exceeded")
			for range 3 {
				f.later(silentAfter * 2)
			}
			has(t, "what the owner hears", f.wantTold("in the end", 1), "Scout did not start")
		})
	}
}

// Nothing of the bot they asked can start either: the owner is told, once, that they were answered and what was not done.
func TestTheOwnerIsToldOnceWhenTheBotAskedCannotStartEither(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string]DelegateOptions{"it waits for an answer": {}, "it wants no answer": {NoAnswer: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAskedFixture(t)
			f.cannotStart(f.hand(opts))
			for range 5 {
				var next string
				if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce((SELECT id::text FROM bot_turns WHERE bot_id = $1 AND status IN ('queued', 'starting') LIMIT 1), '')`, f.chief.ID).Scan(&next); err != nil {
					t.Fatal(err)
				}
				if next == "" {
					break
				}
				f.wantTold("while a turn of Chief's is still to try", 0)
				f.cannotStart(next)
			}
			has(t, "what the owner hears", f.wantTold("once nothing of Chief's could start", 1), workBehind)
			for range 3 {
				f.later(silentAfter * 2)
			}
			f.wantTold("in the end", 1)
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('queued', 'starting', 'running')`); n != 0 {
				t.Fatalf("%d turns still open", n)
			}
		})
	}
}

// Without OwnerMain no bot is woken in their place, so they are told at once, in the same words.
func TestWithoutOwnerMainTheOwnerIsToldAtOnceThatTheWorkCouldNotStart(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.ownerMain("chief", false)
	f.ownerMain("scout", false)
	f.cannotStart(f.hand(DelegateOptions{}))
	has(t, "what the owner hears", f.wantTold("at once", 1), workBehind)
	for range 3 {
		f.later(silentAfter * 2)
	}
	f.wantTold("in the end", 1)
}

// While the chat has not answered them yet, nobody says it has.
func TestWorkThatCannotStartBeforeTheChatAnswered(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.ownerMain("chief", false)
	f.ownerMain("scout", false)
	f.asked = f.post1("chief", owner, NewMessage{Text: "Is the ferry on time?", NotAnswer: true})
	f.pass()
	f.run(f.asked.TurnID, "agent-a")
	res, err := f.s.DelegateWithOptions(f.ctx, f.ann, "host-1", f.asked.TurnID, "scout", "Check the ferry's platform", DelegateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.cannotStart(res.Message.TurnID)
	got := f.wantTold("at once", 1)
	has(t, "what the owner hears", got, "The work behind your message could not start.")
	hasNot(t, "what the owner hears", got, "was answered")
}

// The owner's own message that no turn could answer is told of as before.
func TestAnOwnersMessageThatCannotStartIsStillNotAnswered(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.asked = f.post1("chief", owner, NewMessage{Text: "Is the ferry on time?", NotAnswer: true})
	f.cannotStart(f.asked.TurnID)
	if got := f.notices(); len(got) != 1 {
		t.Fatalf("told %q, want once", got)
	} else {
		has(t, "what the owner hears", got[0], notAnswered)
	}
}

// Work that goes on being tried is told of after ten minutes, urgently and once, as ever.
func TestWorkUnableToStartForTenMinutesStillAlerts(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	id := f.hand(DelegateOptions{})
	f.pass()
	f.refuse(noEnv)
	for until := f.clock.Now().Add(alertAfter + time.Minute); f.clock.Now().Before(until); {
		n := f.starts()
		f.clock.Add(15 * time.Second)
		f.pass()
		if f.starts() > n {
			f.refuse(noEnv)
		}
	}
	if turn, _ := f.turn(id); turn.Status != TurnQueued {
		t.Fatalf("the turn is %s, want it still tried", turn.Status)
	}
	has(t, "the alert", f.wantTold("after ten minutes", 1), "unable to start for over 10 minutes")
	if n := f.count(`SELECT count(*) FROM notification_events WHERE urgency = 'urgent'`); n != 1 {
		t.Fatalf("%d urgent notices, want 1", n)
	}
}

// A turn whose end nothing passes on (an answer that came into a goal's thread, say) wakes the bot asked at once,
// also while other work on the message is open; and when that was done before, the owner is told.
func TestWorkThatPassesNothingOnIsNotLostWhenItCannotStart(t *testing.T) {
	t.Parallel()
	for name, wokenBefore := range map[string]bool{"the bot asked is woken": false, "it was woken before": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAskedFixture(t)
			f.does(f.hand(DelegateOptions{}), "agent-b", "Platform 3.")
			id := f.heard()
			f.exec(`UPDATE bot_turns SET reports = false WHERE id = $1`, id)
			if wokenBefore {
				f.exec(`UPDATE bot_messages SET untold = true WHERE turn_id = $1`, id)
			}
			f.cannotStart(id)
			if wokenBefore {
				has(t, "what the owner hears", f.wantTold("at once", 1), workBehind)
				return
			}
			f.wantTold("at once", 0)
			has(t, "what Chief hears", f.does(f.heard(), "agent-a-bg", "Platform 3, I hear.").TurnPrompt, askedAndUntold, "could not start")
			f.wantTold("in the end", 1)
		})
	}
}
