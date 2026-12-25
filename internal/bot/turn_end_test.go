package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Transcript items, as Paseo's timeline has them.
func said(text string) map[string]any {
	return map[string]any{"type": "assistant_message", "text": text}
}

func asked(command string) map[string]any {
	return map[string]any{"type": "user_message", "text": "asked", "clientMessageId": command}
}

func used(tool, status string) map[string]any {
	return map[string]any{"type": "tool_call", "name": tool, "status": status}
}

// The agent CLIs a bot runs on. Their times come from the same Paseo code, so each must end alike.
var endProviders = []string{"claude", "antigravity", "codex"}

const (
	progress = "Checking the calendar first."
	whole    = "You have two meetings on Tuesday, and the afternoon is free."
	half     = "You have two meetings on Tue"
)

// endFixture is one bot's chat with the owner on agent-1.
type endFixture struct {
	*engineFixture
	turnID, start string // the last turn asked for, and the command that started it
}

func newEndFixture(t *testing.T) *endFixture {
	t.Helper()
	f := &endFixture{engineFixture: newEngineFixture(t)}
	f.bot(f.ann, "chief")
	return f
}

// ask posts text and has its turn's start sent to the host, which has not confirmed it.
func (f *endFixture) ask(text string) {
	f.t.Helper()
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", text)
	if err != nil {
		f.t.Fatal(err)
	}
	f.pass()
	c, _, ok := f.started(m.TurnID)
	if !ok {
		f.t.Fatalf("turn %s has not started", m.TurnID)
	}
	f.turnID, f.start = m.TurnID, c.ID
}

// confirm is the host's word that the start worked.
func (f *endFixture) confirm(reused bool) {
	f.t.Helper()
	f.finish(f.start, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1", Reused: reused}, "")
}

// warm runs a first turn to its end, so the next continues agent-1, idle since the time it returns.
func (f *endFixture) warm() time.Time {
	f.t.Helper()
	f.ask("Good morning.")
	f.confirm(false)
	f.agent("agent-1", "idle", 1, "Good morning!")
	idle := f.clock.Now()
	f.after(0)
	f.after(time.Second)
	f.ended("the first turn", "Good morning!")
	f.landCollects()
	f.clock.Add(time.Minute)
	return idle
}

// after has the engine look again, d later, with the host still reporting.
func (f *endFixture) after(d time.Duration) {
	f.t.Helper()
	f.clock.Add(d)
	f.pass()
}

// silence has the engine look again, d later, with no report from the host meanwhile.
func (f *endFixture) silence(d time.Duration) {
	f.t.Helper()
	f.clock.Add(d)
	f.exec(`UPDATE hosts SET last_seen = $1`, f.clock.Now())
	if err := f.e.Pass(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *endFixture) replies() string {
	f.t.Helper()
	var s string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(string_agg(body, ' // ' ORDER BY id), '') FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, f.turnID).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *endFixture) open(when string) {
	f.t.Helper()
	if turn, _ := f.turn(f.turnID); turn.Status != TurnRunning {
		f.t.Fatalf("%s: the turn is %s (%s), having posted %q; want it open", when, turn.Status, turn.Error, f.replies())
	}
}

// ended checks that the turn succeeded, having posted want and nothing else.
func (f *endFixture) ended(when, want string) {
	f.t.Helper()
	if turn, _ := f.turn(f.turnID); turn.Status != TurnSucceeded {
		f.t.Fatalf("%s: the turn is %s (%s), want it succeeded", when, turn.Status, turn.Error)
	}
	if got := f.replies(); got != want {
		f.t.Fatalf("%s: posted %q, want %q", when, got, want)
	}
}

func (f *endFixture) failed(when, why string) {
	f.t.Helper()
	if turn, _ := f.turn(f.turnID); turn.Status != TurnFailed || !strings.Contains(turn.Error, why) {
		f.t.Fatalf("%s: the turn is %s (%s), want it failed: %s", when, turn.Status, turn.Error, why)
	}
}

func (f *endFixture) provider(name string) {
	f.t.Helper()
	f.exec(`UPDATE bot_turns SET provider = $2 WHERE id = $1`, f.turnID, name)
}

func (f *endFixture) ago(d time.Duration) *time.Time {
	at := f.clock.Now().Add(-d)
	return &at
}

// Case A. A new agent's start is confirmed late: its transcript so far (a progress line, then tool calls) comes at
// once, while the host's last stored report still has it idle, from before it began. It works on.
func TestCaseATurnStaysOpenOnAnIdleFromBeforeItsAgentBegan(t *testing.T) {
	t.Parallel()
	for _, p := range endProviders {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.ask("What is on this week?")
			f.provider(p)
			f.clock.Add(time.Second)
			f.report("agent-1", "idle", f.ago(0))
			f.clock.Add(12 * time.Second)
			f.confirm(false)
			f.entry("agent-1", 1, *f.ago(11 * time.Second), asked("first"))
			f.entry("agent-1", 2, *f.ago(5 * time.Second), said(progress))
			for i := range 3 {
				f.entry("agent-1", 3+i, *f.ago(time.Duration(4-i) * time.Second), used("shell", "completed"))
			}
			for range 10 {
				f.after(2 * time.Second)
				f.open("with only an old idle")
			}
			if _, extra := f.turn(f.turnID); extra["idle_since"] != nil {
				t.Fatalf("idle_since = %v, want none: the agent works", extra["idle_since"])
			}
			f.report("agent-1", "running", f.ago(0))
			f.after(time.Minute)
			f.open("while its agent works")

			f.entry("agent-1", 6, f.clock.Now(), said(whole))
			f.clock.Add(100 * time.Millisecond)
			f.report("agent-1", "idle", f.ago(0))
			f.synced("agent-1")
			f.after(0)
			f.open("before it settled")
			f.after(time.Second)
			f.ended("at its real end", whole)
			f.after(time.Minute)
			f.ended("later", whole)
		})
	}
}

// Case B. A warm agent's stored idle is from before the message; its answer is half written when the engine looks.
// Nothing follows the text, so only the age of the idle tells.
func TestCaseBTurnStaysOpenOnAnIdleFromBeforeItsMessage(t *testing.T) {
	t.Parallel()
	for _, p := range endProviders {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.warm()
			f.ask("What is on this week?")
			f.provider(p)
			f.confirm(true)
			f.entry("agent-1", 2, f.clock.Now(), asked(f.start))
			f.clock.Add(4 * time.Second)
			f.entry("agent-1", 3, f.clock.Now(), said(half))
			for range 10 {
				f.after(2 * time.Second)
				f.open("with half an answer")
			}
			f.entry("agent-1", 3, f.clock.Now(), said(whole))
			f.clock.Add(100 * time.Millisecond)
			f.report("agent-1", "idle", f.ago(0))
			f.synced("agent-1")
			f.after(0)
			f.after(time.Second)
			f.ended("at its real end", whole)
			f.after(time.Minute)
			f.ended("later", whole)
		})
	}
}

// Case C. A warm agent first says "On it" with intelligence bot reply, with nothing it says in the transcript,
// and works on. An idle is read once its first tool call has arrived: one from before the message, or one a
// little newer than that call but older than the next, still on its way. A reply does not end a turn.
func TestCaseCTurnStaysOpenAfterAnEarlyReply(t *testing.T) {
	t.Parallel()
	const early = "On it, I will check."
	for _, p := range endProviders {
		for name, newer := range map[string]bool{"idle from before the message": false, "idle just after the first tool call": true} {
			t.Run(p+", "+name, func(t *testing.T) {
				t.Parallel()
				f := newEndFixture(t)
				f.warm()
				f.ask("What is on this week?")
				f.provider(p)
				f.confirm(true)
				command := func(when string) { // the agent's bot commands, refused once its turn has ended
					t.Helper()
					if _, err := f.s.HostFiles(f.ctx, f.ann, "host-1", f.turnID, ""); err != nil {
						t.Fatalf("%s: bot file: %v", when, err)
					}
				}
				f.entry("agent-1", 2, f.clock.Now(), asked(f.start))
				f.clock.Add(3 * time.Second)
				if _, err := f.s.Reply(f.ctx, f.ann, "host-1", f.turnID, early); err != nil {
					t.Fatal(err)
				}
				f.after(2 * time.Second)
				f.open("with a reply and no work in the transcript")
				first := f.clock.Now()
				f.entry("agent-1", 3, first, used("shell", "completed"))
				if newer {
					at := first.Add(50 * time.Millisecond)
					f.clock.Add(100 * time.Millisecond)
					f.report("agent-1", "idle", &at)
				}
				for range 8 {
					f.after(2 * time.Second)
					f.open("with one tool call")
					command("with one tool call")
				}
				for i := range 10 {
					f.entry("agent-1", 4+i, first.Add(time.Duration(i+1)*2*time.Second), used("shell", "completed"))
					f.after(2 * time.Second)
					f.open("with more tool calls")
					command("with more tool calls")
				}
				if _, err := f.s.Reply(f.ctx, f.ann, "host-1", f.turnID, whole); err != nil {
					t.Fatalf("the second reply: %v", err)
				}
				f.after(2 * time.Second)
				f.open("after its second reply")

				f.entry("agent-1", 14, f.clock.Now(), said(NoReply))
				f.report("agent-1", "idle", f.ago(0))
				f.synced("agent-1")
				f.after(0)
				f.open("before it settled")
				f.after(time.Second)
				f.ended("at its real end", early+" // "+whole)
				f.after(time.Minute)
				f.ended("later", early+" // "+whole)
				if n := f.count(`SELECT count(*) FROM commands WHERE kind = $1 AND args->>'turnId' = $2`, hostclient.BotWorkspaceCollectKind, f.turnID); n != 1 {
					t.Fatalf("the turn ended %d times", n)
				}
			})
		}
	}
}

// The new turn's own words have not come at all: what the transcript has is the turn before's, late.
func TestATurnDoesNotEndBeforeItsMessageIsInTheTranscript(t *testing.T) {
	t.Parallel()
	f := newEndFixture(t)
	idle := f.warm()
	f.ask("What is on this week?")
	f.confirm(true)
	f.entry("agent-1", 2, idle, said("One more thing about this morning."))
	for range 10 {
		f.after(2 * time.Second)
		f.open("before its message arrived")
	}
	f.entry("agent-1", 3, *f.ago(10 * time.Second), asked(f.start))
	f.entry("agent-1", 4, f.clock.Now(), said(whole))
	f.report("agent-1", "idle", f.ago(0))
	f.synced("agent-1")
	f.after(0)
	f.after(time.Second)
	f.ended("once it answered", whole)
}

// The idle is new, but the transcript is not all here, and its host has not said that it is: the end of the text comes later.
func TestATurnWaitsForTheRestOfItsLastMessage(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]bool{"it comes": true, "it never comes": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.ask("What is on this week?")
			f.confirm(false)
			f.entry("agent-1", 1, f.clock.Now(), asked("first"))
			f.entry("agent-1", 2, f.clock.Now(), said(half))
			f.clock.Add(3 * time.Second)
			f.report("agent-1", "idle", f.ago(0))
			f.after(0)
			f.after(15 * time.Second)
			f.open("with half an answer")
			if !late {
				f.after(lateGrace - 16*time.Second)
				f.open("just before the wait is over")
				f.after(time.Second)
				f.ended("after the wait", half)
				return
			}
			f.entry("agent-1", 2, *f.ago(15*time.Second + 50*time.Millisecond), said(whole))
			f.synced("agent-1")
			f.after(0)
			f.open("before the text settled")
			f.after(time.Second)
			f.ended("with the whole text", whole)
		})
	}
}

// A turn that answers and then ends on a tool call ends soon, with that text, also when its host does not say that this is all.
func TestATurnThatEndsOnAToolCallEndsSoon(t *testing.T) {
	t.Parallel()
	for _, p := range endProviders {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.ask("Note that down.")
			f.provider(p)
			f.confirm(false)
			f.entry("agent-1", 1, f.clock.Now(), asked("first"))
			f.entry("agent-1", 2, f.clock.Now(), said(whole))
			f.clock.Add(time.Second)
			f.entry("agent-1", 3, f.clock.Now(), used("shell", "completed"))
			f.report("agent-1", "idle", f.ago(0))
			f.after(0)
			f.after(5 * time.Second)
			f.open("while a last text may still come")
			f.after(lateGrace - 5*time.Second)
			f.ended("after the wait", whole)
		})
	}
}

// The usual turn: it ends a second after its agent's idle is known, not later.
func TestAQuickTurnStillEndsInASecond(t *testing.T) {
	t.Parallel()
	for _, p := range endProviders {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.ask("What is on this week?")
			f.provider(p)
			f.confirm(false)
			f.entry("agent-1", 1, f.clock.Now(), asked("first"))
			f.clock.Add(5 * time.Second)
			f.entry("agent-1", 2, f.clock.Now(), said(whole))
			f.clock.Add(40 * time.Millisecond)
			f.report("agent-1", "idle", f.ago(0))
			f.synced("agent-1")
			f.after(0)
			f.open("before it settled")
			f.after(time.Second)
			f.ended("a second later", whole)
		})
	}
}

// The idle is known a moment before the transcript is, as a host sends them: the turn still ends a second
// after both, with no pass in between to see the transcript come.
func TestAQuickTurnWhoseTranscriptComesAfterItsIdleEndsInASecond(t *testing.T) {
	t.Parallel()
	for name, heard := range map[string]bool{"all of it is late": false, "its answer is late": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.warm()
			f.ask("What is on this week?")
			f.confirm(true)
			began := f.clock.Now()
			if heard {
				f.entry("agent-1", 2, began, asked(f.start))
			}
			f.clock.Add(2 * time.Second)
			f.report("agent-1", "idle", f.ago(0))
			f.silence(0)
			f.clock.Add(100 * time.Millisecond)
			f.entry("agent-1", 2, began, asked(f.start))
			f.entry("agent-1", 3, *f.ago(120 * time.Millisecond), said(whole))
			f.synced("agent-1")
			for range 3 { // as the engine asks to look again
				if d, ok := f.e.nextWake(); ok {
					f.silence(d)
				}
			}
			f.ended("a second after its transcript", whole)
			if turn, _ := f.turn(f.turnID); turn.FinishedAt.Sub(began) > 2*time.Second+1100*time.Millisecond {
				t.Fatalf("ended %s after its idle", turn.FinishedAt.Sub(began)-2*time.Second)
			}
		})
	}
}

// A turn that answered with intelligence bot reply, or kept quiet, is held to the same: an old idle does
// not end it while its agent works on.
func TestARepliedTurnStaysOpenOnAnOldIdle(t *testing.T) {
	t.Parallel()
	f := newEndFixture(t)
	f.warm()
	f.ask("What is on this week?")
	f.confirm(true)
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", f.turnID, whole); err != nil {
		t.Fatal(err)
	}
	f.after(0)
	f.after(10 * time.Second)
	f.open("with nothing of the turn in the transcript")
	f.entry("agent-1", 2, f.clock.Now(), asked(f.start))
	f.entry("agent-1", 3, f.clock.Now(), used("shell", "completed"))
	f.after(10 * time.Second)
	f.open("with an old idle")
	f.entry("agent-1", 4, f.clock.Now(), said(NoReply))
	f.report("agent-1", "idle", f.ago(0))
	f.synced("agent-1")
	f.after(0)
	f.after(time.Second)
	f.ended("at its end", whole)
}

func TestAQuietRoutineStillPostsNothingAndEndsInASecond(t *testing.T) {
	t.Parallel()
	f := newEndFixture(t)
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Check"), Instructions: str("Check."), Every: str("1h")})
	if err != nil {
		t.Fatal(err)
	}
	if f.turnID, err = f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	c, _, _ := f.started(f.turnID)
	f.start = c.ID
	f.confirm(false)
	f.agent("agent-1", "idle", 1, "HEARTBEAT_OK")
	f.after(0)
	f.after(time.Second)
	f.ended("a quiet routine", "")
	if turn, _ := f.turn(f.turnID); turn.Outcome != "no_change" {
		t.Fatalf("outcome = %s", turn.Outcome)
	}
}

// A follow-up is delivered to the agent as it finishes its first answer: the idle after that answer, and
// the transcript up to it, are older than the follow-up.
func TestATurnStaysOpenForAFollowUpItsTranscriptLacks(t *testing.T) {
	t.Parallel()
	f := newEndFixture(t)
	f.ask("What is on this week?")
	f.confirm(false)
	f.agent("agent-1", "running", 0, "")
	if m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "And next week?"); err != nil || m.TurnID != f.turnID {
		t.Fatalf("not steered: %+v (%v)", m, err)
	}
	f.entry("agent-1", 2, f.clock.Now(), said("Two meetings."))
	f.report("agent-1", "idle", f.ago(0))
	f.synced("agent-1")
	send := f.commands(hostclient.SendMessageKind)[0].ID
	f.finish(send, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	for range 6 {
		f.after(5 * time.Second)
		f.open("before the follow-up is in the transcript")
	}
	f.entry("agent-1", 3, *f.ago(28 * time.Second), asked(send))
	f.after(2 * time.Second)
	f.open("with an idle older than the follow-up")
	f.entry("agent-1", 4, f.clock.Now(), said(whole))
	f.report("agent-1", "idle", f.ago(0))
	f.synced("agent-1")
	f.after(0)
	f.after(time.Second)
	f.ended("with both answered", whole)
}

func TestAnAgentThatNeverAnswersStillFailsAfterTenMinutes(t *testing.T) {
	t.Parallel()
	f := newEndFixture(t)
	f.ask("What is on this week?")
	f.confirm(false)
	f.entry("agent-1", 1, f.clock.Now(), asked("first"))
	f.report("agent-1", "idle", f.ago(0))
	f.after(silentIdleGrace)
	f.open("at ten minutes")
	f.after(time.Second)
	f.failed("after ten minutes", "stopped without answering")
}

func TestAProviderErrorAtTheEndStillFailsTheTurnInASecond(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"idle", "error"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.ask("What is on this week?")
			f.confirm(false)
			f.entry("agent-1", 1, f.clock.Now(), asked("first"))
			f.entry("agent-1", 2, f.clock.Now(), said("API Error: Connection lost mid-response. The response above may be incomplete."))
			f.report("agent-1", status, f.ago(0))
			f.synced("agent-1")
			f.after(0)
			f.after(time.Second)
			f.failed("a second later", "API Error")
		})
	}
}

// With no time on the agent's status, or one that never catches up, the turn still ends: once the host
// has gone on reporting that idle for staleGrace after the turn's last news, and lateGrace more.
func TestATurnWhoseIdleNeverCatchesUpStillEnds(t *testing.T) {
	t.Parallel()
	for name, updated := range map[string]func(*endFixture) *time.Time{
		"no time":     func(*endFixture) *time.Time { return nil },
		"an old time": func(f *endFixture) *time.Time { return f.ago(time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.ask("What is on this week?")
			f.confirm(false)
			f.entry("agent-1", 1, f.clock.Now(), asked("first"))
			f.entry("agent-1", 2, f.clock.Now(), said(whole))
			f.report("agent-1", "idle", updated(f))
			f.after(staleGrace - time.Second)
			f.open("before the bound")
			f.after(time.Second)
			f.after(lateGrace - time.Second)
			f.open("just before the bound")
			f.after(time.Second)
			f.ended("at the bound", whole)
		})
	}
}

// Without a new report an old idle says nothing, however long: only the turn's own limit ends it.
func TestAnOldIdleEndsNothingWhileTheHostDoesNotReport(t *testing.T) {
	t.Parallel()
	f := newEndFixture(t)
	f.ask("What is on this week?")
	f.report("agent-1", "idle", f.ago(0))
	f.clock.Add(time.Second)
	f.confirm(false)
	f.entry("agent-1", 1, f.clock.Now(), asked("first"))
	f.entry("agent-1", 2, f.clock.Now(), said(progress))
	for range 10 {
		f.silence(5 * time.Minute)
		f.open("with no report")
	}
	f.silence(defaultTimeout)
	f.failed("at the turn's limit", "timed out")
}

// A warm agent's error or closed from before the turn does not fail it; one of the turn's own does.
func TestAnErrorOrCloseFromBeforeTheTurnDoesNotFailIt(t *testing.T) {
	t.Parallel()
	for status, why := range map[string]string{"error": hostclient.BotAgentErrored, "closed": "its agent closed"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			idle := f.warm()
			f.report("agent-1", status, &idle)
			f.ask("What is on this week?")
			f.confirm(true)
			f.after(0)
			f.after(steerGrace + time.Second)
			f.open("with nothing of the turn in the transcript")
			f.entry("agent-1", 2, *f.ago(5 * time.Second), asked(f.start))
			f.after(10 * time.Second)
			f.open("with an old " + status)

			f.report("agent-1", status, f.ago(0))
			f.synced("agent-1")
			f.after(0)
			f.after(time.Second)
			f.failed("its own", why)
		})
	}
}

// What the engine read may have changed by the time it ends the turn: it looks again, with the turn locked.
func TestATurnIsNotEndedOnceItsAgentWorksAgain(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*endFixture){
		"it runs again": func(f *endFixture) { f.report("agent-1", "running", f.ago(0)) },
		"it says more":  func(f *endFixture) { f.entry("agent-1", 3, f.clock.Now(), said("And one")) },
		"a follow-up is on its way": func(f *endFixture) {
			f.exec(`UPDATE bot_messages SET steer_command_id = gen_random_uuid() WHERE turn_id = $1`, f.turnID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.ask("What is on this week?")
			f.confirm(false)
			f.entry("agent-1", 1, f.clock.Now(), asked("first"))
			f.entry("agent-1", 2, f.clock.Now(), said(progress))
			f.report("agent-1", "idle", f.ago(0))
			f.synced("agent-1")
			f.after(0)
			f.clock.Add(time.Second)
			change(f)
			if err := f.e.finalize(f.ctx, f.ann, f.turnID); err != nil {
				t.Fatal(err)
			}
			f.open("after the change")
		})
	}
}
