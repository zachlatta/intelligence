package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// decide has turn decide on request id as its bot's agent does.
func (f *engineFixture) decide(turn string, id int64, op, why string) error {
	f.t.Helper()
	_, err := f.settle(turn, RequestDecision{ID: id, Op: op, Why: why})
	return err
}

func (f *engineFixture) settle(turn string, in RequestDecision) (already bool, err error) {
	f.t.Helper()
	return f.s.DecideRequest(f.ctx, f.ann, "host-1", turn, in)
}

// settlesRequest has turn settle an old request, and says whether it was so already.
func (f *engineFixture) settlesRequest(turn string, in RequestDecision, already bool) {
	f.t.Helper()
	if got, err := f.settle(turn, in); err != nil || got != already {
		f.t.Fatalf("%s %d: already %v, want %v (%v)", in.Op, in.ID, got, already, err)
	}
}

// refusesRequest wants the decision refused with status and words, and the row left as it was.
func (f *engineFixture) refusesRequest(turn string, in RequestDecision, status int, words string) {
	f.t.Helper()
	const row = `SELECT coalesce((SELECT r::text FROM bot_requests r WHERE asked_message_id=$1),'none')`
	before := f.str(row, in.ID)
	if _, err := f.settle(turn, in); Status(err) != status || !strings.Contains(err.Error(), words) {
		f.t.Fatalf("%+v: got %v, want %d %q", in, err, status, words)
	}
	if after := f.str(row, in.ID); after != before {
		f.t.Fatalf("a refusal changed %s to %s", before, after)
	}
}

// oldRequest is an owner message to slug from before requests were kept, whose end no link shows.
func (f *engineFixture) oldRequest(slug, text string) Message {
	f.t.Helper()
	m := f.post(slug, text)
	f.exec(`UPDATE bot_messages SET turn_id=NULL WHERE id=$1`, m.ID)
	f.exec(`DELETE FROM bot_turns WHERE id=$1`, m.TurnID)
	f.exec(`UPDATE bot_requests SET state='unknown',historical=true WHERE asked_message_id=$1`, m.ID)
	return m
}

// reader is a turn at work of a bot that carries none of the old requests.
func (f *engineFixture) reader() string {
	f.t.Helper()
	f.onBot("reader", "Reader")
	f.clock.Add(time.Second)
	m, _ := f.startChat("reader", "Go through the old notes", "agent-reader")
	return m.TurnID
}

// noNews wants no notice, wake or drop card about request id.
func (f *engineFixture) noNews(id int64) {
	f.t.Helper()
	if n := f.phones(); n != 0 {
		f.t.Errorf("%d notices", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE asked_message_id=$1 AND origin_class='system'`, id); n != 0 {
		f.t.Errorf("woke a bot %d times for request %d", n, id)
	}
	if n := f.count(`SELECT count(*) FROM bot_requests WHERE asked_message_id=$1 AND (show_drop OR alerted_at IS NOT NULL OR alert_suppressed_at IS NOT NULL)`, id); n != 0 {
		f.t.Errorf("request %d shows a drop or an alert", id)
	}
}

// A decision marked old never falls back to the carrier's rule, whichever commands there are: the turn here
// carries the request, and could close it with the same words unmarked.
func TestRequestOldDecisionLeavesOthersAlone(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Find the ferry times", "agent-1")
	row := func() string { return f.str(`SELECT r::text FROM bot_requests r WHERE asked_message_id=$1`, m.ID) }
	for _, historical := range []bool{false, true} {
		f.exec(`UPDATE bot_requests SET historical=$2 WHERE asked_message_id=$1`, m.ID, historical)
		for _, op := range []string{"done", "drop"} {
			before := row()
			if _, err := f.settle(m.TurnID, RequestDecision{ID: m.ID, Op: op, Why: "Handled", Old: true}); err == nil || row() != before {
				t.Fatalf("historical %v: an old %s took a live request (%v)", historical, op, err)
			}
		}
	}
	if err := f.decide(m.TurnID, m.ID, "done", "Handled"); err != nil {
		t.Fatal(err)
	}
	// What the carrier closed is no repeat of a settling.
	before := row()
	if _, err := f.settle(m.TurnID, RequestDecision{ID: m.ID, Op: "done", Why: "Handled", Old: true}); err == nil || row() != before {
		t.Fatalf("an old done passes for a repeat of the carrier's own (%v)", err)
	}
}

// opensAgain is what opening old request id again with slug leaves (request_settle_open.go), a second after all before.
func (f *engineFixture) opensAgain(id int64, slug string) {
	f.t.Helper()
	f.clock.Add(time.Second)
	f.exec(`UPDATE bot_requests SET state='open',historical=true,ended_at=NULL,ended_by_kind=NULL,ended_by_id=NULL,why='',
 carrier_bot_id=b.id,opened_carrier_bot_id=b.id,settled_by_turn_id=gen_random_uuid(),settled_at=$3,settled_why='The gate still sticks'
 FROM bots b WHERE asked_message_id=$1 AND b.slug=$2 AND b.deleted_at IS NULL`, id, slug, f.clock.Now())
	f.clock.Add(time.Second)
}

const requestCarrier = `SELECT b.slug FROM bot_requests r JOIN bots b ON b.id=r.carrier_bot_id WHERE r.asked_message_id=$1`

func (f *engineFixture) wantCarried(when string, id int64, slug string) {
	f.t.Helper()
	f.requestState(id, "open")
	if got := f.str(requestCarrier, id); got != slug {
		f.t.Fatalf("%s: %s carries it, want %s", when, got, slug)
	}
}

func TestRequestOpenStays(t *testing.T) {
	t.Parallel()
	for name, before := range map[string]func(f *engineFixture) int64{
		"no links": func(f *engineFixture) int64 { return f.oldRequest("chief", "Fix the gate").ID },
		"the bot first asked is archived": func(f *engineFixture) int64 {
			id := f.oldRequest("chief", "Fix the gate").ID
			if err := f.s.Delete(f.ctx, f.ann, owner, "chief"); err != nil {
				f.t.Fatal(err)
			}
			return id
		},
		"answered before": func(f *engineFixture) int64 {
			m, _ := f.startChat("chief", "Fix the gate", "agent-1")
			f.says(m.TurnID, "I will look.")
			return m.ID
		},
		"stopped and sent again": func(f *engineFixture) int64 {
			m := f.post("chief", "Fix the gate")
			if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
				f.t.Fatal(err)
			}
			f.clock.Add(time.Second)
			again, _ := f.startChat("chief", "Fix the gate", "agent-1")
			f.says(again.TurnID, "Done.")
			return m.ID
		},
		"failed and dismissed": func(f *engineFixture) int64 {
			m := f.post("chief", "Fix the gate")
			f.exec(`UPDATE bot_turns SET status='failed',finished_at=$2,settled_at=$2,dismissed_at=$2 WHERE id=$1`, m.TurnID, f.clock.Now())
			return m.ID
		},
		"failed": func(f *engineFixture) int64 {
			m := f.post("chief", "Fix the gate")
			f.exec(`UPDATE bot_turns SET status='failed',error='Interrupted',finished_at=$2,settled_at=$2,retry_alerted_at=$2 WHERE id=$1`, m.TurnID, f.clock.Now())
			return m.ID
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := chief(t, true)
			f.onBot("keeper", "Keeper")
			id := before(f)
			f.opensAgain(id, "keeper")
			told := f.phones()
			f.wantCarried("at once", id, "keeper")
			for range 6 {
				f.clock.Add(silentAfter)
				f.pass()
				f.wantCarried("after a pass", id, "keeper")
			}
			f.clock.Add(26 * time.Hour)
			f.pass()
			f.wantCarried("a day later", id, "keeper")
			if n := f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1 AND carrier='Keeper' AND owner_stopped_at IS NULL`, id); n != 1 {
				t.Fatal("Still open does not list it with its carrier")
			}
			if f.phones() != told {
				t.Fatalf("notices went from %d to %d", told, f.phones())
			}
			if n := f.count(`SELECT count(*) FROM bot_messages WHERE asked_message_id=$1 AND origin_class='system'`, id); n != 0 {
				t.Fatalf("%d wakes for it", n)
			}
		})
	}
}

func TestRequestOpenedEnds(t *testing.T) {
	t.Parallel()
	post := Notice{Title: "The gate closes again", Body: "I oiled the hinge.", Reason: ReasonAsked}
	for name, c := range map[string]struct {
		end  func(f *engineFixture, id int64)
		want string
	}{
		"its bot posts the answer in its own chat": {func(f *engineFixture, id int64) {
			turn := f.background("keeper")
			n := post
			n.Asked = id
			f.notify(turn, n)
			f.says(turn, "")
		}, "done/answer"},
		"its bot answers in its own chat": {func(f *engineFixture, id int64) {
			m, _ := f.startChat("keeper", "How is the gate?", "agent-k")
			f.exec(`UPDATE bot_turns SET asked_message_id=$2,from_owner=false WHERE id=$1`, m.TurnID, id)
			f.says(m.TurnID, "The gate closes again.")
		}, "done/answer"},
		"the bot first asked answers": {func(f *engineFixture, id int64) {
			turn := f.background("chief")
			n := post
			n.Asked = id
			f.notify(turn, n)
			f.says(turn, "")
		}, "done/answer"},
		"its bot closes it": {func(f *engineFixture, id int64) {
			m, _ := f.startChat("keeper", "How is the gate?", "agent-k")
			if err := f.decide(m.TurnID, id, "done", "Oiled"); err != nil {
				f.t.Fatal(err)
			}
			f.says(m.TurnID, "It closes again.")
		}, "done/bot"},
		"the owner says never mind": {func(f *engineFixture, id int64) {
			if err := f.s.DismissRequest(f.ctx, f.ann, "chief", id); err != nil {
				f.t.Fatal(err)
			}
		}, "dropped/owner"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := chief(t, true)
			f.onBot("keeper", "Keeper")
			old := f.oldRequest("chief", "Fix the gate")
			f.opensAgain(old.ID, "keeper")
			f.passesAfter(20 * time.Minute)
			f.wantCarried("before", old.ID, "keeper")
			c.end(f, old.ID)
			f.pass()
			f.requestState(old.ID, c.want)
		})
	}
}

func TestRequestOpenedMovesWithWork(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	f.onBot("keeper", "Keeper")
	f.onBot("helper", "Helper")
	old := f.oldRequest("chief", "Fix the gate")
	f.opensAgain(old.ID, "keeper")
	turn := f.background("helper")
	f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,author,body,asked_message_id,created_at)
 SELECT account_id,bot_id,thread_id,id,'user','bot','turn:1','Oil the hinge',$2,$3 FROM bot_turns WHERE id=$1`, turn, old.ID, f.clock.Now())
	f.exec(`UPDATE bot_turns SET asked_message_id=$2 WHERE id=$1`, turn, old.ID)
	f.wantCarried("handed on", old.ID, "helper")
	f.pass()
	f.wantCarried("at work", old.ID, "helper")
	(&askedFixture{engineFixture: f}).fails(turn, "agent-"+turn[:8], "Interrupted")
	told := f.phones()
	f.passesAfter(3 * silentAfter)
	f.wantCarried("after the work", old.ID, "keeper")
	if f.phones() != told || f.count(`SELECT count(*) FROM bot_messages WHERE asked_message_id=$1 AND origin_class='system'`, old.ID) != 0 {
		t.Fatal("work on an opened request that came to nothing told somebody")
	}
}

func TestRequestOpenedThenArchived(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"chief", "keeper"} {
		t.Run(first+" first", func(t *testing.T) {
			t.Parallel()
			f := chief(t, true)
			f.onBot("keeper", "Keeper")
			f.onBot("helper", "Helper")
			old := f.oldRequest("chief", "Fix the gate")
			f.opensAgain(old.ID, "keeper")
			second := map[string]string{"chief": "keeper", "keeper": "chief"}[first]
			for _, slug := range []string{first, second} {
				if err := f.s.Delete(f.ctx, f.ann, owner, slug); err != nil {
					t.Fatal(err)
				}
				f.passesAfter(silentAfter)
				if slug == first {
					f.wantCarried("one archived", old.ID, second)
				}
			}
			f.requestState(old.ID, "unknown")
			f.noNews(old.ID)
			f.opensAgain(old.ID, "helper")
			f.pass()
			f.wantCarried("opened again", old.ID, "helper")
		})
	}
}

// The end of a run from before its request was opened again is told as the end of any run that nobody asked
// for: it names no request, moves none, and what its bot says of it answers none.
func TestRequestOpenedRunNews(t *testing.T) {
	t.Parallel()
	for name, owned := range map[string]bool{"of a bot": true, "of no bot": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRunsFixture(t, true)
			run := f.startedFor("North")[0]
			id := int64(f.count(`SELECT asked_message_id FROM bot_requests`))
			f.onBot("keeper", "Keeper")
			if !owned {
				f.exec(`UPDATE workflow_runs SET owner_bot_id=NULL,owner_bot_slug='' WHERE id=$1`, run)
			}
			f.exec(`UPDATE bot_turns SET status='succeeded',outcome='no_change',finished_at=$1,settled_at=$1,collected_at=$1`, f.clock.Now())
			f.ends(run, "failed", "Blocked")
			f.opensAgain(id, "keeper")
			f.clock.Add(runWakeMost)
			f.pass()
			f.wantCarried("as the run is told", id, "keeper")
			f.pass()
			f.wantCarried("after another pass", id, "keeper")
			if n := f.deliveries(run); n != 1 {
				t.Fatalf("told of the run %d times, want 1", n)
			}
			told := f.str(`SELECT m.turn_id::text FROM bot_messages m WHERE m.role='user' AND m.origin_class='system' AND m.body LIKE '%'||$1||'%' ORDER BY m.id LIMIT 1`, run)
			if n := f.count(`SELECT count(*) FROM bot_messages m JOIN bot_turns t ON t.id=m.turn_id WHERE t.id=$1 AND (m.asked_message_id IS NOT NULL OR t.asked_message_id IS NOT NULL
 OR t.reports OR m.body LIKE '%still open%' OR m.body LIKE '%bot request%')`, told); n != 0 {
				t.Fatal("the news of the run names the request")
			}
			f.does(told, "agent-told", "North is blocked.")
			f.passesAfter(time.Hour)
			f.wantCarried("after its bot spoke", id, "keeper")
		})
	}
}

// An opening and the news of a run that ended before it do not cross: whichever holds the row is first.
func TestRequestRunNewsWaitsForOpening(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	run := f.startedFor("North")[0]
	id := int64(f.count(`SELECT asked_message_id FROM bot_requests`))
	f.onBot("keeper", "Keeper")
	f.exec(`UPDATE workflow_runs SET owner_bot_id=NULL,owner_bot_slug='' WHERE id=$1`, run)
	f.exec(`UPDATE bot_turns SET status='succeeded',outcome='no_change',finished_at=$1,settled_at=$1,collected_at=$1`, f.clock.Now())
	f.exec(`UPDATE bot_requests SET state='unknown',historical=true`)
	f.ends(run, "failed", "Blocked")
	f.clock.Add(runWakeMost)
	writer := f.requestWriter()
	f.requestSQL(writer, `UPDATE bot_requests SET state='open',carrier_bot_id=b.id,opened_carrier_bot_id=b.id,settled_by_turn_id=gen_random_uuid(),settled_at=$2,settled_why='x'
 FROM bots b WHERE asked_message_id=$1 AND b.slug='keeper'`, id, f.clock.Now())
	if err := f.e.tellRunOutcomes(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if n := f.deliveries(run); n != 0 {
		t.Fatal("told of the run while the request was being opened")
	}
	if err := writer.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.wantCarried("once opened", id, "keeper")
	if n := f.deliveries(run); n != 1 {
		t.Fatalf("told of the run %d times, want 1", n)
	}
}

// What another turn or a promise from before the opening still brings does not touch the request either.
func TestRequestOpenedAfterOtherWork(t *testing.T) {
	t.Parallel()
	t.Run("an answer sent late", func(t *testing.T) {
		t.Parallel()
		f := newAskedFixture(t)
		worker := f.hand(DelegateOptions{})
		f.run(worker, "agent-worker")
		f.exec(`UPDATE bot_turns SET status='succeeded',outcome='done',finished_at=$2,settled_at=$2,collected_at=$2 WHERE id=$1`, worker, f.clock.Now())
		f.opensAgain(f.asked.ID, "scout")
		if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
			ok, err := toBotTx(f.ctx, tx, f.scout, worker, f.chief.ID, "", "The rest of it.", Message{askedID: f.asked.ID, reports: true}, f.clock.Now())
			if err == nil && !ok {
				t.Error("the answer was not passed on")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		f.wantCarried("at once", f.asked.ID, "scout")
		f.pass()
		f.wantCarried("after a pass", f.asked.ID, "scout")
		if n := f.count(`SELECT count(*) FROM bot_turns t JOIN bot_messages m ON m.turn_id=t.id WHERE m.body='The rest of it.' AND (m.asked_message_id IS NOT NULL OR t.reports)`); n != 0 {
			t.Fatal("it is told as work on the request")
		}
	})
	t.Run("a promise", func(t *testing.T) {
		t.Parallel()
		f := chief(t, true)
		m := promises(t, f, "2h")
		f.opensAgain(m.ID, "chief")
		told := f.phones()
		f.pass()
		f.wantPromised("opened again", "replaced")
		f.clock.Add(3 * time.Hour)
		f.passesAfter(followupGrace + time.Minute)
		f.wantCarried("past its time", m.ID, "chief")
		if f.reminders() != 0 || f.phones() != told {
			t.Fatal("a promise from before the opening woke its bot or told the owner")
		}
	})
	t.Run("a failure notice held back", func(t *testing.T) {
		t.Parallel()
		f := chief(t, true)
		m, _ := f.startChat("chief", "Fix the gate", "agent-1")
		f.exec(`UPDATE bot_turns SET status='failed',error='Interrupted',finished_at=$2,settled_at=$2 WHERE id=$1`, m.TurnID, f.clock.Now())
		f.opensAgain(m.ID, "chief")
		failed, err := f.s.GetTurn(f.ctx, f.ann, m.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
			p, err := tryRetryFailedAlertTx(f.ctx, tx, f.ann, failed, "Interrupted", false, UrgencyNormal, f.clock.Now())
			if err == nil && p != nil {
				t.Error("told the owner of a failure from before the opening")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// Later work that ends with nothing said wakes the bot the owner asked, and
// then tells the owner. For a request that a bot opened again it does neither.
func TestRequestOpenedSilentEnd(t *testing.T) {
	t.Parallel()
	for _, opened := range []bool{false, true} {
		f := newAskedFixture(t)
		worker := f.hand(DelegateOptions{})
		f.run(worker, "agent-worker")
		if opened {
			f.opensAgain(f.asked.ID, "scout")
		}
		f.says(worker, "Checked.")
		f.fails(f.heard(), "agent-first", "Interrupted")
		if !opened {
			f.want("an ordinary request", 0, 1)
			continue
		}
		f.want("opened again", 0, 0)
		// Nor does the later look at what ended in silence.
		f.passesAfter(3 * silentAfter)
		f.want("later", 0, 0)
		f.wantCarried("later", f.asked.ID, "scout")
	}
}

// A goal that waits (goal_waits.go) holds an opened request with its own bot. Once its wait is over it wakes
// the bot that gave it, as any goal does, and neither that nor what follows tells the owner anything.
func TestRequestOpenedWithAGoalThatWaits(t *testing.T) {
	t.Parallel()
	f := newGivenGoal(t)
	dbtest.EditAudit(t, f.d.Owner, `DELETE FROM audit WHERE action='grant.use' AND run_id=$1`, f.waits)
	f.waitsForHours(5)
	id := int64(f.count(`SELECT asked_message_id FROM bot_goals WHERE id=$1`, f.work.ID))
	f.opensAgain(id, "scout")
	told := f.phones()
	f.hours(4)
	f.wantCarried("while it waits", id, "scout")
	f.wantWoken("while it waits", 0)
	f.hoursUntil(1, 4) // once the wait is over
	f.wantCarried("as its giver hears of it", id, "scout")
	(&askedFixture{engineFixture: f.engineFixture}).fails(f.queued(f.a.BackgroundThreadID), "agent-a", "Interrupted")
	f.passesAfter(3 * silentAfter)
	f.wantCarried("later", id, "scout")
	f.wantWoken("later", 1)
	if n := f.phones(); n != told {
		t.Fatalf("notices went from %d to %d", told, n)
	}
}
