package bot

import (
	"testing"
	"time"
)

// stepsOf runs what two parts of a request can come to, a day long, and is what the chat and the phone had of it.
// settled is what a bot made of the request after the first two had ended and before the other two did.
func stepsOf(t *testing.T, settle func(f *stepsFixture)) (f *stepsFixture, lines []string, pushes int) {
	t.Helper()
	f = newStepsFixture(t, true)
	f.onBot("keeper", "Keeper")
	runs := f.asks("Live before", "Failed before", "Live after", "Failed after")
	f.goesLive(runs[0])
	f.ends(runs[1], "failed", "Blocked")
	f.exec(`UPDATE bot_turns SET status='succeeded',outcome='no_change',finished_at=$1,settled_at=$1,collected_at=$1`, f.clock.Now())
	settle(f)
	before := f.phones()
	f.clock.Add(runWakeMost)
	f.pass()
	f.pass()
	f.goesLive(runs[2])
	f.ends(runs[3], "failed", "Blocked again")
	for range 8 { // whoever is told of it keeps quiet
		f.clock.Add(silentAfter)
		f.exec(`UPDATE bot_turns SET status='succeeded',outcome='no_change',host='host-1',finished_at=$1,settled_at=$1,collected_at=$1 WHERE status IN ('queued','starting','running')`, f.clock.Now())
		f.pass()
	}
	f.clock.Add(24 * time.Hour)
	f.pass()
	return f, f.lines(), f.phones() - before
}

// The chat has no line, and the phone no notice, of the parts of a request that a bot settled: not of those from
// before, nor of those since. The same runs of any other request have both.
func TestRequestSettledHasNoSteps(t *testing.T) {
	t.Parallel()
	t.Run("nobody settled it", func(t *testing.T) {
		t.Parallel()
		f, lines, pushes := stepsOf(t, func(*stepsFixture) {})
		if len(lines) == 0 || pushes == 0 {
			t.Fatalf("%d lines and %d notices: these runs would show nothing", len(lines), pushes)
		}
		if f.count(`SELECT count(*) FROM bot_request_steps WHERE kind='failed'`) != 2 {
			t.Fatal("the failed parts were not told")
		}
	})
	for name, settle := range map[string]func(f *stepsFixture){
		"opened again": func(f *stepsFixture) { f.opensAgain(f.asked, "keeper") },
		"linked": func(f *stepsFixture) {
			f.exec(`UPDATE bot_requests SET state='done',historical=true,ended_at=$2,ended_by_kind='answer',ended_by_id=asked_message_id::text,
 settled_at=$2,settled_by_turn_id=gen_random_uuid(),settled_why='Answered' WHERE asked_message_id=$1`, f.asked, f.clock.Now())
		},
		"done": func(f *stepsFixture) {
			f.exec(`UPDATE bot_requests SET state='done',historical=true,ended_at=$2,ended_by_kind='bot',ended_by_id='x',why='Small talk',
 settled_at=$2,settled_by_turn_id=gen_random_uuid(),settled_why='Small talk' WHERE asked_message_id=$1`, f.asked, f.clock.Now())
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, lines, pushes := stepsOf(t, settle)
			if len(lines) != 0 || pushes != 0 {
				t.Errorf("%d notices, and lines %q", pushes, lines)
			}
			if n := f.count(`SELECT count(*) FROM bot_request_steps`); n != 0 {
				t.Errorf("%d steps recorded as told", n)
			}
			if n := f.count(`SELECT count(*) FROM bot_requests WHERE alerted_at IS NOT NULL OR alert_suppressed_at IS NOT NULL`); n != 0 {
				t.Error("the request has an alert")
			}
			if n := f.count(`SELECT count(*) FROM bot_messages WHERE author=$1`, stepsAuthor); n != 0 {
				t.Errorf("%d lines for a prompt to repeat", n)
			}
		})
	}
}

// A step that was told of a request before it was settled, with its notice still due, sends none after.
func TestRequestSettledDropsDueNotice(t *testing.T) {
	t.Parallel()
	f := newStepsFixture(t, true)
	runs := f.asks("One", "Two")
	f.ends(runs[0], "failed", "Blocked")
	f.settled()
	if got := f.str(`SELECT push FROM bot_request_steps`); got != "due" {
		t.Fatalf("push %s", got)
	}
	f.onBot("keeper", "Keeper")
	f.opensAgain(f.asked, "keeper")
	lines, told := f.lines(), f.phones()
	f.exec(`UPDATE bot_turns SET status='succeeded',outcome='no_change',host='host-1',finished_at=$1,settled_at=$1,collected_at=$1`, f.clock.Now())
	f.passesAfter(3 * silentAfter)
	if got := f.str(`SELECT push FROM bot_request_steps`); got != "dropped" || f.phones() != told {
		t.Fatalf("push %s, %d notices", got, f.phones())
	}
	f.wantLines("settled", lines...)
}

// One turn can carry two requests, and its runs are parts of one of them. Settling the other takes none of
// them away: the chat has every line that it would have had.
func TestRequestSettledLeavesPartsToOthers(t *testing.T) {
	t.Parallel()
	var want []string
	for _, opened := range []bool{false, true} {
		f := newStepsFixture(t, true)
		f.onBot("keeper", "Keeper")
		runs := f.asks("One", "Two")
		other := int64(f.count(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,turn_id,body,created_at)
 SELECT account_id,bot_id,thread_id,'user','owner',turn_id,'And the hinge',created_at FROM bot_messages WHERE id=$1 RETURNING id`, f.asked))
		// The turn names one of the two, whose parts its runs are while that one is open.
		f.exec(`UPDATE bot_turns SET asked_message_id=$2 WHERE id=$1`, f.turn, other)
		f.exec(`UPDATE bot_requests SET state='unknown',historical=true WHERE asked_message_id=$1`, other)
		if opened {
			f.opensAgain(other, "keeper")
		}
		f.goesLive(runs[0])
		f.settled()
		f.settled()
		if !opened {
			if want = f.lines(); len(want) != 1 {
				t.Fatalf("lines %q", want)
			}
		}
		f.wantLines("opened", want...)
	}
}
