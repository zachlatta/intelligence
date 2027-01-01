package bot

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestRequestAnswerRequiresMoreThanAnAck(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Hello", "agent-1")
	if _, err := f.s.AckReply(f.ctx, f.ann, "host-1", m.TurnID, "Checking"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.requestState(m.ID, "open")
	f.says(m.TurnID, "Hello there.")
	f.requestState(m.ID, "done/answer")
}

func TestRequestPromiseAndLastRemarkAreNotAnAnswer(t *testing.T) {
	t.Parallel()
	f := chief(t, false)
	m := promises(t, f, "2h")
	f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,created_at)
 SELECT account_id,bot_id,thread_id,id,'bot','bot','Until then.',finished_at FROM bot_turns WHERE id=$1`, m.TurnID)
	f.pass()
	f.requestState(m.ID, "open")
	f.clock.Add(121 * time.Minute)
	f.pass()
	turn := f.count1(`SELECT turn_id::text FROM bot_messages WHERE body LIKE 'You promised the owner%'`)
	f.does(turn, "agent-2", "Here is the result.")
	f.pass()
	f.requestState(m.ID, "done/answer")
}

func TestRequestOwnerStopsPromisingTurn(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Plan a picnic", "agent-1")
	f.agent("agent-1", "running", 0, "")
	f.replyLater(m.TurnID, "1h")
	f.wantPromised("after reply", "open")
	f.clock.Add(time.Second)
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.wantPromised("after owner stop", "replaced")
	f.clock.Add(time.Hour)
	f.pass()
	f.passesAfter(followupGrace + time.Minute)
	f.requestState(m.ID, "open")
	if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1
 AND waiting_on='answer' AND owner_stopped_at IS NOT NULL`, m.ID) != 1 {
		t.Fatal("missing owner stop on the request")
	}
	if f.reminders() != 0 || f.toldAlerts() != "" || f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID) != 0 {
		t.Fatal("stopped promise produced a wake, notice or retry")
	}
}

func TestRequestNeedsTheLastRunAndItsReport(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check two paths", "agent-1")
	a, b := f.launched(m, 1), f.launched(m, 2)
	f.says(m.TurnID, "I started both.")
	f.runEnds(a)
	f.does(f.heardOfRun(1), "agent-2", "The first is clear.")
	f.requestState(m.ID, "open")
	if id := f.count1(`SELECT run_id::text FROM bot_open_requests WHERE asked_message_id=$1`, m.ID); id != b {
		t.Fatalf("waiting on %s", id)
	}
	f.runEnds(b)
	f.requestState(m.ID, "open")
	f.does(f.heardOfRun(2), "agent-3", "The second is clear too.")
	f.pass()
	f.requestState(m.ID, "done/run")
	if id := f.count1(`SELECT ended_by_id FROM bot_requests WHERE asked_message_id=$1`, m.ID); id != b {
		t.Fatalf("ended by %s", id)
	}
}

func TestRequestWaitsForUntoldSiblingWithinGroupingWindow(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	f.useScheduleClock()
	runs := f.startedFor("North", "South")
	f.ends(runs[0], "succeeded", "")
	f.settled()
	f.pass()
	reporter := f.str(`SELECT m.turn_id::text FROM bot_messages m JOIN bot_run_outcomes o ON m.id=o.message_id WHERE o.run_id=$1`, runs[0])
	f.run(reporter, "agent-report")
	f.ends(runs[1], "failed", "Blocked")
	f.clock.Add(5 * time.Second)
	f.says(reporter, "The north route is clear.")
	f.pass()
	if f.count(`SELECT count(*) FROM bot_open_requests WHERE run_id=$1`, runs[1]) != 1 || f.deliveries(runs[1]) != 0 {
		t.Fatal("an earlier report closed a request with an untold end")
	}
	// The upper bound uses database time. No unbounded wait on lost delivery.
	f.exec(`UPDATE workflow_runs SET finished_at=now()-interval '3 minutes' WHERE id=$1`, runs[1])
	if f.count(`SELECT count(*) FROM bot_request_facts WHERE decision='done'`) != 1 {
		t.Fatal("an old delivery still held the request")
	}
}

func TestRequestGoalStopUsesTheRecordedCaller(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{audit.ActorBrowser, audit.ActorBotTurn, ""} {
		f := chief(t, true)
		m := f.post("chief", "/goal Find the path")
		goal := f.str(`SELECT id::text FROM bot_goals WHERE asked_message_id=$1`, m.ID)
		f.runGoalTurnToEnd(m.BotID, func(string) {
			ctx := audit.WithActor(f.ctx, audit.Actor{Kind: kind})
			if _, err := f.s.CancelGoal(ctx, f.ann, owner, "chief", goal, "Stop"); err != nil {
				t.Fatal(err)
			}
			f.clock.Add(time.Second) // both the round and its settlement finish after cancellation
		}, "")
		f.pass()
		f.requestState(m.ID, "open")
		if f.count(`SELECT count(*) FROM bot_open_requests r JOIN bot_goals g USING (asked_message_id)
 JOIN bot_goal_events e ON e.goal_id=g.id AND e.kind='canceled'
 WHERE r.asked_message_id=$1 AND g.updated_at>e.created_at
 AND r.owner_stopped_at IS NOT DISTINCT FROM CASE WHEN $2::boolean THEN e.created_at END`, m.ID, kind == audit.ActorBrowser) != 1 {
			t.Fatalf("wrong stop marker for caller %q", kind)
		}
	}
}

func TestRequestCompletedGoal(t *testing.T) {
	t.Parallel()
	for _, main := range []bool{false, true} {
		f, b, g := goalFor(t, main)
		f.runGoalTurnToEnd(b.ID, func(turn string) {
			if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, CheckpointInput{GoalID: g.ID, Decision: GoalDecisionComplete, Progress: "Ready"}); err != nil {
				t.Fatal(err)
			}
		}, "")
		f.pass()
		if n := f.count(`SELECT count(*) FROM bot_requests WHERE ended_by_kind='goal' AND ended_by_id=$1`, g.ID); n != 1 {
			t.Fatalf("owner_main=%v: got %d goal endings", main, n)
		}
	}
}

func TestRequestArchiveAndUnknownHistory(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m := f.post("chief", "Keep a place")
	f.exec(`UPDATE bot_messages SET turn_id=NULL WHERE id=$1`, m.ID)
	f.exec(`UPDATE bot_turns SET asked_message_id=NULL WHERE id=$1`, m.TurnID)
	f.exec(`UPDATE bot_requests SET historical=true WHERE asked_message_id=$1`, m.ID)
	if got := f.count1(`SELECT decision FROM bot_request_facts WHERE asked_message_id=$1`, m.ID); got != "unknown" {
		t.Fatalf("unlinked history = %s", got)
	}
	f.exec(`UPDATE bot_requests SET historical=false WHERE asked_message_id=$1`, m.ID)
	if err := f.s.Delete(f.ctx, f.ann, owner, "chief"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.requestState(m.ID, "dropped/archive")
	if got := f.count1(`SELECT why FROM bot_unseen_request_drops WHERE asked_message_id=$1`, m.ID); got != "Bot archived" {
		t.Fatalf("archive reason %q", got)
	}
	if err := f.s.SeeRequestDrop(f.ctx, f.ann, m.BotID, m.ID); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM bot_unseen_request_drops`) != 0 {
		t.Fatal("acknowledged archive is still listed")
	}
	// Replay the same evidence as an old message.
	f.exec(`UPDATE bot_requests SET historical=true,state='open',ended_at=NULL,ended_by_kind=NULL,ended_by_id=NULL`)
	if got := f.str(`SELECT decision FROM bot_request_facts`); got != "unknown" {
		t.Fatalf("old archive = %s", got)
	}
}

func TestRequestAnswerBeforeArchiveWins(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Find the trail", "agent-a")
	f.says(m.TurnID, "Found it.")
	// Simulate a writer that committed the answer before reconciliation.
	f.exec(`UPDATE bot_requests SET state='open',ended_at=NULL,ended_by_kind=NULL,ended_by_id=NULL`)
	if err := f.s.Delete(f.ctx, f.ann, owner, "chief"); err != nil {
		t.Fatal(err)
	}
	f.requestState(m.ID, "done/answer")
	if f.count(`SELECT count(*) FROM bot_unseen_request_drops`) != 0 {
		t.Fatal("archive dropped an answered request")
	}
}

func TestRequestStopPromiseWakeOrRetry(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"due wake", "retry", "retry of retry"} {
		t.Run(path, func(t *testing.T) {
			f := chief(t, true)
			m := promises(t, f, "1h")
			var turn string
			wantWakes := 0
			if path == "due wake" {
				f.clock.Add(time.Hour)
				f.pass()
				f.wantPromised("due", "woken")
				turn = f.count1(`SELECT turn_id::text FROM bot_messages WHERE asked_message_id=$1 AND origin_class='system'`, m.ID)
				wantWakes++
			} else {
				f.exec(`UPDATE bot_turns SET status='failed',outcome='failed' WHERE id=$1`, m.TurnID)
				tx, err := f.s.DB.Begin(f.ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(f.ctx) }()
				turn, err = queueRetryTx(f.ctx, tx, m.TurnID, "", f.clock.Now())
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(f.ctx); err != nil {
					t.Fatal(err)
				}
				if path == "retry of retry" {
					f.exec(`UPDATE bot_turns SET status='failed',outcome='failed',finished_at=$2,settled_at=$2 WHERE id=$1`, turn, f.clock.Now())
					next, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", turn)
					if err != nil {
						t.Fatal(err)
					}
					turn = next.ID
				}
			}
			f.clock.Add(time.Second)
			if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", turn); err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.wantPromised("after stop", "replaced")
			f.passesAfter(time.Hour + followupGrace + time.Minute)
			f.requestState(m.ID, "open")
			if f.reminders() != wantWakes || f.toldAlerts() != "" {
				t.Fatal("the stopped promise produced another wake or an alert")
			}
		})
	}
}

func (f *engineFixture) joinOwnerTurn(turn, body string) int64 {
	f.t.Helper()
	f.clock.Add(time.Second)
	return int64(f.count(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,turn_id,body,created_at)
 SELECT account_id,bot_id,thread_id,'user','owner',id,$2,$3 FROM bot_turns WHERE id=$1 RETURNING id`, turn, body, f.clock.Now()))
}

func TestRequestJoinedTurnHasItsOwnWorkBoundary(t *testing.T) {
	t.Parallel()
	for _, link := range []string{"turn", "agent", "proposal"} {
		t.Run(link, func(t *testing.T) {
			f := newRunsFixture(t, true)
			first, _ := f.startChat("helper", "Check the route", "agent-1")
			f.clock.Add(time.Second)
			want := "run"
			if link == "proposal" {
				want = "proposal"
				f.exec(`INSERT INTO workflow_proposals(account_id,operation,workflow_id,summary,proposer,
 filed_by_agent_id,created_at,expires_at) VALUES($1,'run',$2,'Route','host:host-1','agent-1',$3,now()+interval '1 day')`,
					f.ann, f.workflow, f.clock.Now())
			} else {
				run := f.launched(first, 1)
				if link == "agent" {
					dbtest.EditAudit(t, f.d.Owner, `UPDATE audit SET turn_id=NULL WHERE action='grant.use' AND run_id=$1`, run)
				}
			}
			middle := f.joinOwnerTurn(first.TurnID, "Check the time")
			last := f.joinOwnerTurn(first.TurnID, "Check the fare")
			f.clock.Add(time.Second)
			f.requestPost(middle, first.TurnID)
			f.exec(`UPDATE bot_turns SET status='succeeded',finished_at=$2,settled_at=$2 WHERE id=$1`, first.TurnID, f.clock.Now())
			if f.count(`SELECT count(*) FROM bot_request_facts WHERE asked_message_id=$1 AND waiting_on=$2`, first.ID, want) != 1 {
				t.Fatal("the original question lost its work")
			}
			row := func(ids ...int64) string {
				return f.str(`SELECT to_jsonb(x)::text FROM public.bot_request_facts_for($1::bigint[]) x
 WHERE asked_message_id=$2 AND ended_by_kind='answer' AND NOT had_job`, ids, middle)
			}
			alone := row(middle)
			if row(first.ID, middle) != alone || row(middle, last) != alone || row(last, first.ID, middle) != alone {
				t.Fatal("the answer depended on the other requests in the batch")
			}
		})
	}
}
