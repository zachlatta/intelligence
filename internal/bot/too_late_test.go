package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// once makes a one-time routine of bot slug that runs in an hour and is too late window after that.
func (f *engineFixture) once(slug, name string, window time.Duration, gate string) Routine {
	f.t.Helper()
	at := f.clock.Now().Add(time.Hour)
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, slug, RoutineSpec{Name: str(name), Instructions: str("Do the job of " + name + "."), GateCommand: str(gate),
		At: str(at.Format(time.RFC3339)), TooLateAfter: str(at.Add(window).Format(time.RFC3339))})
	if err != nil {
		f.t.Fatal(err)
	}
	if r.TooLateAfter == nil || !r.TooLateAfter.Equal(at.Add(window)) {
		f.t.Fatalf("too late after = %v, want %s", r.TooLateAfter, at.Add(window))
	}
	return r
}

// due makes one as once does, and moves to its time.
func (f *engineFixture) due(slug, name string, window time.Duration, gate string) Routine {
	f.t.Helper()
	r := f.once(slug, name, window, gate)
	f.clock.Add(time.Hour)
	return r
}

// wasExpired checks that routine r ended as expired, with the turn it had queued, if any, canceled and no
// run of it at work.
func (f *engineFixture) wasExpired(r Routine) {
	f.t.Helper()
	got := f.routine(r.ID)
	if got.Status != RoutineEnded || got.NextAt != nil || got.StatusReason != tooLate {
		f.t.Fatalf("routine %s = %s %q, next %v", r.Name, got.Status, got.StatusReason, got.NextAt)
	}
	var status, reason string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, reason FROM bot_routine_firings WHERE routine_id = $1 ORDER BY id DESC LIMIT 1`, r.ID).Scan(&status, &reason); err != nil ||
		status != "expired" || !strings.HasPrefix(reason, tooLate) {
		f.t.Fatalf("firing of %s = %s %q (%v)", r.Name, status, reason, err)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1 AND NOT (status = 'canceled' AND outcome = 'canceled' AND canceled_by = 'scheduler'
			AND error = $2 AND finished_at IS NOT NULL AND start_retry_at IS NULL)`, r.ID, tooLate); n != 0 {
		f.t.Fatalf("%d turns of %s are not canceled as expired", n, r.Name)
	}
}

// wake is the one turn that tells bot slug what expired, and all it is told.
func (f *engineFixture) wake(slug string) (turn, words string) {
	f.t.Helper()
	var turns int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT count(DISTINCT m.turn_id), coalesce(max(m.turn_id::text), ''), coalesce(string_agg(m.body, E'\n' ORDER BY m.id), '')
		FROM bot_messages m JOIN bots b ON b.id = m.bot_id WHERE b.slug = $1 AND m.origin_class = 'system'`, slug).Scan(&turns, &turn, &words); err != nil {
		f.t.Fatal(err)
	}
	if turns != 1 {
		f.t.Fatalf("%s was woken by %d turns, want 1: %s", slug, turns, words)
	}
	return turn, words
}

func (f *engineFixture) pushedNothingBut(n int, when string) {
	f.t.Helper()
	if got := f.count(`SELECT count(*) FROM notification_events`); got != n || len(f.push.msgs) != n {
		f.t.Fatalf("%s: %d notices, %d pushes, want %d: %+v", when, got, len(f.push.msgs), n, f.push.msgs)
	}
}

func TestTooLateAfterIsCheckedAndCleared(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.bot(f.ann, "test-bot")
	in := func(d time.Duration) *string { return str(t0.Add(d).Format(time.RFC3339)) }
	create := func(sp RoutineSpec) (Routine, error) {
		sp.Name, sp.Instructions = str("Job"), str("Do it.")
		return f.s.CreateRoutine(f.ctx, f.ann, owner, "test-bot", sp)
	}
	for name, sp := range map[string]RoutineSpec{
		"with cron":           {Cron: str("0 7 * * *"), TooLateAfter: in(2 * time.Hour)},
		"with every":          {Every: str("1h"), TooLateAfter: in(2 * time.Hour)},
		"at its time":         {At: in(time.Hour), TooLateAfter: in(time.Hour)},
		"before its time":     {At: in(time.Hour), TooLateAfter: in(30 * time.Minute)},
		"passed":              {At: in(time.Hour), TooLateAfter: in(-time.Minute)},
		"both passed":         {At: in(-2 * time.Hour), TooLateAfter: in(-time.Hour)},
		"paused, before time": {At: in(time.Hour), TooLateAfter: in(30 * time.Minute), Status: str(RoutinePaused)},
		"no time":             {At: in(time.Hour), TooLateAfter: str("soon")},
	} {
		if _, err := create(sp); Status(err) != 400 {
			t.Errorf("%s: %v, want a 400", name, err)
		}
	}
	if r, err := create(RoutineSpec{At: in(time.Hour)}); err != nil || r.TooLateAfter != nil {
		t.Fatalf("without one: %v (%v)", r.TooLateAfter, err)
	}
	if r, err := create(RoutineSpec{Every: str("1h"), TooLateAfter: str("")}); err != nil || r.TooLateAfter != nil {
		t.Fatalf("a recurring one with none: %v (%v)", r.TooLateAfter, err)
	}

	r, err := create(RoutineSpec{At: in(time.Hour), TooLateAfter: in(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	update := func(sp RoutineSpec) (Routine, error) {
		return f.s.UpdateRoutine(f.ctx, f.ann, owner, "test-bot", r.ID, sp)
	}
	keeps := func(when string, got Routine, err error, want *string) {
		t.Helper()
		has := ""
		if got.TooLateAfter != nil {
			has = got.TooLateAfter.UTC().Format(time.RFC3339)
		}
		if err != nil || want == nil && has != "" || want != nil && has != *want {
			t.Fatalf("%s: too late after %q (%v)", when, has, err)
		}
	}
	got, err := update(RoutineSpec{Name: str("Renamed")})
	keeps("another change", got, err, in(2*time.Hour))
	for name, sp := range map[string]RoutineSpec{
		"a cadence that recurs, with one": {Every: str("1h"), TooLateAfter: in(3 * time.Hour)},
		"a later time past the old one":   {At: in(5 * time.Hour)},
		"one before its time":             {TooLateAfter: in(30 * time.Minute)},
	} {
		if _, err := update(sp); Status(err) != 400 {
			t.Errorf("%s: %v, want a 400", name, err)
		}
	}
	got, err = update(RoutineSpec{TooLateAfter: str("")})
	keeps("cleared", got, err, nil)
	got, err = update(RoutineSpec{At: in(5 * time.Hour), TooLateAfter: in(6 * time.Hour)})
	keeps("both moved", got, err, in(6*time.Hour))
	if n := f.d.Owner.QueryRow(f.ctx, `SELECT 1 FROM audit_events WHERE action = 'bot_routine.update' AND summary->'changed_fields' ? 'tooLateAfter' LIMIT 1`).Scan(new(int)); n != nil {
		t.Errorf("a changed deadline is not audited: %v", n)
	}
	got, err = update(RoutineSpec{Every: str("1h")})
	keeps("made to recur", got, err, nil)
}

// One-time routines the server finds past their deadline run nothing: they end, their bot is woken once
// for all of them and may keep quiet, and the owner hears nothing.
func TestExpiredOneTimeRoutinesWakeTheirBotOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "test-bot")
	f.bot(f.ann, "bot-b")
	a, b := f.once("test-bot", "Alpha job", 30*time.Minute, "true"), f.once("test-bot", "Beta job", time.Hour, "")
	c := f.once("test-bot", "Later job", 20*time.Hour, "")
	other := f.once("bot-b", "Other job", 30*time.Minute, "")
	f.clock.Add(time.Hour + time.Hour) // both deadlines have come; Beta's is this very moment
	f.exec(`UPDATE bot_routines SET next_at = $2, run_at = $2 WHERE id = $1`, c.ID, f.clock.Now().Add(time.Hour))
	if n, err := f.s.FireDue(f.ctx); err != nil || n != 3 {
		t.Fatalf("fired, skipped or expired %d (%v), want 3", n, err)
	}
	for _, r := range []Routine{a, b, other} {
		f.wasExpired(r)
	}
	if f.routine(c.ID).Status != RoutineActive || len(f.commands(hostclient.BotGateRunKind)) != 0 {
		t.Fatalf("later = %+v, gates = %d", f.routine(c.ID), len(f.commands(hostclient.BotGateRunKind)))
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id IS NOT NULL`); n != 0 {
		t.Fatalf("%d runs were queued", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id = $1 AND kind = 'scheduled' AND slot = $2 AND reason = $3`, a.ID, *a.RunAt, tooLate); n != 1 {
		t.Fatalf("firings of its slot = %d", n)
	}
	turn, words := f.wake("test-bot")
	for _, want := range []string{"Alpha job", a.ID, a.RunAt.UTC().Format(time.RFC3339), a.TooLateAfter.UTC().Format(time.RFC3339), "Do the job of Alpha job.",
		"Beta job", b.ID, "intelligence bot quiet"} {
		if !strings.Contains(words, want) {
			t.Errorf("the bot is not told %q: %s", want, words)
		}
	}
	if strings.Contains(words, "Later job") || strings.Contains(words, "Other job") {
		t.Errorf("the bot is told too much: %s", words)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1`, turn); n != 1 {
		t.Errorf("%d messages for what expired together, want 1", n)
	}
	f.wake("bot-b")

	// Another that expires while the turn waits joins it.
	d := f.once("test-bot", "Delta job", time.Minute, "")
	f.clock.Add(2 * time.Hour)
	f.exec(`UPDATE bot_routines SET next_at = $2 WHERE id = $1`, c.ID, f.clock.Now().Add(time.Hour))
	if _, err := f.s.FireDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.wasExpired(d)
	joined, words := f.wake("test-bot")
	if joined != turn || !strings.Contains(words, "Delta job") {
		t.Fatalf("woken by %s, want %s: %s", joined, turn, words)
	}
	f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'bot-b'`)

	// It replies, to nobody's phone.
	f.pass()
	if a := startArgs(t, f.commands(hostclient.BotTurnStartKind)[0]); a.TurnID != turn || !strings.Contains(a.TurnPrompt, "Alpha job") || !strings.Contains(a.TurnPrompt, "Delta job") {
		t.Fatalf("started %+v", a)
	}
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, "Nothing is left to do."); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "Replied.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	if got, extra := f.turn(turn); got.Status != TurnSucceeded || extra["settled_at"] == nil {
		t.Fatalf("turn = %+v", got)
	}
	f.pushedNothingBut(0, "after it replied")
}

// A run that waits to be tried again at its deadline, one that waits behind other work then, and one the
// engine comes to only then are all canceled, and start no model.
func TestAWaitingRunExpiresAtItsDeadline(t *testing.T) {
	t.Parallel()
	for name, wait := range map[string]func(f *engineFixture, r Routine){
		"retried": func(f *engineFixture, r Routine) {
			f.clock.Add(time.Hour)
			f.pass()
			f.refuse(noEnv)
			turn, extra := f.turn(f.routineTurn(r.ID))
			until, err := time.Parse(time.RFC3339, fmt.Sprint(extra["start_retry_until"]))
			if err != nil || !until.Equal(*r.TooLateAfter) || turn.StartRetryAt == nil || turn.StartRetryAt.Sub(f.clock.Now()) > time.Minute {
				f.t.Fatalf("retried until %s at %v (%v), want until %s, soon", until, turn.StartRetryAt, err, r.TooLateAfter)
			}
			f.clock.Add(30 * time.Minute)
			f.pass()
		},
		"no host": func(f *engineFixture, r Routine) {
			f.exec(`UPDATE hosts SET connected = false`)
			f.clock.Add(time.Hour)
			f.pass()
			f.clock.Add(5 * time.Minute)
			f.pass()
			f.exec(`UPDATE bot_turns SET start_delayed_since = $1`, f.clock.Now()) // no alert of it yet
			f.clock.Add(25 * time.Minute)
			f.exec(`UPDATE hosts SET connected = true`)
			f.pass()
		},
		"seen by the start alone": func(f *engineFixture, r Routine) {
			f.clock.Add(time.Hour)
			if _, err := f.s.FireDue(f.ctx); err != nil {
				f.t.Fatal(err)
			}
			f.clock.Add(30 * time.Minute)
			if err := f.e.startTurn(f.ctx, f.ann, f.routineTurn(r.ID)); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			r := f.once("test-bot", "Reminder", 30*time.Minute, "")
			wait(f, r)
			f.wasExpired(r)
			turn, _ := f.wake("test-bot")
			run := f.routineTurn(r.ID)
			if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id = $1 AND turn_id = $2`, r.ID, run); n != 1 {
				t.Fatalf("its firing lost its turn")
			}
			before := len(f.commands(hostclient.BotTurnStartKind))
			f.pass()
			f.startAgent("agent-1")
			f.clock.Add(time.Hour)
			f.pass()
			woken := 0
			for i, c := range f.commands(hostclient.BotTurnStartKind) {
				switch a := startArgs(t, c); {
				case a.TurnID == turn:
					woken++
				case i >= before || a.TurnID != run:
					t.Fatalf("started turn %s", a.TurnID)
				}
			}
			if woken != 1 {
				t.Fatalf("the wake started %d times", woken)
			}
			f.pushedNothingBut(0, "expired")
		})
	}
}

// A start that fails with no time left for another try expires the routine at once, whether or not an agent
// may have got it; one that turns up after all is stopped.
func TestAStartThatFailsPastTheDeadlineExpires(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name           string
		window, passes time.Duration
		certain        bool
	}{
		{"past it", 5 * time.Minute, 6 * time.Minute, true},
		{"the next try would be past it", 10 * time.Second, 0, true},
		{"past it, uncertain", 5 * time.Minute, 6 * time.Minute, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			r := f.due("test-bot", "Reminder", c.window, "")
			f.pass()
			id := f.routineTurn(r.ID)
			start := f.liveStart()
			f.clock.Add(c.passes)
			if c.certain {
				f.refuse(noEnv)
			} else {
				f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, start, f.clock.Now())
				f.finish(start, hostclient.CommandFailed, nil, "deadline exceeded")
			}
			f.wasExpired(r)
			if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE turn_id = $1 AND reason LIKE '%could not start: %'`, id); n != 1 {
				t.Fatalf("its firing does not say why it had not started")
			}
			if _, words := f.wake("test-bot"); strings.Contains(words, "may have begun") == c.certain {
				t.Fatalf("the bot is told %q", words)
			}
			f.pushedNothingBut(0, "expired")
			if !c.certain {
				f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-late"}, "")
				if n := len(f.commands(hostclient.CancelAgentKind)); n != 1 {
					t.Fatalf("a late agent was stopped %d times", n)
				}
				f.wasExpired(r)
			}
			if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "test-bot", id); Status(err) != 409 {
				t.Fatalf("retried: %v", err)
			}
		})
	}
}

// A run given up on before its deadline is not tried again past it: only Run now runs the routine then.
func TestAFailedRunIsNotRetriedPastTheDeadline(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "test-bot")
	r := f.due("test-bot", "Reminder", time.Hour, "")
	f.pass()
	id := f.liveStart()
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
	f.finish(id, hostclient.CommandFailed, nil, "deadline exceeded") // it may have started: no retry by itself
	f.pushedNothingBut(1, "given up on in time")
	f.clock.Add(2 * time.Hour)
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "test-bot", f.routineTurn(r.ID)); Status(err) != 409 || !strings.Contains(err.Error(), "Run now") {
		t.Fatalf("retried past the deadline: %v", err)
	}
}

// A gate that answers, or cannot be run, too late starts nothing.
func TestAGatePastTheDeadlineExpires(t *testing.T) {
	t.Parallel()
	wakes := hostclient.CommandResult{Gate: &hostclient.BotGateResult{ValidJSON: true, WakeAgent: true, Summary: "1 new"}}
	for _, c := range []struct {
		name           string
		window, passes time.Duration
		finish         func(f *engineFixture, gate string)
	}{
		{"it says to wake", 5 * time.Minute, 5 * time.Minute, func(f *engineFixture, gate string) { f.finish(gate, hostclient.CommandSucceeded, wakes, "") }},
		{"it never ran", 5 * time.Minute, 6 * time.Minute, func(f *engineFixture, gate string) { f.finish(gate, hostclient.CommandFailed, nil, "not connected") }},
		{"its next try would be late", 30 * time.Second, 0, func(f *engineFixture, gate string) { f.finish(gate, hostclient.CommandFailed, nil, "not connected") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			r := f.due("test-bot", "Reminder", c.window, "./check")
			f.pass()
			gate := f.commands(hostclient.BotGateRunKind)[0].ID
			f.clock.Add(c.passes)
			c.finish(f, gate)
			f.wasExpired(r)
			f.wake("test-bot")
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID); n != 0 {
				t.Fatalf("%d runs were queued", n)
			}
			f.pass()
			f.startAgent("agent-1")
			f.clock.Add(time.Hour)
			f.pass()
			f.pushedNothingBut(0, "later")
			if n := len(f.commands(hostclient.BotGateRunKind)); n != 1 {
				t.Fatalf("the gate ran %d times", n)
			}
		})
	}
}

// Gates no host can take expire together too.
func TestGatesNoHostTakesExpireTogether(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "test-bot")
	a, b := f.once("test-bot", "Alpha job", 30*time.Second, "true"), f.due("test-bot", "Beta job", 30*time.Second, "true")
	f.exec(`UPDATE hosts SET connected = false`)
	if _, err := f.s.FireDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.wasExpired(a)
	f.wasExpired(b)
	turn, _ := f.wake("test-bot")
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1`, turn); n != 1 {
		t.Fatalf("%d messages, want 1", n)
	}
}

// A paused bot's routines end and it is not woken; other bots' fire.
func TestAPausedBotIsNotWokenForWhatExpired(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "bot-a")
	f.bot(f.ann, "bot-b")
	a, waiting := f.once("bot-a", "Alpha job", time.Minute, ""), f.once("bot-a", "Waiting job", 90*time.Minute, "")
	b := f.once("bot-b", "Beta job", 24*time.Hour, "")
	f.exec(`UPDATE bot_routines SET next_at = NULL, status = 'ended' WHERE id = $1`, waiting.ID)
	f.exec(`WITH t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, created_by)
			SELECT r.account_id, r.bot_id, h.id, 'routine', r.id, 'scheduler' FROM bot_routines r JOIN bot_threads h ON h.bot_id = r.bot_id AND h.is_default WHERE r.id = $1 RETURNING *)
		INSERT INTO bot_routine_firings (account_id, bot_id, routine_id, kind, slot, status, turn_id) SELECT account_id, bot_id, routine_id, 'scheduled', now(), 'fired', id FROM t`, waiting.ID)
	f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'bot-a'`)
	f.clock.Add(3 * time.Hour)
	f.pass()
	f.wasExpired(a)
	f.wasExpired(waiting)
	if n := f.count(`SELECT count(*) FROM bot_messages`); n != 0 {
		t.Fatalf("%d messages: a paused bot was woken", n)
	}
	if got, _ := f.turn(f.routineTurn(b.ID)); got.Status != TurnStarting {
		t.Fatalf("another bot's routine = %+v", got)
	}
	f.startAgent("agent-1")
	f.exec(`UPDATE bots SET status = 'active' WHERE slug = 'bot-a'`)
	f.clock.Add(time.Hour)
	f.pass()
	f.pushedNothingBut(0, "resumed")
}

// The wake waits its turn: it is not steered into what the bot is at, and has one that is to be tried again
// tried neither sooner nor for longer. The owner's message there still does both.
func TestAWakeLeavesOtherTurnsAsTheyAre(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.botOff(f.ann, "test-bot") // the owner's message joins the wake's turn
	f.exec(`UPDATE bots SET max_turns = 3`)
	first := f.post("test-bot", "Hello?").TurnID
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	f.agent("agent-1", "running", 1, "")
	r := f.once("test-bot", "Reminder", time.Minute, "")
	f.clock.Add(2 * time.Hour)
	if _, err := f.s.FireDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.wasExpired(r)
	turn, _ := f.wake("test-bot")
	if turn == first || len(f.commands(hostclient.SendMessageKind)) != 0 {
		t.Fatal("the wake was steered into the chat at work")
	}

	retry, until := f.clock.Now().Add(4*time.Minute), f.clock.Now().Add(3*time.Hour)
	f.exec(`UPDATE bot_turns SET start_failures = 9, start_retry_at = $2, start_retry_until = $3 WHERE id = $1`, turn, retry, until)
	times := func() string {
		_, extra := f.turn(turn)
		return fmt.Sprint(extra["start_retry_at"], " ", extra["start_retry_until"])
	}
	before := times()
	f.once("test-bot", "Second job", time.Minute, "")
	f.exec(`UPDATE bot_routines SET run_at = run_at - interval '3 hours', next_at = next_at - interval '3 hours', too_late_after = too_late_after - interval '3 hours' WHERE status = 'active'`)
	if _, err := f.s.FireDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got, words := f.wake("test-bot"); got != turn || !strings.Contains(words, "Second job") || times() != before {
		t.Fatalf("joined %s with times %s, want %s with %s", got, times(), turn, before)
	}
	f.exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = now(), settled_at = now() WHERE id = $1`, first)
	if f.post("test-bot", "Still there?").TurnID != turn || !strings.HasPrefix(times(), "<nil> ") || times() == before {
		t.Fatalf("the owner's message did not have it tried at once: %s", times())
	}
}

// When the wake itself is given up on, the owner is told once, of what was missed.
func TestTheOwnerHearsOfAWakeThatCannotStart(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "test-bot")
	f.once("test-bot", "Alpha job", time.Minute, "")
	f.once("test-bot", "Beta job", time.Minute, "")
	f.clock.Add(2 * time.Hour)
	f.pass()
	turn, _ := f.wake("test-bot")
	id := f.liveStart()
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
	f.finish(id, hostclient.CommandFailed, nil, "deadline exceeded") // uncertain: not retried
	if got, _ := f.turn(turn); got.Status != TurnFailed || !got.StartFailed {
		t.Fatalf("wake = %+v", got)
	}
	f.alerts(1, "given up on")
	f.names("Alpha job", "Beta job")
	if strings.Contains(f.push.msgs[0].Body, "Your message") {
		t.Fatalf("notice = %q", f.push.msgs[0].Body)
	}
	for range 5 {
		f.clock.Add(11 * time.Minute)
		f.pass()
	}
	f.alerts(1, "later")
	// The owner has it tried again, and it fails again: it says what it is of again.
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "test-bot", turn); err != nil {
		t.Fatal(err)
	}
	f.pass()
	id = f.liveStart()
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
	f.finish(id, hostclient.CommandFailed, nil, "deadline exceeded")
	f.alerts(2, "retried")
	f.names("Alpha job", "Beta job")
}

// names checks that the newest push names each of want.
func (f *engineFixture) names(want ...string) {
	f.t.Helper()
	m := f.push.msgs[len(f.push.msgs)-1]
	for _, w := range want {
		if !strings.Contains(m.Body, w) {
			f.t.Fatalf("notice %q %q does not name %q", m.Title, m.Body, w)
		}
	}
}

// An owner's message in the turn is what the notice is of first; the routines are named beside it.
func TestAWakeWithTheOwnersMessageSaysBoth(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.botOff(f.ann, "test-bot") // the owner's message joins the wake's turn
	f.once("test-bot", "Alpha job", time.Minute, "")
	f.clock.Add(2 * time.Hour)
	if _, err := f.s.FireDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	turn, _ := f.wake("test-bot")
	if got := f.post("test-bot", "Are you there?").TurnID; got != turn {
		t.Fatalf("the message queued %s, want %s", got, turn)
	}
	f.pass()
	id := f.liveStart()
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
	f.finish(id, hostclient.CommandFailed, nil, "deadline exceeded")
	f.alerts(1, "given up on")
	f.names("Your message was not answered", "Alpha job")
}

// A wake that has been unable to start for 10 minutes alerts the owner of the routines by name, once, with no
// other alert of the same outage; one that expires later into the same turn is told of apart.
func TestADelayedWakeAlertsOfTheMissedRoutines(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "test-bot")
	f.allDay("test-bot") // quiet hours hold it back no more than any alert of an outage
	f.once("test-bot", "Alpha job", time.Minute, "")
	f.once("test-bot", "Beta job", time.Minute, "")
	f.clock.Add(2 * time.Hour)
	f.pass()
	f.failFor(9 * time.Minute)
	f.alerts(0, "after 9 minutes")
	f.failFor(2 * time.Minute)
	f.alerts(1, "after 11 minutes")
	f.names("Alpha job", "Beta job")
	f.failFor(30 * time.Minute)
	f.alerts(1, "half an hour on")

	f.once("test-bot", "Gamma job", time.Minute, "")
	f.failFor(68 * time.Minute)
	f.alerts(1, "just after another expired")
	f.failFor(10 * time.Minute)
	f.alerts(2, "10 minutes after another expired")
	f.names("Gamma job")
	if b := f.push.msgs[1].Body; strings.Contains(b, "Alpha") {
		t.Fatalf("told again of the first: %q", b)
	}
	turn, _ := f.wake("test-bot")
	f.nearlyUp(turn)
	f.failFor(35 * time.Minute) // until it is given up on
	f.alerts(2, "given up on")
	f.wake("test-bot")
}

// With an alert of the outage already out, for this bot or another, the wake still has its own.
func TestADelayedWakeAlertsDuringAnOutage(t *testing.T) {
	t.Parallel()
	for _, slug := range []string{"test-bot", "bot-b"} {
		t.Run(slug, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			f.bot(f.ann, "bot-b")
			f.exec(`UPDATE bots SET max_turns = 3`)
			th, err := f.s.CreateThread(f.ctx, f.ann, owner, slug, "Another chat")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.PostMessage(f.ctx, f.ann, owner, slug, th.ID, "Hello?"); err != nil {
				t.Fatal(err)
			}
			f.once("test-bot", "Alpha job", 10*time.Second, "")
			f.pass()
			f.failFor(12 * time.Minute)
			f.alerts(1, "the outage")
			if n := f.count(`SELECT count(*) FROM bot_start_outages WHERE told_at IS NOT NULL AND passed_at IS NULL`); n != 1 {
				t.Fatalf("open outages = %d", n)
			}
			f.failFor(50 * time.Minute) // its time comes, and passes
			f.wake("test-bot")
			f.alerts(1, "just expired")
			f.failFor(12 * time.Minute)
			f.alerts(2, "10 minutes after it expired")
			f.names("Alpha job")
			f.failFor(2 * time.Hour)
			f.alerts(2, "later")
		})
	}
}

// A wake that starts within 10 minutes, or waits only for the bot's other work, alerts of nothing.
func TestAWakeThatOnlyWaitsIsNotAlerted(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.TurnTimeout = 24 * time.Hour // what works here works long
	f.bot(f.ann, "test-bot")
	f.post("test-bot", "Take your time.")
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	f.agent("agent-1", "running", 1, "")
	f.once("test-bot", "Alpha job", time.Minute, "")
	f.clock.Add(61 * time.Minute)
	for range 30 {
		f.report("agent-1", "running", nil)
		f.clock.Add(time.Minute)
		f.pass()
	}
	f.wake("test-bot")
	f.pushedNothingBut(0, "behind work")
}

// The owner's ask that made a routine is seen to by its bot, which was woken, not by a second wake or a post.
func TestAnExpiredRoutineOfAnAskIsNotToldTwice(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.onBot("test-bot", "Test Bot")
	asked := f.post("test-bot", "Remind me at noon.")
	f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'replied', replied = true, host = 'host-1', finished_at = $2, settled_at = $2, main_seen_id = 0 WHERE id = $1`, asked.TurnID, f.clock.Now())
	r := f.once("test-bot", "Reminder", 30*time.Second, "")
	f.exec(`UPDATE bot_routines SET asked_message_id = $2 WHERE id = $1`, r.ID, asked.ID)
	f.clock.Add(time.Hour)
	f.pass()
	f.clock.Add(time.Minute)
	f.refuse(noEnv)
	f.wasExpired(r)
	f.pass()
	f.startAgent("agent-1")
	for range 4 {
		f.clock.Add(11 * time.Minute)
		f.pass()
	}
	f.wake("test-bot")
	if n := f.count(`SELECT count(*) FROM bot_owner_posts`); n != 0 {
		t.Fatalf("%d posts to the owner", n)
	}
	f.pushedNothingBut(0, "later")
}

// Run now works past the deadline, and the run is told it is late, whichever prompt its bot has.
func TestRunNowWorksPastTheDeadline(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "test-bot")
	r := f.once("test-bot", "Reminder", 30*time.Minute, "")
	f.clock.Add(2 * time.Hour)
	f.pass()
	f.wasExpired(r)
	f.startAgent("agent-1")
	f.clock.Add(time.Second)
	turn, err := f.s.RunRoutine(f.ctx, f.ann, owner, "test-bot", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	a := startArgs(t, starts[len(starts)-1])
	if a.TurnID != turn {
		t.Fatalf("started %s, want %s", a.TurnID, turn)
	}
	for _, want := range []string{"past its deadline", r.TooLateAfter.UTC().Format(time.RFC3339), "still wanted", "30m ago"} {
		if !strings.Contains(a.TurnPrompt, want) {
			t.Errorf("turn prompt lacks %q: %s", want, a.TurnPrompt)
		}
	}
	f.refuse(noEnv) // its start is retried as any run by hand
	if got, _ := f.turn(turn); got.Status != TurnQueued {
		t.Fatalf("run by hand = %+v", got)
	}
	f.clock.Add(time.Minute)
	f.pass()
	if got, _ := f.turn(turn); got.Status != TurnStarting {
		t.Fatalf("run by hand, tried again = %+v", got)
	}
}

func TestOnlyALateRunIsToldOfItsDeadline(t *testing.T) {
	t.Parallel()
	due, late := t0, t0.Add(time.Hour)
	note := func(now time.Time, scheduled bool) string {
		return PromptInput{Now: now, Scheduled: scheduled, Routine: &Routine{RunAt: &due, TooLateAfter: &late}}.lateNote()
	}
	if got := note(late.Add(-time.Second), false); got != "" {
		t.Errorf("run by hand in time: %q", got)
	}
	if got := note(late.Add(-time.Second), true); !strings.Contains(got, "is late") || strings.Contains(got, "deadline") {
		t.Errorf("late but in time: %q", got)
	}
	if got := note(late, false); !strings.Contains(got, "past its deadline") {
		t.Errorf("run by hand at its deadline: %q", got)
	}
	for _, legacy := range []bool{false, true} {
		system, _ := BuildPrompt(PromptInput{Bot: Bot{Slug: "test-bot", Name: "Test Bot", Runtime: RuntimePaseo, LegacyPrompt: legacy}, Turn: Turn{Kind: "message"}})
		if strings.Contains(system, "--at <RFC3339> [--too-late-after <RFC3339>])`") == legacy {
			t.Errorf("legacy prompt %v: the routine help is wrong", legacy)
		}
	}
}

// More than one pass ends at a time are left for the next: none of the rest fires.
func TestManyExpiredRoutinesNeverFire(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "test-bot")
	r := f.once("test-bot", "Job", time.Minute, "")
	f.exec(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, run_at, next_at, too_late_after)
		SELECT account_id, bot_id, 'Job ' || n, 'x', run_at, run_at, too_late_after FROM bot_routines, generate_series(1, $2) n WHERE id = $1`, r.ID, fireBatch)
	f.clock.Add(2 * time.Hour)
	for _, want := range []int{fireBatch, 1, 0} {
		if n, err := f.s.FireDue(f.ctx); err != nil || n != want {
			t.Fatalf("expired %d (%v), want %d", n, err, want)
		}
	}
	f.wake("test-bot")
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id IS NOT NULL`); n != 0 {
		t.Fatalf("%d of them ran", n)
	}
}

// A gate that was being tried again when its routine expired is no longer one that cannot run: the owner is
// not alerted of it once the bot has been woken.
func TestAnExpiredRoutinesGateIsNotAlertedOf(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "test-bot")
	r := f.due("test-bot", "Reminder", 5*time.Minute, "./check")
	f.pass()
	f.failFor(5 * time.Minute)
	f.wasExpired(r)
	f.wake("test-bot")
	f.clock.Add(time.Minute)
	f.pass()
	f.startAgent("agent-1")
	for range 4 {
		f.clock.Add(5 * time.Minute)
		f.pass()
	}
	f.pushedNothingBut(0, "after its bot was woken")
}

// goesOut checks that the newest host command of kind has its whole ttl, and is to go to no host from by on
// (nil: whenever).
func (f *engineFixture) goesOut(kind string, ttl time.Duration, by *time.Time) {
	f.t.Helper()
	var made, expires time.Time
	var got *time.Time
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT created_at, expires_at, deliver_by FROM commands WHERE kind = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, kind).
		Scan(&made, &expires, &got); err != nil {
		f.t.Fatal(err)
	}
	if expires.Sub(made) != ttl || !sameTime(got, by) {
		f.t.Fatalf("%s has %s, and is delivered by %v; want %s, and %v", kind, expires.Sub(made), got, ttl, by)
	}
}

// claims is the kinds of the commands host-1, which connects now, is given.
func (f *engineFixture) claims() []string { f.t.Helper(); return f.claimed(false) }

// claimed is claims, or with again also those it had been given on a connection it lost.
func (f *engineFixture) claimed(again bool) []string {
	f.t.Helper()
	got, err := fleet.New(f.d.Owner).Claim(f.ctx, "host-1", fleet.ClaimOptions{Replay: again}, f.clock.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	var kinds []string
	for _, c := range got {
		kinds = append(kinds, c.Kind)
	}
	return kinds
}

// A start or a gate queued in time for a host that is away is not given to it from the deadline on: it expires
// then, with its routine, and the bot is woken once.
func TestWhatAHostHasNotTakenExpiresAtTheDeadline(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		gate, kind string
		ttl        time.Duration
	}{
		"start": {"", hostclient.BotTurnStartKind, startTTL},
		"gate":  {"./check", hostclient.BotGateRunKind, gateTTL},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			f.exec(`UPDATE bots SET host = 'host-1'`) // pinned: its commands wait for the host, away or not
			f.exec(`UPDATE hosts SET connected = false`)
			r := f.due("test-bot", "Reminder", time.Minute, c.gate)
			f.pass()
			f.goesOut(c.kind, c.ttl, r.TooLateAfter)
			f.clock.Add(time.Minute) // the deadline itself; no pass has seen it yet
			if got := f.claims(); len(got) != 0 {
				t.Fatalf("the host was given %v at the deadline", got)
			}
			f.pass()
			f.wasExpired(r)
			turn, words := f.wake("test-bot")
			if strings.Contains(words, "may have begun") {
				t.Fatalf("the bot is told that what no host took may have begun: %s", words)
			}
			f.pushedNothingBut(0, "expired")
			f.clock.Add(time.Minute)
			f.pass()
			f.exec(`UPDATE hosts SET connected = true`)
			if got := f.claims(); !slices.Equal(got, []string{hostclient.BotTurnStartKind}) {
				t.Fatalf("back, the host was given %v, want the wake's start alone", got)
			}
			starts := f.commands(hostclient.BotTurnStartKind)
			if a := startArgs(t, starts[len(starts)-1]); a.TurnID != turn {
				t.Fatalf("it started %s, want the wake %s", a.TurnID, turn)
			}
			f.goesOut(hostclient.BotTurnStartKind, startTTL, nil)
		})
	}
}

// A run by hand goes to a host at any time, before its routine's deadline and after it.
func TestARunByHandHasNoDeadline(t *testing.T) {
	t.Parallel()
	for name, wait := range map[string]time.Duration{"before": 0, "after": 2 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			r := f.once("test-bot", "Reminder", time.Minute, "")
			f.exec(`UPDATE bot_routines SET status = 'ended', next_at = NULL, run_at = $2, too_late_after = $3 WHERE id = $1`, r.ID,
				f.clock.Now().Add(-time.Minute), f.clock.Now().Add(time.Minute))
			f.clock.Add(wait)
			if _, err := f.s.RunRoutine(f.ctx, f.ann, owner, "test-bot", r.ID); err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.goesOut(hostclient.BotTurnStartKind, startTTL, nil)
		})
	}
}

// A container turn's start goes to no host from the deadline on either.
func TestAContainersStartHasTheDeadline(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.containerBot(t)
	var slug string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT slug FROM bots`).Scan(&slug); err != nil {
		t.Fatal(err)
	}
	r := f.due(slug, "Reminder", time.Minute, "")
	f.pass()
	f.goesOut(hostclient.BotTurnStartKind, containerStartTTL, r.TooLateAfter)
	f.clock.Add(time.Minute)
	if got, err := fleet.New(f.d.Owner).Claim(f.ctx, "box-1", fleet.ClaimOptions{}, f.clock.Now()); err != nil || len(got) != 0 {
		t.Fatalf("its host was given %d commands at the deadline (%v)", len(got), err)
	}
	f.pass()
	f.wasExpired(r)
	f.wake(slug)
	f.pushedNothingBut(0, "expired")
}

// A gate that ran and failed, its answer coming past the deadline, expires the routine too, and the firing
// keeps why; one that says late that there is nothing to do is a quiet run, and wakes no one.
func TestAGatesLateAnswer(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		gate   hostclient.BotGateResult
		passes time.Duration
		why    string // in the expired firing; "" when it does not expire
		status string
	}{
		"nonzero exit":   {hostclient.BotGateResult{ExitCode: 1, Error: "gate exited 1", Stderr: "boom"}, 2 * time.Minute, "stderr: boom", "expired"},
		"timeout":        {hostclient.BotGateResult{ExitCode: -1, Error: "gate command timed out after 30s"}, 2 * time.Minute, "timed out", "expired"},
		"no verdict":     {hostclient.BotGateResult{Error: "gate's last line is not a JSON object"}, time.Minute, "not a JSON object", "expired"},
		"nothing to do":  {hostclient.BotGateResult{ValidJSON: true, Summary: "quiet"}, 2 * time.Minute, "", "gate_skipped"},
		"failed in time": {hostclient.BotGateResult{ExitCode: 1, Error: "gate exited 1"}, 30 * time.Second, "", "gate_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			r := f.due("test-bot", "Reminder", time.Minute, "./check")
			f.pass()
			gate := f.commands(hostclient.BotGateRunKind)[0].ID
			f.clock.Add(c.passes)
			f.finish(gate, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &c.gate}, "")
			var status, reason string
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, reason FROM bot_routine_firings WHERE routine_id = $1`, r.ID).Scan(&status, &reason); err != nil || status != c.status {
				t.Fatalf("firing = %s %q (%v), want %s", status, reason, err, c.status)
			}
			if c.why == "" {
				if n := f.count(`SELECT count(*) FROM bot_messages`); n != 0 {
					t.Fatalf("the bot was woken by %d messages", n)
				}
				return
			}
			f.wasExpired(r)
			if !strings.Contains(reason, c.why) {
				t.Fatalf("firing reason %q lacks %q", reason, c.why)
			}
			f.wake("test-bot")
			f.pass()
			f.startAgent("agent-1")
			f.clock.Add(time.Hour)
			f.pass()
			f.wake("test-bot")
			f.pushedNothingBut(0, "later")
		})
	}
}

// taken makes a one-time routine whose start, or with gate its gate, host-1 takes 5 seconds before the
// deadline and says it runs. Passes then see the deadline go by. It returns the command.
func (f *engineFixture) taken(gate string) (Routine, string) {
	f.t.Helper()
	f.bot(f.ann, "test-bot")
	r := f.due("test-bot", "Reminder", time.Minute, gate)
	f.pass()
	kind := hostclient.BotTurnStartKind
	if gate != "" {
		kind = hostclient.BotGateRunKind
	}
	f.clock.Add(55 * time.Second)
	if got := f.claims(); !slices.Equal(got, []string{kind}) {
		f.t.Fatalf("5 seconds before the deadline the host was given %v, want %s", got, kind)
	}
	id := f.commands(kind)[0].ID
	f.reports(id, hostclient.CommandUpdate{Status: hostclient.CommandRunning})
	for range 3 {
		f.clock.Add(5 * time.Second)
		f.pass()
	}
	return r, id
}

// reports has host-1 send u of command id to the server, and the engine follow it.
func (f *engineFixture) reports(id string, u hostclient.CommandUpdate) {
	f.t.Helper()
	u.ID = id
	if err := fleet.New(f.d.Owner).UpdateCommand(f.ctx, "host-1", u, f.clock.Now()); err != nil {
		f.t.Fatal(err)
	}
	if err := f.e.CommandUpdated(f.ctx, id); err != nil {
		f.t.Fatal(err)
	}
}

func resultOf(t *testing.T, r hostclient.CommandResult) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A run that a host took in time runs, though the host says so only after the deadline.
func TestAStartTakenInTimeRuns(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	r, id := f.taken("")
	f.reports(id, hostclient.CommandUpdate{Status: hostclient.CommandSucceeded, Result: resultOf(t, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"})})
	f.pass()
	if got, _ := f.turn(f.routineTurn(r.ID)); got.Status != TurnRunning || got.AgentID != "agent-1" {
		t.Fatalf("its run = %+v", got)
	}
	if got := f.routine(r.ID); got.Status != RoutineEnded || got.StatusReason != "fired its one time" {
		t.Fatalf("routine = %s %q", got.Status, got.StatusReason)
	}
	if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id = $1 AND status = 'fired'`, r.ID); n != 1 {
		t.Fatalf("%d fired", n)
	}
	if n, m := len(f.commands(hostclient.CancelAgentKind)), f.count(`SELECT count(*) FROM bot_messages`); n != 0 || m != 0 {
		t.Fatalf("its agent was stopped %d times, and the bot told %d messages", n, m)
	}
	f.pushedNothingBut(0, "running")
}

// A run that a host took in time and could not start is not tried again past the deadline.
func TestAStartTakenInTimeThatFailsExpires(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	r, id := f.taken("")
	f.reports(id, hostclient.CommandUpdate{Status: hostclient.CommandFailed, Error: noEnv, Result: resultOf(t, hostclient.CommandResult{NotStarted: true})})
	f.wasExpired(r)
	f.wake("test-bot")
	if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id = $1 AND reason LIKE '%' || $2`, r.ID, noEnv); n != 1 {
		t.Fatal("the firing does not say why it had not started")
	}
	f.pushedNothingBut(0, "expired")
}

// What a gate that a host took in time says after the deadline counts, as the host sent it.
func TestAGateTakenInTimeIsHeard(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		gate   hostclient.BotGateResult
		status string
		reason string
	}{
		"nothing to do": {hostclient.BotGateResult{ValidJSON: true, Summary: "quiet"}, "gate_skipped", "quiet"},
		"failed":        {hostclient.BotGateResult{ExitCode: 1, Error: "gate exited 1", Stderr: "boom"}, "expired", "stderr: boom"},
		"wakes":         {hostclient.BotGateResult{ValidJSON: true, WakeAgent: true, Summary: "1 new"}, "expired", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			r, id := f.taken("./check")
			f.reports(id, hostclient.CommandUpdate{Status: hostclient.CommandSucceeded, Result: resultOf(t, hostclient.CommandResult{Gate: &c.gate})})
			var status, reason string
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, reason FROM bot_routine_firings WHERE routine_id = $1`, r.ID).Scan(&status, &reason); err != nil ||
				status != c.status || !strings.Contains(reason, c.reason) || strings.Contains(reason, "no result") {
				t.Fatalf("firing = %s %q (%v), want %s with %q", status, reason, err, c.status, c.reason)
			}
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID); n != 0 {
				t.Fatalf("%d runs were queued", n)
			}
			if c.status == "expired" {
				f.wasExpired(r)
				f.wake("test-bot")
				f.pass()
				f.startAgent("agent-1")
			} else if n := f.count(`SELECT count(*) FROM bot_messages`); n != 0 {
				t.Fatalf("the bot was woken by %d messages", n)
			}
			f.clock.Add(time.Hour)
			f.pass()
			f.pushedNothingBut(0, "later")
		})
	}
}

// After the deadline a host that lost its connection is sent again what it had said it runs, and not a start
// it never answered for: that one may not have reached it, and would run late.
func TestALostStartIsNotSentAgainPastTheDeadline(t *testing.T) {
	t.Parallel()
	for _, answered := range []bool{true, false} {
		t.Run(fmt.Sprint("answered ", answered), func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			r := f.due("test-bot", "Reminder", time.Minute, "")
			f.pass()
			if got := f.claims(); len(got) != 1 {
				t.Fatalf("given %v", got)
			}
			if answered {
				f.reports(f.liveStart(), hostclient.CommandUpdate{Status: hostclient.CommandRunning})
			} else if got := f.claimed(true); len(got) != 1 {
				t.Fatalf("before the deadline it is sent again as any command, not %v", got)
			}
			f.clock.Add(time.Minute)
			if got := f.claimed(true); len(got) == 1 != answered {
				t.Fatalf("at the deadline it was given %v", got)
			}
			f.clock.Add(startTTL)
			f.pass()
			f.wasExpired(r)
			if _, words := f.wake("test-bot"); !strings.Contains(words, "may have begun") {
				t.Fatalf("the bot is not told that it may have begun: %s", words)
			}
		})
	}
}

// It expires all the same when the host never comes back to ask: the engine sees to it.
func TestWhatNoHostTakesExpiresByItself(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ gate, kind string }{"start": {"", hostclient.BotTurnStartKind}, "gate": {"./check", hostclient.BotGateRunKind}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			f.exec(`UPDATE bots SET host = 'host-1'`)
			f.exec(`UPDATE hosts SET connected = false`)
			r := f.due("test-bot", "Reminder", time.Minute, c.gate)
			f.pass()
			f.clock.Add(time.Minute - time.Second)
			f.pass()
			if n := f.count(`SELECT count(*) FROM commands WHERE kind = $1 AND status = 'queued'`, c.kind); n != 1 {
				t.Fatal("it expired before the deadline")
			}
			f.clock.Add(time.Second)
			f.pass()
			f.wasExpired(r)
			f.wake("test-bot")
			if n := f.count(`SELECT count(*) FROM commands WHERE kind = $1 AND status = 'expired' AND finished_at = $2`, c.kind, *r.TooLateAfter); n != 1 {
				t.Fatal("its command did not expire at the deadline")
			}
			f.pushedNothingBut(0, "expired")
		})
	}
}

// A scheduled run starts while something else has its routine locked: what fires a routine by hand locks it
// before the bot, which the start has locked by then, so waiting for it could deadlock.
func TestAScheduledStartWaitsForNoRoutineLock(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]bool{"no deadline": false, "a deadline to come": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "test-bot")
			var r Routine
			if late {
				r = f.due("test-bot", "Reminder", time.Hour, "")
			} else {
				r = f.oneTime("test-bot")
				f.clock.Add(time.Hour)
			}
			f.exec(`UPDATE hosts SET last_seen = $1, report_received_at = $1`, f.clock.Now()) // there to take it
			if _, err := f.s.FireDue(f.ctx); err != nil {
				t.Fatal(err)
			}
			id := f.routineTurn(r.ID)

			held, err := f.d.Owner.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = held.Rollback(f.ctx) }()
			if _, err := held.Exec(f.ctx, `SELECT 1 FROM bot_routines WHERE id = $1 FOR UPDATE`, r.ID); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
			defer cancel()
			if err := f.e.startTurn(ctx, f.ann, id); err != nil {
				t.Fatalf("the start waited for the routine's lock: %v", err)
			}
			if got, _ := f.turn(id); got.Status != TurnStarting {
				t.Fatalf("turn = %+v", got)
			}
			f.goesOut(hostclient.BotTurnStartKind, startTTL, r.TooLateAfter)
		})
	}
}
