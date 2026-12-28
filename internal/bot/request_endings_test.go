package bot

import (
	"testing"
	"time"
)

// A post is linked by both the requested message and the posting turn.
func (f *engineFixture) requestPost(id int64, turn string) {
	f.t.Helper()
	f.exec(`WITH posted AS (
 INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,author,body,asked_message_id,created_at)
 SELECT account_id,bot_id,thread_id,'bot','bot','owner-post','Route checked',id,$3 FROM bot_messages WHERE id=$1
 RETURNING *)
 INSERT INTO bot_owner_posts(account_id,bot_id,reason,status,title,turn_id,message_id,asked_message_id,created_at,posted_at)
 SELECT account_id,bot_id,'asked','posted','Route checked',$2,id,asked_message_id,$3,$3 FROM posted`, id, turn, f.clock.Now())
}

func TestRequestLastWorkPostsItsOwnResult(t *testing.T) {
	t.Parallel()
	for _, laterSibling := range []bool{false, true} {
		f := newRunsFixture(t, true)
		m, _ := f.startChat("helper", "Check both paths", "agent-a")
		run := f.launched(m, 1)
		f.says(m.TurnID, "Checking.")
		if !laterSibling {
			f.ends(run, "succeeded", "")
		}
		f.clock.Add(time.Second)
		turn := f.str(`WITH routine AS (
 INSERT INTO bot_routines(account_id,bot_id,name,instructions,run_at,status,asked_message_id,created_at)
 SELECT account_id,bot_id,'Return','Check again',$2,'ended',id,created_at FROM bot_messages WHERE id=$1 RETURNING *)
 INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,routine_id,host,status,finished_at,settled_at,created_by,created_at,asked_message_id)
 SELECT r.account_id,r.bot_id,m.thread_id,'routine',r.id,'host-1','succeeded',$2::timestamptz + interval '2 minutes',$2::timestamptz + interval '2 minutes','scheduler',$2,m.id
 FROM routine r JOIN bot_messages m ON m.id=r.asked_message_id RETURNING id::text`, m.ID, f.clock.Now())
		f.requestPost(m.ID, turn)
		if laterSibling {
			f.clock.Add(time.Minute)
			f.ends(run, "succeeded", "")
		}
		f.clock.Add(3 * time.Minute)
		if _, err := f.e.reconcileRequests(f.ctx); err != nil {
			t.Fatal(err)
		}
		if laterSibling {
			f.requestState(m.ID, "open")
		} else {
			f.requestState(m.ID, "done/answer")
		}
	}
}

func TestRequestOwnerStopThenAnswer(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"turn", "run"} {
		t.Run(kind, func(t *testing.T) {
			f := newRunsFixture(t, true)
			m := f.post("helper", "Find the route")
			if kind == "turn" {
				if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "helper", m.TurnID); err != nil {
					t.Fatal(err)
				}
			} else {
				f.pass()
				f.run(m.TurnID, "agent-a")
				run := f.launched(m, 1)
				f.says(m.TurnID, "Looking.")
				f.cancelByOwner(run)
				f.settled()
				f.does(f.queued(f.b.workThread()), "agent-stop", "")
			}
			f.passesAfter(20 * time.Minute)
			f.requestState(m.ID, "open")
			if f.count(`SELECT count(*) FROM bot_open_requests WHERE owner_stopped_at IS NOT NULL`) != 1 ||
				f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id IS NOT NULL`) != 0 || f.toldAlerts() != "" {
				t.Fatal("a stop must stay visible without any retry or notice")
			}
			f.exec(`UPDATE bot_requests SET historical=true`)
			if got := f.str(`SELECT decision FROM bot_request_facts`); got != "unknown" {
				t.Fatalf("historical stop = %s", got)
			}
			f.exec(`UPDATE bot_requests SET historical=false`)
			later, _ := f.startChat("helper", "Any news?", "agent-b")
			f.requestPost(m.ID, later.TurnID)
			f.says(later.TurnID, "")
			f.pass()
			if got := f.count1(`SELECT state FROM bot_requests WHERE asked_message_id=$1`, m.ID); got != "done" {
				t.Fatalf("after a linked post = %s", got)
			}
		})
	}
}

func TestRequestStoppedRepeatChain(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	const words = "Find the trail"
	stop := func() Message {
		t.Helper()
		m := f.post("chief", words)
		if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(time.Second)
		return m
	}
	first, second := stop(), stop()
	third := f.post("chief", words)
	f.exec(`UPDATE bot_messages SET body='  Find the trail  ' WHERE id=$1`, second.ID)
	f.exec(`UPDATE bot_requests SET historical=true WHERE asked_message_id=$1`, first.ID)
	f.pass()
	for _, link := range [][2]int64{{first.ID, second.ID}, {second.ID, third.ID}} {
		f.requestState(link[0], "replaced/replaced")
		if f.count(`SELECT count(*) FROM bot_requests WHERE asked_message_id=$1 AND replacement_message_id=$2`, link[0], link[1]) != 1 {
			t.Fatalf("wrong replacement %v", link)
		}
	}
	f.requestState(third.ID, "open")
	if f.count(`SELECT count(*) FROM bot_unseen_request_drops`) != 0 {
		t.Fatal("a repeat is not a drop")
	}
}

func TestRequestAnswerToOriginalWinsOverRepeat(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"before", "after", "after reconciliation", "both"} {
		f := chief(t, true)
		const words = "Find the trail"
		first := f.post("chief", words)
		if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", first.TurnID); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(time.Second)
		before := when == "before" || when == "both"
		if before {
			report := f.post("chief", "Any news?")
			f.requestPost(first.ID, report.TurnID)
			f.clock.Add(time.Second)
		}
		next := f.post("chief", words)
		if when == "after reconciliation" {
			f.pass()
			f.requestState(first.ID, "replaced/replaced")
		}
		if when != "before" {
			f.clock.Add(time.Second)
			f.requestPost(first.ID, next.TurnID)
		}
		f.pass()
		if before {
			f.requestState(first.ID, "done/answer")
		} else {
			f.requestState(first.ID, "replaced/replaced")
			if f.count(`SELECT count(*) FROM bot_requests WHERE asked_message_id=$1 AND replacement_message_id=$2`, first.ID, next.ID) != 1 {
				t.Fatalf("%s: missing successor", when)
			}
		}
		f.requestState(next.ID, "open")
	}
}

func TestRequestRepeatNeedsExactTextAndPriorStop(t *testing.T) {
	t.Parallel()
	const file = "[attachment:11111111-1111-4111-8111-111111111111]"
	for _, tc := range []struct {
		first, next string
		stop        bool
	}{
		{"Check route", "Another route", true},
		{"Check route", "check route", true},
		{"Check route", "Check  route", true},
		{"Check route", "Check route", false},
		{" ", "   ", true},
		{file, file, true},
		{"Read " + file, "Read [attachment:22222222-2222-4222-8222-222222222222]", true},
	} {
		f := chief(t, true)
		first := f.post("chief", "First")
		if tc.stop {
			if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", first.TurnID); err != nil {
				t.Fatal(err)
			}
		} else {
			f.does(first.TurnID, "agent-a", "")
		}
		f.clock.Add(time.Second)
		second := f.post("chief", "Next")
		// The message table rejects the empty string. Exercise empty text
		// after trimming and attachment-only bodies at the storage boundary.
		f.exec(`UPDATE bot_messages SET body=$2 WHERE id=$1`, first.ID, tc.first)
		f.exec(`UPDATE bot_messages SET body=$2 WHERE id=$1`, second.ID, tc.next)
		f.pass()
		f.requestState(first.ID, "open")
	}
}

func TestRequestExplicitDropWinsOverPendingRepeat(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	runs := f.startedFor("One", "Two")
	f.cancelByOwner(runs[0])
	f.clock.Add(time.Second)
	next, _ := f.startChat("helper", "Paint the house", "agent-next")
	first := int64(f.count(`SELECT min(asked_message_id) FROM bot_requests`))
	if f.count(`SELECT count(*) FROM bot_request_facts WHERE asked_message_id=$1
 AND decision='open' AND repeat_id=$2 AND run_id=$3`, first, next.ID, runs[1]) != 1 {
		t.Fatal("expected a pending repeat beside the live sibling")
	}
	err := f.s.DecideRequest(f.ctx, f.ann, "host-1", next.TurnID, first, "done", "Handled")
	wantStatus(t, err, 409)
	if err := f.s.DecideRequest(f.ctx, f.ann, "host-1", next.TurnID, first, "drop", "Plan withdrawn"); err != nil {
		t.Fatal(err)
	}
	f.ends(runs[1], "succeeded", "")
	f.pass()
	f.requestState(first, "dropped/bot")
	f.requestState(next.ID, "open")
}

func TestRequestRepeatWaitsForOtherWork(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	runs := f.startedFor("One", "Two")
	f.cancelByOwner(runs[0])
	f.clock.Add(time.Second)
	next := f.post("helper", "Paint the house")
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_requests WHERE state='open'`); n != 2 {
		t.Fatalf("open with sibling running = %d", n)
	}
	f.run(next.TurnID, "agent-next")
	first := f.count(`SELECT min(asked_message_id) FROM bot_requests`)
	err := f.s.DecideRequest(f.ctx, f.ann, "host-1", next.TurnID, int64(first), "done", "Already handled")
	wantStatus(t, err, 409)
	f.ends(runs[1], "succeeded", "")
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_requests WHERE state='replaced' AND replacement_message_id=$1`, next.ID); n != 1 {
		t.Fatal("missing replacement after sibling finished")
	}
}
