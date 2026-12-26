package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// refusedWake has turn's bot ask gamma-bot in the topic, which has no turns left, and is what the topic says of it.
func (f *engineFixture) refusedWake(turn, title string) string {
	f.t.Helper()
	f.clock.Add(time.Minute)
	p := f.tells(turn, title, "@gamma-bot still there?")
	if len(p.Wakes) != 1 || p.Wakes[0].Status != WakeRefused {
		f.t.Fatalf("wakes = %+v", p.Wakes)
	}
	f.pass()
	return p.Notice
}

// noteSettled settles the only question of the topic with what the owner says now in a chat.
func (f *engineFixture) noteSettled(turn, topic string) {
	f.t.Helper()
	f.clock.Add(time.Minute)
	got, err := f.settles(turn, topic, fmt.Sprint(f.post("alpha-bot", "Leave it for now.").ID), 0)
	if err != nil || got.Status != TopicOpen {
		f.t.Fatalf("settled = %+v, %v", got, err)
	}
}

// withOwner checks that a topic out of turns is in Needs you, once, and that note says so; withPrimary that it is
// not, that note says so, and that chief was told n times.
func (f *engineFixture) withOwner(when, topic, note string, questions int) {
	f.t.Helper()
	f.wantOwed(when, "topic Hoses")
	if n := len(f.topic(topic).Topic.Asking); n != questions || !strings.Contains(note, "waiting for the owner") {
		f.t.Errorf("%s: %d questions, want %d; the topic says %q", when, n, questions, note)
	}
}

func (f *engineFixture) withPrimary(when, note string, n int) {
	f.t.Helper()
	f.wantOwed(when, "")
	if told := f.chiefTold(); told != n || !strings.Contains(note, "waiting for the primary bot") {
		f.t.Errorf("%s: chief was told %d times, want %d; the topic says %q", when, told, n, note)
	}
}

// A primary bot that was told and is paused since sees to nothing: the next refused wake asks the owner.
func TestOutOfTurnsIsTheOwnersOnceTheToldPrimaryBotIsPaused(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	alpha := f.working("alpha-bot")
	p := f.outOfTurns(alpha, "Hoses")
	f.pass()
	f.withPrimary("told", p.Notice, 1)
	f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'chief'`)
	f.withOwner("chief is paused", p.Topic.ID, f.refusedWake(alpha, "Hoses"), 1)
	f.withOwner("and refused again", p.Topic.ID, f.refusedWake(alpha, "Hoses"), 1)
	// the owner has it: chief, back, is not told beside them
	f.exec(`UPDATE bots SET status = 'active' WHERE slug = 'chief'`)
	f.withOwner("chief is back", p.Topic.ID, f.refusedWake(alpha, "Hoses"), 1)
	if n := f.chiefTold(); n != 1 {
		t.Errorf("chief was told %d times", n)
	}
}

// Once the note that asked the owner is settled, and gave no turns, the next refused wake asks them again.
func TestOutOfTurnsAsksTheOwnerAgainOnceItsNoteIsSettled(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	f.exec(`UPDATE bots SET is_primary = false`)
	alpha := f.working("alpha-bot")
	p := f.outOfTurns(alpha, "Hoses")
	f.withOwner("no primary bot", p.Topic.ID, p.Notice, 1)
	f.noteSettled(alpha, p.Topic.ID)
	f.wantOwed("settled", "")
	f.withOwner("refused after that", p.Topic.ID, f.refusedWake(alpha, "Hoses"), 1)
}

// Where the owner was asked first, a primary bot that can see to it by the next refused wake after that is told, once.
func TestAPrimaryBotIsToldOnceTheOwnersNoteIsSettled(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]bool{"none at first": false, "paused before it was told": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := questionsFixture(t)
			alpha := f.working("alpha-bot")
			pause := func() { f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'chief'`) }
			if !late {
				pause()
			}
			p := f.outOfTurns(alpha, "Hoses")
			if late {
				pause()
			}
			f.pass()
			f.wantOwed("chief is paused", "topic Hoses")
			f.noteSettled(alpha, p.Topic.ID)
			f.exec(`UPDATE bots SET status = 'active' WHERE slug = 'chief'`)
			f.withPrimary("chief is back", f.refusedWake(alpha, "Hoses"), 1)
			f.withPrimary("and refused again", f.refusedWake(alpha, "Hoses"), 1)
		})
	}
}

// While the primary bot can see to it, it is told once however many wakes are refused.
func TestOutOfTurnsIsToldOnceHoweverManyWakesAreRefused(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	alpha := f.working("alpha-bot")
	f.outOfTurns(alpha, "Hoses")
	for i := range 4 {
		f.withPrimary(fmt.Sprintf("refusal %d", i), f.refusedWake(alpha, "Hoses"), 1)
	}
}

// The note stands once beside a bot's question, hides none of it, and goes alone when the primary bot gives turns.
func TestTheOutOfTurnsNoteStandsOnceBesideAQuestion(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	alpha, chief := f.working("alpha-bot"), f.working("chief")
	id := f.tells(alpha, "Hoses", "@owner long or short?").Topic.ID
	f.outOfTurnsHere(alpha, "Hoses")
	f.pass()
	if n := f.chiefTold(); n != 1 {
		t.Fatalf("chief was told %d times", n)
	}
	f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'chief'`)
	for range 2 {
		f.withOwner("beside a question", id, f.refusedWake(alpha, "Hoses"), 2)
		has(t, "Needs you", f.askedOfOwner(), "Alpha: @owner long or short?", "Channels: Topic paused at 12/12 bot turns: waiting for the owner")
	}
	f.exec(`UPDATE bots SET status = 'active' WHERE slug = 'chief'`)
	if _, err := f.s.HostMoreTurns(f.ctx, f.ann, "host-1", chief, id); err != nil {
		t.Fatal(err)
	}
	if got := f.askedOfOwner(); got != "Alpha: @owner long or short?" {
		t.Errorf("with more turns Needs you has %q", got)
	}
}
