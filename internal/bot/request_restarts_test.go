package bot

import (
	"strings"
	"testing"
	"time"
)

// These are of failed work that a bot starts again with `bot runs launch`, which names no run it is for.

// launchedBy is a new run that turn launched, as `bot runs launch` leaves it.
func (f *stepsFixture) launchedBy(turn, title, input string) string {
	f.t.Helper()
	run := f.owned("Example")
	f.titled(run, title)
	f.exec(`UPDATE workflow_runs SET input = $2 WHERE id = $1`, run, input)
	f.launches(turn, run)
	return run
}

// failsAndIsHeard has run fail and its bot be told, and gives the turn that is.
func (f *stepsFixture) failsAndIsHeard(run string) string {
	f.t.Helper()
	f.ends(run, "failed", "Broken")
	f.settled()
	return f.hearer(run)
}

// allQuiet ends every turn there is with nothing said, and looks.
func (f *stepsFixture) allQuiet() {
	f.t.Helper()
	f.clock.Add(time.Second)
	for range 3 {
		f.exec(`UPDATE bot_turns SET status = 'succeeded', host = 'host-1', finished_at = $1, settled_at = $1, outcome = 'no_change' WHERE status IN ('queued', 'starting', 'running')`, f.clock.Now())
		f.pass()
	}
}

func (f *stepsFixture) wantPushes(when string, want int) {
	f.t.Helper()
	if n := f.pushes(); n != want {
		f.t.Fatalf("%s: %d pushes, want %d: %s", when, n, want, f.str(`SELECT coalesce(string_agg(body, ' // '), '') FROM notification_events WHERE title LIKE '%of what you asked for failed%'`))
	}
}

func (f *stepsFixture) parts() string {
	f.t.Helper()
	return f.str(`SELECT coalesce(string_agg(title || ' ' || state, ', ' ORDER BY title, state), '') FROM bot_request_parts`)
}

func (f *stepsFixture) wantParts(when, want string) {
	f.t.Helper()
	if got := f.parts(); got != want {
		f.t.Fatalf("%s: %s, want %s", when, got, want)
	}
}

const longInput = "Look at the gate in the north field, find why it does not close, repair the hinge and the latch, and show that it closes ten times in a row. "

func TestFailedWorkStartedAfreshIsOnePart(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ title, was, now string }{
		"by its title":                    {"Two", longInput, "Something shorter"},
		"by its input, with no title yet": {"", longInput, longInput + "Mind the paint."},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, true)
			runs := f.asks("One", "Two", "Three")
			f.titled(runs[1], c.title)
			f.exec(`UPDATE workflow_runs SET input = $2 WHERE id = $1`, runs[1], c.was)
			h := f.failsAndIsHeard(runs[1])
			again := f.launchedBy(h, c.title, c.now)
			f.allQuiet()
			f.clock.Add(time.Hour)
			f.allQuiet()
			f.wantPushes("the new run is open", 0)
			f.titled(again, "Two, as it is called now") // a run gets its title as it goes: the link stays
			f.wantParts("started again", "One open, Three open, Two, as it is called now open")
			f.goesLive(again)
			f.settled()
			f.allQuiet()
			got := f.lines()
			if last := got[len(got)-1]; last != "Live: “Two, as it is called now”. 1 of 3 parts done, 2 still open." {
				t.Errorf("the last line: %s", last)
			}
			f.clock.Add(time.Hour)
			f.allQuiet()
			f.wantPushes("it is live", 0)
		})
	}
}

func TestTheOnlyRunStartedAfresh(t *testing.T) {
	t.Parallel()
	for name, title := range map[string]string{"the same title": "One", "another title": "One, with a longer hinge"} {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, true)
			runs := f.asks("One")
			h := f.failsAndIsHeard(runs[0])
			again := f.launchedBy(h, title, "Again, in other words")
			f.allQuiet()
			f.clock.Add(time.Hour)
			f.allQuiet()
			f.wantLines("the new run is open")
			f.wantPushes("the new run is open", 0)
			f.goesLive(again)
			f.settled()
			f.afterwards(again, "The gate is fixed.")
			f.settled()
			f.wantLines("its bot answered")
			f.requestState(f.asked, "done/run")
			f.clock.Add(time.Hour)
			f.allQuiet()
			f.wantPushes("its bot answered", 0)
		})
	}
}

// Whatever becomes of the new run, the owner hears once that nobody is at the work.
func TestFailedWorkStartedAfreshThatStopsToo(t *testing.T) {
	t.Parallel()
	for _, only := range []bool{true, false} {
		for name, c := range map[string]struct {
			title string
			stop  func(f *stepsFixture, run string)
			says  string
		}{
			"fails":                    {"One", func(f *stepsFixture, run string) { f.ends(run, "failed", "Broken") }, "Failed: “One”. "},
			"is canceled":              {"One", func(f *stepsFixture, run string) { f.cancels(run, "dropped_because", "Not now") }, "Failed, then canceled: “One”. "},
			"other work fails":         {"Sweep the path", func(f *stepsFixture, run string) { f.ends(run, "failed", "Broken") }, "“One”"},
			"other work is over":       {"Sweep the path", func(f *stepsFixture, run string) { f.ends(run, "succeeded", "") }, "Failed: “One”. "},
			"other work is called off": {"Sweep the path", func(f *stepsFixture, run string) { f.cancels(run, "dropped_because", "Not now") }, "Failed: “One”. "},
			"it is replaced, and fails": {"One", func(f *stepsFixture, run string) {
				next := f.retried(run, "One")
				f.cancels(run, "replaced_by", next)
				f.allQuiet()
				f.wantPushes("replaced", 0)
				f.ends(next, "failed", "Broken")
			}, "Failed: “One”. "},
		} {
			t.Run(name+map[bool]string{true: ", alone", false: ", of several"}[only], func(t *testing.T) {
				f := newStepsFixture(t, true)
				titles := []string{"One", "Two"}
				if only {
					titles = titles[:1]
				}
				runs := f.asks(titles...)
				next := f.launchedBy(f.failsAndIsHeard(runs[0]), c.title, "In other words")
				f.allQuiet()
				f.clock.Add(time.Hour)
				f.allQuiet()
				f.wantPushes("the new run is open", 0)
				c.stop(f, next)
				f.settled()
				for range 5 {
					f.clock.Add(5 * time.Minute)
					f.allQuiet()
				}
				// with nothing left of the request, the notice that it stopped can be the one
				if n := f.count(`SELECT count(*) FROM notification_events WHERE kind = 'bot_alert'`); n != 1 {
					t.Fatalf("%d notices, want 1", n)
				}
				if !only && c.title == "One" {
					if n := f.count(`SELECT count(*) FROM bot_request_steps WHERE push = 'sent'`); n != 1 {
						t.Errorf("one failure of one part was told by %d steps", n)
					}
				}
				if !only {
					has(t, "the notice", f.str(`SELECT body FROM notification_events WHERE kind = 'bot_alert'`), c.says, "Nobody is working on it again.")
				}
			})
		}
	}
}

// No part is taken for another: what differs is counted apart, and one new run takes up one failed one.
func TestStartingOtherWorkHidesNoFailedPart(t *testing.T) {
	t.Parallel()
	t.Run("two others", func(t *testing.T) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two")
		h := f.failsAndIsHeard(runs[0])
		// the same words as the failed one had, under names that say it is something else
		f.exec(`UPDATE workflow_runs SET input = $2 WHERE id = $1`, runs[0], longInput)
		f.launchedBy(h, "Sweep the path", longInput)
		f.launchedBy(h, "Water the lawn", longInput)
		f.allQuiet()
		f.wantParts("both are parts", "One failed, Sweep the path open, Two open, Water the lawn open")
		f.wantPushes("either may be it", 0)
	})
	t.Run("two of one name", func(t *testing.T) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two")
		h := f.failsAndIsHeard(runs[0])
		f.launchedBy(h, "One", longInput)
		f.launchedBy(h, "One", longInput)
		f.allQuiet()
		f.wantParts("one takes it up", "One open, One open, Two open")
		if n := f.count(`SELECT count(*) FROM bot_run_restarts`); n != 1 {
			t.Errorf("%d runs took up one failure", n)
		}
	})
	t.Run("two that failed", func(t *testing.T) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "One", "Two")
		f.ends(runs[1], "failed", "Broken")
		h := f.failsAndIsHeard(runs[0])
		f.launchedBy(h, "One", longInput)
		f.allQuiet()
		f.wantParts("one is left", "One failed, One open, Two open")
	})
	t.Run("another workflow", func(t *testing.T) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two")
		h := f.failsAndIsHeard(runs[0])
		next := f.launchedBy(h, "One", "Do it")
		other := f.str(`INSERT INTO workflows (account_id, name, description, version, created_at, updated_at) VALUES ($1, 'Other', '', 1, now(), now()) RETURNING id::text`, f.ann)
		f.exec(`INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at) VALUES ($1, $2, 1, '{"steps":[]}', now())`, f.ann, other)
		f.exec(`UPDATE workflow_runs SET workflow_id = $2 WHERE id = $1`, next, other)
		f.allQuiet()
		f.wantParts("it is other work", "One failed, One open, Two open")
	})
	t.Run("an input that is only like it", func(t *testing.T) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two")
		f.titled(runs[0], "")
		f.exec(`UPDATE workflow_runs SET input = $2 WHERE id = $1`, runs[0], longInput)
		h := f.failsAndIsHeard(runs[0])
		f.launchedBy(h, "", "Look at the gate in the south field, and paint it green on both sides before the rain comes on Friday.")
		f.allQuiet()
		f.wantParts("it is other work", " failed,  open, Two open")
	})
	t.Run("launched before the failure", func(t *testing.T) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "One", "Two")
		f.clock.Add(time.Minute)
		f.failsAndIsHeard(runs[0])
		f.allQuiet()
		f.wantParts("it was there before", "One failed, One open, Two open")
		f.wantPushes("it is not at the failed one", 1)
	})
	t.Run("on another host's checkout", func(t *testing.T) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two", "Three")
		f.ends(runs[1], "failed", "Broken")
		h := f.failsAndIsHeard(runs[0])
		f.exec(`UPDATE workflow_runs SET repo = '/a/' || CASE WHEN id = $1 THEN 'app' ELSE 'site' END`, runs[0])
		f.exec(`UPDATE workflow_runs SET repo = '/other/app' WHERE id = $1`, f.launchedBy(h, "One", longInput))
		f.exec(`UPDATE workflow_runs SET repo = '/other/else' WHERE id = $1`, f.launchedBy(h, "Two", longInput))
		f.allQuiet()
		f.wantParts("the same repository is the same work", "One open, Three open, Two failed, Two open")
	})
	t.Run("job after job", func(t *testing.T) { // the bot is never without a run, and none is this one's
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two")
		run := f.launchedBy(f.failsAndIsHeard(runs[0]), "Job 1", longInput)
		f.allQuiet()
		f.wantPushes("the first may be it", 0)
		f.ends(run, "succeeded", "")
		f.settled()
		f.launchedBy(f.hearer(run), "Job 2", longInput)
		f.allQuiet()
		f.wantPushes("what comes after that is not", 1)
	})
	t.Run("bots that go on talking", func(t *testing.T) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two")
		h := f.failsAndIsHeard(runs[0])
		f.exec(`UPDATE bots SET status = 'paused'`) // nobody hears more of it
		f.exec(`UPDATE bot_turns SET status = 'succeeded', host = 'host-1', finished_at = $2, settled_at = $2 WHERE id = $1`, h, f.clock.Now())
		for i := range 5 {
			f.clock.Add(2 * time.Hour)
			next := f.turnLike(h, "asked_message_id", nil)
			f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, from_turn_id, turn_id)
				SELECT account_id, bot_id, thread_id, 'user', 'bot', 'bot:x:turn:x', 'And then?', $2, $1::uuid, $3::uuid FROM bot_turns WHERE id = $1::uuid`, h, f.clock.Now(), next)
			h = next
			if i == 4 {
				f.launchedBy(h, "Some job", longInput)
			}
		}
		f.pass()
		f.wantPushes("ten hours on it is another matter", 1)
	})
	t.Run("by a turn that was not told", func(t *testing.T) {
		f := newStepsFixture(t, true)
		runs := f.asks("One", "Two")
		f.failsAndIsHeard(runs[0])
		f.launchedBy(f.turn, "Sweep the path", longInput)
		f.allQuiet()
		f.wantPushes("it knows nothing of the failure", 1)
	})
}

// Later turns of the wake may take the work up as well: a retry of it, one that it was handed to, a round of its goal.
func TestLaterTurnsOfTheWakeStartItAfresh(t *testing.T) {
	t.Parallel()
	for name, later := range map[string]func(f *stepsFixture, h string) string{
		"a retry": func(f *stepsFixture, h string) string {
			id := f.turnLike(h, `retry_of_turn_id`, h)
			f.exec(`UPDATE bot_messages SET turn_id = $2 WHERE turn_id = $1 AND role = 'user'`, h, id)
			return h // it launched before it failed; the message is the retry's now
		},
		"another bot's": func(f *stepsFixture, h string) string {
			id := f.turnLike(h, `asked_message_id`, nil)
			f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, from_turn_id, turn_id)
				SELECT account_id, bot_id, thread_id, 'user', 'bot', 'bot:x:turn:x', 'Take it', $2, $1::uuid, $3::uuid FROM bot_turns WHERE id = $1::uuid`, h, f.clock.Now(), id)
			return id
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, true)
			runs := f.asks("One", "Two")
			h := f.failsAndIsHeard(runs[0])
			f.exec(`UPDATE bot_turns SET status = 'succeeded', host = 'host-1', finished_at = $2, settled_at = $2 WHERE id = $1`, h, f.clock.Now())
			f.clock.Add(time.Second)
			again := f.launchedBy(later(f, h), "One", longInput)
			f.allQuiet()
			f.clock.Add(time.Hour)
			f.allQuiet()
			f.wantPushes("the new run is open", 0)
			if got := f.str(`SELECT run_id::text FROM bot_request_parts WHERE title = 'One'`); got != again {
				t.Errorf("the part is run %s, want %s", got, again)
			}
		})
	}
}

// turnLike is an ended turn like turn, with column set.
func (f *stepsFixture) turnLike(turn, column string, value any) string {
	f.t.Helper()
	return f.str(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, created_at, finished_at, settled_at, `+column+`)
		SELECT account_id, bot_id, thread_id, 'message', 'succeeded', 'host-1', $2, $2, $2, $3 FROM bot_turns WHERE id = $1 RETURNING id::text`, turn, f.clock.Now(), value)
}

func TestACanceledPartThatGoesOnIsNotCalledFailed(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two", "Three")
	f.cancels(runs[0], "", nil)
	f.settled()
	next := f.owned("One")
	f.titled(next, "One")
	f.exec(`UPDATE workflow_run_events SET replaced_by = $2 WHERE run_id = $1 AND kind = 'cancel'`, runs[0], next)
	f.goesLive(runs[1])
	f.settled()
	if got := strings.Join(f.lines(), " // "); got != "Live: “Two”. Canceled, started again: “One”. 1 of 3 parts done, 2 still open." {
		t.Error(got)
	}
}
