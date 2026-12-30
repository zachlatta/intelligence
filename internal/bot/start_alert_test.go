package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// allDay puts bot slug in quiet hours all day: a notice that is not urgent is dropped.
func (f *engineFixture) allDay(slug string) {
	f.t.Helper()
	f.exec(`UPDATE bots SET quiet_hours = '{"start": "00:00", "end": "23:59", "tz": "UTC"}' WHERE slug = $1`, slug)
}

// failFor has every start and gate refused for d, stepping by 2 minutes near either end of d
// (first and last 10 minutes) and by 15 minutes across long unchecked stretches in between.
func (f *engineFixture) failFor(d time.Duration) {
	f.t.Helper()
	start := f.clock.Now()
	end := start.Add(d)
	for f.clock.Now().Before(end) {
		f.refuseAll()
		now := f.clock.Now()
		step := 2 * time.Minute
		if now.Sub(start) >= 10*time.Minute && end.Sub(now) > 10*time.Minute {
			step = min(15*time.Minute, end.Sub(now)-10*time.Minute)
			if step < 2*time.Minute {
				step = 2 * time.Minute
			}
		}
		f.clock.Add(min(step, end.Sub(now)))
		f.pass()
	}
	f.refuseAll()
}

func (f *engineFixture) refuseAll() {
	f.t.Helper()
	for {
		rows, err := f.d.Owner.Query(f.ctx, `
			SELECT 'turn', start_command_id::text FROM bot_turns WHERE status = 'starting' AND start_command_id IS NOT NULL
			UNION ALL
			SELECT 'gate', gate_command_id::text FROM bot_routine_firings WHERE status = 'gating' AND gate_command_id IS NOT NULL`)
		if err != nil {
			f.t.Fatal(err)
		}
		type item struct{ Kind, ID string }
		items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[item])
		if err != nil {
			f.t.Fatal(err)
		}
		if len(items) == 0 {
			return
		}
		for _, it := range items {
			if it.Kind == "turn" {
				f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, it.ID, f.clock.Now())
				f.finish(it.ID, hostclient.CommandFailed, hostclient.CommandResult{WorkspaceID: "wks-bot", NotStarted: true}, noEnv)
			} else {
				f.finish(it.ID, hostclient.CommandFailed, nil, "not connected")
			}
		}
	}
}

// startAgent has the start under way succeed, and its turn end, so its bot is free again.
func (f *engineFixture) startAgent(agent string) {
	f.t.Helper()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: agent}, "")
	f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'done', finished_at = $1, settled_at = $1 WHERE status = 'running'`, f.clock.Now())
}

func (f *engineFixture) alerts(n int, when string) {
	f.t.Helper()
	if got := f.count(`SELECT count(*) FROM notification_events WHERE kind = 'bot_alert'`); got != n || len(f.push.msgs) != n {
		f.t.Fatalf("%s: %d alerts, %d pushes, want %d: %+v", when, got, len(f.push.msgs), n, f.push.msgs)
	}
}

// Each of what can hold a message or a one-time job up alerts the owner after 10 minutes, in quiet
// hours too, and once.
func TestWhatCannotStartFor10MinutesAlertsTheOwnerUrgently(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		slug  string
		setup func(f *engineFixture)
		off   bool // no host is connected
		says  string
	}{
		"a message's start fails": {setup: func(f *engineFixture) { f.post("chief", "Hello?"); f.pass() }, says: "open the chat"},
		"a one-time routine's start fails": {setup: func(f *engineFixture) {
			f.oneTime("chief")
			f.clock.Add(time.Hour)
			f.pass()
		}, says: "open the chat"},
		"no host is connected": {off: true, setup: func(f *engineFixture) { f.post("chief", "Hello?"); f.pass() }, says: "open the chat"},
		"a one-time routine's gate cannot run": {setup: func(f *engineFixture) {
			f.gated("chief", RoutineSpec{At: str(f.clock.Now().Add(time.Hour).Format(time.RFC3339))})
		}, says: `gate of "Gated"`},
		"no host is connected for its gate": {off: true, setup: func(f *engineFixture) {
			f.gated("chief", RoutineSpec{At: str(f.clock.Now().Add(time.Hour).Format(time.RFC3339))})
		}, says: `gate of "Gated"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			f.allDay("chief")
			if c.off {
				f.exec(`UPDATE hosts SET connected = false`)
			}
			c.setup(f)
			f.failFor(9 * time.Minute)
			f.alerts(0, "after 9 minutes")
			f.failFor(2 * time.Minute)
			f.alerts(1, "after 11 minutes")
			if b := f.push.msgs[0].Body; !strings.Contains(b, c.says) || !strings.Contains(b, "10 minutes") {
				t.Fatalf("alert = %q", b)
			}
			f.failFor(3 * time.Hour)
			f.alerts(1, "after 3 hours")
		})
	}
}

// gated makes a routine with a gate and moves to its first slot.
func (f *engineFixture) gated(slug string, sp RoutineSpec) Routine {
	f.t.Helper()
	sp.Name, sp.Instructions, sp.GateCommand = str("Gated"), str("x"), str("true")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, slug, sp)
	if err != nil {
		f.t.Fatal(err)
	}
	f.clock.Add(r.NextAt.Sub(f.clock.Now()))
	f.pass()
	return r
}

func TestAnUndeliveredStartCountsFromWhenItWasQueued(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.allDay("chief")
	f.post("chief", "Hello?")
	f.pass()
	f.clock.Add(startTTL + time.Second)
	f.pass()
	f.alerts(1, "a start no host took for 10 minutes")
}

// A turn given up on while a quiet hour drops the notice of it still alerts, once.
func TestATurnGivenUpOnInQuietHoursAlerts(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.allDay("chief")
	f.post("chief", "Pay the invoice.")
	f.pass()
	id := f.liveStart()
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
	f.finish(id, hostclient.CommandFailed, nil, "deadline exceeded")
	f.alerts(0, "at once")
	f.clock.Add(11 * time.Minute)
	f.pass()
	f.clock.Add(time.Hour)
	f.pass()
	f.alerts(1, "later")
	if f.count("SELECT count(*) FROM bot_turns t JOIN notification_events e ON e.id=coalesce(t.failure_event_id,t.start_event_id) WHERE t.start_failed") != 1 {
		t.Fatal("failed start missing its alert event")
	}
}

func TestAutomaticStartRetryKeepsOutageAlert(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{TurnFailed, TurnSucceeded} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.clock.Add(time.Now().UTC().Truncate(time.Second).Sub(f.clock.Now()))
			f.bot(f.ann, "helper")
			id := f.post("helper", "Check the list").TurnID
			f.pass()
			f.failFor(alertAfter + time.Minute)
			f.alerts(1, "outage")
			f.clock.Add(startRetryGap)
			f.pass()
			f.refuse(noEnv)
			f.clock.Add(startRetryGap)
			f.pass()
			if outcome == TurnFailed {
				cmd := f.liveStart()
				f.exec("UPDATE commands SET sent_at=$2, attempts=1 WHERE id=$1", cmd, f.clock.Now())
				f.finish(cmd, hostclient.CommandFailed, nil, "deadline exceeded")
			} else {
				f.run(id, "fresh")
				f.done(id)
			}
			f.pass()
			f.alerts(1, "after automatic retry")
			if f.count(`SELECT count(*) FROM bot_turn_audit_24h a JOIN notification_events e ON e.id=a.start_event_id
				WHERE a.turn_id=$1 AND a.status=$2 AND e.kind='bot_alert' AND a.start_alert_at=e.created_at
				AND CASE WHEN a.start_failed THEN a.failure_notice_state='sent' AND a.alert_event_id=e.id
				ELSE a.failure_notice_state IS NULL AND a.alert_event_id IS NULL END`, id, outcome) != 1 {
				t.Fatal("automatic retry lost or misattributed the outage alert")
			}
		})
	}
}

// One alert covers an outage's bots, messages and routines; a clean start ends it, and the next
// outage alerts again.
func TestDelayedStartsAlertOncePerOutage(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.bot(f.ann, "other")
	f.bot(f.ann, "third")
	f.bot(f.bob, "theirs")
	f.host(f.bob, "host-2")
	f.post("chief", "One.")
	f.oneTime("chief")
	f.pass()
	f.failFor(5 * time.Minute)
	f.post("other", "Two.")
	f.pass()
	f.failFor(2 * time.Hour)
	f.alerts(1, "one outage, two bots, three jobs")
	// a restarted server remembers
	e := NewEngine(f.s)
	e.Logf = t.Logf
	f.e = e
	f.failFor(20 * time.Minute)
	f.alerts(1, "after a restart")

	// It is over: what waited starts, none of it alerting on its way.
	for i := range 40 {
		f.clock.Add(time.Minute)
		f.pass()
		for f.count(`SELECT count(*) FROM bot_turns WHERE status = 'starting'`) > 0 {
			f.startAgent("agent-1")
		}
		if f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('queued', 'starting')`) == 0 {
			f.clock.Add(time.Duration(39-i) * time.Minute)
			break
		}
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status = 'queued'`); n != 0 {
		t.Fatalf("%d turns still wait", n)
	}
	f.alerts(1, "once it is over")

	f.post("chief", "Three.")
	f.pass()
	f.failFor(11 * time.Minute)
	f.alerts(2, "the next outage")
}

// When an outage passes, a bot its alert covered has a while to start before it is told of.
func TestABotStillStuckAfterAnOutageAlerts(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.bot(f.ann, "other")
	f.post("chief", "One.")
	f.pass()
	f.failFor(5 * time.Minute)
	mOther := f.post("other", "Two.")
	f.pass()
	f.failFor(20 * time.Minute)
	f.alerts(1, "the outage")
	f.exec(`UPDATE bot_turns SET start_retry_at = NULL WHERE bot_id = (SELECT id FROM bots WHERE slug = 'chief')`)
	f.exec(`UPDATE bot_turns SET start_retry_at = $1 WHERE bot_id = (SELECT id FROM bots WHERE slug = 'other')`, f.clock.Now().Add(5*time.Minute))
	f.pass()
	f.startAgent("agent-1")
	f.failFor(15 * time.Minute)
	f.alerts(1, "just after it")
	f.failFor(10 * time.Minute)
	f.alerts(2, "still stuck")
	wantURL := fmt.Sprintf("/bots/other?message=%d", mOther.ID)
	if f.push.msgs[1].URL != wantURL {
		t.Fatalf("alert = %+v, want URL %s", f.push.msgs[1], wantURL)
	}
}

// A bot that alone cannot start alerts once, however often the others start; another bot's own
// trouble meanwhile is another outage.
func TestABotThatAloneCannotStartAlertsOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "broken")
	f.bot(f.ann, "well")
	f.bot(f.ann, "late")
	f.exec(`UPDATE bots SET host = 'gone' WHERE slug = 'broken'`) // refused: not an enrolled host
	f.post("broken", "One.")
	for i := range 18 {
		if i%4 == 0 {
			f.post("well", "Hello.")
		}
		f.pass()
		for f.count(`SELECT count(*) FROM bot_turns WHERE status = 'starting'`) > 0 {
			f.startAgent("agent-1")
		}
		f.clock.Add(5 * time.Minute)
	}
	f.alerts(1, "one broken bot")
	f.post("late", "Two.")
	f.pass()
	f.failFor(11 * time.Minute)
	f.alerts(2, "another bot's trouble")
}

// A recurring routine through a long outage stays active, retries its gate, tells the owner once
// and says why on its page.
func TestARecurringRoutineSurvivesALongOutage(t *testing.T) {
	t.Parallel()
	for name, gate := range map[string]bool{"its gate cannot run": true, "its starts fail": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "watch")
			f.allDay("watch")
			sp := RoutineSpec{Every: str("24h"), MaxConsecutiveFailures: new(1)}
			var r Routine
			if gate {
				r = f.gated("watch", sp)
			} else {
				sp.Name, sp.Instructions = str("Daily"), str("x")
				var err error
				if r, err = f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", sp); err != nil {
					t.Fatal(err)
				}
				f.clock.Add(24 * time.Hour)
				f.pass()
			}
			step := time.Hour
			if !gate {
				step = 6 * time.Hour
			}
			for end := f.clock.Now().Add(5 * 24 * time.Hour); f.clock.Now().Before(end); {
				f.refuseAll()
				f.clock.Add(step)
				f.pass()
			}
			f.refuseAll()
			got := f.routine(r.ID)
			if got.Status != RoutineActive || got.ConsecutiveFailures != 0 || got.NextAt == nil {
				t.Fatalf("routine = %+v", got)
			}
			f.alerts(1, "in 5 days")
			if !gate {
				return
			}
			if !strings.Contains(got.StatusReason, "gate could not run") {
				t.Fatalf("reason = %q", got.StatusReason)
			}
			if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id = $1 AND status = 'gate_failed'`, r.ID); n < 100 { // 24 a day
				t.Fatalf("tries of the gate = %d", n)
			}
			// back: the lost slot runs at its next try, and the routine keeps its times
			f.clock.Add(16 * time.Minute)
			f.pass()
			gates := f.commands(hostclient.BotGateRunKind)
			f.finish(gates[len(gates)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{
				Gate: &hostclient.BotGateResult{WakeAgent: true, ValidJSON: true}}, "")
			got = f.routine(r.ID)
			if got.StatusReason != "" || got.NextAt.Sub(r.CreatedAt)%(24*time.Hour) != 0 ||
				f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID) != 1 {
				t.Fatalf("back: %+v", got)
			}
		})
	}
}

// The owner retries a start of unknown result, and then it turns out to have worked: only the
// retry's agent goes on.
func TestAReplacedStartThatWorkedAfterAllIsStopped(t *testing.T) {
	t.Parallel()
	for name, retryRuns := range map[string]bool{"the retry waits": false, "the retry runs": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			m := f.post("chief", "Pay the invoice.")
			f.pass()
			first := f.liveStart()
			f.exec(`UPDATE commands SET status = 'sent', sent_at = $2, attempts = 1 WHERE id = $1`, first, f.clock.Now())
			f.clock.Add(startTTL + time.Second)
			f.pass()
			if turn, _ := f.turn(m.TurnID); !turn.StartUncertain {
				t.Fatalf("turn = %+v", turn)
			}
			if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
				t.Fatal(err)
			}
			if retryRuns {
				f.pass()
				f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-2"}, "")
				// its result was missed: the next pass finds it
				f.exec(`UPDATE commands SET status = 'succeeded', result = '{"agentId": "agent-1"}' WHERE id = $1`, first)
				f.pass()
			} else {
				f.finish(first, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
				f.pass()
				f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-2"}, "")
			}
			f.pass()
			c := f.commands(hostclient.CancelAgentKind)
			if len(c) != 1 || !strings.Contains(string(c[0].Args), "agent-1") {
				t.Fatalf("cancels = %+v", c)
			}
			if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning || turn.AgentID != "agent-2" {
				t.Fatalf("turn = %+v", turn)
			}
		})
	}
}

// A retry that continues the same warm agent as the start it replaced must not have it stopped.
func TestAReplacedStartOnTheRetrysOwnAgentIsLeftAlone(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Hello.")
	f.pass()
	first := f.liveStart()
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, first, f.clock.Now())
	f.finish(first, hostclient.CommandExpired, nil, "")
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.exec(`UPDATE commands SET args = args || '{"reuseAgentId": "warm-1"}' WHERE id = $1`, f.liveStart())
	f.finish(first, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "warm-1"}, "")
	if c := f.commands(hostclient.CancelAgentKind); len(c) != 0 {
		t.Fatalf("cancels = %+v", c)
	}
}

// daily makes slug's gated routine, first due in a day.
func (f *engineFixture) daily(slug string) Routine {
	f.t.Helper()
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, slug, RoutineSpec{Name: str("Daily " + slug), Instructions: str("x"),
		GateCommand: str("true"), Every: str("24h")})
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// runGates has every gate under way run, and wake its agent or not, and every start succeed.
// It returns true if at least one gate or start command was finished.
func (f *engineFixture) runGates(wake bool) bool {
	f.t.Helper()
	did := false
	for f.count(`SELECT count(*) FROM bot_routine_firings WHERE status = 'gating'`) > 0 {
		var id string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT gate_command_id::text FROM bot_routine_firings WHERE status = 'gating' LIMIT 1`).Scan(&id); err != nil {
			f.t.Fatal(err)
		}
		f.finish(id, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{WakeAgent: wake, ValidJSON: true}}, "")
		did = true
	}
	for f.count(`SELECT count(*) FROM bot_turns WHERE status = 'starting'`) > 0 {
		f.startAgent("agent-1")
		did = true
	}
	return did
}

// staggered has three bots whose daily gates came due 37 minutes apart with no host connected, for
// four hours and extra: one alert.
func (f *engineFixture) staggered(extra time.Duration) (first Routine) {
	f.t.Helper()
	for i, slug := range []string{"one", "two", "three"} {
		f.bot(f.ann, slug)
		if r := f.daily(slug); i == 0 {
			first = r
		}
		f.clock.Add(37 * time.Minute)
	}
	f.clock.Add(first.NextAt.Sub(f.clock.Now()) - time.Minute)
	f.pass()
	f.exec(`UPDATE hosts SET connected = false`)
	f.failFor(4*time.Hour + extra)
	f.alerts(1, "during the outage")
	if f.count(`SELECT count(DISTINCT f.bot_id) FROM bot_routine_firings f
		JOIN notification_events e ON e.id=f.notice_event_id WHERE f.notice_kind='outage'`) == 0 {
		f.t.Fatal("no missed gate has its outage event")
	}
	return first
}

// Gates that run again one after another end the outage as a clean start does: none of the bots
// its alert covered is told of on the way, and the next outage alerts.
func TestStaggeredGatesRecoverWithoutAnotherAlert(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		extra time.Duration
		wake  bool
	}{"quiet gates": {0, false}, "quiet gates, later": {5 * time.Minute, false}, "quiet gates, later still": {10 * time.Minute, false}, "waking gates": {5 * time.Minute, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.staggered(c.extra)
			f.exec(`UPDATE hosts SET connected = true`)
			for i := range 45 {
				f.clock.Add(time.Minute)
				f.pass()
				if f.runGates(c.wake) {
					f.pass()
				}
				if f.count(`SELECT count(*) FROM bot_routines WHERE gate_failing_since IS NOT NULL`) == 0 &&
					f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('queued', 'starting')`) == 0 {
					f.clock.Add(time.Duration(44-i) * time.Minute)
					break
				}
			}
			f.alerts(1, "after the host came back")
			if n := f.count(`SELECT count(*) FROM bot_routines WHERE gate_failing_since IS NOT NULL`); n != 0 {
				t.Fatalf("%d gates still fail", n)
			}
			f.exec(`UPDATE hosts SET connected = false`)
			f.post("two", "Hello?")
			f.pass()
			f.failFor(11 * time.Minute)
			f.alerts(2, "the next outage")
		})
	}
}

// Pausing or editing the routine the alert named, or pausing its bot, ends no outage, however long
// that goes on.
func TestChangingARoutineDuringAnOutageDoesNotAlertAgain(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(f *engineFixture, r Routine) error{
		"pause": func(f *engineFixture, r Routine) error {
			_, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "one", r.ID, RoutineSpec{Status: str(RoutinePaused)})
			return err
		},
		"edit": func(f *engineFixture, r Routine) error {
			_, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "one", r.ID, RoutineSpec{Instructions: str("y")})
			return err
		},
		"delete": func(f *engineFixture, r Routine) error { return f.s.DeleteRoutine(f.ctx, f.ann, owner, "one", r.ID) },
		"pause the bot": func(f *engineFixture, _ Routine) error {
			f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'one'`)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			r := f.staggered(0)
			if err := change(f, r); err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.failFor(30 * time.Minute)
			f.alerts(1, "just after")
			for range 4 {
				f.clock.Add(15 * time.Hour)
				f.pass()
			}
			f.alerts(1, "days later, the host still off")
		})
	}
}

// A gate whose retries are over waits for its next slot, days off: once the host is back, it is not
// reported as failing still.
func TestAGateWaitingForAFarSlotDoesNotAlertAfterTheOutage(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.bot(f.ann, "weekly")
	f.exec(`UPDATE hosts SET connected = false`)
	f.post("chief", "Hello?")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "weekly", RoutineSpec{Name: str("Weekly"), Instructions: str("x"), GateCommand: str("true"), Every: str("168h")})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_routines SET next_at = $1 WHERE id = $2`, f.clock.Now().Add(time.Hour), r.ID)
	f.exec(`UPDATE bot_routines SET created_at = $1 WHERE id = $2`, f.clock.Now().Add(time.Hour-7*24*time.Hour), r.ID)
	for range 27 * 4 {
		f.clock.Add(15 * time.Minute)
		f.pass()
	}
	f.alerts(1, "the outage")
	if got := f.routine(r.ID); got.NextAt.Sub(f.clock.Now()) < 5*24*time.Hour {
		t.Fatalf("still retried: %+v", got)
	}
	f.exec(`UPDATE hosts SET connected = true`)
	f.pass()
	f.startAgent("agent-1")
	for range 8 {
		f.clock.Add(15 * time.Minute)
		f.pass()
	}
	f.alerts(1, "after it")
}

// TestGoalPausedAlertLinksToMessage verifies that tryGoalPausedAlertTx links directly to the
// goal's thread and its posted pause-notice message (?thread=<tid>&message=<id>).
func TestGoalPausedAlertLinksToMessage(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	var sideThread string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_at)
		VALUES ($1, $2, 'Goal thread', false, $3) RETURNING id::text`, f.ann, b.ID, f.clock.Now()).Scan(&sideThread); err != nil {
		t.Fatal(err)
	}
	var goalID string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, created_at, updated_at)
		VALUES ($1, $2, $3::uuid, 'Paint shed', 'Paint it', 'paused', $4, $4) RETURNING id::text`, f.ann, b.ID, sideThread, f.clock.Now()).Scan(&goalID); err != nil {
		t.Fatal(err)
	}
	var noticeMsgID int64
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body, created_at)
		VALUES ($1, $2, $3::uuid, 'bot', 'bot', 'Paused goal "Paint shed" after repeated failures.', $4) RETURNING id`, f.ann, b.ID, sideThread, f.clock.Now()).Scan(&noticeMsgID); err != nil {
		t.Fatal(err)
	}
	if err := f.e.inTx(f.ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		p, err := tryGoalPausedAlertTx(f.ctx, tx, f.ann, goalID, b.ID, sideThread, `Paused goal "Paint shed" after repeated failures.`, UrgencyNormal, now)
		return addPending(nil, p), err
	}); err != nil {
		t.Fatal(err)
	}
	wantURL := fmt.Sprintf("/bots/chief?thread=%s&message=%d", sideThread, noticeMsgID)
	var gotURL string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT url FROM notification_events WHERE kind = 'bot_alert' ORDER BY id DESC LIMIT 1`).Scan(&gotURL); err != nil || gotURL != wantURL {
		t.Fatalf("notification url = %q (err=%v), want %q", gotURL, err, wantURL)
	}
	if len(f.push.msgs) != 1 || f.push.msgs[0].URL != wantURL {
		t.Fatalf("push = %+v, want URL %s", f.push.msgs, wantURL)
	}

	// Held quiet-hours retry: even if a newer bot message is posted in the thread before quiet
	// hours end, the retried goal-paused alert still links to the goal's own pause notice.
	var heldThread string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_at)
		VALUES ($1, $2, 'Held goal thread', false, $3) RETURNING id::text`, f.ann, b.ID, f.clock.Now()).Scan(&heldThread); err != nil {
		t.Fatal(err)
	}
	heldNotice := `Paused goal "Fix fence" after repeated failures.`
	var heldGoalID string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, pause_reason, created_at, updated_at)
		VALUES ($1, $2, $3::uuid, 'Fix fence', 'Fix it', 'paused', 'stalled', $4, $4) RETURNING id::text`, f.ann, b.ID, heldThread, f.clock.Now()).Scan(&heldGoalID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(f.ctx, `INSERT INTO bot_goal_events (account_id, goal_id, bot_id, kind, summary, created_at)
		VALUES ($1, $2::uuid, $3, 'stalled', $4, $5)`, f.ann, heldGoalID, b.ID, heldNotice, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	var pauseMsgID int64
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3::uuid, 'bot', 'bot', 'goal-engine', $4, $5) RETURNING id`, f.ann, b.ID, heldThread, heldNotice, f.clock.Now()).Scan(&pauseMsgID); err != nil {
		t.Fatal(err)
	}
	// Put chief in quiet hours so the first attempt is held back.
	f.exec(`UPDATE bots SET quiet_hours = '{"start": "00:00", "end": "23:59", "tz": "UTC"}' WHERE id = $1`, b.ID)
	f.pass()
	if len(f.push.msgs) != 1 {
		t.Fatalf("expected held goal-paused alert to be suppressed during quiet hours, got %d pushes", len(f.push.msgs))
	}
	// Another bot reply arrives in the same thread while the alert is held.
	f.clock.Add(time.Minute)
	if _, err := f.d.Owner.Exec(f.ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3::uuid, 'bot', 'bot', '', 'Unrelated later reply in the thread.', $4)`, f.ann, b.ID, heldThread, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	// Quiet hours end and the held alert retry fires: it must still point at pauseMsgID.
	f.exec(`UPDATE bots SET quiet_hours = '{}' WHERE id = $1`, b.ID)
	f.pass()
	wantHeldURL := fmt.Sprintf("/bots/chief?thread=%s&message=%d", heldThread, pauseMsgID)
	var gotHeldURL string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT url FROM notification_events WHERE kind = 'bot_alert' ORDER BY id DESC LIMIT 1`).Scan(&gotHeldURL); err != nil || gotHeldURL != wantHeldURL {
		t.Fatalf("held retry notification url = %q (err=%v), want %q", gotHeldURL, err, wantHeldURL)
	}
	if len(f.push.msgs) != 2 || f.push.msgs[1].URL != wantHeldURL {
		t.Fatalf("held retry push = %+v, want URL %s", f.push.msgs, wantHeldURL)
	}
}

// twoTurns are the ways a bot's two turns, first and second, share what only one can have at a time.
var twoTurns = map[string]func(f *engineFixture) (first, second string){
	"one turn at a time": func(f *engineFixture) (string, string) {
		f.laneHosts()
		f.bot(f.ann, "chief")
		f.maxTurns("chief", 1)
		return f.twoChats()
	},
	"routines at two places, one kept for chat": func(f *engineFixture) (string, string) {
		f.laneHosts()
		f.bot(f.ann, "chief")
		f.maxTurns("chief", 2)
		return f.twoRoutines()
	},
	"routines beside a main chat that is the owner's": func(f *engineFixture) (string, string) {
		f.onBot("chief", "Chief")
		return f.twoRoutines()
	},
	"routines at two places beside a main chat that is the owner's": func(f *engineFixture) (string, string) {
		f.onBot("chief", "Chief")
		f.maxTurns("chief", 2)
		return f.twoRoutines()
	},
	"one folder, on a host that keeps no lanes": func(f *engineFixture) (string, string) {
		f.bot(f.ann, "chief")
		f.maxTurns("chief", 3)
		return f.twoChats()
	},
	"two topics of a bot that runs three turns at once": func(f *engineFixture) (string, string) {
		f.inChannels("chief", 3)
		return f.asked("chief", "First"), f.asked("chief", "Second")
	},
	"a topic beside a chat, one turn at a time": func(f *engineFixture) (string, string) {
		f.inChannels("chief", 1)
		return f.asked("chief", "First"), f.say("chief", f.thread("chief", "Side"), "One.")
	},
	"a topic beside a routine, at two places": func(f *engineFixture) (string, string) {
		f.inChannels("chief", 2)
		topic, routine := f.asked("chief", "First"), ""
		routine, _ = f.twoRoutines()
		f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now(), settled_at = now() WHERE kind = 'routine' AND id <> $1`, routine)
		return topic, routine
	},
}

func (f *engineFixture) twoChats() (first, second string) {
	f.t.Helper()
	first = f.say("chief", f.thread("chief", "Side"), "One.")
	f.clock.Add(time.Second)
	return first, f.say("chief", f.thread("chief", "More"), "Two.")
}

func (f *engineFixture) twoRoutines() (first, second string) {
	f.t.Helper()
	var runs [2]string
	for i, name := range []string{"Sweep", "Digest"} {
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str(name), Instructions: str("Go."), Every: str("240h")})
		if err != nil {
			f.t.Fatal(err)
		}
		if runs[i], err = f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID); err != nil {
			f.t.Fatal(err)
		}
		f.clock.Add(time.Second)
	}
	return runs[0], runs[1]
}

// tryOnly has the next pass try turn id and no other that waits.
func (f *engineFixture) tryOnly(id string) {
	f.t.Helper()
	f.exec(`UPDATE bot_turns SET start_retry_at = CASE WHEN id = $1 THEN $2::timestamptz ELSE $2::timestamptz + interval '1 day' END WHERE status = 'queued'`, id, f.clock.Now())
}

// Two turns that both cannot start, and cannot be tried at once, alert once, 10 minutes after the
// first failed, whichever is tried when: the try of one is no reason to forget how long the other waits.
func TestTwoTurnsThatCannotStartAlertOnTimeInEveryOrder(t *testing.T) {
	t.Parallel()
	const tries = 4 // an order is of this many tries, over and over
	for name, setup := range twoTurns {
		for order := range 1 << tries {
			t.Run(fmt.Sprintf("%s/%0*b", name, tries, order), func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				first, second := setup(f)
				f.allDay("chief")
				turns := [2]string{first, second}
				steps := []time.Duration{0, 3 * time.Minute, 6 * time.Minute, 9 * time.Minute, 10 * time.Minute}
				start := f.clock.Now()
				for n, at := range steps {
					if d := start.Add(at).Sub(f.clock.Now()); d > 0 {
						f.clock.Add(d)
					}
					f.tryOnly(turns[order>>(n%tries)&1])
					f.pass()
					f.exec(`UPDATE bot_turns SET start_retry_at = NULL WHERE status = 'queued'`)
					f.pass() // the other's time comes while this one is starting
					f.refuseAll()
					want := 0
					if at >= alertAfter {
						want = 1
					}
					f.alerts(want, fmt.Sprintf("after %s", at))
				}
			})
		}
	}
}

// Two turns with nowhere to start alert on time as well.
func TestTwoTurnsWithNoHostAlertOnTime(t *testing.T) {
	t.Parallel()
	for name, sql := range map[string]string{
		"their bot's own host is gone": `UPDATE bots SET host = 'gone'`,
		"no host is connected":         `UPDATE hosts SET connected = false`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			f.allDay("chief")
			f.exec(sql)
			f.twoChats()
			f.pass()
			f.clock.Add(alertAfter - time.Second)
			f.pass()
			f.alerts(0, "before 10 minutes")
			f.clock.Add(time.Second)
			f.pass()
			f.alerts(1, "at 10 minutes")
			f.failFor(30 * time.Minute)
			f.alerts(1, "later")
		})
	}
}

// The same with the tries the engine makes of itself, on its own tick.
func TestTwoTurnsThatCannotStartAlertOnTimeAsTheEngineRetriesThem(t *testing.T) {
	t.Parallel()
	for name, setup := range twoTurns {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			setup(f)
			f.allDay("chief")
			f.pass()
			from := f.clock.Now()
			f.refuseAll()
			end := from.Add(40 * time.Minute)
			for f.clock.Now().Before(end) {
				next := f.clock.Now().Add(Tick)
				var minRetry *time.Time
				if err := f.d.Owner.QueryRow(f.ctx, `SELECT min(start_retry_at) FROM bot_turns WHERE status = 'queued' AND start_retry_at IS NOT NULL`).Scan(&minRetry); err != nil {
					t.Fatal(err)
				}
				if minRetry != nil && minRetry.After(next) {
					target := *minRetry
					for _, mark := range []time.Time{from.Add(alertAfter - Tick), from.Add(alertAfter), from.Add(alertAfter + Tick), end} {
						if mark.After(f.clock.Now()) && mark.Before(target) {
							target = mark
						}
					}
					ticks := (target.Sub(f.clock.Now()) + Tick - 1) / Tick
					next = f.clock.Now().Add(ticks * Tick)
				}
				if next.After(end) {
					next = end
				}
				f.clock.Add(next.Sub(f.clock.Now()))
				f.pass()
				f.refuseAll()
				switch waited := f.clock.Now().Sub(from); {
				case waited < alertAfter:
					f.alerts(0, waited.String())
				case waited >= alertAfter+Tick:
					f.alerts(1, waited.String())
				}
			}
		})
	}
}

// A turn that only waits for one that works alerts nobody, however long that takes: not one that was
// never tried, nor one that failed to start before the other did start, slowly.
func TestATurnBehindOneThatWorksIsNotAlerted(t *testing.T) {
	t.Parallel()
	for name, setup := range twoTurns {
		for _, failed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/failed once %v", name, failed), func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				f.e.TurnTimeout = 24 * time.Hour // what works here works long
				waits, works := setup(f)
				f.allDay("chief")
				if failed {
					f.tryOnly(waits)
					f.pass()
					f.refuseTurn(waits)
				}
				f.tryOnly(works)
				f.pass()
				f.exec(`UPDATE bot_turns SET start_retry_at = NULL WHERE id = $1`, waits)
				for range 3 { // its agent takes a while to start
					f.clock.Add(time.Minute)
					f.pass()
				}
				if n := f.count(`SELECT count(*) FROM bot_turns WHERE start_delayed_since IS NOT NULL`); (n == 1) != failed {
					t.Fatalf("%d turns are delayed while the other starts", n)
				}
				f.run(works, "agent-works")
				for range 3 {
					f.clock.Add(20 * time.Minute)
					f.pass()
				}
				f.alerts(0, "while the other works")
				if n := f.count(`SELECT count(*) FROM bot_turns WHERE start_delayed_since IS NOT NULL`); n != 0 {
					t.Fatalf("%d turns are delayed, want none: one works, and one waits for it", n)
				}

				f.end(works, nil)
				for _, step := range []time.Duration{3 * time.Minute, 3 * time.Minute, 2 * time.Minute, time.Minute} { // from here it cannot start: its 10 minutes begin now
					f.tryOnly(waits)
					f.pass()
					f.refuseAll()
					f.clock.Add(step)
				}
				f.alerts(0, "9 minutes after its turn came")
				for range 2 {
					f.tryOnly(waits)
					f.pass()
					f.refuseAll()
					f.clock.Add(time.Minute)
				}
				f.alerts(1, "11 minutes after its turn came")
			})
		}
	}
}

// Once two turns that could not start do, one after the other, nobody is told again, and the next
// outage is a new one.
func TestTwoTurnsThatRecoverAlertNoMore(t *testing.T) {
	t.Parallel()
	for name, setup := range twoTurns {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.e.TurnTimeout = 24 * time.Hour // what works here works long
			first, second := setup(f)
			f.allDay("chief")
			turns := [2]string{first, second}
			fail := func() {
				for n, step := range []time.Duration{3 * time.Minute, 3 * time.Minute, 3 * time.Minute, 2 * time.Minute, time.Minute} {
					f.tryOnly(turns[n%2])
					f.pass()
					f.refuseAll()
					f.clock.Add(step)
				}
			}
			fail()
			f.alerts(1, "the outage")
			for i, id := range turns {
				f.tryOnly(id)
				f.pass()
				f.run(id, fmt.Sprintf("agent-%d", i))
				f.exec(`UPDATE bot_turns SET start_retry_at = NULL WHERE status = 'queued'`)
				for range 2 {
					f.clock.Add(20 * time.Minute)
					f.pass()
				}
				f.end(id, nil)
			}
			f.alerts(1, "once both ran")
			turns[0], turns[1] = f.twoChats()
			fail()
			f.alerts(2, "the next outage")
		})
	}
}
