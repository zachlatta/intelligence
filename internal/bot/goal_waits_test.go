package bot

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// givenGoal is a goal that chief gave scout, for something the owner asked, and has been told of nothing yet.
type givenGoal struct {
	*engineFixture
	a, b  Bot
	work  Goal
	waits string // a run that goes on
	from  time.Time
}

func newGivenGoal(t *testing.T) *givenGoal {
	t.Helper()
	f := &givenGoal{engineFixture: newEngineFixture(t)}
	f.a, f.b = f.onBot("chief", "Chief"), f.onBot("scout", "Scout")
	f.primary(f.a)
	m := f.post1("chief", owner, NewMessage{Text: "Have the attic sorted"})
	f.pass()
	f.run(m.TurnID, "agent-a")
	res, err := f.s.DelegateWithOptions(f.ctx, f.ann, "host-1", m.TurnID, "scout", "Sort the attic", DelegateOptions{AsGoal: true})
	if err != nil {
		t.Fatal(err)
	}
	f.says(m.TurnID, "Scout does it.")
	f.work = *res.Goal
	f.waits = f.launched(m, 1)
	f.from = f.clock.Now()
	return f
}

// pauses has scout pause the goal in its round, for reason, and not say what it waits for.
func (f *givenGoal) pauses(reason string) {
	f.t.Helper()
	f.pausesFor("", reason)
}

// waitsForRun has it pause until the run ends.
func (f *givenGoal) waitsForRun() {
	f.t.Helper()
	f.pausesFor("run:"+f.waits[:8], "")
}

// waitsForHours has it pause for n hours.
func (f *givenGoal) waitsForHours(n int) {
	f.t.Helper()
	f.pausesFor("time:"+f.clock.Now().Add(time.Duration(n)*time.Hour).UTC().Format(time.RFC3339), "Nothing to do for now")
}

func (f *givenGoal) pausesFor(waitsFor, reason string) {
	f.t.Helper()
	f.pass()
	round := f.queuedGoal(f.work)
	f.run(round, "agent-b")
	if _, err := f.s.HostPauseGoal(f.ctx, f.ann, "host-1", round, f.work.ID, waitsFor, reason); err != nil {
		f.t.Fatal(err)
	}
	f.says(round, "")
	f.goal(f.b, f.work.ID, GoalPaused)
}

func (f *givenGoal) resumes() {
	f.t.Helper()
	f.clock.Add(time.Minute)
	if _, err := f.s.ResumeGoal(f.ctx, f.ann, owner, "scout", f.work.ID, false); err != nil {
		f.t.Fatal(err)
	}
}

// woken counts the turns of chief since it gave the goal.
func (f *givenGoal) woken() int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM bot_turns WHERE bot_id = $1 AND created_at >= $2`, f.a.ID, f.from)
}

func (f *givenGoal) wantWoken(when string, want int) {
	f.t.Helper()
	f.clock.Add(time.Minute)
	f.pass()
	if n := f.woken(); n != want {
		f.t.Fatalf("%s: chief had %d turns, want %d", when, n, want)
	}
}

// chats has the owner write to chief, and returns the prompt of that turn, which then ends.
func (f *givenGoal) chats(text string) string {
	f.t.Helper()
	m := f.post1("chief", owner, NewMessage{Text: text})
	args := f.does(m.TurnID, "agent-a", "Yes.")
	return args.Prompt
}

const waitNote = "that they paused to wait"

// aRoutine is an active weekly routine of bot slug.
func (f *givenGoal) aRoutine(slug string) string {
	f.t.Helper()
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, slug, RoutineSpec{Name: str("Attic look"), Instructions: str("Look."), Every: str("168h")})
	if err != nil {
		f.t.Fatal(err)
	}
	return r.ID
}

func TestAPauseThatSaysWhatItWaitsForWakesNobody(t *testing.T) {
	t.Parallel()
	for name, waitsFor := range map[string]func(f *givenGoal) (option, told string){
		"a run": func(f *givenGoal) (string, string) { return "run:" + f.waits[:8], "waits for run " + f.waits },
		"a routine": func(f *givenGoal) (string, string) {
			id := f.aRoutine("scout")
			return "routine:" + id, "waits for routine " + id
		},
		"a time, with nothing else open": func(f *givenGoal) (string, string) {
			f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
			at := f.clock.Now().Add(5 * time.Hour)
			return "time:" + at.In(time.FixedZone("", 2*60*60)).Format(time.RFC3339), "waits for " + at.UTC().Format(time.RFC3339)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGivenGoal(t)
			option, told := waitsFor(f)
			f.pausesFor(option, "Its tests are at work, no blocker")
			f.wantWoken("right after", 0)
			f.clock.Add(15 * time.Minute) // past silentAfter
			f.wantWoken("a while later", 0)
			// its next turn has it, once
			has(t, "chief's next turn", f.chats("Is the kettle on?"), waitNote, "@scout", "Sort the attic", told, "Its tests are at work")
			if p := f.chats("And the lamp?"); strings.Contains(p, waitNote) {
				t.Error("told twice")
			}
			f.clock.Add(25 * time.Hour)
			want := 2
			if strings.HasPrefix(name, "a time") {
				want = 3 // it is over: TestAWaitThatIsOverAndNotResumedWakesItsGiverOnce
			}
			f.wantWoken("told, a day later", want)
		})
	}
}

// Without the option the giver is woken as ever, whatever the words are; with it, when they say more than a wait.
func TestAPauseThatMayNeedItsGiverWakesIt(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	told := func() int {
		return f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND body LIKE 'The goal you gave me%is paused, and goes on only when it is resumed%'`, f.a.ID)
	}
	run := "run " + f.waits[:8]
	for _, c := range []struct {
		option  bool
		reasons []string
	}{
		{false, []string{"", "I am stuck: the ladder is gone", "Waiting for " + run, "Waiting until 14:00Z",
			"Waiting for Chief to pick a colour until 14:00Z",
			"Waiting for Chief's go-ahead; routine 5e6f7a8b wakes me daily to look",
			"Waiting for Chief to sign off the plan; routine 5e6f7a8b resumes this goal",
			"Waiting for " + run + ". Please tell me which bike to keep.",
			"Waiting for " + run + ". Let me know if I may throw the bike away.",
			"Waiting for " + run + ". The login expired, someone has to log in.",
			"Waiting for " + run + ", which is hung",
			"Done waiting for " + run + ", all work is finished",
			"The door was open until 11:00Z today"}},
		{true, []string{"Stuck on the lock", "Which bike goes first?", "Chief must decide what to keep", "It needs a decision on the old bike",
			"Waiting for Chief to pick a colour until 14:00Z",
			"Waiting for Chief's go-ahead; routine 5e6f7a8b wakes me daily to look",
			"Waiting for Chief to sign off the plan; routine 5e6f7a8b resumes this goal",
			"Waiting for " + run + ". Please tell me which bike to keep.",
			"Waiting for " + run + ". Let me know if I may throw the bike away.",
			"Waiting for " + run + ". The login expired, someone has to log in.",
			"Waiting for " + run + ", which is hung",
			"Waiting for the owner to pay the bill",
			"I made no headway and am out of ideas; routine 5e6f7a8b tries again",
			"Chief: pick A or B"}},
	} {
		for _, reason := range c.reasons {
			f.pass()
			round, before := f.queuedGoal(f.work), told()
			f.run(round, "agent-b")
			option := ""
			if c.option {
				option = "run:" + f.waits
			}
			g, err := f.s.HostPauseGoal(f.ctx, f.ann, "host-1", round, f.work.ID, option, reason)
			if err != nil {
				t.Fatal(err)
			}
			if n := told() - before; n != 1 || !g.GiverWoken {
				t.Errorf("option %v, %q: chief is told %d times, said to be woken: %v", c.option, reason, n, g.GiverWoken)
			}
			if f.noticeKept() {
				t.Errorf("option %v, %q: a notice is kept as well", c.option, reason)
			}
			f.says(round, "")
			f.resumes()
		}
	}
	f = newGivenGoal(t)
	f.pauses("Waiting")
	f.wantWoken("with no option", 1)
}

// What is not there is refused, with what to do, and the goal goes on.
func TestAWaitForWhatIsNotThereIsRefused(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	other := f.aRoutine("chief")
	off, ended := f.aRoutine("scout"), f.aRoutine("scout")
	f.exec(`UPDATE bot_routines SET status = 'paused' WHERE id = $1`, off)
	f.exec(`UPDATE bot_routines SET status = 'ended', next_at = NULL WHERE id = $1`, ended)
	copyRun := func(id, status string) string {
		f.exec(`INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at, finished_at)
			SELECT $2, account_id, workflow_id, version, host, title, input, step, $3, created_at, updated_at, CASE WHEN $3 = 'stalled' THEN NULL ELSE updated_at END FROM workflow_runs WHERE id = $1`, f.waits, id, status)
		return id
	}
	done, failed, stalled := copyRun("7c2e5b1f-0000-4000-8000-000000000001", "succeeded"), copyRun("7c2e5b1f-0000-4000-8000-000000000002", "failed"), copyRun("7c2e5b1f-0000-4000-8000-000000000003", "stalled")
	at := func(d time.Duration) string { return "time:" + f.clock.Now().Add(d).UTC().Format(time.RFC3339) }
	f.pass()
	round := f.queuedGoal(f.work)
	f.run(round, "agent-b")
	for option, says := range map[string]string{
		"run:" + done:               "finished already: look at its result",
		"run:" + failed:             "failed already: look at its result",
		"run:" + stalled:            "has stalled",
		"run:7c2e5b1f":              "more than one run begins with",
		"run:0badcafe":              "there is no run of this account 0badcafe",
		"run:0bad":                  "is no id of a run",
		"run:":                      "is no id of a run",
		"run:%%%%%%%%":              "is no id of a run",
		"run:" + other:              "there is no run of this account",
		"routine:" + other:          "there is no routine of yours",
		"routine:" + f.waits:        "there is no routine of yours",
		"routine:" + off:            "is paused and will not wake you",
		"routine:" + ended:          "is ended and will not wake you",
		"routine:Attic look":        "is no id of a routine",
		at(-time.Minute):            "has passed",
		at(0):                       "has passed",
		at(waitsMost + time.Minute): "more than 31 days off",
		"time:14:00Z":               "is no time",
		"time:2026-03-05":           "is no time",
		"time:2099-01-02T15:04:05":  "is no time", // no zone
		"time:":                     "is no time",
		"bot:chief":                 "is not understood",
		f.waits:                     "is not understood",
		"run " + f.waits:            "is not understood",
		"Chief":                     "is not understood",
	} {
		_, err := f.s.HostPauseGoal(f.ctx, f.ann, "host-1", round, f.work.ID, option, "Waiting")
		if err == nil || !strings.Contains(err.Error(), says) || !strings.Contains(err.Error(), "The goal is not paused.") {
			t.Errorf("%s: %v, want a refusal that says %q", option, err, says)
			continue
		}
		if !strings.Contains(err.Error(), "--waits-for") {
			t.Errorf("%s: %v does not say what to do", option, err)
		}
	}
	f.goal(f.b, f.work.ID, GoalActive)
	if n := f.count(`SELECT count(*) FROM bot_goal_events WHERE goal_id = $1 AND kind = 'paused'`, f.work.ID); n != 0 {
		t.Errorf("%d pauses", n)
	}
	// the last moment allowed
	if _, err := f.s.HostPauseGoal(f.ctx, f.ann, "host-1", round, f.work.ID, at(waitsMost), ""); err != nil {
		t.Error(err)
	}
	f.wantWoken("after them all", 0)
}

func TestARunOrRoutineOfAnotherAccountIsNotThere(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	for _, option := range []string{"run:" + f.waits, "routine:" + f.aRoutine("scout")} {
		err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
			if _, err := waitsForTx(f.ctx, tx, f.ann, f.b.ID, option, f.clock.Now()); err != nil {
				return err
			}
			got, err := waitsForTx(f.ctx, tx, f.ann+1000, f.b.ID, option, f.clock.Now())
			if err == nil || got != "" {
				t.Errorf("%s of another account is taken: %q", option, got)
			}
			return nil
		})
		if err != nil {
			t.Error(err)
		}
	}
}

func TestReasonAsksMore(t *testing.T) {
	t.Parallel()
	for want, reasons := range map[bool][]string{
		true: {"I'm stuck", "Blocked by the lock", "Which one?", "Which one? Routine 5e6f7a8b looks daily", "It can't find the key", "It can’t go on", "It cannot go on", "I gave up", "No way forward",
			"Please look", "Let me know", "Tell me", "One open question", "I need help", "It needs some input from Chief", "Not stuck, but it needs an answer",
			"It needs a decision", "Chief has to pick one", "Waiting for Chief's go-ahead", "Awaiting approval of the plan", "Waiting for Chief to sign off the plan", "Waiting for Chief's sign-off", "Awaiting Chief's confirmation", "Waiting for a reply",
			"Somebody must log in", "Waiting for the owner",
			// what is not there yet is needed
			"No answer yet", "There is no decision from Chief", "No approval so far"},
		false: {"", "Waiting", "Its tests are at work", "No blocker", "This unblocks the next one", "It is not blocked", "Not stuck", "No open questions", "It needs no input", "No decision is needed",
			"Needs nothing from anyone", "The plan was approved", "At sign-off", "It wakes on failure or stall",
			"Waiting for run 1a2b3c4d and its landing; routine 5e6f7a8b resumes this goal", "See https://example.com/a?b=c", "Waiting until 14:00Z"},
	} {
		for _, r := range reasons {
			if got := reasonAsksMore(r); got != want {
				t.Errorf("%q: %v, want %v", r, got, want)
			}
		}
	}
}

// quietWait has the goal pause to wait, which wakes nobody, and go on again.
func (f *givenGoal) quietWait() {
	f.t.Helper()
	f.waitsForRun()
	f.wantWoken("while it waits", 0)
	f.resumes()
}

// noticeKept reports whether the goal keeps a wait's notice, which newer word drops.
func (f *givenGoal) noticeKept() bool {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM bot_goals WHERE id = $1 AND giver_notice_since IS NOT NULL`, f.work.ID) == 1
}

// What a goal asks goes to the owner, as a post of the bot that works on it, and wakes the giver no more than it
// ever did: an earlier wait that woke nobody changes neither.
func TestAGoalsQuestionAsksTheOwnerAndNotItsGiver(t *testing.T) {
	t.Parallel()
	for name, waited := range map[string]bool{"at once": false, "after a quiet wait": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGivenGoal(t)
			if waited {
				f.quietWait()
			}
			f.askGoalAgain(f.b, f.work, "May I throw the old bike away?")
			if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE bot_id = $1 AND goal_id = $2 AND reason = 'decision' AND status = 'posted' AND body LIKE '%old bike%'`, f.b.ID, f.work.ID); n != 1 {
				t.Errorf("the owner is asked %d times", n)
			}
			f.wantWoken("right after", 0)
			f.clock.Add(15 * time.Minute) // past silentAfter
			f.wantWoken("a while later", 0)
			f.clock.Add(25 * time.Hour)
			f.wantWoken("a day later", 0)
			if waited { // nothing is lost: the next turn hears of the wait and of the question
				has(t, "chief's next turn", f.chats("Is the kettle on?"), waitNote, "now waits for an answer")
			}
		})
	}
}

// A goal that Intelligence pauses, as it failed, stalled or is out of rounds, wakes its giver, and an earlier wait is told no more.
func TestAGoalThatIntelligencePausesWakesItsGiver(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set, fail, reason, said string
		checkpoint              bool
	}{
		"its turn failed": {`stall_count = stall_limit - 1`, "The ladder broke", "turn_failed", "The ladder broke", false},
		"no checkpoint":   {`stall_count = stall_limit - 1`, "", "stalled", "without a checkpoint", false},
		"no progress":     {`stall_count = stall_limit - 1`, "", "stalled", "without forward progress", true},
		"out of rounds":   {`round_count = max_rounds - 1`, "", "max_rounds_reached", "round budget", true},
	} {
		for when, waited := range map[string]bool{"at once": false, "after a quiet wait": true} {
			t.Run(name+" "+when, func(t *testing.T) {
				t.Parallel()
				f := newGivenGoal(t)
				if waited {
					f.quietWait()
					if !f.noticeKept() {
						t.Fatal("no notice waits")
					}
				}
				f.exec(`UPDATE bot_goals SET `+c.set+` WHERE id = $1`, f.work.ID)
				f.runGoalTurnToEnd(f.b.ID, func(turn string) {
					if !c.checkpoint {
						return
					}
					progress := c.reason == "max_rounds_reached"
					// Words that say it waits do not make this a wait.
					if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, CheckpointInput{GoalID: f.work.ID, Decision: GoalDecisionContinue,
						Progress: "Waiting for run " + f.waits[:8], MadeProgress: &progress}); err != nil {
						t.Fatal(err)
					}
				}, c.fail)
				if g := f.goal(f.b, f.work.ID, GoalPaused); g.PauseReason != c.reason {
					t.Fatalf("paused for %q", g.PauseReason)
				}
				f.wantWoken("paused", 1)
				if f.noticeKept() {
					t.Error("the old notice is kept")
				}
				p := f.does(f.queued(f.a.BackgroundThreadID), "agent-a-bg", "Noted.").Prompt
				has(t, "its prompt", p, "is paused, and goes on only when it is resumed", c.said)
				if strings.Contains(p, waitNote) {
					t.Error("the old wait is told as well")
				}
				f.clock.Add(25 * time.Hour)
				f.wantWoken("a day later", 1)
			})
		}
	}
}

// The end of a goal reaches the giver as ever, also after a pause that woke nobody.
func TestTheEndOfAGoalThatWaitedWakesItsGiver(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.waitsForRun()
	f.resumes()
	f.pass()
	round := f.queuedGoal(f.work)
	f.run(round, "agent-b")
	if _, err := f.s.HostCancelGoal(f.ctx, f.ann, "host-1", round, f.work.ID, "The attic burned down"); err != nil {
		t.Fatal(err)
	}
	f.says(round, "")
	f.wantWoken("canceled", 1)
	p := f.does(f.queued(f.a.BackgroundThreadID), "agent-a-bg", "It is off.").Prompt
	has(t, "its prompt", p, "was canceled", "burned down")
	if strings.Contains(p, waitNote) {
		t.Error("the pause is told after the end")
	}

	f = newGivenGoal(t)
	f.waitsForRun()
	f.resumes()
	f.exec(`UPDATE bot_goals SET audit_done = true WHERE id = $1`, f.work.ID)
	f.runGoalTurnToEnd(f.b.ID, func(turn string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, CheckpointInput{GoalID: f.work.ID, Decision: GoalDecisionComplete, Progress: "All sorted"}); err != nil {
			t.Fatal(err)
		}
	}, "")
	f.wantWoken("done", 1)
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND answer_to_message_id IS NOT NULL AND body LIKE '%is done%All sorted%'`, f.a.ID); n != 1 {
		t.Errorf("%d answers", n)
	}
}

// A goal the owner gave tells them that it is paused, whatever it waits for.
func TestAnOwnersGoalThatWaitsIsStillTold(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.waitsForRun()
	f.post1("scout", owner, NewMessage{Text: "/goal Wax the floor"})
	f.work = f.goal(f.b, f.count1(`SELECT id::text FROM bot_goals WHERE title = 'Wax the floor'`), GoalActive)
	f.waitsForRun()
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE bot_id = $1 AND title = 'Paused: Wax the floor'`, f.b.ID); n != 1 {
		t.Errorf("%d posts", n)
	}
}

func TestAGiverWithNoTurnForADayIsToldOnce(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.waitsForRun()
	f.clock.Add(20 * time.Hour)
	f.resumes()
	f.pausesFor("run:"+f.waits[:8], "Its tests are at work") // the day goes on from the first
	f.wantWoken("before the day is over", 0)
	f.clock.Add(4 * time.Hour)
	f.e = restarted(f.e)
	f.wantWoken("after a day", 1)
	p := f.does(f.queued(f.a.BackgroundThreadID), "agent-a-bg", "It waits.").Prompt
	has(t, "its prompt", p, "is paused", "Its tests are at work", "It waits for run "+f.waits)
	if strings.Contains(p, waitNote) {
		t.Error("told twice in one prompt")
	}
	f.clock.Add(49 * time.Hour)
	f.wantWoken("two days on", 1)
}

// A turn that starts as the day is over has the notice, and no other is woken for it; nor do two servers wake it twice.
func TestADueNoticeIsToldByOneTurn(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.waitsForRun()
	f.clock.Add(25 * time.Hour)
	has(t, "chief's turn", f.chats("Is the kettle on?"), waitNote)
	f.wantWoken("told by the owner's turn", 1)

	f = newGivenGoal(t)
	f.waitsForHours(1) // over as well as a day old
	f.clock.Add(25 * time.Hour)
	f.exec(`UPDATE hosts SET last_seen = $1, report_received_at = $1`, f.clock.Now())
	other, done := restarted(f.e), make(chan error)
	go func() { done <- other.tellGiverNotices(f.ctx) }()
	if err := errors.Join(f.e.tellGiverNotices(f.ctx), <-done); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND body LIKE 'The goal you gave me%'`, f.a.ID); n != 1 {
		t.Errorf("told %d times", n)
	}
}

// restarted is the engine of a server that knows only what the database has.
func restarted(e *Engine) *Engine {
	n := NewEngine(e.Store)
	n.Logf = e.Logf
	return n
}

// A goal that goes on again wakes nobody for a pause that is over; the next turn hears of both.
func TestAWaitThatIsOverWakesNobody(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.waitsForRun()
	f.resumes()
	f.clock.Add(25 * time.Hour)
	f.wantWoken("resumed", 0)
	has(t, "chief's next turn", f.chats("Is the kettle on?"), waitNote, "resumed since")
}

// A turn that came to nothing told nobody.
func TestANoticeInATurnThatFailedIsToldAgain(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.waitsForRun()
	m := f.post1("chief", owner, NewMessage{Text: "Is the kettle on?"})
	f.pass()
	has(t, "the first try", f.run(m.TurnID, "agent-a").Prompt, waitNote)
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "It crashed"); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collect(m.TurnID, nil)
	f.clock.Add(time.Minute)
	has(t, "the next turn", f.chats("Hello?"), waitNote)
}

// A paused giver is told when it works again, and an archived one never.
func TestAPausedOrArchivedGiverIsNotWoken(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.waitsForRun()
	f.exec(`UPDATE bots SET status = 'paused' WHERE id = $1`, f.a.ID)
	f.clock.Add(25 * time.Hour)
	f.wantWoken("paused", 0)
	if err := f.s.Delete(f.ctx, f.ann, owner, "chief"); err != nil {
		t.Fatal(err)
	}
	f.wantWoken("archived", 0)
	if _, err := f.s.Unarchive(f.ctx, f.ann, owner, f.a.ID, ""); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bots SET status = 'active' WHERE id = $1`, f.a.ID)
	f.wantWoken("back", 1)
}

// A round of a goal that another bot gave says how to pause it quietly; the owner's own goal does not.
func TestARoundSaysHowToWaitQuietly(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.pass()
	has(t, "scout's round", f.run(f.queuedGoal(f.work), "agent-b").TurnPrompt, pauseToWait)
	_, turn := BuildPrompt(PromptInput{Bot: f.b, Turn: Turn{Kind: "goal"}, Goal: &Goal{ID: f.work.ID, Title: "Wax", CreatedBy: GoalCreatedByOwner, Status: GoalActive}})
	if strings.Contains(turn, pauseToWait) {
		t.Error("the owner's goal says it")
	}
}

// wantPosts wants so many posts to the owner.
func (f *givenGoal) wantPosts(when string, want int) {
	f.t.Helper()
	if n := f.count(`SELECT count(*) FROM bot_owner_posts`); n != want {
		f.t.Fatalf("%s: %d posts to the owner, want %d", when, n, want)
	}
}

// hours has the clock pass n hours, with the engine at work.
func (f *givenGoal) hours(n int) {
	f.t.Helper()
	for range 3 * n {
		f.clock.Add(20 * time.Minute)
		f.pass()
	}
}

// hoursUntil is hours, but stops as chief has had n turns, which it must within most hours.
func (f *givenGoal) hoursUntil(n, most int) {
	f.t.Helper()
	for range 3 * most {
		f.clock.Add(20 * time.Minute)
		f.pass()
		if f.woken() >= n {
			f.wantWoken("as it is woken", n)
			return
		}
	}
	f.t.Fatalf("chief had %d turns in %d hours, want %d", f.woken(), most, n)
}

// What the owner asked does not end without a word when its goal waits, its giver hears of that beside something else, and
// the goal never goes on: once the wait is over the giver is woken for it, once, and when that comes to nothing the owner is told.
func TestAWaitThatNeverEndsIsNotTheLastWord(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ tells, fails bool }{"it tells them": {tells: true}, "it keeps quiet": {}, "it fails": {fails: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGivenGoal(t)
			f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
			f.waitsForHours(2)
			f.wantWoken("at the pause", 0)
			has(t, "chief's turn", f.chats("Is the kettle on?"), waitNote)
			f.hours(3)
			f.wantWoken("within the grace", 1)
			f.hoursUntil(2, 2)
			id := f.queued(f.a.BackgroundThreadID)
			has(t, "its prompt", f.run(id, "agent-a-bg").Prompt, "That is over, and nobody has resumed the goal")
			posts, turns := 0, 2
			switch {
			case c.tells:
				f.says(id, "The attic still waits.")
				posts = 1
			case c.fails:
				if _, err := f.s.Fail(f.ctx, f.ann, "host-1", id, "It crashed"); err != nil {
					t.Fatal(err)
				}
				posts, turns = 1, 3 // a turn that fails with word for the owner is recovered from once, as ever
			default:
				f.says(id, "")
			}
			f.hours(30)
			if n := f.woken(); n != turns {
				t.Errorf("two days on chief had %d turns, want %d", n, turns)
			}
			f.wantPosts("two days on", posts)
		})
	}
}

// kinds of wait, each with how it ends.
var waitKinds = map[string]struct {
	option func(f *givenGoal) string
	ends   func(f *givenGoal, option string)
}{
	"a run that ends": {func(f *givenGoal) string { return "run:" + f.waits }, func(f *givenGoal, _ string) {
		f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2, updated_at = $2 WHERE id = $1`, f.waits, f.clock.Now())
	}},
	"a run that stalls": {func(f *givenGoal) string { return "run:" + f.waits }, func(f *givenGoal, _ string) {
		f.exec(`UPDATE workflow_runs SET status = 'stalled', updated_at = $2 WHERE id = $1`, f.waits, f.clock.Now())
	}},
	"a routine that is paused": {func(f *givenGoal) string { return "routine:" + f.aRoutine("scout") }, func(f *givenGoal, option string) {
		if _, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "scout", option[len("routine:"):], RoutineSpec{Status: str("paused")}); err != nil {
			f.t.Fatal(err)
		}
	}},
	"a routine that is deleted": {func(f *givenGoal) string { return "routine:" + f.aRoutine("scout") }, func(f *givenGoal, option string) {
		if err := f.s.DeleteRoutine(f.ctx, f.ann, owner, "scout", option[len("routine:"):]); err != nil {
			f.t.Fatal(err)
		}
	}},
	"a time": {func(f *givenGoal) string { return "time:" + f.clock.Now().Add(72*time.Hour).UTC().Format(time.RFC3339) }, func(*givenGoal, string) {}},
}

// Whatever a goal waits for: while that holds, a giver that was told is not woken, for days; once it is over, and the goal does not
// go on within a while, it is, once, also with no request of the owner behind it.
func TestAWaitThatIsOverAndNotResumedWakesItsGiverOnce(t *testing.T) {
	t.Parallel()
	for name, k := range waitKinds {
		for _, asked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, asked by the owner %v", name, asked), func(t *testing.T) {
				t.Parallel()
				f := newGivenGoal(t)
				f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
				if !asked {
					f.exec(`UPDATE bot_goals SET asked_message_id = NULL WHERE id = $1`, f.work.ID)
				}
				option := k.option(f)
				f.pausesFor(option, "")
				has(t, "chief's turn", f.chats("Is the kettle on?"), waitNote, "goes on only when it is resumed")
				f.hours(71) // a legitimate wait of days
				if n := f.woken(); n != 1 {
					t.Fatalf("chief had %d turns while the wait holds, want 1", n)
				}
				f.clock.Add(time.Hour)
				k.ends(f, option)
				f.hours(1)
				f.wantWoken("within the grace", 1)
				f.e = restarted(f.e)
				f.hoursUntil(2, 2)
				has(t, "its prompt", f.does(f.queued(f.a.BackgroundThreadID), "agent-a-bg", "").Prompt, "That is over, and nobody has resumed the goal")
				f.hours(72)
				if n := f.woken(); n != 2 {
					t.Errorf("three days on chief had %d turns, want 2", n)
				}
			})
		}
	}
}

// A goal that goes on in the grace wakes nobody, nor does a wait that turns out to hold.
func TestAWaitThatIsOverAndResumedWakesNobody(t *testing.T) {
	t.Parallel()
	for name, k := range waitKinds {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGivenGoal(t)
			f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
			option := k.option(f)
			f.pausesFor(option, "")
			f.chats("Is the kettle on?")
			f.clock.Add(72 * time.Hour)
			k.ends(f, option)
			f.hours(1)
			f.resumes()
			f.hours(6)
			f.goal(f.b, f.work.ID, GoalActive)
			if n := f.woken(); n != 1 {
				t.Errorf("chief had %d turns, want 1", n)
			}
		})
	}
	f := newGivenGoal(t) // a stalled run that goes on again
	f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
	f.waitsForRun()
	f.chats("Is the kettle on?")
	f.exec(`UPDATE workflow_runs SET status = 'stalled', updated_at = $2 WHERE id = $1`, f.waits, f.clock.Now())
	f.hours(1)
	f.exec(`UPDATE workflow_runs SET status = 'running', updated_at = $2 WHERE id = $1`, f.waits, f.clock.Now())
	f.hours(30)
	if n := f.woken(); n != 1 {
		t.Errorf("a run that goes on again: chief had %d turns, want 1", n)
	}
}

// A one-time routine is over as it fires, but its turn, which is to resume the goal, may be long on its way.
func TestARoutineOnItsWayIsNotOver(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
	id := f.aRoutine("scout")
	f.pausesFor("routine:"+id, "")
	f.chats("Is the kettle on?")
	f.exec(`UPDATE bot_routines SET status = 'ended', next_at = NULL, updated_at = $2 WHERE id = $1`, id, f.clock.Now())
	turn := f.count1(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at, start_retry_at)
		VALUES ($1, $2, $3, 'routine', 'background', $4, 'manual', $5, $5::timestamptz + interval '20 days') RETURNING id::text`, f.ann, f.b.ID, f.b.BackgroundThreadID, id, f.clock.Now())
	f.hours(5)
	if n := f.woken(); n != 1 {
		t.Fatalf("while its turn waits chief had %d turns, want 1", n)
	}
	f.exec(`UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', finished_at = $2 WHERE id = $1`, turn, f.clock.Now())
	f.hoursUntil(2, 1)
}

// One whose giver had no other turn is woken once: after a day while the wait holds, else once it is over, never for both.
func TestAGiverThatWasNotToldIsWokenOnce(t *testing.T) {
	t.Parallel()
	for hold, says := range map[int]string{2: "That is over", 60: "It waits for"} {
		t.Run(fmt.Sprint(hold, " hours"), func(t *testing.T) {
			t.Parallel()
			f := newGivenGoal(t)
			f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
			f.waitsForHours(hold)
			quiet := min(hold+1, 23)
			f.hours(quiet)
			f.wantWoken("before that", 0)
			f.hoursUntil(1, 2)
			has(t, "its prompt", f.does(f.queued(f.a.BackgroundThreadID), "agent-a-bg", "").Prompt, says)
			f.hours(100)
			if n := f.woken(); n != 1 {
				t.Errorf("chief had %d turns, want 1", n)
			}
		})
	}
}

// A giver that is paused as the day ends hears of the wait when it is back, and not twice.
func TestAWaitThatNeverEndsWithAPausedGiver(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
	f.waitsForHours(2)
	f.exec(`UPDATE bots SET status = 'paused' WHERE id = $1`, f.a.ID)
	f.hours(50)
	if n := f.woken(); n != 0 {
		t.Fatalf("chief had %d turns while paused", n)
	}
	f.exec(`UPDATE bots SET status = 'active' WHERE id = $1`, f.a.ID)
	f.hoursUntil(1, 1)
	f.does(f.queued(f.a.BackgroundThreadID), "agent-a-bg", "")
	f.hours(30)
	if n := f.woken(); n != 1 {
		t.Errorf("chief had %d turns, want 1", n)
	}
}

// A goal paused again, by the owner or by Intelligence, is not in the wait its notice is of.
func TestAnotherPauseIsNotTheWait(t *testing.T) {
	t.Parallel()
	for name, pause := range map[string]func(f *givenGoal){
		"by the owner": func(f *givenGoal) {
			if _, err := f.s.PauseGoal(f.ctx, f.ann, owner, "scout", f.work.ID, "Hold off for now"); err != nil {
				f.t.Fatal(err)
			}
		},
		"for a review": func(f *givenGoal) { // as settleGoalTx does
			f.exec(`UPDATE bot_goals SET status = 'paused', pause_reason = 'proposal_review' WHERE id = $1`, f.work.ID)
			f.exec(`INSERT INTO bot_goal_events (account_id, goal_id, bot_id, kind, decision, reason, summary) VALUES ($1, $2, $3, 'paused', 'needs_input', 'x', 'Waiting for proposal review')`, f.ann, f.work.ID, f.b.ID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGivenGoal(t)
			f.quietWait()
			pause(f)
			f.clock.Add(25 * time.Hour)
			f.pass()
			f.pass()
			if n := f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND body LIKE 'The goal you gave me%'`, f.a.ID); n != 0 {
				t.Errorf("chief is woken %d times with the old reason", n)
			}
			has(t, "chief's next turn", f.chats("Is the kettle on?"), waitNote, "paused again for another reason")
		})
	}
	// the same pause, a second wait, is one: its own reason is told
	f := newGivenGoal(t)
	f.quietWait()
	f.pausesFor("run:"+f.waits[:8], "Its tests are at work")
	p := f.chats("Is the kettle on?")
	has(t, "chief's next turn", p, "Its tests are at work", "waits for run "+f.waits)
	if strings.Contains(p, "since") && strings.Contains(p, "resumed since") {
		t.Error("the wait it is in is told as over")
	}
}

// A chat of its bot may pause a goal that has had no round yet: no turn of the goal's is there to tell of it.
func TestAWaitOfAGoalWithNoRoundIsTold(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
	err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		at := f.clock.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		g, err := pauseGoalForTx(f.ctx, tx, f.ann, f.b.ID, f.work.ThreadID, f.work.ID, at, "", "bot:scout", f.clock.Now())
		if err != nil {
			return err
		}
		quiet, err := waitsQuietlyTx(f.ctx, tx, f.b, g, at, "", f.clock.Now())
		if err == nil && !quiet {
			t.Error("it is not quiet")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_turns SET goal_id = NULL WHERE goal_id = $1`, f.work.ID)
	f.clock.Add(4 * time.Hour)
	f.wantWoken("the wait is over", 1)
}

// A goal that ends as its notice waits, with its owner or with its bot, is not told as one that waits.
func TestAGoalThatEndsAsItsNoticeWaits(t *testing.T) {
	t.Parallel()
	for name, ends := range map[string]func(f *givenGoal) error{
		"the owner cancels it": func(f *givenGoal) error {
			_, err := f.s.CancelGoal(f.ctx, f.ann, owner, "scout", f.work.ID, "")
			return err
		},
		"its bot is archived": func(f *givenGoal) error { return f.s.Delete(f.ctx, f.ann, owner, "scout") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGivenGoal(t)
			f.exec(`DELETE FROM agent_approval_token_uses WHERE run_id = $1`, f.waits)
			f.waitsForHours(2)
			if err := ends(f); err != nil {
				t.Fatal(err)
			}
			if got := f.count1(`SELECT status FROM bot_goals WHERE id = $1`, f.work.ID); got != GoalCanceled {
				t.Fatalf("the goal is %s", got)
			}
			f.clock.Add(25 * time.Hour)
			f.pass()
			if n := f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND body LIKE '%goes on only when it is resumed%'`, f.a.ID); n != 0 {
				t.Errorf("chief is woken %d times for a wait that is no more", n)
			}
			has(t, "chief's next turn", f.chats("Is the kettle on?"), waitNote, "canceled since")
		})
	}
}
