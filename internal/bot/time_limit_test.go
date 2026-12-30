package bot

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// works has agent id go on working for d, a pass of the engine each minute.
func (f *engineFixture) works(id string, d time.Duration) {
	f.t.Helper()
	for end := f.clock.Now().Add(d); f.clock.Now().Before(end); {
		f.clock.Add(time.Minute)
		f.agent(id, "running", 1, "")
		f.pass()
	}
}

// steers are the texts steered into agent id so far.
func (f *engineFixture) steers(id string) (texts, commands []string) {
	f.t.Helper()
	for _, c := range f.commands(hostclient.SendMessageKind) {
		var a hostclient.AgentArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			f.t.Fatal(err)
		}
		if a.AgentID == id && a.Behavior == hostclient.Steer {
			texts, commands = append(texts, a.Text), append(commands, c.ID)
		}
	}
	return texts, commands
}

// alerted are the owner's bot_alert notices, oldest first, each title and body on a line.
func (f *engineFixture) alerted() []string {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT title || E'\n' || body FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert' ORDER BY id`, f.ann)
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

// A chat turn is told at 5 minutes, and once more at 8, to wrap up; at 20 its agent is stopped and the owner is told.
func TestAChatTurnIsToldToWrapUpThenStopped(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "example-bot")
	m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")

	f.works("agent-1", 4*time.Minute)
	if texts, _ := f.steers("agent-1"); len(texts) != 0 {
		t.Fatalf("steered before 5 minutes: %q", texts)
	}
	for i, c := range []struct {
		until time.Duration
		says  []string
	}{
		{2 * time.Minute, []string{"run for 5 minutes", "to end before 10 minutes"}},
		{3 * time.Minute, []string{"run for 8 minutes", "told before", "Stop now"}},
	} {
		f.works("agent-1", c.until)
		texts, ids := f.steers("agent-1")
		if len(texts) != i+1 {
			t.Fatalf("steers = %q, want %d", texts, i+1)
		}
		for _, want := range append(c.says, m.TurnID, "stopped at 20", "heat, locks, a guest who cannot get in", "owner's decision", "rules on notices, nights included, still hold", "Save what you found", "longer work", "workflow run", "reply now", "If your whole answer is already sent", "give your answer in full") {
			if !strings.Contains(texts[i], want) {
				t.Errorf("warning %d lacks %q:\n%s", i+1, want, texts[i])
			}
		}
		f.finish(ids[i], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
		if _, row := f.turn(m.TurnID); row["wrap_up_at"] == nil || row["wrap_up_command_id"] != nil {
			t.Errorf("after warning %d arrived: at %v, on its way %v", i+1, row["wrap_up_at"], row["wrap_up_command_id"])
		}
	}
	f.works("agent-1", 10*time.Minute)
	if texts, _ := f.steers("agent-1"); len(texts) != 2 {
		t.Fatalf("warned %d times, want twice", len(texts))
	}
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning || len(f.alerted()) != 0 {
		t.Fatalf("at 19 minutes: %s, alerts %q", turn.Status, f.alerted())
	}

	f.works("agent-1", 2*time.Minute)
	turn, row := f.turn(m.TurnID)
	if turn.Status != TurnFailed || turn.Error != "timed out after 20 minutes" || row["timed_out"] != true {
		t.Fatalf("past 20 minutes: %s %q, timed out %v", turn.Status, turn.Error, row["timed_out"])
	}
	if n := len(f.commands(hostclient.CancelAgentKind)); n != 1 {
		t.Errorf("its agent was stopped %d times, want once", n)
	}
	f.works("agent-1", 3*time.Minute)
	alerts := f.alerted()
	if len(alerts) != 1 || !strings.Contains(alerts[0], "stopped after 20 minutes") || !strings.Contains(alerts[0], "not answered") {
		t.Errorf("alerts = %q, want one that says it was stopped after 20 minutes and did not answer", alerts)
	}
}

// A turn that heeds the warning ends as any other: nothing is stopped, nobody is alerted.
func TestATurnThatWrapsUpEndsAsUsual(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "example-bot")
	m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
	f.works("agent-1", 6*time.Minute)
	_, ids := f.steers("agent-1")
	if len(ids) != 1 {
		t.Fatalf("steers = %d", len(ids))
	}
	// The agent goes idle as the warning is on its way: the turn waits for what it says to it.
	f.agent("agent-1", "idle", 1, "Working on it.")
	f.pass()
	f.clock.Add(steerGrace)
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning {
		t.Fatalf("ended (%s) with the warning on its way", turn.Status)
	}
	f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	f.clock.Add(steerGrace)
	f.agent("agent-1", "idle", 2, "Half the shed is tidy; the rest is handed on.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnSucceeded || !turn.Replied {
		t.Fatalf("turn = %s, replied %v", turn.Status, turn.Replied)
	}
	if a := f.alerted(); len(a) != 0 {
		t.Errorf("alerts = %q", a)
	}
}

// An agent that ended its turn just before the limit is not stopped while the end of its transcript is waited for
// (its host, an older one, never says that it is whole): what it said is posted, and an error is what it is. One that
// goes on to work is stopped.
func TestATurnThatEndedBeforeItsLimitIsNotStopped(t *testing.T) {
	t.Parallel()
	const answer = "The shed is tidy."
	for _, c := range []struct {
		name, status, says, after string
		check                     func(t *testing.T, turn Turn, timedOut any)
	}{
		{"an answer", "idle", answer, "", func(t *testing.T, turn Turn, timedOut any) {
			if turn.Status != TurnSucceeded || !turn.Replied || timedOut != false {
				t.Errorf("turn = %s %q, replied %v, timed out %v; want its answer posted", turn.Status, turn.Error, turn.Replied, timedOut)
			}
		}},
		{"an error", "error", `API Error: 529 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, "", func(t *testing.T, turn Turn, timedOut any) {
			if turn.Status != TurnFailed || !strings.Contains(turn.Error, "529") || timedOut != false {
				t.Errorf("turn = %s %q, timed out %v; want the provider's error", turn.Status, turn.Error, timedOut)
			}
		}},
		{"more work", "idle", answer, "running", func(t *testing.T, turn Turn, timedOut any) {
			if turn.Status != TurnFailed || turn.Error != "timed out after 20 minutes" || timedOut != true {
				t.Errorf("turn = %s %q, timed out %v; want it stopped at its limit", turn.Status, turn.Error, timedOut)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "example-bot")
			m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
			for i, d := range []time.Duration{6 * time.Minute, 3 * time.Minute} {
				f.works("agent-1", d)
				_, ids := f.steers("agent-1")
				if len(ids) != i+1 {
					t.Fatalf("steers = %d, want %d", len(ids), i+1)
				}
				f.finish(ids[i], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
			}
			f.works("agent-1", 10*time.Minute)

			f.clock.Add(50 * time.Second)
			now := f.clock.Now()
			f.heard("agent-1", now)
			f.entry("agent-1", 1, now, said(c.says))
			f.report("agent-1", c.status, &now)
			f.pass()
			f.clock.Add(20 * time.Second)
			f.report("agent-1", c.status, &now)
			f.pass()
			if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning {
				t.Fatalf("past the limit, with the end of its transcript awaited: %s %q", turn.Status, turn.Error)
			}
			if c.after != "" {
				f.agent("agent-1", c.after, 2, "")
			}
			f.clock.Add(15 * time.Second)
			f.pass()
			turn, row := f.turn(m.TurnID)
			c.check(t, turn, row["timed_out"])
		})
	}
}

// A warning that no host delivered is sent again, not each pass; the first and the second alike. The second is
// owed also when only the first arrived.
func TestAWarningNotDeliveredIsSentAgain(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "example-bot")
	m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
	refuse := func(n int) {
		t.Helper()
		_, ids := f.steers("agent-1")
		if len(ids) != n {
			t.Fatalf("steers = %d, want %d", len(ids), n)
		}
		f.finish(ids[n-1], hostclient.CommandFailed, nil, "the host is restarting")
		f.pass()
		if _, ids := f.steers("agent-1"); len(ids) != n {
			t.Fatalf("steers right after = %d, want %d", len(ids), n)
		}
	}
	f.works("agent-1", 5*time.Minute)
	refuse(1)
	f.works("agent-1", 2*time.Minute) // minute 7
	texts, ids := f.steers("agent-1")
	if len(ids) != 2 || strings.Contains(texts[1], "told before") {
		t.Fatalf("steers at 7 minutes = %q, want the first again", texts)
	}
	f.finish(ids[1], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	f.works("agent-1", time.Minute)
	if _, ids := f.steers("agent-1"); len(ids) != 2 {
		t.Fatalf("told again a minute after the first arrived")
	}
	f.works("agent-1", time.Minute) // minute 9
	refuse(3)
	f.works("agent-1", 2*time.Minute)
	texts, ids = f.steers("agent-1")
	if len(ids) != 4 || !strings.Contains(texts[3], "told before") {
		t.Fatalf("steers at 11 minutes = %q, want the second again", texts)
	}
	f.finish(ids[3], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	f.works("agent-1", 8*time.Minute)
	if _, ids := f.steers("agent-1"); len(ids) != 4 {
		t.Errorf("steers = %d after both arrived, want 4", len(ids))
	}
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning {
		t.Errorf("turn = %s", turn.Status)
	}
}

// A turn that could not be told in time, its agent not seen at work until then, is told once, as if for the first time.
func TestATurnFirstToldLateIsToldOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "example-bot")
	f.startChat("example-bot", "Tidy the shed.", "agent-1")
	f.clock.Add(11 * time.Minute)
	f.works("agent-1", time.Minute)
	texts, ids := f.steers("agent-1")
	if len(ids) != 1 || strings.Contains(texts[0], "told before") || strings.Contains(texts[0], "before 10 minutes") {
		t.Fatalf("steers = %q, want one that is no second", texts)
	}
	f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	f.works("agent-1", 6*time.Minute)
	if _, ids := f.steers("agent-1"); len(ids) != 1 {
		t.Errorf("steers = %d, want 1", len(ids))
	}
}

// A goal's round is told to record its checkpoint and end, as the next round goes on from it.
func TestAGoalsRoundIsToldToCheckpoint(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "example-bot")
	f.startChat("example-bot", "Tidy the shed.", "agent-1")
	f.exec(`UPDATE bot_turns SET kind = 'goal'`)
	f.works("agent-1", 6*time.Minute)
	_, ids := f.steers("agent-1")
	if len(ids) != 1 {
		t.Fatalf("steers at 6 minutes = %d, want 1", len(ids))
	}
	f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	f.works("agent-1", 3*time.Minute)
	texts, _ := f.steers("agent-1")
	if len(texts) != 2 {
		t.Fatalf("steers = %q, want two", texts)
	}
	for _, text := range texts {
		has(t, "the warning", text, "stopped at 30 minutes", "intelligence bot goal checkpoint", "end this round", "next round goes on", "a guest who cannot get in", "owner's decision")
		if strings.Contains(text, "Then reply now") {
			t.Errorf("a round is told to reply:\n%s", text)
		}
	}
}

// A routine's turn has the same limit, and the owner hears of it at the first one stopped.
func TestARoutineTurnPastItsLimitAlertsTheOwner(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "example-bot")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "example-bot", RoutineSpec{Name: str("Digest"), Instructions: str("Digest."), Every: str("12h")})
	if err != nil {
		t.Fatal(err)
	}
	id, err := f.s.RunRoutine(f.ctx, f.ann, owner, "example-bot", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bots SET quiet_hours = jsonb_build_object('start', to_char($1::timestamptz AT TIME ZONE 'UTC', 'HH24:MI'), 'end', to_char(($1::timestamptz + interval '1 hour') AT TIME ZONE 'UTC', 'HH24:MI'), 'tz', 'UTC')`, f.clock.Now())
	f.pass()
	f.run(id, "agent-r")
	f.works("agent-r", 22*time.Minute)
	if turn, _ := f.turn(id); turn.Status != TurnFailed || turn.Error != "timed out after 20 minutes" {
		t.Fatalf("turn = %s %q", turn.Status, turn.Error)
	}
	if a := f.alerted(); len(a) != 0 {
		t.Fatalf("alerted in quiet hours: %q", a)
	}
	f.works("agent-r", time.Hour)
	if a := f.alerted(); len(a) != 1 || !strings.Contains(a[0], "Digest") || !strings.Contains(a[0], "stopped after 20 minutes") {
		t.Errorf("alerts after quiet hours = %q, want one about Digest", a)
	}
}

// A bot, or one turn, with longer work gets a longer limit, and is told once, at half of it. A goal's round has 30
// minutes and a reflection 2 hours, whatever their bot's.
func TestTurnLimits(t *testing.T) {
	t.Parallel()
	usual := []int{5, 8}
	for name, c := range map[string]struct {
		set    string
		until  int // the minutes it runs at least
		why    string
		warned []int // the minutes it is told at
	}{
		"the usual":              {`SELECT 1`, 19, "timed out after 20 minutes", usual},
		"the bot's":              {`UPDATE bots SET turn_limit_minutes = 45`, 44, "timed out after 45 minutes", []int{24}},
		"just over the default":  {`UPDATE bots SET turn_limit_minutes = 22`, 21, "timed out after 22 minutes", []int{11}},
		"the default, set":       {`UPDATE bots SET turn_limit_minutes = 20`, 19, "timed out after 20 minutes", usual},
		"the shortest":           {`UPDATE bots SET turn_limit_minutes = 15`, 14, "timed out after 15 minutes", usual},
		"the turn's own":         {`UPDATE bots SET turn_limit_minutes = 15; UPDATE bot_turns SET turn_limit_minutes = 30`, 29, "timed out after 30 minutes", []int{15}},
		"a goal's round":         {`UPDATE bots SET turn_limit_minutes = 15; UPDATE bot_turns SET kind = 'goal'`, 29, "timed out after 30 minutes", usual},
		"a goal's, a longer bot": {`UPDATE bots SET turn_limit_minutes = 60; UPDATE bot_turns SET kind = 'goal'`, 29, "timed out after 30 minutes", usual},
		"a goal's, shorter":      {`UPDATE bot_turns SET kind = 'goal', turn_limit_minutes = 25`, 24, "timed out after 25 minutes", usual},
		"a goal's, longer":       {`UPDATE bot_turns SET kind = 'goal', turn_limit_minutes = 60`, 59, "timed out after 60 minutes", []int{30}},
		"a reflection":           {`UPDATE bots SET turn_limit_minutes = 15; UPDATE bot_turns SET kind = 'reflect'`, 119, "timed out after 120 minutes", nil},
		"a reflection, its own":  {`UPDATE bot_turns SET kind = 'reflect', turn_limit_minutes = 30`, 29, "timed out after 30 minutes", nil},
		"a turn in a container":  {`UPDATE bot_turns SET runtime = 'container'`, 19, "timed out after 20 minutes", usual},
		"a turn in a topic":      {`UPDATE bot_turns SET kind = 'comms'; UPDATE bot_messages SET turn_id = NULL`, 19, "timed out after 20 minutes", usual}, // a message in it would have joined it (one_request.go)
		"a routine's":            {`UPDATE bot_turns SET kind = 'routine'`, 19, "timed out after 20 minutes", usual},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "example-bot")
			m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
			for _, sql := range strings.Split(c.set, "; ") {
				f.exec(sql)
			}
			var warned []int
			step := 1 + c.until/30 // the long ones are looked at every 2 to 4 minutes
			last := c.until - c.until%step
			for minute := step; minute <= last; minute += step {
				f.clock.Add(time.Duration(step-1) * time.Minute)
				f.works("agent-1", time.Minute)
				_, ids := f.steers("agent-1")
				if len(ids) == len(warned) {
					continue
				}
				warned = append(warned, minute)
				if len(ids) != len(warned) {
					t.Fatalf("%d warnings at minute %d", len(ids), minute)
				}
				f.finish(ids[len(ids)-1], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
			}
			if !slices.Equal(warned, c.warned) {
				t.Errorf("warned at minutes %v, want %v", warned, c.warned)
			}
			if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning {
				t.Fatalf("after %d minutes: %s %q", last, turn.Status, turn.Error)
			}
			f.works("agent-1", time.Duration(c.until-last+2)*time.Minute)
			if turn, _ := f.turn(m.TurnID); turn.Status != TurnFailed || turn.Error != c.why {
				t.Errorf("then: %s %q, want %q", turn.Status, turn.Error, c.why)
			}
		})
	}
}

// A turn given longer after its first warning is told again at half its new limit.
func TestATurnGivenLongerIsToldAtHalfOfIt(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "example-bot")
	m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
	f.works("agent-1", 6*time.Minute)
	_, ids := f.steers("agent-1")
	if len(ids) != 1 {
		t.Fatalf("steers = %d, want 1", len(ids))
	}
	f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	if _, err := f.s.LimitTurn(f.ctx, f.ann, owner, "example-bot", m.TurnID, 60); err != nil {
		t.Fatal(err)
	}
	f.works("agent-1", 23*time.Minute)
	if _, ids := f.steers("agent-1"); len(ids) != 1 {
		t.Fatalf("steers at 29 minutes = %d, want 1", len(ids))
	}
	f.works("agent-1", 2*time.Minute)
	if _, ids := f.steers("agent-1"); len(ids) != 2 {
		t.Fatalf("steers at 31 minutes = %d, want 2", len(ids))
	}
}

// The owner sets a bot's limit in its settings and a turn's own while it is unfinished; 0 takes it back.
func TestSettingTurnLimits(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "example-bot")
	if b.TurnLimitMinutes != 0 {
		t.Fatalf("a new bot's limit = %d, want 0 (the default)", b.TurnLimitMinutes)
	}
	for _, n := range []int{-1, 14, 241} {
		_, err := f.s.Update(f.ctx, f.ann, owner, "example-bot", Patch{TurnLimitMinutes: &n})
		wantStatus(t, err, 400)
	}
	for _, n := range []int{15, 240, 0} {
		if b, err := f.s.Update(f.ctx, f.ann, owner, "example-bot", Patch{TurnLimitMinutes: &n}); err != nil || b.TurnLimitMinutes != n {
			t.Errorf("limit %d = %d (%v)", n, b.TurnLimitMinutes, err)
		}
	}
	m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
	for _, n := range []int{-1, 14, 241} {
		_, err := f.s.LimitTurn(f.ctx, f.ann, owner, "example-bot", m.TurnID, n)
		wantStatus(t, err, 400)
	}
	for _, n := range []int{60, 0} {
		if turn, err := f.s.LimitTurn(f.ctx, f.ann, owner, "example-bot", m.TurnID, n); err != nil || turn.LimitMinutes != n {
			t.Errorf("turn limit %d = %d (%v)", n, turn.LimitMinutes, err)
		}
	}
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "example-bot", m.TurnID); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.LimitTurn(f.ctx, f.ann, owner, "example-bot", m.TurnID, 60)
	wantStatus(t, err, 409)
}

// Stopping the turn that pauses its routine tells the owner once, of the pause.
func TestATimeoutThatPausesItsRoutineAlertsOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "example-bot")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "example-bot", RoutineSpec{Name: str("Digest"), Instructions: str("Digest."), Every: str("12h"), MaxConsecutiveFailures: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	id, err := f.s.RunRoutine(f.ctx, f.ann, owner, "example-bot", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.run(id, "agent-r")
	f.works("agent-r", 30*time.Minute)
	if n := f.count(`SELECT count(*) FROM notification_events`); n != 1 {
		t.Errorf("%d notices, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE kind = 'bot_routine_paused'`); n != 1 {
		t.Errorf("%d pause notices, want 1", n)
	}
}

// A turn that answered and then worked on past its limit is told of as stopped, not as unanswered.
func TestAnAnsweredTurnThatIsStoppedIsNotCalledUnanswered(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "example-bot")
	m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Tidied."); err != nil {
		t.Fatal(err)
	}
	f.works("agent-1", 25*time.Minute)
	a := f.alerted()
	if len(a) != 1 || !strings.Contains(a[0], "stopped after 20 minutes") || strings.Contains(a[0], "not answered") {
		t.Errorf("alerts = %q, want one that says only that it was stopped", a)
	}
}

// Having posted, notified or kept quiet, a turn that works on still holds up the messages behind it: it is
// told to wrap up like any other.
func TestATurnThatWorksOnAfterItAnsweredIsWarned(t *testing.T) {
	t.Parallel()
	for outcome, act := range map[string]func(f *engineFixture, turn string) error{
		"replied": func(f *engineFixture, turn string) error {
			_, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, "Tidied.")
			return err
		},
		"notified": func(f *engineFixture, turn string) error {
			_, err := f.s.Notify(f.ctx, f.ann, "host-1", turn, Notice{Title: "Shed", Body: "The door is stuck."})
			return err
		},
		"no_change": func(f *engineFixture, turn string) error {
			_, err := f.s.Quiet(f.ctx, f.ann, "host-1", turn, "")
			return err
		},
	} {
		for _, kind := range []string{"message", "routine", "comms"} {
			t.Run(outcome+"/"+kind, func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				f.bot(f.ann, "example-bot")
				m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
				if err := act(f, m.TurnID); err != nil {
					t.Fatal(err)
				}
				f.exec(`UPDATE bot_turns SET kind = $1`, kind)
				if turn, _ := f.turn(m.TurnID); turn.Outcome != outcome {
					t.Fatalf("outcome = %q, want %q", turn.Outcome, outcome)
				}
				f.works("agent-1", 4*time.Minute)
				if texts, _ := f.steers("agent-1"); len(texts) != 0 {
					t.Fatalf("warned before 5 minutes")
				}
				f.works("agent-1", 2*time.Minute)
				texts, ids := f.steers("agent-1")
				if len(ids) != 1 || !strings.Contains(texts[0], "If your whole answer is already sent") {
					t.Fatalf("warnings = %q, want one", texts)
				}
				f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
				f.works("agent-1", 3*time.Minute)
				if _, ids = f.steers("agent-1"); len(ids) != 2 {
					t.Fatalf("warned %d times by 9 minutes, want twice", len(ids))
				}
				f.finish(ids[1], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
				f.works("agent-1", 9*time.Minute)
				if _, ids := f.steers("agent-1"); len(ids) != 2 {
					t.Errorf("warned %d times, want twice", len(ids))
				}
			})
		}
	}
}

// Every notify policy but none delivers one alert of a turn that was stopped, at normal urgency; quiet
// hours hold it until they end, under urgent_only too.
func TestTheStoppedAlertUnderEachNotifyPolicy(t *testing.T) {
	t.Parallel()
	for policy, want := range map[string]int{NotifyAll: 1, NotifyImportant: 1, NotifyUrgentOnly: 1, NotifyNone: 0} {
		for _, quiet := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/quiet %v", policy, quiet), func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				f.bot(f.ann, "example-bot")
				f.exec(`UPDATE bots SET notify_policy = $1`, policy)
				if quiet {
					f.quietFor(time.Hour)
				}
				m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
				f.works("agent-1", 22*time.Minute)
				if turn, _ := f.turn(m.TurnID); !turn.TimedOut {
					t.Fatalf("turn = %+v, want it stopped", turn)
				}
				if quiet {
					f.works("agent-1", 30*time.Minute)
					if a := f.alerted(); len(a) != 0 {
						t.Fatalf("alerted in quiet hours: %q", a)
					}
				}
				f.works("agent-1", time.Hour)
				if a := f.alerted(); len(a) != want {
					t.Errorf("alerts = %q, want %d", a, want)
				}
				if n := f.count(`SELECT count(*) FROM notification_events WHERE urgency <> 'normal' OR alert_level <> ''`); n != 0 {
					t.Errorf("%d alerts would sound an alarm, want none", n)
				}
			})
		}
	}
}

// A timeout that pauses its routine is told once whatever holds the pause's own notice back: the policy
// urgent_only, or a notice the turn sent before. A decision of the bot's own that was sent back for its missing kind
// told the owner nothing, and holds back nothing: neither the alert nor, where that goes out instead, the pause's notice.
func TestATimeoutThatPausesItsRoutineIsAlwaysTold(t *testing.T) {
	t.Parallel()
	const (
		silent         = iota // it asks nothing
		asked                 // it asks, with a kind
		sentBack              // it asks without one, and leaves it at that
		sentBackThenOn        // it asks without one, and then again as it is
	)
	stopped, paused := []string{"stopped after 20 minutes", "paused"}, []string{"Digest", "paused itself"}
	for name, c := range map[string]struct {
		policy string
		asks   int
		want   int
		kind   string
		says   []string
	}{
		"urgent_only":                          {NotifyUrgentOnly, silent, 1, "bot_alert", stopped},
		"important, after a notice of its own": {NotifyImportant, asked, 1, "bot_alert", stopped},
		"none":                                 {NotifyNone, silent, 0, "", nil},
		"urgent_only, a notice sent back":      {NotifyUrgentOnly, sentBack, 1, "bot_alert", stopped},
		"important, a notice sent back":        {NotifyImportant, sentBack, 1, "bot_routine_paused", paused},
		"important, sent back, then sent":      {NotifyImportant, sentBackThenOn, 1, "bot_alert", stopped},
	} {
		for _, quiet := range []bool{false, true} {
			for _, main := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/quiet %v/owner's main chat %v", name, quiet, main), func(t *testing.T) {
					t.Parallel()
					f := newEngineFixture(t)
					f.bot(f.ann, "example-bot")
					f.ownerMain("example-bot", main)
					f.exec(`UPDATE bots SET notify_policy = $1`, c.policy)
					r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "example-bot", RoutineSpec{Name: str("Digest"), Instructions: str("Digest."), Every: str("12h"), MaxConsecutiveFailures: new(1)})
					if err != nil {
						t.Fatal(err)
					}
					id, err := f.s.RunRoutine(f.ctx, f.ann, owner, "example-bot", r.ID)
					if err != nil {
						t.Fatal(err)
					}
					f.pass()
					f.run(id, "agent-r")
					ask := Notice{Title: "Started", Body: "On it.", Reason: ReasonDecision}
					if c.asks == asked {
						ask.Kind = "cannot_be_undone"
					}
					if c.asks == sentBack || c.asks == sentBackThenOn {
						_, err := f.tryNotify(id, ask)
						wantStatus(t, err, 422)
						if n := f.count(`SELECT count(*) FROM notification_events`); n != 0 {
							t.Fatalf("%d notices of what was sent back", n)
						}
					}
					if c.asks == asked || c.asks == sentBackThenOn {
						if n, err := f.tryNotify(id, ask); err != nil || !n.Notified {
							t.Fatalf("notified = %+v, %v", n, err)
						}
					}
					if quiet {
						f.quietFor(time.Hour)
					}
					before := f.count(`SELECT count(*) FROM notification_events`)
					f.works("agent-r", 50*time.Minute)
					if quiet && f.count(`SELECT count(*) FROM notification_events`) != before {
						t.Fatal("alerted in quiet hours")
					}
					f.works("agent-r", time.Hour)
					if n := f.count(`SELECT count(*) FROM notification_events`) - before; n != c.want {
						t.Fatalf("%d alerts, want %d", n, c.want)
					}
					if c.want == 1 {
						var alert string
						if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce((SELECT title || E'\n' || body FROM notification_events
							WHERE account_id = $1 AND kind = $2 ORDER BY id DESC LIMIT 1), '')`, f.ann, c.kind).Scan(&alert); err != nil {
							t.Fatal(err)
						}
						if alert == "" {
							t.Fatalf("no %s notice for the owner", c.kind)
						}
						has(t, "the alert", alert, c.says...)
					}
				})
			}
		}
	}
}

// quietFor has every bot's quiet hours run from now for d.
func (f *engineFixture) quietFor(d time.Duration) {
	f.t.Helper()
	now := f.clock.Now().UTC()
	f.exec(`UPDATE bots SET quiet_hours = jsonb_build_object('start', $1::text, 'end', $2::text, 'tz', 'UTC')`, now.Format("15:04"), now.Add(d).Format("15:04"))
}

// A retry, by itself after a provider's error or by the owner, may run as long as the turn it retries.
func TestARetryKeepsTheTurnsOwnLimit(t *testing.T) {
	t.Parallel()
	for name, retry := range map[string]func(f *engineFixture, turn string) error{
		"provider error": func(f *engineFixture, turn string) error {
			f.agent("agent-1", "idle", 1, `API Error: 529 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
			f.pass()
			f.clock.Add(2 * time.Second)
			f.pass()
			return nil
		},
		"the owner's": func(f *engineFixture, turn string) error {
			if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "crashed"); err != nil {
				return err
			}
			_, err := f.s.RetryTurn(f.ctx, f.ann, owner, "example-bot", turn)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "example-bot")
			m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
			if _, err := f.s.LimitTurn(f.ctx, f.ann, owner, "example-bot", m.TurnID, 60); err != nil {
				t.Fatal(err)
			}
			if err := retry(f, m.TurnID); err != nil {
				t.Fatal(err)
			}
			if n := f.count(`SELECT coalesce(max(turn_limit_minutes), 0) FROM bot_turns WHERE retry_of_turn_id = $1`, m.TurnID); n != 60 {
				t.Errorf("the retry's limit = %d, want 60", n)
			}
		})
	}
}

// The limit counts as it is when the turn is ended, not as it was when the pass read the turn: one given
// longer in between goes on, and one whose limit passed in between is told of as stopped at it.
func TestALimitThatMovesDuringAPass(t *testing.T) {
	t.Parallel()
	read := func(f *engineFixture, turn string) running {
		t.Helper()
		list, err := runningTurns(f.ctx, f.d.Owner, turn)
		if err != nil || len(list) != 1 {
			t.Fatalf("running turns = %d (%v), want 1", len(list), err)
		}
		return list[0]
	}
	t.Run("longer", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "example-bot")
		m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
		f.works("agent-1", 19*time.Minute)
		f.clock.Add(2 * time.Minute)
		x := read(f, m.TurnID)
		if _, err := f.s.LimitTurn(f.ctx, f.ann, owner, "example-bot", m.TurnID, 60); err != nil {
			t.Fatal(err)
		}
		if err := f.e.reconcileOne(f.ctx, x, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning {
			t.Errorf("turn = %s %q, want it to go on", turn.Status, turn.Error)
		}
	})
	t.Run("passed", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "example-bot")
		m, _ := f.startChat("example-bot", "Tidy the shed.", "agent-1")
		f.works("agent-1", 19*time.Minute)
		f.agent("agent-1", "closed", 1, "")
		x, before := read(f, m.TurnID), f.clock.Now()
		f.clock.Add(2 * time.Minute)
		if err := f.e.reconcileOne(f.ctx, x, before); err != nil {
			t.Fatal(err)
		}
		if turn, _ := f.turn(m.TurnID); !turn.TimedOut || turn.Error != "timed out after 20 minutes" {
			t.Errorf("turn = %s %q, timed out %v, want it stopped at its limit", turn.Status, turn.Error, turn.TimedOut)
		}
	})
}
