package bot

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func (f *runsFixture) cancelByOwner(id string) {
	f.t.Helper()
	f.ends(id, "canceled", "Stop")
	f.exec(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,text,caller)
 VALUES($1,$2,$3,'cancel','Stop','{"kind":"browser"}')`, id, f.ann, f.clock.Now())
}

func (f *runsFixture) deliveries(run string) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM (
 SELECT message_id FROM bot_run_outcomes WHERE run_id=$1 AND bot_id=$2
 UNION ALL SELECT message_id FROM bot_run_wakes WHERE run_id=$1 AND bot_id=$2 AND kind='ended'
 ) d WHERE message_id IS NOT NULL`, run, f.b.ID)
}

func TestRequestCatchUpOnlyFindsUntoldLinkedRuns(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	linked := f.startedFor("First", "Second")
	unrelated := f.owned("Unrelated")
	for _, run := range append(linked, unrelated) {
		f.ends(run, "failed", "Stopped")
	}
	f.clock.Add(21 * 24 * time.Hour)
	// None of these runs is in the normal six-hour window. Both linked
	// outcomes, including the one hidden by the other, must survive restart.
	f.e = NewEngine(f.s)
	f.pass()
	f.pass()
	if a, b, c := f.deliveries(linked[0]), f.deliveries(linked[1]), f.deliveries(unrelated); a != 1 || b != 1 || c != 0 {
		t.Fatalf("wake counts %d, %d, %d", a, b, c)
	}
}

func TestRequestClosedRunStillReachesOwnerBot(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"withdrawn", "stopped turn", "done", "drop", "launch after closure", "single thread"} {
		t.Run(name, func(t *testing.T) {
			f := newRunsFixture(t, name != "single thread")
			m, _ := f.startChat("helper", "Check the trail", "agent-1")
			start := func() string {
				run := f.owned("Find the path")
				f.exec(`INSERT INTO audit(grant_id,account_id,run_id,action,permission,agent_id,at,actor_kind,turn_id)
 SELECT id,$1,$2,'grant.use','launch','agent-1',$3,'bot_turn',$4 FROM agent_approval_tokens LIMIT 1`, f.ann, run, f.clock.Now(), m.TurnID)
				return run
			}
			var run string
			if name != "launch after closure" {
				run = start()
			}
			switch name {
			case "done", "drop":
				if err := f.decide(m.TurnID, m.ID, name, "Handled elsewhere"); err != nil {
					t.Fatal(err)
				}
			case "stopped turn":
				f.exec(`UPDATE bot_turns SET status='canceled',canceled_by='account:owner',finished_at=$2,settled_at=$2 WHERE id=$1`, m.TurnID, f.clock.Now())
			default:
				if err := f.s.DismissRequest(f.ctx, f.ann, "helper", m.ID); err != nil {
					t.Fatal(err)
				}
			}
			if run == "" {
				run = start()
			}
			if name != "stopped turn" {
				f.says(m.TurnID, "Underway.")
			}
			f.pass()
			if name == "stopped turn" {
				f.requestState(m.ID, "open")
			} else if f.count(`SELECT count(*) FROM bot_requests WHERE ended_at IS NOT NULL`) != 1 {
				t.Fatal("request still open")
			}
			f.ends(run, "failed", "Interrupted")
			f.settled()
			f.settled()
			if n := f.deliveries(run); n != 1 {
				t.Fatalf("deliveries %d", n)
			}
			body := f.wantWakes("ordinary outcome", 1)[0]
			has(t, "ordinary wake", body, run, "Interrupted")
			hasNot(t, "ordinary wake", body, "still open")
		})
	}
}

func TestRequestEvidenceNamesWaitingRoutine(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	run := f.startedFor("Check access")[0]
	f.ends(run, "succeeded", "")
	id := f.str(`INSERT INTO bot_routines(account_id,bot_id,name,instructions,run_at,next_at,asked_message_id)
 SELECT account_id,bot_id,'Return','Check again',now()+interval '1 hour',now()+interval '1 hour',asked_message_id
 FROM bot_requests RETURNING id::text`)
	if got := f.str(`SELECT routine_id::text FROM bot_open_requests WHERE waiting_on='routine' AND run_id IS NULL AND goal_id IS NULL`); got != id {
		t.Fatalf("routine %s", got)
	}
}

func TestRequestEvidenceForASharedTurn(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	target := f.owned("Prerequisite")
	f.clock.Add(time.Minute)
	run := f.startedFor("First task")[0]
	f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,turn_id,body,created_at)
 SELECT account_id,bot_id,thread_id,'user','owner',turn_id,'Second task',created_at FROM bot_messages WHERE origin_class='owner' LIMIT 1`)
	f.exec(`WITH routine AS (
 INSERT INTO bot_routines(account_id,bot_id,name,instructions,run_at,status,asked_message_id)
 SELECT account_id,bot_id,'Return','Check again',now(),'ended',id FROM bot_messages WHERE origin_class='owner' ORDER BY id DESC LIMIT 1
 RETURNING *), worked AS (
 INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,routine_id,host,status,finished_at,settled_at,created_by,asked_message_id)
 SELECT r.account_id,r.bot_id,m.thread_id,'routine',r.id,'host-1','succeeded',now(),now(),'scheduler',m.id FROM routine r JOIN bot_messages m ON m.id=r.asked_message_id RETURNING *),
 channel AS (INSERT INTO comms_channels(account_id,slug,name) SELECT account_id,'general','General' FROM worked RETURNING *),
 topic AS (INSERT INTO comms_topics(account_id,channel_id,title) SELECT account_id,id,'Check' FROM channel RETURNING id)
 INSERT INTO comms_messages(account_id,topic_id,sender_type,sender_bot_id,turn_id,body,refs)
 SELECT w.account_id,p.id,'bot',w.bot_id,w.id,'Still waiting',jsonb_build_array(jsonb_build_object('kind','run','id',$1::text)) FROM topic p, worked w`, target)
	if got := f.str(`SELECT run_id::text FROM bot_open_requests ORDER BY asked_message_id DESC LIMIT 1`); got != target {
		t.Fatalf("got %s, expected the verified prerequisite, not the shared launch %s", got, run)
	}
	f.ends(run, "succeeded", "")
	if f.count(`SELECT count(*) FROM bot_request_facts WHERE waiting_on='run'`) != 0 {
		t.Fatal("a reference alone kept the request open")
	}
}

func TestRequestSiblingStaysOpenAfterOwnerCancel(t *testing.T) {
	t.Parallel()
	for _, cohort := range []string{"historical", "new"} {
		t.Run(cohort, func(t *testing.T) {
			f := newRunsFixture(t, true)
			runs := f.startedFor("East", "West")
			f.exec(`UPDATE bot_requests SET historical=$1`, cohort == "historical")
			f.cancelByOwner(runs[1])
			// Check the backfill decision itself. Reconciliation keeps an
			// already open row even when the historical verdict is unknown.
			if f.count(`SELECT count(*) FROM bot_request_facts WHERE decision='open'
 AND waiting_on='run' AND run_id=$1 AND owner_stopped_at IS NULL`, runs[0]) != 1 {
				t.Fatal("the live sibling must still carry the request")
			}
			f.settled()
			if f.count(`SELECT count(*) FROM bot_open_requests WHERE run_id=$1`, runs[0]) != 1 || f.deliveries(runs[1]) != 1 {
				t.Fatal("lost the live sibling or the cancellation")
			}
		})
	}
}

func TestRequestCancelOneOfTwoRuns(t *testing.T) {
	t.Parallel()
	for _, duringGroup := range []bool{true, false} {
		f := newRunsFixture(t, true)
		runs := f.startedFor("East", "West")
		if duringGroup {
			f.ends(runs[0], "succeeded", "")
			f.clock.Add(time.Second)
			f.pass()
		}
		f.cancelByOwner(runs[1])
		f.pass()
		if !duringGroup {
			if got := f.str(`SELECT run_id::text FROM bot_open_requests`); got != runs[0] {
				t.Fatalf("remaining work %s", got)
			}
			f.clock.Add(time.Second)
			f.ends(runs[0], "succeeded", "")
		}
		f.settled()
		f.settled()
		if a, b := f.deliveries(runs[0]), f.deliveries(runs[1]); a != 1 || b != 1 {
			t.Fatalf("during group %v: deliveries %d and %d", duringGroup, a, b)
		}
	}
}

func TestRequestDoneFromListBeforeRunEnds(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	run := f.startedFor("Check the road")[0]
	asked := int64(f.count(`SELECT asked_message_id FROM bot_open_requests WHERE run_id=$1`, run))
	next, a := f.startChat("helper", "Another route", "agent-next")
	has(t, "prior request", a.TurnPrompt, openRequestsHeader, "Paint the house")
	if err := f.decide(next.TurnID, asked, "done", "Separate work"); err != nil {
		t.Fatal(err)
	}
	f.says(next.TurnID, "")
	f.requestState(asked, "done/bot")
	if got := f.str(`SELECT status FROM workflow_runs WHERE id=$1`, run); got != "running" {
		t.Fatalf("run status %s", got)
	}
	f.ends(run, "succeeded", "")
	f.settled()
	f.settled()
	if f.deliveries(run) != 1 || f.toldAlerts() != "" {
		t.Fatal("expected one ordinary wake and no alert")
	}
	f.requestState(asked, "done/bot")
}

func TestRequestOwnerCancelIsInformationOnly(t *testing.T) {
	t.Parallel()
	for _, main := range []bool{false, true} {
		for _, name := range []string{"without request", "closed", "quiet", "failed", "provider failure", "timeout", "two"} {
			t.Run(name, func(t *testing.T) {
				f := newRunsFixture(t, main)
				var runs []string
				switch name {
				case "without request":
					runs = []string{f.owned("North")}
				case "two":
					runs = f.startedFor("North", "South")
				default:
					runs = f.startedFor("North")
				}
				if name == "closed" {
					id := int64(f.count(`SELECT asked_message_id FROM bot_requests`))
					if err := f.s.DismissRequest(f.ctx, f.ann, "helper", id); err != nil {
						t.Fatal(err)
					}
				}
				for _, id := range runs {
					f.cancelByOwner(id)
				}
				f.settled()
				f.settled()
				table := "bot_run_wakes"
				if main && name != "without request" {
					table = "bot_run_outcomes"
				}
				turn := f.str(`SELECT DISTINCT t.id::text FROM ` + table + ` w JOIN bot_messages m ON m.id=w.message_id
 JOIN bot_turns t ON t.id=m.turn_id WHERE t.asked_message_id IS NULL AND NOT t.reports AND m.asked_message_id IS NULL`)
				a := f.run(turn, "agent-stop")
				for _, id := range runs {
					has(t, "owner stop", a.TurnPrompt, "The owner canceled run "+id+". Do not start it again unless they ask.")
				}
				hasNot(t, "owner stop", a.TurnPrompt, "try again", "is still open", openRequestsHeader)
				if name == "provider failure" {
					f.agent("agent-stop", "idle", 1, "API Error: 503 Service Unavailable")
					for range 2 {
						f.clock.Add(2 * time.Second)
						f.pass()
					}
					f.landCollects()
					if got := f.str(`SELECT status FROM bot_turns WHERE id=$1`, turn); got != "failed" {
						t.Fatalf("provider failure ended as %s", got)
					}
				} else if name == "timeout" {
					f.works("agent-stop", 21*time.Minute)
					if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND timed_out`, turn) != 1 {
						t.Fatal("the cancellation wake did not time out")
					}
				} else if name == "failed" {
					if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "Interrupted"); err != nil {
						t.Fatal(err)
					}
					f.clock.Add(2 * time.Second)
					f.pass()
					f.collect(turn, nil)
				} else {
					f.says(turn, "")
				}
				f.passesAfter(20 * time.Minute)
				for _, id := range runs {
					if f.deliveries(id) != 1 {
						t.Fatal("expected just one cancellation")
					}
				}
				if name != "closed" && name != "without request" &&
					f.count(`SELECT count(*) FROM bot_open_requests WHERE owner_stopped_at IS NOT NULL`) != 1 {
					t.Fatal("wake changed the stop")
				}
				if f.toldAlerts() != "" || f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id IS NOT NULL`) != 0 {
					t.Fatal("cancellation prompted a retry or alert")
				}
			})
		}
	}
}

func TestRequestOwnerCancelWaitsForStart(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"offline", "refused", "expired"} {
		t.Run(name, func(t *testing.T) {
			f := newRunsFixture(t, true)
			run := f.startedFor("North")[0]
			if name == "offline" {
				f.exec(`UPDATE hosts SET connected=false`)
			}
			f.cancelByOwner(run)
			f.settled()
			f.pass()
			id := f.str(`SELECT id::text FROM bot_turns WHERE created_by=$1`, ownerCancelAuthor)
			if name == "offline" {
				f.passesAfter(alertAfter + time.Minute)
				f.exec(`UPDATE hosts SET connected=true`)
			} else {
				f.refuse(noEnv)
				if name == "expired" {
					f.clock.Add(startRetryFor)
				} else {
					f.clock.Add(startRetryFirst)
				}
			}
			if turn, _ := f.turn(id); turn.Status != TurnQueued || f.toldAlerts() != "" {
				t.Fatalf("waiting for delivery: %+v", turn)
			}
			f.pass()
			if name == "expired" {
				f.refuse(noEnv)
				if turn, _ := f.turn(id); turn.Status != TurnFailed {
					t.Fatal("retried past the start deadline")
				}
			} else {
				a := f.run(id, "agent-stop")
				has(t, "cancellation", a.TurnPrompt, "The owner canceled run "+run)
				f.says(id, "")
			}
			f.passesAfter(alertAfter + time.Minute)
			if f.toldAlerts() != "" || f.deliveries(run) != 1 ||
				f.count(`SELECT count(*) FROM bot_turns WHERE created_by=$1 OR retry_of_turn_id=$2`, ownerCancelAuthor, id) != 1 {
				t.Fatal("duplicate cancellation or unexpected notice")
			}
		})
	}
}

func TestRequestOwnerWakeDoesNotSettleLauncherDelivery(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	run := f.startedFor("North")[0]
	other := f.botOff(f.ann, "worker")
	f.exec(`UPDATE workflow_runs SET owner_bot_id=$2,owner_bot_slug='worker' WHERE id=$1`, run, other.ID)
	f.exec(`UPDATE bots SET status='paused',is_primary=false WHERE id=$1`, f.b.ID)
	f.clock.Add(time.Second)
	f.ends(run, "succeeded", "")
	f.settled()
	if f.count(`SELECT count(*) FROM bot_run_wakes WHERE run_id=$1 AND bot_id=$2 AND kind='ended'
 AND message_id IS NOT NULL`, run, other.ID) != 1 || f.deliveries(run) != 0 {
		t.Fatal("expected only the run owner to hear the end")
	}
	if f.count(`SELECT count(*) FROM bot_request_facts WHERE $1=ANY(untold_run_ids)`, run) != 1 {
		t.Fatal("the launcher is still owed the result")
	}
	f.clock.Add(7 * time.Hour)
	f.exec(`UPDATE bots SET status='active' WHERE id=$1`, f.b.ID)
	f.pass()
	f.pass()
	if f.deliveries(run) != 1 {
		t.Fatal("expected one catch-up for the launcher")
	}
}

func TestRequestOwnerCancelDeliveryFollowsRunOwner(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"different owner", "no recipient"} {
		t.Run(name, func(t *testing.T) {
			f := newRunsFixture(t, name == "different owner")
			run := f.startedFor("North")[0]
			var recipient string
			if name == "different owner" {
				recipient = f.botOff(f.ann, "worker").ID
				f.exec(`UPDATE workflow_runs SET owner_bot_id=$2, owner_bot_slug='worker' WHERE id=$1`, run, recipient)
			} else {
				f.exec(`UPDATE workflow_runs SET owner_bot_id=NULL, owner_bot_slug='' WHERE id=$1`, run)
			}
			f.cancelByOwner(run)
			if recipient != "" && f.count(`SELECT count(*) FROM bot_request_facts WHERE $1=ANY(untold_run_ids)`, run) != 1 {
				t.Fatal("the owner is still owed the cancellation")
			}
			f.settled()
			f.settled()
			if recipient != "" {
				if f.count(`SELECT count(*) FROM bot_run_wakes WHERE run_id=$1 AND bot_id=$2
 AND kind='ended' AND message_id IS NOT NULL`, run, recipient) != 1 {
					t.Fatal("the run owner missed its wake")
				}
			}
			if f.deliveries(run) != 0 || f.toldAlerts() != "" ||
				f.count(`SELECT count(*) FROM bot_request_facts WHERE decision='open'
 AND owner_stopped_at IS NOT NULL AND cardinality(untold_run_ids)=0`) != 1 {
				t.Fatal("the launcher still expects a delivery")
			}
		})
	}
}

func TestRequestArchivedRunOwnerIsNotOwedAStop(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	run := f.startedFor("North")[0]
	b := f.botOff(f.ann, "worker")
	f.exec(`UPDATE workflow_runs SET owner_bot_id=$2,owner_bot_slug='worker' WHERE id=$1`, run, b.ID)
	f.cancelByOwner(run)
	f.clock.Add(time.Minute)
	if err := f.s.Delete(f.ctx, f.ann, owner, b.Slug); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"archived", "restored"} {
		if state == "restored" {
			f.clock.Add(time.Minute)
			if _, err := f.s.Unarchive(f.ctx, f.ann, owner, b.ID, b.Slug); err != nil {
				t.Fatal(err)
			}
		}
		f.settled()
		if f.count(`SELECT count(*) FROM bot_request_facts WHERE owner_stopped_at IS NOT NULL
 AND cardinality(untold_run_ids)=0`) != 1 || f.count(`SELECT count(*) FROM bot_run_wakes WHERE run_id=$1`, run) != 0 ||
			f.deliveries(run) != 0 || f.toldAlerts() != "" {
			t.Fatalf("%s bot still due a cancellation", state)
		}
	}
}

// A second failure could post immediately. End without a reply so only
// the silent-end pass can send the notice.
func (f *askedFixture) silentRecovery(worker string) {
	f.t.Helper()
	f.does(worker, "agent-worker", "Checked.")
	f.fails(f.heard(), "agent-first", "Interrupted")
	recovery := f.heard()
	f.pass()
	f.run(recovery, "agent-next")
	f.end(recovery, nil)
	f.want("before the silent interval", 0, 1)
}

func TestRequestRefusedLaunchDoesNotDelaySilentEnd(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	worker := f.hand(DelegateOptions{})
	f.silentRecovery(worker)
	run := f.launched(Message{TurnID: worker}, 1)
	dbtest.EditAudit(t, f.d.Owner, `UPDATE audit SET result='refused' WHERE action='grant.use' AND run_id=$1`, run)
	f.later(2 * silentAfter)
	f.want("refused launch", 1, 1)
}

func TestRequestRunSurvivesProviderRetry(t *testing.T) {
	t.Parallel()
	checkRetriedLaunch(t, false, false)
}

func TestRequestRunSurvivesRetryOfRetry(t *testing.T) {
	t.Parallel()
	checkRetriedLaunch(t, true, false)
}

func TestRequestRetryLaunchesRun(t *testing.T) {
	t.Parallel()
	checkRetriedLaunch(t, false, true)
}

func checkRetriedLaunch(t *testing.T, retryAgain, launchOnRetry bool) {
	t.Helper()
	f := newRunsFixture(t, true)
	first, _ := f.startChat("helper", "Check the route", "agent-1")
	f.clock.Add(time.Second)
	var run string
	var second int64
	if !launchOnRetry {
		run = f.launched(first, 1)
		second = f.joinOwnerTurn(first.TurnID, "Which gate is nearest?")
	}
	f.agent("agent-1", "idle", 1, "API Error: 503 Service Unavailable")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	retry := f.str(`SELECT id::text FROM bot_turns WHERE retry_of_turn_id=$1`, first.TurnID)
	f.landCollects()
	f.clock.Add(time.Second)
	if _, _, ok := f.started(retry); !ok {
		f.pass()
	}
	f.run(retry, "agent-2")
	if retryAgain {
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", retry, "Interrupted"); err != nil {
			t.Fatal(err)
		}
		f.agent("agent-2", "idle", 1, "")
		f.clock.Add(2 * time.Second)
		f.pass()
		f.collect(retry, nil)
		next, err := f.s.RetryTurn(f.ctx, f.ann, owner, "helper", retry)
		if err != nil {
			t.Fatal(err)
		}
		retry = next.ID
		f.pass()
		f.run(retry, "agent-3")
	}
	if launchOnRetry {
		f.clock.Add(time.Second)
		run = f.launched(Message{TurnID: retry}, 1)
		dbtest.EditAudit(t, f.d.Owner, `UPDATE audit SET agent_id='agent-2' WHERE action='grant.use' AND run_id=$1`, run)
		second = f.joinOwnerTurn(retry, "Which gate is nearest?")
		if f.count(`SELECT count(*) FROM bot_request_turn_links($1,NULL) WHERE turn_id=$2`, second, first.TurnID) != 0 {
			t.Fatal("a question added to the retry leaked back to the first turn")
		}
	}
	if f.count(`SELECT count(*) FROM bot_messages WHERE id IN ($1,$2) AND turn_id=$3`, first.ID, second, retry) != 2 {
		t.Fatal("the last attempt does not have both questions")
	}
	f.says(retry, "The north gate.")
	f.requestState(second, "done/answer")
	if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1 AND run_id=$2`, first.ID, run) != 1 {
		t.Fatal("the moved question lost its run")
	}
	f.runEnds(run)
	f.does(f.heardOfRun(1), "agent-result", "Checked the route.")
	f.settled()
	f.requestState(first.ID, "done/run")
	f.requestState(second, "done/answer")
	if f.deliveries(run) != 1 || f.count(`SELECT count(*) FROM bot_owner_posts WHERE reason='asked' AND asked_message_id=$1`, first.ID) != 1 {
		t.Fatal("expected one report for the question that launched the run")
	}
}

func TestRequestRunSkipsClosedOwnQuestion(t *testing.T) {
	t.Parallel()
	for _, closeBy := range []string{"owner", "bot"} {
		t.Run(closeBy, func(t *testing.T) {
			f := newRunsFixture(t, true)
			first, _ := f.startChat("helper", "Check the route", "agent-1")
			next := f.joinOwnerTurn(first.TurnID, "Check the hours")
			own := f.joinOwnerTurn(first.TurnID, "Which gate is nearest?")
			f.clock.Add(time.Second)
			run := f.launched(first, 1)
			if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND asked_message_id=$2`, first.TurnID, own) != 1 {
				t.Fatal("expected the last owner message to be the turn's own question")
			}
			if closeBy == "owner" {
				if err := f.s.DismissRequest(f.ctx, f.ann, "helper", own); err != nil {
					t.Fatal(err)
				}
			} else if err := f.decide(first.TurnID, own, "done", "Handled separately"); err != nil {
				t.Fatal(err)
			}
			f.says(first.TurnID, "Started.")
			f.runEnds(run)
			f.does(f.heardOfRun(1), "agent-result", "Checked the hours.")
			f.settled()
			f.requestState(next, "done/run")
			if f.deliveries(run) != 1 || f.count(`SELECT count(*) FROM bot_owner_posts WHERE reason='asked' AND asked_message_id=$1`, next) != 1 {
				t.Fatal("expected one report for the newest open question")
			}
			f.requestState(first.ID, "open")
			if closeBy == "owner" {
				f.requestState(own, "dropped/owner")
			} else {
				f.requestState(own, "done/bot")
			}
		})
	}
}

func TestRequestJoinedAfterLaunch(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"succeeded", "failed", "canceled", "owner stop", "ordinary wake", "unowned", "two before", "proposal", "agent"} {
		t.Run(name, func(t *testing.T) {
			f := newRunsFixture(t, true)
			first, _ := f.startChat("helper", "Check access", "agent-1")
			asked := first.ID
			if name == "two before" {
				asked = f.joinOwnerTurn(first.TurnID, "Check both entrances")
			}
			f.clock.Add(time.Second)
			run := f.launched(first, 1)
			if name != "unowned" {
				f.exec(`UPDATE workflow_runs SET owner_bot_id=$2,owner_bot_slug='helper' WHERE id=$1`, run, f.b.ID)
			}
			if name == "agent" {
				dbtest.EditAudit(t, f.d.Owner, `UPDATE audit SET turn_id=NULL WHERE action='grant.use' AND run_id=$1`, run)
			}
			if name == "proposal" {
				dbtest.EditAudit(t, f.d.Owner, `DELETE FROM audit WHERE action='grant.use' AND run_id=$1`, run)
				f.exec(`INSERT INTO workflow_proposals(account_id,operation,workflow_id,summary,proposer,
 filed_by_agent_id,started_run_id,status,created_at,expires_at,decided_at,asker_told_at)
 SELECT account_id,'run',workflow_id,'Route','host:host-1','agent-1',id,'applied',$2,$2::timestamptz+interval '1 day',$2,$2
 FROM workflow_runs WHERE id=$1`, run, f.clock.Now())
			}
			later := f.joinOwnerTurn(first.TurnID, "Which gate is nearest?")
			f.clock.Add(time.Second)
			f.says(first.TurnID, "The north gate.")
			f.requestState(later, "done/answer")
			f.requestState(asked, "open")
			if name == "ordinary wake" {
				if err := f.s.DismissRequest(f.ctx, f.ann, "helper", asked); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "failed", "canceled":
				f.ends(run, name, "Stopped")
			case "owner stop":
				f.cancelByOwner(run)
			default:
				f.ends(run, "succeeded", "")
			}
			f.settled()
			f.pass()
			switch name {
			case "ordinary wake":
				f.wantWakes("closed question", 1)
				f.requestState(asked, "dropped/owner")
			case "owner stop":
				id := f.str(`SELECT id::text FROM bot_turns WHERE created_by=$1 AND asked_message_id IS NULL AND NOT reports`, ownerCancelAuthor)
				f.does(id, "agent-stop", "")
				if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1 AND owner_stopped_at IS NOT NULL`, asked) != 1 || f.toldAlerts() != "" {
					t.Fatal("owner cancellation lost its mark or notified")
				}
			default:
				id := f.str(`SELECT t.id::text FROM bot_run_outcomes o JOIN bot_messages m ON m.id=o.message_id
 JOIN bot_turns t ON t.id=m.turn_id WHERE o.run_id=$1 AND m.asked_message_id=$2 AND t.asked_message_id=$2 AND t.reports`, run, asked)
				f.does(id, "agent-result", "Checked the entrance.")
				f.pass()
				f.requestState(asked, "done/run")
				if f.count(`SELECT count(*) FROM bot_owner_posts WHERE reason='asked' AND asked_message_id=$1`, asked) != 1 {
					t.Fatal("missing report for the launch")
				}
				if asked != first.ID {
					f.requestState(first.ID, "open")
				}
			}
			f.settled()
			f.requestState(later, "done/answer")
			if f.deliveries(run) != 1 || f.count(`SELECT count(*) FROM bot_owner_posts WHERE asked_message_id=$1`, later) != 0 {
				t.Fatal("duplicate or misdirected result")
			}
		})
	}
}

func TestRequestSilentEndChecksEarlierLaunch(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	worker := f.hand(DelegateOptions{})
	f.silentRecovery(worker)
	// The turn now names its latest question. The first still has a
	// linked launch and cannot be treated as a lost result.
	run := f.launched(f.asked, 1)
	f.joinOwnerTurn(f.asked.TurnID, "Which gate?")
	f.later(2 * silentAfter)
	f.want("run still going", 0, 1)
	dbtest.EditAudit(t, f.d.Owner, `UPDATE audit SET result='refused' WHERE action='grant.use' AND run_id=$1`, run)
	f.later(2 * silentAfter)
	f.want("without a linked run", 1, 1)
}

// The second question comes from a different bot. A hand-on can join
// the first turn without changing the question that turn works for.
func TestRequestRunKeepsOwnQuestion(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	other := f.botOff(f.ann, "worker")
	first, _ := f.startChat("helper", "Check the route", "agent-1")
	f.clock.Add(time.Second)
	second := f.count(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,created_at)
 VALUES($1,$2,$3,'user','owner','Check the hours',$4) RETURNING id`, f.ann, other.ID, other.DefaultThreadID, f.clock.Now())
	f.clock.Add(time.Second)
	f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,created_at,turn_id,asked_message_id)
 SELECT account_id,bot_id,thread_id,'user','bot','Check the hours',$3,id,$2 FROM bot_turns WHERE id=$1`,
		first.TurnID, second, f.clock.Now())
	f.clock.Add(time.Second)
	run := f.launched(first, 1)
	if f.count(`SELECT count(*) FROM bot_request_facts WHERE run_id=$1`, run) != 2 {
		t.Fatal("both questions reached the turn before launch")
	}
	f.says(first.TurnID, "Started.")
	f.ends(run, "succeeded", "")
	f.settled()
	if f.count(`SELECT count(*) FROM bot_run_outcomes o JOIN bot_messages m ON m.id=o.message_id
 WHERE o.run_id=$1 AND m.asked_message_id=$2`, run, first.ID) != 1 {
		t.Fatal("a newer hand-on took the original report")
	}
}

func TestRequestRunExcludesLateJoin(t *testing.T) {
	t.Parallel()
	for _, link := range []string{"hand-on", "steered", "copy"} {
		t.Run(link, func(t *testing.T) {
			f := newRunsFixture(t, true)
			other := f.botOff(f.ann, "worker")
			first, _ := f.startChat("helper", "Check the route", "agent-1")
			f.clock.Add(time.Second)
			sent := f.clock.Now()
			f.clock.Add(time.Second)
			run := f.launched(first, 1)
			f.clock.Add(time.Second)
			var second int
			if link == "steered" {
				// The turn itself names the late steer. Its older creation
				// time must not override the recorded delivery.
				second = f.count(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,turn_id,created_at,steered_at)
 SELECT account_id,bot_id,thread_id,'user','owner','Check the hours',id,$2,$3 FROM bot_turns WHERE id=$1 RETURNING id`,
					first.TurnID, sent, f.clock.Now())
			} else {
				second = f.count(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,created_at)
 VALUES($1,$2,$3,'user','owner','Check the hours',$4) RETURNING id`, f.ann, other.ID, other.DefaultThreadID, sent)
				f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,turn_id,created_at,asked_message_id,copy_of_message_id)
 SELECT account_id,bot_id,thread_id,'user','bot','Check the hours',id,$3,
 CASE WHEN NOT $4 THEN $2::bigint END,CASE WHEN $4 THEN $2::bigint END FROM bot_turns WHERE id=$1`,
					first.TurnID, second, f.clock.Now(), link == "copy")
			}
			if f.count(`SELECT count(*) FROM bot_request_facts WHERE asked_message_id=$1 AND NOT had_job`, second) != 1 {
				t.Fatal("an earlier launch became work for a later arrival")
			}
			f.says(first.TurnID, "Started.")
			f.ends(run, "succeeded", "")
			f.settled()
			if f.count(`SELECT count(*) FROM bot_run_outcomes o JOIN bot_messages m ON m.id=o.message_id
 WHERE o.run_id=$1 AND m.asked_message_id=$2`, run, first.ID) != 1 {
				t.Fatal("the late arrival took the report")
			}
		})
	}
}
