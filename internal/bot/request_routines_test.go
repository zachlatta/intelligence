package bot

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestRequestRepeatingRoutineDoesNotHoldAnAnswer(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "When is the next train?", "agent-first")
	f.exec(`INSERT INTO bot_routines(account_id,bot_id,name,instructions,every_seconds,next_at,asked_message_id)
 SELECT account_id,bot_id,'Train','Check the timetable',3600,now()+interval '1 day',id FROM bot_messages WHERE id=$1`, m.ID)
	f.exec(`UPDATE bot_requests SET historical=true`)
	f.says(m.TurnID, "At noon.")
	f.pass()
	f.requestState(m.ID, "done/answer")
	f.passesAfter(20 * time.Minute)
	if f.toldAlerts() != "" {
		t.Fatal("recurring schedule caused an alert")
	}
}

// The view measures lateness against Postgres, not the engine clock.
// Start just behind it so a later database insert follows the first post.
func (f *engineFixture) useScheduleClock() {
	f.t.Helper()
	var now time.Time
	if err := f.d.Owner.QueryRow(f.ctx, "SELECT now()").Scan(&now); err != nil {
		f.t.Fatal(err)
	}
	f.clock.Add(now.Sub(f.clock.Now()) - time.Minute)
}

func scheduledRequest(t *testing.T, answered bool) (*engineFixture, Message, string) {
	t.Helper()
	return scheduledRequestAgo(t, answered, 0)
}

func scheduledRequestAgo(t *testing.T, answered bool, ago time.Duration) (*engineFixture, Message, string) {
	t.Helper()
	f := chief(t, true)
	f.useScheduleClock()
	f.clock.Add(-ago)
	m, _ := f.startChat("chief", "Arrange a pickup", "agent-first")
	id := f.str(`INSERT INTO bot_routines(account_id,bot_id,name,instructions,run_at,next_at,asked_message_id,created_at)
 SELECT account_id,bot_id,'Pickup','Confirm the time',now()+interval '2 days',now()+interval '2 days',id,created_at
 FROM bot_messages WHERE id=$1 RETURNING id::text`, m.ID)
	f.clock.Add(time.Second)
	if answered {
		f.requestPost(m.ID, m.TurnID)
	}
	f.says(m.TurnID, "")
	f.pass()
	return f, m, id
}

func TestRequestSetForLater(t *testing.T) {
	t.Parallel()
	f, m, id := scheduledRequest(t, true)
	f.requestState(m.ID, "open")
	if f.count(`SELECT count(*) FROM bot_pending_requests l JOIN bot_routines r ON r.id=l.routine_id
 WHERE l.asked_message_id=$1 AND l.routine_id=$2 AND l.set_for_later_at=r.run_at`, m.ID, id) != 1 ||
		f.count(`SELECT count(*) FROM bot_open_requests`) != 0 {
		t.Fatal("scheduled answer must be separate from the open count")
	}
	f.exec(`UPDATE bot_requests SET historical=true`)
	f.exec(`UPDATE bot_routines SET run_at=now()-interval '59 minutes' WHERE id=$1`, id)
	if f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at IS NOT NULL`) != 1 {
		t.Fatal("still within the hour")
	}
	f.exec(`UPDATE bot_routines SET run_at=now()-interval '61 minutes' WHERE id=$1`, id)
	f.wantRoutineAttention(m.ID)
	f.exec(`UPDATE bot_routines SET run_at=now()+interval '1 day' WHERE id=$1`, id)
	if f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at>now()`) != 1 {
		t.Fatal("moving the time must clear overdue")
	}
	f.exec(`UPDATE bot_routines SET status='paused',next_at=NULL WHERE id=$1`, id)
	f.wantRoutineAttention(m.ID)
}

func (f *engineFixture) wantRoutineAttention(asked int64) {
	f.t.Helper()
	if f.count(`SELECT count(*) FROM bot_open_requests o JOIN bot_request_facts x USING (asked_message_id)
 WHERE o.asked_message_id=$1 AND x.decision='open' AND x.set_for_later_at IS NULL`, asked) != 1 {
		f.t.Fatal("expected plain open work")
	}
	f.passesAfter(20 * time.Minute)
	f.requestState(asked, "open")
	if f.toldAlerts() != "" || f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id IS NOT NULL`) != 0 ||
		f.count(`SELECT count(*) FROM bot_messages WHERE untold`) != 0 {
		f.t.Fatal("unexpected recovery or alert")
	}
}

func TestRequestQuietGateFinishesAnsweredCheck(t *testing.T) {
	t.Parallel()
	for _, retry := range []bool{false, true} {
		f, m, id := scheduledRequest(t, true)
		f.exec(`UPDATE bot_routines SET gate_command='check',run_at=$2,next_at=$2 WHERE id=$1`, id, f.clock.Now().Add(2*time.Minute))
		gate := f.sent(Routine{ID: id}, "host-1")
		if retry {
			f.finish(gate, hostclient.CommandFailed, nil, "Host stopped")
			gate = f.sent(Routine{ID: id}, "host-1")
		}
		if f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at IS NOT NULL AND asked_message_id=$1`, m.ID) != 1 {
			t.Fatal("lost the schedule while its gate was running")
		}
		f.answers(gate, quietGate)
		f.pass()
		f.requestState(m.ID, "done/routine")
		if f.count(`SELECT count(*) FROM bot_requests r JOIN bot_routine_firings g ON r.ended_by_id=g.id::text
 JOIN commands c ON c.id=g.gate_command_id WHERE r.asked_message_id=$1 AND g.routine_id=$2
 AND g.status='gate_skipped' AND g.turn_id IS NULL AND r.ended_at=c.finished_at`, m.ID, id) != 1 {
			t.Fatal("missing quiet firing evidence")
		}
		if f.toldAlerts() != "" {
			t.Fatal("quiet gate produced an alert")
		}
	}
}

func (f *engineFixture) quietCheckRetry(turn, id, kind string) string {
	f.t.Helper()
	f.agent("agent-check", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	f.collect(turn, nil)
	retry := f.str(`SELECT t.id::text FROM bot_turns t JOIN bot_routine_firings g ON g.turn_id=t.id
 WHERE t.retry_of_turn_id=$1 AND g.routine_id=$2 AND g.kind=$3`, turn, id, kind)
	// Done stamps the finish before the helper advances the clock.
	f.clock.Add(time.Second)
	f.does(retry, "agent-retry", "")
	f.pass()
	return retry
}

func TestRequestQuietRetryKeepsTheFiringItCameFrom(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"manual", "scheduled"} {
		t.Run(kind, func(t *testing.T) {
			// The gate's hour has passed on the database clock.
			f, m, id := scheduledRequestAgo(t, true, 2*time.Hour)
			f.exec(`UPDATE bot_routines SET gate_command='check',run_at=$2,next_at=$2 WHERE id=$1`, id, f.clock.Now().Add(2*time.Minute))
			gate := f.sent(Routine{ID: id}, "host-1")
			var turn string
			if kind == "manual" {
				f.answers(gate, failedGate)
				if f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id=$1 AND status='gate_failed'`, id) != 1 {
					t.Fatal("expected a failed scheduled gate")
				}
				f.clock.Add(70 * time.Minute)
				var err error
				turn, err = f.s.RunRoutine(f.ctx, f.ann, owner, "chief", id)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				f.answers(gate, wakingGate)
				turn = f.str(`SELECT turn_id::text FROM bot_routine_firings WHERE routine_id=$1 AND kind='scheduled'`, id)
			}
			f.atWork(turn, "agent-check")
			retry := f.quietCheckRetry(turn, id, kind)
			if kind == "scheduled" {
				f.requestState(m.ID, "done/routine")
				if f.str(`SELECT ended_by_id FROM bot_requests WHERE asked_message_id=$1`, m.ID) != retry {
					t.Fatal("the scheduled retry must account for the check")
				}
				return
			}
			f.requestState(m.ID, "open")
			if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1 AND waiting_on='answer'`, m.ID) != 1 {
				t.Fatal("a manual retry hid the missed check")
			}
		})
	}
}

func TestRequestManualCheckAfterScheduledQuietEnd(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"quiet", "quiet retry", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			f, m, id := scheduledRequest(t, true)
			f.exec(`UPDATE bot_routines SET overlap_policy='queue',run_at=$2,next_at=$2 WHERE id=$1`, id, f.clock.Now().Add(time.Minute))
			f.clock.Add(time.Minute)
			f.pass()
			scheduled := f.str(`SELECT turn_id::text FROM bot_routine_firings WHERE routine_id=$1 AND kind='scheduled'`, id)
			f.run(scheduled, "agent-scheduled")
			f.clock.Add(time.Second)
			manual, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", id)
			if err != nil {
				t.Fatal(err)
			}
			f.clock.Add(time.Second)
			f.says(scheduled, "")
			f.atWork(manual, "agent-check")
			f.requestState(m.ID, "open")
			f.clock.Add(time.Second)
			switch outcome {
			case "failed":
				// Inspect the failure before the engine has a chance to report it.
				f.finishRequestCheck(manual, "failed")
				if f.count(`SELECT count(*) FROM bot_request_facts WHERE asked_message_id=$1
 AND decision='open' AND waiting_on='answer' AND set_for_later_at IS NULL`, m.ID) != 1 {
					t.Fatal("the later failure still needs an answer")
				}
				return
			case "quiet retry":
				f.quietCheckRetry(manual, id, "manual")
			case "quiet":
				f.says(manual, "")
			}
			f.pass()
			f.requestState(m.ID, "done/routine")
			if f.str(`SELECT ended_by_id FROM bot_requests WHERE asked_message_id=$1`, m.ID) != scheduled {
				t.Fatal("only the scheduled check supplied the quiet end")
			}
		})
	}
}

func TestRequestUnprovedGateGetsAnHour(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"missing", "gate_failed", "gating"} {
		t.Run(status, func(t *testing.T) {
			// Both the request and its answer precede the scheduled slot.
			f, m, id := scheduledRequestAgo(t, true, 2*time.Hour)
			f.clock.Add(2 * time.Hour)
			f.exec(`UPDATE bot_routines SET gate_command='check',status='ended',next_at=NULL,
 run_at=now()-interval '59 minutes',updated_at=now() WHERE id=$1`, id)
			if status != "missing" {
				f.exec(`INSERT INTO bot_routine_firings(account_id,bot_id,routine_id,kind,slot,status)
 SELECT account_id,bot_id,id,'scheduled',run_at,$2 FROM bot_routines WHERE id=$1`, id, status)
			}
			if f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at IS NOT NULL AND asked_message_id=$1`, m.ID) != 1 {
				t.Fatal("lost the schedule before the hour")
			}
			f.exec(`WITH moved AS (UPDATE bot_routines SET run_at=now()-interval '61 minutes' WHERE id=$1 RETURNING *)
 UPDATE bot_routine_firings f SET slot=r.run_at FROM moved r WHERE f.routine_id=r.id`, id)
			f.wantRoutineAttention(m.ID)
		})
	}
}

func TestRequestScheduleNeedsAnAnswerAndNoOtherWork(t *testing.T) {
	t.Parallel()
	for _, answered := range []bool{false, true} {
		f, m, _ := scheduledRequest(t, answered)
		if answered {
			f.launched(m, 1)
		}
		if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1`, m.ID) != 1 ||
			f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at IS NOT NULL`) != 0 {
			t.Fatalf("answer=%v: lost ordinary open work", answered)
		}
	}
}

func TestRequestRemovedSchedule(t *testing.T) {
	t.Parallel()
	for _, historical := range []bool{false, true} {
		f, m, id := scheduledRequest(t, true)
		f.exec(`UPDATE bot_requests SET historical=$1`, historical)
		f.exec(`DELETE FROM bot_routines WHERE id=$1`, id)
		f.wantRoutineAttention(m.ID)
	}
}

func TestRequestSchedulingReplyIsNotAResultPost(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the timetable tomorrow", "agent-first")
	f.exec(`INSERT INTO bot_routines(account_id,bot_id,name,instructions,run_at,next_at,asked_message_id,created_at)
 SELECT account_id,bot_id,'Check','Check the timetable',now()+interval '1 day',now()+interval '1 day',id,created_at
 FROM bot_messages WHERE id=$1`, m.ID)
	f.clock.Add(time.Second)
	f.says(m.TurnID, "I scheduled the check.")
	f.pass()
	if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1 AND waiting_on='routine'`, m.ID) != 1 {
		t.Fatal("a reply in the scheduling turn hid the requested work")
	}
}

func TestRequestQuietManualCheckCannotCoverLostSlot(t *testing.T) {
	t.Parallel()
	for _, loss := range []string{"skipped", "removed"} {
		t.Run(loss, func(t *testing.T) {
			f := chief(t, true)
			f.useScheduleClock()
			m, _ := f.startChat("chief", "Check the timetable tomorrow", "agent-first")
			id := f.str(`INSERT INTO bot_routines(account_id,bot_id,name,instructions,run_at,next_at,asked_message_id,created_at,overlap_policy)
 SELECT account_id,bot_id,'Check','Check the timetable',$2,$2,id,created_at,'skip'
 FROM bot_messages WHERE id=$1 RETURNING id::text`, m.ID, f.clock.Now().Add(20*time.Second))
			f.clock.Add(time.Second)
			f.says(m.TurnID, "I scheduled the check.")
			manual, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", id)
			if err != nil {
				t.Fatal(err)
			}
			f.atWork(manual, "agent-manual")
			if loss == "removed" {
				f.exec(`DELETE FROM bot_routines WHERE id=$1`, id)
			} else {
				f.clock.Add(20 * time.Second)
				f.pass()
				if f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id=$1
 AND kind='scheduled' AND status='skipped' AND turn_id IS NULL`, id) != 1 {
					t.Fatal("the busy routine should have missed its slot")
				}
			}
			f.says(manual, "")
			f.pass()
			f.requestState(m.ID, "open")
			if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1 AND waiting_on='answer'`, m.ID) != 1 {
				t.Fatal("the scheduling reply did not report a result")
			}
		})
	}
}

func TestRequestLaterRoutineResult(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"reported", "no_change", "failed", "running", "queued"} {
		t.Run(outcome, func(t *testing.T) {
			f, m, id := scheduledRequest(t, true)
			f.exec(`UPDATE bot_routines SET status='ended',next_at=NULL,run_at=now()-interval '2 hours' WHERE id=$1`, id)
			turn := f.str(`INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,routine_id,created_by,status,created_at)
 SELECT r.account_id,r.bot_id,m.thread_id,'routine',r.id,'scheduler','queued',$2
 FROM bot_routines r JOIN bot_messages m ON m.id=r.asked_message_id WHERE r.id=$1 RETURNING id::text`, id, f.clock.Now())
			f.exec(`UPDATE bot_requests SET historical=true`)
			if outcome == "queued" {
				if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1`, m.ID) != 1 {
					t.Fatal("the overdue turn has not started")
				}
				return
			}
			f.exec(`UPDATE bot_turns SET status='running',host='host-1',started_at=$2 WHERE id=$1`, turn, f.clock.Now())
			if outcome == "running" {
				if f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at IS NOT NULL AND asked_message_id=$1`, m.ID) != 1 {
					t.Fatal("a running turn is not overdue")
				}
				return
			}
			status, result := "succeeded", outcome
			if outcome == "failed" {
				status = "failed"
			} else if outcome == "reported" {
				result = "replied"
				f.clock.Add(time.Second)
				f.requestPost(m.ID, turn)
			}
			f.clock.Add(time.Second)
			f.exec(`UPDATE bot_turns SET status=$2,outcome=$3,finished_at=$4,settled_at=$4 WHERE id=$1`, turn, status, result, f.clock.Now())
			if outcome == "failed" {
				f.wantRoutineAttention(m.ID)
				return
			}
			other := f.post("chief", "Another pickup")
			if _, err := f.e.reconcileRequests(f.ctx); err != nil {
				t.Fatal(err)
			}
			f.requestState(other.ID, "open")
			if outcome == "reported" {
				f.requestState(m.ID, "done/answer")
			} else {
				f.requestState(m.ID, "done/routine")
				if f.count1(`SELECT ended_by_id FROM bot_requests WHERE asked_message_id=$1`, m.ID) != turn {
					t.Fatal("wrong quiet turn")
				}
			}
			if f.toldAlerts() != "" {
				t.Fatal("unexpected notice")
			}
		})
	}
}

func TestRequestScheduledTurnKeepsResultNotice(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"told", "quiet", "failed", "closed by hand"} {
		t.Run(outcome, func(t *testing.T) {
			f, m, id := scheduledRequest(t, outcome != "closed by hand")
			if outcome == "closed by hand" {
				next, a := f.startChat("chief", "Leave that pickup scheduled", "agent-next")
				has(t, "prior request", a.TurnPrompt, openRequestsHeader, "Arrange a pickup")
				if err := f.decide(next.TurnID, m.ID, "done", "Arranged"); err != nil {
					t.Fatal(err)
				}
				f.says(next.TurnID, "")
				f.requestState(m.ID, "done/bot")
			}
			f.exec(`UPDATE bot_routines SET run_at=$2,next_at=$2 WHERE id=$1`, id, f.clock.Now().Add(time.Minute))
			f.clock.Add(2 * time.Minute)
			f.pass()
			turn := f.str(`SELECT id::text FROM bot_turns WHERE routine_id=$1`, id)
			if outcome == "failed" {
				f.run(turn, "agent-pickup")
				if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "Route closed"); err != nil {
					t.Fatal(err)
				}
				f.clock.Add(2 * time.Second)
				f.pass()
				f.collect(turn, nil)
				f.pass()
				wake := f.count1(`SELECT turn_id::text FROM bot_messages WHERE asked_message_id=$1 AND untold`, m.ID)
				f.does(wake, "agent-report", "")
				f.requestState(m.ID, "open")
			} else if outcome == "told" {
				f.does(turn, "agent-pickup", "Pickup confirmed.")
				f.requestState(m.ID, "done/answer")
			} else {
				f.does(turn, "agent-pickup", "")
				if outcome == "quiet" {
					f.requestState(m.ID, "done/routine")
				} else {
					f.requestState(m.ID, "done/bot")
				}
			}
			f.passesAfter(20 * time.Minute)
			wantAlerts := 0
			if outcome == "told" {
				wantAlerts = 1
			}
			if f.count(`SELECT count(*) FROM bot_turns WHERE routine_id=$1`, id) != 1 ||
				f.count(`SELECT count(*) FROM notification_events WHERE kind='bot_alert'`) != wantAlerts {
				t.Fatalf("expected one scheduled turn and %d alerts, got %q", wantAlerts, f.toldAlerts())
			}
		})
	}
}

func TestRequestQuietRecurringCheckKeepsOwnerStop(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m := f.post("chief", "Watch for openings")
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Minute)
	f.exec(`WITH schedule AS (
 INSERT INTO bot_routines(account_id,bot_id,name,instructions,every_seconds,asked_message_id)
 SELECT account_id,bot_id,'Watch','Look again',3600,id FROM bot_messages WHERE id=$1 RETURNING *)
 INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,routine_id,created_by,host,status,outcome,finished_at,settled_at,asked_message_id)
 SELECT r.account_id,r.bot_id,m.thread_id,'routine',r.id,'scheduler','host-1','succeeded','no_change',$2,$2,m.id
 FROM schedule r JOIN bot_messages m ON m.id=r.asked_message_id`, m.ID, f.clock.Now())
	if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1 AND owner_stopped_at IS NOT NULL`, m.ID) != 1 {
		t.Fatal("a quiet repeating check erased the stop")
	}
}

// Model a scheduled dispatch on the fixture clock. A running check may
// schedule its successor or remove itself before it finishes.
func (f *engineFixture) beginRequestCheck(id string) string {
	f.t.Helper()
	f.clock.Add(time.Second)
	f.exec(`UPDATE bot_routines SET status='ended',next_at=NULL,run_at=$2,updated_at=$2 WHERE id=$1`, id, f.clock.Now())
	return f.str(`INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,routine_id,created_by,host,status,created_at,started_at)
 SELECT r.account_id,r.bot_id,h.id,'routine',r.id,'scheduler','host-1','running',$2,$2
 FROM bot_routines r JOIN bot_threads h ON h.bot_id=r.bot_id AND h.is_default WHERE r.id=$1 RETURNING id::text`, id, f.clock.Now())
}

func (f *engineFixture) finishRequestCheck(turn, outcome string) {
	f.t.Helper()
	f.clock.Add(time.Second)
	f.exec(`UPDATE bot_turns SET status=CASE WHEN $2='failed' THEN 'failed' ELSE 'succeeded' END,
 outcome=$2,finished_at=$3,settled_at=$3 WHERE id=$1`, turn, outcome, f.clock.Now())
}

func TestRequestInterimPostBeforeRunEnd(t *testing.T) {
	t.Parallel()
	f, m, id := scheduledRequest(t, true)
	run := f.launched(m, 1)
	f.clock.Add(time.Minute)
	f.exec(`UPDATE workflow_runs SET status='succeeded',finished_at=$2 WHERE id=$1`, run, f.clock.Now())
	if f.count(`SELECT count(*) FROM bot_open_requests WHERE routine_id=$1`, id) != 1 {
		t.Error("a post before the run ended hid the request")
	}
	f.finishRequestCheck(f.beginRequestCheck(id), "no_change")
	if got := f.str(`SELECT decision FROM bot_request_facts WHERE asked_message_id=$1`, m.ID); got != "open" {
		t.Fatalf("the quiet check cannot report a later run: %s", got)
	}
}

func TestRequestCheckDeletesItself(t *testing.T) {
	t.Parallel()
	for _, result := range []string{"no_change", "notified"} {
		t.Run(result, func(t *testing.T) {
			f, m, id := scheduledRequest(t, true)
			turn := f.beginRequestCheck(id)
			if result == "notified" {
				f.clock.Add(time.Second)
				f.requestPost(m.ID, turn)
			}
			if err := f.s.HostDeleteRoutine(f.ctx, f.ann, "host-1", turn, id); err != nil {
				t.Fatal(err)
			}
			if f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at IS NOT NULL AND routine_id=$1`, id) != 1 {
				t.Error("lost the running check")
			}
			f.finishRequestCheck(turn, result)
			if _, err := f.e.reconcileRequests(f.ctx); err != nil {
				t.Fatal(err)
			}
			if result == "notified" {
				f.requestState(m.ID, "done/answer")
			} else {
				f.requestState(m.ID, "done/routine")
			}
		})
	}
}

func (f *engineFixture) nextRequestCheck(turn string) string {
	f.t.Helper()
	f.clock.Add(time.Second)
	at := f.clock.Now().Add(24 * time.Hour).Format(time.RFC3339)
	r, err := f.s.HostCreateRoutine(f.ctx, f.ann, "host-1", turn, RoutineSpec{
		Name: str("Follow up"), Instructions: str("Check the route"), At: &at,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return r.ID
}

func TestRequestPostedBeforeScheduleInSameTurn(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	f.useScheduleClock()
	m, _ := f.startChat("chief", "Arrange a ride", "agent-first")
	f.requestPost(m.ID, m.TurnID)
	id := f.nextRequestCheck(m.TurnID)
	f.says(m.TurnID, "")
	if f.count(`SELECT count(*) FROM bot_pending_requests WHERE routine_id=$1 AND set_for_later_at>now()`, id) != 1 {
		t.Fatal("same-turn result lost")
	}
}

func TestRequestChainOfQuietChecks(t *testing.T) {
	t.Parallel()
	f, m, id := scheduledRequest(t, true)
	for range 2 {
		turn := f.beginRequestCheck(id)
		id = f.nextRequestCheck(turn)
		f.finishRequestCheck(turn, "no_change")
		if f.count(`SELECT count(*) FROM bot_pending_requests l JOIN bot_routines r ON r.id=l.routine_id
 WHERE r.id=$1 AND l.set_for_later_at=r.run_at`, id) != 1 {
			t.Fatal("lost the answer or the new schedule time")
		}
	}
	last := f.beginRequestCheck(id)
	f.finishRequestCheck(last, "no_change")
	if f.count(`SELECT count(*) FROM bot_request_facts WHERE asked_message_id=$1 AND decision='done'
 AND ended_by_kind='routine' AND ended_by_id=$2`, m.ID, last) != 1 {
		t.Fatal("the last quiet turn did not finish the chain")
	}
}

func TestRequestLostCheckBesideAnother(t *testing.T) {
	t.Parallel()
	for _, loss := range []string{"failed", "removed", "overdue", "answered"} {
		t.Run(loss, func(t *testing.T) {
			f, m, first := scheduledRequest(t, true)
			second := f.str(`INSERT INTO bot_routines(account_id,bot_id,name,instructions,run_at,next_at,asked_message_id,created_at)
 SELECT account_id,bot_id,'Return',instructions,run_at,next_at,asked_message_id,created_at
 FROM bot_routines WHERE id=$1 RETURNING id::text`, first)
			f.exec(`UPDATE bot_requests SET historical=true`)
			switch loss {
			case "removed":
				f.exec(`DELETE FROM bot_routines WHERE id=$1`, first)
				var removed time.Time
				if err := f.d.Owner.QueryRow(f.ctx, `SELECT removed_at FROM bot_request_removed_routines WHERE id=$1`, first).Scan(&removed); err != nil {
					t.Fatal(err)
				}
				f.clock.Add(removed.Sub(f.clock.Now()))
			case "overdue":
				f.exec(`UPDATE bot_routines SET run_at=now()-interval '2 hours' WHERE id=$1`, first)
			default:
				f.finishRequestCheck(f.beginRequestCheck(first), "failed")
			}
			if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1`, m.ID) != 1 {
				t.Error("a sibling hid the lost check")
			}
			if loss == "overdue" {
				// The slot was missed without starting. The remaining
				// sibling must still be plain open after dispatch ends.
				f.exec(`UPDATE bot_routines SET status='ended',next_at=NULL,updated_at=$2 WHERE id=$1`, first, f.clock.Now())
				if f.count(`SELECT count(*) FROM bot_open_requests WHERE routine_id=$1`, second) != 1 {
					t.Error("a missed slot was hidden after expiry")
				}
			}
			if loss == "answered" {
				f.clock.Add(time.Second)
				f.requestPost(m.ID, m.TurnID)
				if f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at IS NOT NULL AND routine_id=$1`, second) != 1 {
					t.Fatal("a later answer should allow the remaining check")
				}
			}
			f.finishRequestCheck(f.beginRequestCheck(second), "no_change")
			want := "open"
			if loss == "answered" {
				want = "done"
			}
			if f.count(`SELECT count(*) FROM bot_request_facts WHERE asked_message_id=$1 AND decision=$2
 AND set_for_later_at IS NULL`, m.ID, want) != 1 {
				t.Fatalf("after the quiet sibling, want %s", want)
			}
		})
	}
}

func TestRequestArchiveWithPendingCheck(t *testing.T) {
	t.Parallel()
	for _, carried := range []bool{false, true} {
		f, m, id := scheduledRequest(t, true)
		var worker Bot
		if carried {
			worker = f.onBot("scout", "Scout")
			f.exec(`UPDATE bot_routines SET bot_id=$2 WHERE id=$1`, id, worker.ID)
		}
		if err := f.s.Delete(f.ctx, f.ann, owner, "chief"); err != nil {
			t.Fatal(err)
		}
		if carried {
			f.requestState(m.ID, "open")
			if f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at IS NOT NULL AND carrier_bot_id=$1 AND routine_id=$2`, worker.ID, id) != 1 {
				t.Fatal("lost the live carrier")
			}
			continue
		}
		f.requestState(m.ID, "dropped/archive")
		if f.count(`SELECT count(*) FROM bot_unseen_request_drops WHERE asked_message_id=$1 AND why='Bot archived'`, m.ID) != 1 {
			t.Fatal("the owner cannot see why the scheduled check was lost")
		}
		if err := f.s.SeeRequestDrop(f.ctx, f.ann, m.BotID, m.ID); err != nil {
			t.Fatal(err)
		}
		if f.count(`SELECT count(*) FROM bot_unseen_request_drops`) != 0 {
			t.Fatal("archive explanation remained after acknowledgment")
		}
	}
}

func TestRequestPausedBotMissesCheck(t *testing.T) {
	t.Parallel()
	f, m, id := scheduledRequest(t, true)
	f.exec(`UPDATE bots SET status='paused' WHERE id=$1`, m.BotID)
	f.exec(`UPDATE bot_routines SET run_at=now()-interval '61 minutes' WHERE id=$1`, id)
	f.wantRoutineAttention(m.ID)
}

func TestRequestCommsResultBeforeTurnEnd(t *testing.T) {
	t.Parallel()
	for _, otherWork := range []bool{false, true} {
		f, m, id := scheduledRequest(t, false)
		turn := f.str(`INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,host,status,asked_message_id,created_at)
 SELECT account_id,bot_id,thread_id,'comms','host-1','running',id,$2
 FROM bot_messages WHERE id=$1 RETURNING id::text`, m.ID, f.clock.Now())
		f.requestPost(m.ID, turn)
		f.clock.Add(time.Second)
		f.exec(`UPDATE bot_routines SET created_by='turn:'||$2::text,created_at=$3 WHERE id=$1`, id, turn, f.clock.Now())
		if otherWork {
			run := f.launched(m, 1)
			f.exec(`UPDATE workflow_runs SET status='succeeded',finished_at=$2 WHERE id=$1`, run, f.clock.Now())
		}
		f.finishRequestCheck(turn, "notified")
		if marked := f.count(`SELECT count(*) FROM bot_pending_requests WHERE set_for_later_at IS NOT NULL AND routine_id=$1`, id) == 1; marked == otherWork {
			t.Fatalf("other work ended after post=%v, marked=%v", otherWork, marked)
		}
		f.finishRequestCheck(f.beginRequestCheck(id), "no_change")
		if done := f.count(`SELECT count(*) FROM bot_request_facts WHERE asked_message_id=$1 AND decision='done'`, m.ID) == 1; done == otherWork {
			t.Fatalf("other work ended after post=%v, done=%v", otherWork, done)
		}
	}
}

func (f *engineFixture) finishOneOfTwoChecks(bot string) string {
	f.t.Helper()
	add := func(name string) string {
		return f.str(`INSERT INTO bot_routines(account_id,bot_id,name,instructions,run_at,next_at,asked_message_id,created_at)
 SELECT account_id,$1,$2,'Check again',now()+interval '1 day',now()+interval '1 day',asked_message_id,$3
 FROM bot_requests RETURNING id::text`, bot, name, f.clock.Now())
	}
	remaining := add("Later")
	f.finishRequestCheck(f.beginRequestCheck(add("First")), "no_change")
	return remaining
}

func TestRequestLostCheckKeepsFailedRunAlert(t *testing.T) {
	t.Parallel()
	for _, lost := range []string{"removed", "failed", "failed in quiet hours"} {
		t.Run(lost, func(t *testing.T) {
			f := newRunsFixture(t, true)
			f.useScheduleClock()
			run := f.startedFor("Check both routes")[0]
			check := f.finishOneOfTwoChecks(f.b.ID)
			f.clock.Add(time.Second)
			f.ends(run, "failed", "Interrupted")
			f.settled()
			f.does(f.queued(f.b.workThread()), "agent-result", "")
			if lost == "removed" {
				f.exec(`DELETE FROM bot_routines WHERE id=$1`, check)
			} else {
				f.finishRequestCheck(f.beginRequestCheck(check), "failed")
			}
			if lost == "failed in quiet hours" {
				f.quietFor(15 * time.Minute)
			}
			f.passesAfter(20 * time.Minute)
			if f.count(`SELECT count(*) FROM notification_events WHERE kind='bot_alert' AND title LIKE '%could not finish%'`) != 1 {
				t.Fatalf("expected one failed-run notice, got %q", f.toldAlerts())
			}
			if f.count(`SELECT count(*) FROM bot_messages WHERE untold`) != 0 {
				t.Fatal("woke the bot again after its failed-run recovery")
			}
		})
	}
}

func TestRequestLostCheckKeepsSilentHandOnWake(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.useScheduleClock()
	f.does(f.hand(DelegateOptions{}), "agent-check", "")
	remaining := f.finishOneOfTwoChecks(f.scout.ID)
	f.exec(`DELETE FROM bot_routines WHERE id=$1`, remaining)
	f.later(silentAfter + time.Minute)
	f.want("unanswered hand-on", 0, 1)
}

func TestRequestRunningCheckWithSuccessor(t *testing.T) {
	t.Parallel()
	f, m, id := scheduledRequest(t, true)
	parent := f.beginRequestCheck(id)
	child := f.nextRequestCheck(parent)
	if f.count(`SELECT count(*) FROM bot_pending_requests l JOIN bot_routines r ON r.id=l.routine_id
 WHERE l.asked_message_id=$1 AND r.id=$2 AND l.set_for_later_at=r.run_at`, m.ID, child) != 1 ||
		f.count(`SELECT count(*) FROM bot_open_requests`) != 0 {
		t.Fatal("scheduling the next check interrupted the mark")
	}
	f.exec(`UPDATE bot_routines SET created_by='' WHERE id=$1`, child)
	if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1`, m.ID) != 1 {
		t.Fatal("an unrelated check was mistaken for a successor")
	}
}

func TestRequestPausedWorkKeepsSilentEndNotice(t *testing.T) {
	t.Parallel()
	for _, work := range []string{"goal", "routine"} {
		t.Run(work, func(t *testing.T) {
			f := newAskedFixture(t)
			turn := f.hand(DelegateOptions{})
			if work == "goal" {
				f.exec(`INSERT INTO bot_goals(account_id,bot_id,thread_id,title,objective,status,asked_message_id)
 VALUES($1,$2,$3,'Route','Check access','paused',$4)`, f.ann, f.scout.ID, f.scout.DefaultThreadID, f.asked.ID)
			} else {
				f.exec(`INSERT INTO bot_routines(account_id,bot_id,name,instructions,status,run_at,asked_message_id)
 VALUES($1,$2,'Route','Check access','paused',now()+interval '1 day',$3)`, f.ann, f.scout.ID, f.asked.ID)
			}
			f.silentRecovery(turn)
			f.later(2 * silentAfter)
			f.later(2 * silentAfter)
			f.want("paused work", 1, 1)
			if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1 AND waiting_on=$2`, f.asked.ID, work) != 1 {
				t.Fatal("paused work must still be listed")
			}
		})
	}
}
