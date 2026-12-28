package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestRequestWaitsForJoinedQuestion(t *testing.T) {
	t.Parallel()
	f, post := joinFixture(t)
	m := f.post1("alpha-bot", owner, NewMessage{Text: "Pick a picnic spot"})
	f.atWork(m.TurnID, "agent-main")
	f.joins(m.TurnID, post)
	f.says(m.TurnID, "I am waiting for a choice.")
	f.passesAfter(silentAfter + time.Minute)
	f.requestState(m.ID, "open")
	if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1 AND waiting_on='question'`, m.ID) != 1 {
		t.Fatal("expected to wait for the other bot's question")
	}
	if f.count(`SELECT count(*) FROM bot_messages WHERE untold`) != 0 {
		t.Fatal("retried work waiting for a decision")
	}
	f.post1("gamma-bot", owner, NewMessage{Text: "Use the park.", PostID: post})
	f.pass()
	f.requestState(m.ID, "open")
	if f.count(`SELECT count(*) FROM bot_owner_post_joins WHERE post_id=$1 AND told_at IS NOT NULL`, post) != 1 {
		t.Fatal("missing joined answer")
	}
}

func TestRequestRecoveryWaitingForQuestionDoesNotAlert(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	f.onBot("planner", "Planner")
	asking := f.background("planner")
	post := f.notify(asking, Notice{Title: "Choose a date", Body: "Monday or Friday?", Reason: ReasonDecision, Kind: "money"})
	f.end(asking, nil)
	run := f.startedFor("Prepare the plan")[0]
	f.ends(run, "failed", "Interrupted")
	f.settled()
	turn := f.str(`SELECT m.turn_id::text FROM bot_messages m JOIN bot_run_outcomes o ON m.id=o.message_id WHERE o.run_id=$1`, run)
	f.atWork(turn, "agent-recover")
	f.joins(turn, post.PostID)
	f.says(turn, "")
	f.passesAfter(2 * silentAfter)
	if f.count(`SELECT count(*) FROM bot_requests WHERE state='open' AND alerted_at IS NULL`) != 1 ||
		f.count(`SELECT count(*) FROM notification_events WHERE kind='bot_alert' AND title LIKE '%could not finish%'`) != 0 {
		t.Fatal("joining the open decision was mistaken for an empty recovery")
	}
}

func TestRequestWaitsForContainerSettlement(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "boxed")
	m := f.post(b.Slug, "Find the next crossing")
	f.exec(`UPDATE bot_turns SET status='running',runtime='container',host='host-1',provider='antigravity',
 model='model-a',agent_id='agent-c1' WHERE id=$1`, m.TurnID)
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Checking now."); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.requestState(m.ID, "open")
	if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND status='succeeded' AND settled_at IS NULL`, m.TurnID) != 1 {
		t.Fatal("expected to be waiting for the host")
	}
	_, err := f.s.FinishContainer(f.ctx, f.ann, "host-1", m.TurnID, hostclient.BotContainerFinish{
		Answer: "⚠ NOT_FOUND (code 404): Requested entity was not found.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM bot_messages m JOIN bot_turns t ON t.id=m.turn_id
 WHERE m.id=$1 AND t.retry_of_turn_id=$2 AND t.status='queued'`, m.ID, m.TurnID) != 1 {
		t.Fatal("owner message did not follow the retry")
	}
	if _, err := f.e.reconcileRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.requestState(m.ID, "open")
}

func TestRequestSettlesAfterDoneWithoutHost(t *testing.T) {
	t.Parallel()
	for _, runtime := range []string{RuntimeContainer, RuntimePaseo} {
		t.Run(runtime, func(t *testing.T) {
			for _, restart := range []bool{false, true} {
				f := newEngineFixture(t)
				f.useScheduleClock()
				f.bot(f.ann, "helper")
				m := f.post("helper", "When does the ferry leave?")
				f.exec(`UPDATE bot_turns SET status='running',runtime=$2,host='host-1',agent_id='agent-ferry' WHERE id=$1`, m.TurnID, runtime)
				if runtime == RuntimePaseo {
					f.agent("agent-ferry", "running", 0, "")
				}
				answer, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "At noon.")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
					t.Fatal(err)
				}
				f.die("host-1")
				f.pass()
				if restart {
					f.e = NewEngine(f.s)
				}
				f.clock.Add(2*time.Minute - time.Second)
				f.pass()
				f.requestState(m.ID, "open")
				if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND settled_at IS NULL`, m.TurnID) != 1 {
					t.Fatalf("settled early, restart=%v", restart)
				}
				f.clock.Add(time.Second)
				f.pass()
				f.requestState(m.ID, "done/answer")
				if f.count(`SELECT count(*) FROM bot_requests r JOIN bot_turns t ON t.id=$2
 WHERE r.asked_message_id=$1 AND r.ended_by_id=$3::bigint::text AND t.settled_at=t.finished_at+interval '2 minutes'`,
					m.ID, m.TurnID, answer.ID) != 1 {
					t.Fatalf("missing settlement or wrong answer, restart=%v", restart)
				}
			}
		})
	}
}

func TestRequestTopicDecisionIsNotALaterAnswer(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		replied bool
		result  bool
	}{
		{false, false}, {true, false}, {false, true}, {true, true},
	} {
		f, _, _ := ownerFixture(t)
		m, _ := f.startChat("alpha-bot", "Find a route", "agent-main")
		f.agent("agent-main", "running", 0, "")
		if test.replied {
			if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Checking now."); err != nil {
				t.Fatal(err)
			}
		}
		f.quietFor(15 * time.Minute)
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Route unavailable"); err != nil {
			t.Fatal(err)
		}
		f.agent("agent-main", "idle", 0, "")
		f.pass()
		f.landCollects()
		f.clock.Add(time.Second)
		if test.result {
			turn := f.background("alpha-bot")
			post := f.notify(turn, Notice{Title: "Route found", Body: "Take the bridge.", Reason: ReasonAsked, Asked: m.ID})
			if post.Post != PostPosted {
				t.Fatal("missing result in the main chat")
			}
			f.end(turn, nil)
		} else {
			_, turn, _ := f.question("alpha-bot", "Supplies", "Spend 20?", "")
			f.end(turn, nil)
			if f.count(`SELECT count(*) FROM bot_owner_posts WHERE topic_message_id IS NOT NULL AND message_id IS NOT NULL`) != 1 {
				t.Fatal("expected a question in the main chat")
			}
		}
		// Check the shared predicate itself too. An intervening pass
		// can already have closed the request on the real result.
		unanswered := f.count(`SELECT count(*) FROM bot_messages m JOIN bot_turns t ON t.id=m.turn_id
 WHERE m.id=$1 AND `+noLaterOwnerAnswer, m.ID)
		if (unanswered == 0) != test.result {
			t.Fatalf("wrong later answer check for %+v", test)
		}
		f.passesAfter(20 * time.Minute)
		n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID)
		if test.result {
			f.requestState(m.ID, "done/answer")
			if got := f.toldAlerts(); n != 0 || got != "" {
				t.Fatalf("result after reply=%v, retries %d, notices %q", test.replied, n, got)
			}
		} else if test.replied {
			if got := f.toldAlerts(); n != 0 || strings.Count(got, " | ") != 1 || !strings.Contains(got, "stopped before finishing |") {
				t.Fatalf("retries %d, notices %q", n, got)
			}
		} else if n != 1 {
			t.Fatalf("an unrelated question blocked the retry, got %d", n)
		}
	}
}
