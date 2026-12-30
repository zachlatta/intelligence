package bot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// atWorkInBox is a turn of the owner's in a container, whose agent, agent-1, is at work.
func atWorkInBox(t *testing.T) (f *boxFixture, turn, host string) {
	t.Helper()
	f = newBoxFixture(t)
	turn, host, a := f.says("", "Tidy the shed.")
	f.runs(turn, a)
	return f, turn, host
}

func (f *boxFixture) owner(text string) Message {
	f.t.Helper()
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, f.b.ID, "", text)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// steer is the only send_message so far to turn's agent, n in all.
func (f *boxFixture) steer(n int, turn string) (string, hostclient.AgentArgs) {
	f.t.Helper()
	list := f.commands(hostclient.SendMessageKind)
	if len(list) != n {
		f.t.Fatalf("%d send_messages, want %d", len(list), n)
	}
	var a hostclient.AgentArgs
	if err := json.Unmarshal(list[n-1].Args, &a); err != nil {
		f.t.Fatal(err)
	}
	if a.BotTurnID != turn || a.AgentID != "agent-1" || a.Behavior != hostclient.Steer || list[n-1].Host != f.column(turn, "host") {
		f.t.Fatalf("send = %+v on %s", a, list[n-1].Host)
	}
	return list[n-1].ID, a
}

func (f *boxFixture) finishes(host, turn, answer string, steered ...string) {
	f.t.Helper()
	if _, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Answer: answer, Session: fine, Steered: steered}); err != nil {
		f.t.Fatal(err)
	}
}

// inTurn checks that message m is turn's alone, delivered, and that nothing else waits.
func (f *boxFixture) inTurn(m Message, turn, when string) {
	f.t.Helper()
	if f.count(`SELECT count(*) FROM bot_messages WHERE id = $1 AND turn_id = $2 AND steered_at IS NOT NULL`, m.ID, turn) != 1 || f.count(`SELECT count(*) FROM bot_turns WHERE status = 'queued'`) != 0 {
		f.t.Fatalf("%s: the message is on turn %s, with %d turns queued", when, f.text(`SELECT turn_id::text FROM bot_messages WHERE id = $1`, m.ID), f.count(`SELECT count(*) FROM bot_turns WHERE status = 'queued'`))
	}
}

// ownTurn checks that message m waits for one turn of its own.
func (f *boxFixture) ownTurn(m Message, turn, when string) {
	f.t.Helper()
	if f.count(`SELECT count(*) FROM bot_messages m JOIN bot_turns t ON t.id = m.turn_id WHERE m.id = $1 AND t.id <> $2 AND m.steer_command_id IS NULL AND m.steered_at IS NULL`, m.ID, turn) != 1 ||
		f.count(`SELECT count(*) FROM bot_turns WHERE id <> $1`, turn) != 1 {
		f.t.Fatalf("%s: it has no turn of its own, or more than one", when)
	}
}

func TestAFollowUpIsSteeredIntoAContainerTurn(t *testing.T) {
	t.Parallel()
	f, turn, host := atWorkInBox(t)
	m := f.owner("Also the pump.")
	if m.TurnID != turn {
		t.Fatalf("it waits for turn %s", m.TurnID)
	}
	id, a := f.steer(1, turn)
	if !strings.Contains(a.Text, "Also the pump.") || a.AfterCommand != nil || a.OnlyIfRunning {
		t.Errorf("send = %+v", a)
	}
	f.finish(id, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
	f.inTurn(m, turn, "delivered")
	f.finishes(host, turn, "The shed and the pump.", id)
	f.settles()
	f.inTurn(m, turn, "answered")
	if f.answers(turn) != 1 || f.collectOf(turn) == "" {
		t.Errorf("%d answers, collect %q", f.answers(turn), f.collectOf(turn))
	}
}

func TestFollowUpsToAStartingContainerTurnGoWithItsStart(t *testing.T) {
	t.Parallel()
	for name, delivered := range map[string]bool{"delivered": true, "refused": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBoxFixture(t)
			turn, host, a := f.says("", "Tidy the shed.")
			one, two := f.owner("Also the pump."), f.owner("And the gate.")
			if one.TurnID != turn || two.TurnID != turn || len(f.commands(hostclient.SendMessageKind)) != 0 {
				t.Fatalf("they are on turns %s and %s", one.TurnID, two.TurnID)
			}
			f.runs(turn, a)
			id, args := f.steer(1, turn)
			if !strings.Contains(args.Text, "Also the pump.") || !strings.Contains(args.Text, "And the gate.") || args.AfterCommand == nil || *args.AfterCommand != f.startOf(turn) {
				t.Fatalf("send = %+v", args)
			}
			if !delivered {
				f.finish(id, hostclient.CommandFailed, hostclient.CommandResult{NotDelivered: true}, "the turn has ended")
				f.ownTurn(one, turn, "refused")
				f.ownTurn(two, turn, "refused")
				return
			}
			// A word on the way is no reason to take what was delivered for lost.
			reply, err := f.s.Reply(f.ctx, f.ann, host, turn, "On it.")
			if err != nil {
				t.Fatal(err)
			}
			f.finish(id, hostclient.CommandSucceeded, nil, "")
			f.inTurn(one, turn, "delivered")
			if _, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Answer: "All three.", ReplyIDs: []int64{reply.ID}, RepliesBefore: 1, Session: fine, Steered: []string{id}}); err != nil {
				t.Fatal(err)
			}
			f.settles()
			f.inTurn(two, turn, "answered")
			if f.answers(turn) != 2 {
				t.Errorf("%d answers", f.answers(turn))
			}
		})
	}
}

// A container turn takes no message once it answered or its host said that it is over.
func TestAContainerTurnThatIsOverTakesNoFollowUp(t *testing.T) {
	t.Parallel()
	for name, sql := range map[string]string{
		"replied":  `UPDATE bot_turns SET replied = true WHERE id = $1`,
		"held":     `UPDATE bot_turns SET reply_held_at = now() WHERE id = $1`,
		"finished": `UPDATE bot_turns SET idle_since = now() WHERE id = $1`,
		"a retry":  `UPDATE bot_turns SET created_by = '` + requestRetryAuthor + `' WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn, _ := atWorkInBox(t)
			f.exec(sql, turn)
			f.ownTurn(f.owner("Also the pump."), turn, name)
			f.steerNone()
		})
	}
}

func (f *boxFixture) steerNone() {
	f.t.Helper()
	if n := len(f.commands(hostclient.SendMessageKind)); n != 0 {
		f.t.Fatalf("%d messages steered", n)
	}
}

// A message that waits is sent into a container's reply under way, and waits again when its host refuses it.
func TestSendNowReachesAContainerTurn(t *testing.T) {
	t.Parallel()
	f, turn, _ := atWorkInBox(t)
	first := f.owner("Also the pump.")
	id, _ := f.steer(1, turn)
	f.finish(id, hostclient.CommandFailed, nil, `send_message args: json: unknown field "botTurnId"`) // a host from before
	f.ownTurn(first, turn, "an older host")
	f.clock.Add(time.Second) // commands are listed by when they were made
	if m, err := f.s.SendWaitingNow(f.ctx, f.ann, owner, f.b.ID, first.ID); err != nil || m.TurnID != turn {
		t.Fatalf("sent now = %+v, %v", m, err)
	}
	id, _ = f.steer(2, turn)
	f.finish(id, hostclient.CommandSucceeded, nil, "")
	f.inTurn(first, turn, "sent now")
}

// A turn's end and the result of a steer come apart, in either order and whatever the turn ended with: the message is
// the turn's when its agent got it, and else has one turn of its own.
func TestAContainerTurnsEndRacesAFollowUp(t *testing.T) {
	t.Parallel()
	delivered := func(f *boxFixture, id string) { f.finish(id, hostclient.CommandSucceeded, nil, "") }
	refused := func(f *boxFixture, id string) {
		f.finish(id, hostclient.CommandFailed, hostclient.CommandResult{NotDelivered: true}, "the turn has ended")
	}
	for name, tc := range map[string]struct {
		got        bool // the agent got it
		done       bool // the turn ended itself (`intelligence bot done`) first
		resultLast bool
	}{
		"got, its result first":                       {got: true},
		"got, its result last":                        {got: true, resultLast: true},
		"got, its result first, the turn done before": {got: true, done: true},
		"got, its result last, the turn done before":  {got: true, done: true, resultLast: true},
		"refused, its result first":                   {},
		"refused, its result last":                    {resultLast: true},
		"refused, the turn done before":               {done: true, resultLast: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn, host := atWorkInBox(t)
			m := f.owner("Also the pump.")
			id, _ := f.steer(1, turn)
			result := func() {
				if tc.got {
					delivered(f, id)
				} else {
					refused(f, id)
				}
			}
			if tc.done {
				if _, err := f.s.Done(f.ctx, f.ann, host, turn, ""); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.resultLast {
				result()
				f.pass()
			}
			if tc.got {
				f.finishes(host, turn, "The shed and the pump.", id)
			} else {
				f.finishes(host, turn, "The shed.")
			}
			if tc.resultLast && !tc.got {
				f.settles()
				if f.column(turn, "settled_at") != "" {
					t.Fatal("the turn settled with a message on it that has no answer in it")
				}
			}
			if tc.resultLast {
				result()
			}
			f.finishes(host, turn, "The shed.") // told twice changes nothing
			f.settles()
			if f.answers(turn) != 1 || f.column(turn, "status") != TurnSucceeded || f.collectOf(turn) == "" {
				t.Fatalf("it is %s with %d answers, collect %q", f.column(turn, "status"), f.answers(turn), f.collectOf(turn))
			}
			if tc.got {
				f.inTurn(m, turn, name)
				if n := f.count(`SELECT count(*) FROM bot_messages r JOIN bot_messages q ON q.id = $1 WHERE r.turn_id = $2 AND r.role = 'bot' AND r.created_at >= q.steered_at`, m.ID, turn); n != 1 {
					t.Error("its answer is dated before the message was delivered")
				}
			} else {
				f.ownTurn(m, turn, name)
			}
		})
	}
}

// A finish that comes at once with the result of a steer leaves the message on one turn.
func TestAContainerTurnsEndAtOnceWithAFollowUpsResult(t *testing.T) {
	t.Parallel()
	for name, got := range map[string]bool{"got": true, "refused": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn, host := atWorkInBox(t)
			m := f.owner("Also the pump.")
			id, _ := f.steer(1, turn)
			status, steered := hostclient.CommandFailed, []string(nil)
			if got {
				status, steered = hostclient.CommandSucceeded, []string{id}
			}
			f.exec(`UPDATE commands SET status = $2, result = '{}', finished_at = $3 WHERE id = $1`, id, status, f.clock.Now())
			done := make(chan error, 2)
			go func() { done <- f.e.CommandUpdated(f.ctx, id) }()
			go func() {
				_, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Answer: "Fine.", Session: fine, Steered: steered})
				done <- err
			}()
			for range 2 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			f.settles()
			if got {
				f.inTurn(m, turn, name)
			} else {
				f.ownTurn(m, turn, name)
			}
		})
	}
}

// A follow-up posted as the turn ends is its host's to take or refuse, or waits: it is on one turn in any order.
func TestAFollowUpPostedAsAContainerTurnEnds(t *testing.T) {
	t.Parallel()
	f, turn, host := atWorkInBox(t)
	done := make(chan error, 1)
	go func() {
		_, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Answer: "Fine.", Session: fine})
		done <- err
	}()
	m := f.owner("Also the pump.")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, c := range f.commands(hostclient.SendMessageKind) { // the host had finished: it refuses it
		f.finish(c.ID, hostclient.CommandFailed, hostclient.CommandResult{NotDelivered: true}, "the turn has ended")
	}
	f.settles()
	f.ownTurn(m, turn, "posted as it ended")
}

func (f *boxFixture) minutes(n int) {
	f.t.Helper()
	for range n {
		f.clock.Add(time.Minute)
		f.pass()
	}
}

func TestAContainerTurnIsToldToWrapUp(t *testing.T) {
	t.Parallel()
	f, turn, host := atWorkInBox(t)
	f.minutes(4)
	f.steerNone()
	f.minutes(1)
	id, a := f.steer(1, turn)
	if !a.OnlyIfRunning || !strings.Contains(a.Text, "run for 5 minutes") {
		t.Fatalf("send = %+v", a)
	}
	f.minutes(1) // one on its way is not sent again
	f.steer(1, turn)
	f.finish(id, hostclient.CommandSucceeded, nil, "")
	f.minutes(1)
	f.steer(1, turn)
	f.minutes(1)
	id, a = f.steer(2, turn)
	if !strings.Contains(a.Text, "run for 8 minutes") || !strings.Contains(a.Text, "told before") {
		t.Fatalf("send = %+v", a)
	}
	// The turn ends before the result comes: that does not take the end back.
	f.finishes(host, turn, "Half the shed.", id)
	f.finish(id, hostclient.CommandSucceeded, nil, "")
	if f.column(turn, "idle_since") == "" || f.column(turn, "wrap_up_command_id") != "" {
		t.Errorf("idle since %q, on its way %q", f.column(turn, "idle_since"), f.column(turn, "wrap_up_command_id"))
	}
	f.settles()
	f.minutes(3)
	f.steer(2, turn)
	if f.answers(turn) != 1 || f.collectOf(turn) == "" {
		t.Errorf("%d answers, collect %q", f.answers(turn), f.collectOf(turn))
	}
}

// Word its host refuses, as an older one does, is sent again wrapUpRetry later.
func TestAContainersRefusedWrapUpIsSentAgain(t *testing.T) {
	t.Parallel()
	f, turn, _ := atWorkInBox(t)
	f.minutes(5)
	id, _ := f.steer(1, turn)
	f.finish(id, hostclient.CommandFailed, nil, "unknown field")
	f.minutes(1)
	f.steer(1, turn)
	f.minutes(1)
	f.steer(2, turn)
}

func TestWhichContainerTurnsAreToldToWrapUp(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sql      string
		at, told int
	}{
		"a reflection":          {`UPDATE bot_turns SET kind = 'reflect' WHERE id = $1`, 9, 0},
		"over, by its host":     {`UPDATE bot_turns SET idle_since = now() WHERE id = $1`, 9, 0},
		"a longer limit, early": {`UPDATE bot_turns SET turn_limit_minutes = 60 WHERE id = $1`, 29, 0},
		"a longer limit, half":  {`UPDATE bot_turns SET turn_limit_minutes = 60 WHERE id = $1`, 30, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn, _ := atWorkInBox(t)
			f.exec(tc.sql, turn)
			f.minutes(tc.at)
			if n := len(f.commands(hostclient.SendMessageKind)); n != tc.told {
				t.Errorf("told %d times, want %d", n, tc.told)
			}
		})
	}
	t.Run("a follow-up on its way", func(t *testing.T) {
		t.Parallel()
		f, turn, _ := atWorkInBox(t)
		f.minutes(4)
		f.owner("Also the pump.")
		f.minutes(1)
		id, a := f.steer(1, turn)
		if !strings.Contains(a.Text, "pump") {
			t.Fatalf("send = %+v", a)
		}
		f.finish(id, hostclient.CommandSucceeded, nil, "")
		f.minutes(1)
		if _, a = f.steer(2, turn); !a.OnlyIfRunning {
			t.Errorf("send = %+v", a)
		}
	})
}
