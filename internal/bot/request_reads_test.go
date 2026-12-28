package bot

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Count SQL sent by the engine, independently of the connection used
// by the fixture to change work between selection and the locked read.
type requestReads struct {
	bulk, single  atomic.Int32
	beforeCheck   func()
	afterBatch    func()
	afterOutcomes func()
}

func (r *requestReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	switch {
	case q.SQL == runOutcomesSQL && r.afterOutcomes != nil:
		return context.WithValue(ctx, r, r.afterOutcomes)
	case strings.Contains(q.SQL, "bot_request_facts_for(ARRAY[$"):
		r.single.Add(1)
		if r.beforeCheck != nil {
			r.beforeCheck()
		}
	case strings.Contains(q.SQL, "bot_request_facts"), strings.Contains(q.SQL, "bot_open_requests"):
		r.bulk.Add(1)
		if r.afterBatch != nil {
			return context.WithValue(ctx, r, r.afterBatch)
		}
	}
	return ctx
}

func (r *requestReads) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryEndData) {
	if after, ok := ctx.Value(r).(func()); ok && q.Err == nil {
		after()
	}
}

func (f *engineFixture) traceRequestReads() *requestReads {
	f.t.Helper()
	reads := &requestReads{}
	cfg := f.d.Owner.Config()
	cfg.ConnConfig.Tracer = reads
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "500ms"
	pool, err := pgxpool.NewWithConfig(f.ctx, cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(pool.Close)
	f.s.DB = pool
	return reads
}

func TestRequestOwnerCancelChangesDeliveryPath(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	run := f.startedFor("Check access")[0]
	f.cancelByOwner(run)
	f.clock.Add(runWakeQuiet)
	r := f.traceRequestReads()
	switched := false
	r.afterOutcomes = func() {
		// A second server takes the ordinary wake path between the
		// first server's candidate read and its lock on the bot.
		f.exec(`UPDATE bots SET owner_main=false WHERE id=$1`, f.b.ID)
		if err := f.e.wakeForRuns(f.ctx, nil); err != nil {
			t.Fatal(err)
		}
		switched = true
	}
	if err := f.e.tellRunOutcomes(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	r.afterOutcomes = nil
	f.settled()
	if !switched || f.deliveries(run) != 1 || len(f.woken()) != 1 ||
		f.count(`SELECT count(*) FROM bot_messages WHERE body LIKE '%'||$1::text||'%' AND origin_class='system'`, run) != 1 {
		t.Fatal("the cancellation must reach the bot once, by its new path")
	}
}

func TestRequestStopWhileChoosingRunOutcome(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	m, _ := f.startChat("helper", "Check the trail", "agent-launch")
	run := f.owned("Check access")
	f.exec(`INSERT INTO agent_approval_token_uses(token_id,account_id,run_id,workflow_id,action,agent_id,at,allowed,bot_turn_id)
 SELECT id,$1,$2,$3,'launch','agent-launch',$4,true,$5 FROM agent_approval_tokens LIMIT 1`, f.ann, run, f.workflow, f.clock.Now(), m.TurnID)
	f.ends(run, "failed", "Interrupted")
	f.clock.Add(runWakeQuiet)
	f.traceRequestReads()
	stop := f.requestWriter()
	// Both reads see a running launcher until the owner's stop commits.
	f.requestSQL(stop, `UPDATE bot_turns SET status='canceled',outcome='canceled',canceled_by='account:owner',
 finished_at=$2 WHERE id=$1`, m.TurnID, f.clock.Now())
	if err := f.e.tellRunOutcomes(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if f.deliveries(run) != 0 {
		t.Fatal("sent the result while the owner was stopping its launcher")
	}
	if err := stop.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.settled()
	f.settled()
	body := f.wantWakes("stopped launcher", 1)[0]
	has(t, "ordinary wake", body, run, "Interrupted")
	hasNot(t, "stopped launcher", body, "try again", "still open")
	if f.deliveries(run) != 1 {
		t.Fatal("expected one ordinary wake")
	}
}

func TestRequestPendingFollowUpWaitsForDelivery(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the trail", "agent-first")
	f.agent("agent-first", "running", 0, "")
	next := f.post("chief", "Check the crossing too")
	command := f.str(`SELECT steer_command_id::text FROM bot_messages WHERE id=$1 AND turn_id=$2`, next.ID, m.TurnID)
	f.clock.Add(time.Second)
	f.says(m.TurnID, "The trail is open.")
	f.pass()
	f.requestState(m.ID, "done/answer")
	f.requestState(next.ID, "open")
	f.finish(command, hostclient.CommandFailed, hostclient.CommandResult{AgentGone: true}, "Agent gone")
	f.pass()
	turn := f.str(`SELECT turn_id::text FROM bot_messages WHERE id=$1 AND turn_id<>$2`, next.ID, m.TurnID)
	f.run(turn, "agent-second")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "Crossing unavailable"); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-second", "idle", 1, "")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.landCollects()
	f.pass()
	f.requestState(next.ID, "open")
	if len(f.alerted()) != 1 {
		t.Fatalf("wanted a failure notice for the follow-up, got %q", f.alerted())
	}
}

func TestRequestBusyDecisionReturnsConflict(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the trail", "agent-first")
	f.traceRequestReads()
	writer := f.requestWriter()
	f.requestSQL(writer, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, m.ID)
	for _, op := range []string{"dismiss", "done", "drop"} {
		var err error
		if op == "dismiss" {
			err = f.s.DismissRequest(f.ctx, f.ann, "chief", m.ID)
		} else {
			err = f.s.DecideRequest(f.ctx, f.ann, "host-1", m.TurnID, m.ID, op, "Checked the trail")
		}
		if Status(err) != 409 || !strings.Contains(err.Error(), "try again") {
			t.Fatalf("%s should offer another try, got %v", op, err)
		}
	}
	if err := writer.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.s.DismissRequest(f.ctx, f.ann, "chief", m.ID); err != nil {
		t.Fatal(err)
	}
	f.requestState(m.ID, "dropped/owner")
}

func TestRequestReconcileAlongsideBotReference(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the trail", "agent-first")
	f.exec(`UPDATE bot_turns SET status='succeeded',finished_at=$2,settled_at=$2 WHERE id=$1`, m.TurnID, f.clock.Now())
	f.requestPost(m.ID, m.TurnID)
	f.traceRequestReads()
	writer := f.requestWriter()
	f.requestSQL(writer, `SELECT 1 FROM bots WHERE id=$1 FOR KEY SHARE`, m.BotID)
	if err := f.e.reconcileRequest(f.ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	f.requestState(m.ID, "done/answer")
}

func TestRequestWithdrawnBeforeStartStaysSilent(t *testing.T) {
	t.Parallel()
	for _, delayed := range []bool{true, false} {
		f := chief(t, true)
		m := f.post("chief", "Check the trail")
		// Withdraw while waiting for the host or its start result. Before
		// dispatch, withdrawal would prevent even attempting the start.
		if delayed {
			f.exec(`UPDATE hosts SET connected=false`)
		}
		f.pass()
		if err := f.s.DismissRequest(f.ctx, f.ann, "chief", m.ID); err != nil {
			t.Fatal(err)
		}
		if delayed {
			if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND start_delayed_since IS NOT NULL`, m.TurnID) != 1 {
				t.Fatal("expected the host to be unavailable")
			}
			f.clock.Add(alertAfter + time.Minute)
			f.pass()
		} else {
			c, _, ok := f.started(m.TurnID)
			if !ok {
				t.Fatal("missing start command")
			}
			f.exec(`UPDATE commands SET sent_at=$2,attempts=1 WHERE id=$1`, c.ID, f.clock.Now())
			f.finish(c.ID, hostclient.CommandFailed, nil, "deadline exceeded")
			if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND start_failed`, m.TurnID) != 1 {
				t.Fatal("expected an uncertain start failure")
			}
			f.clock.Add(alertAfter + time.Minute)
			f.pass()
		}
		if got := f.toldAlerts(); got != "" {
			t.Fatalf("delay=%v, unexpected alert %s", delayed, got)
		}
	}
}

func TestRequestDismissWithPendingFollowUp(t *testing.T) {
	t.Parallel()
	for _, retry := range []bool{false, true} {
		f := chief(t, true)
		f.traceRequestReads()
		m, _ := f.startChat("chief", "Check the trail", "agent-first")
		f.agent("agent-first", "running", 0, "")
		next := f.post("chief", "Check the crossing too")
		command := f.str(`SELECT steer_command_id::text FROM bot_messages WHERE id=$1 AND turn_id=$2`, next.ID, m.TurnID)
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Interrupted"); err != nil {
			t.Fatal(err)
		}
		if retry {
			child, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID)
			if err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE bot_turns SET start_failures=1 WHERE id=$1`, child.ID)
			delivery := f.requestWriter()
			f.requestSQL(delivery, `SELECT 1 FROM bot_messages WHERE id=$1 AND turn_id=$2 FOR UPDATE`, next.ID, child.ID)
			if _, err := f.s.DismissTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
				t.Fatalf("expected a transient conflict, got %v", err)
			}
			f.requestSQL(delivery, `SELECT 1 FROM bot_turns WHERE id=$1 AND status='queued' FOR UPDATE NOWAIT`, child.ID)
			if err := delivery.Commit(f.ctx); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f.s.DismissTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
			t.Fatal(err)
		}
		if f.str(`SELECT status FROM commands WHERE id=$1`, command) != "expired" {
			t.Fatal("a queued follow-up remained available to the host")
		}
		f.finish(command, hostclient.CommandFailed, hostclient.CommandResult{AgentGone: true}, "Agent gone")
		f.pass()
		for _, id := range []int64{m.ID, next.ID} {
			f.requestState(id, "dropped/owner")
		}
		if f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('queued','starting','running')`) != 0 {
			t.Fatal("late delivery revived a withdrawn follow-up")
		}
	}
}

func TestRequestBusyFailureWakesOnNextPass(t *testing.T) {
	t.Parallel()
	f, m, id := scheduledRequest(t, true)
	f.exec(`UPDATE bot_routines SET run_at=$2,next_at=$2 WHERE id=$1`, id, f.clock.Now().Add(time.Minute))
	f.clock.Add(2 * time.Minute)
	f.pass()
	turn := f.str(`SELECT id::text FROM bot_turns WHERE routine_id=$1`, id)
	f.run(turn, "agent-pickup")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "Route closed"); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(2 * time.Second)
	f.traceRequestReads()
	writer := f.requestWriter()
	f.requestSQL(writer, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, m.ID)
	f.pass()
	const wakes = `SELECT count(*) FROM bot_messages WHERE asked_message_id=$1 AND untold`
	if f.count(wakes, m.ID) != 0 || f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND settled_at IS NULL`, turn) != 1 {
		t.Fatal("the skipped wake retired the failed turn")
	}
	if err := writer.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.e = NewEngine(f.s)
	f.pass()
	f.collect(turn, nil)
	f.pass()
	if f.count(wakes, m.ID) != 1 || f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND settled_at IS NOT NULL`, turn) != 1 {
		t.Fatal("the failed check must wake its bot exactly once after the lock clears")
	}
}

func TestRequestBusyStartFailureKeepsWakePending(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	worker := f.hand(DelegateOptions{NoAnswer: true})
	f.pass()
	c, _, ok := f.started(worker)
	if !ok {
		t.Fatal("expected a start command")
	}
	f.traceRequestReads()
	writer := f.requestWriter()
	f.requestSQL(writer, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, f.asked.ID)
	f.exec(`UPDATE commands SET sent_at=$2,attempts=1 WHERE id=$1`, c.ID, f.clock.Now())
	f.finish(c.ID, hostclient.CommandFailed, nil, "deadline exceeded")
	if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND status='starting' AND retry_alerted_at IS NULL`, worker) != 1 {
		t.Fatal("the busy request consumed the start failure")
	}
	f.want("before releasing the request", 0, 0)
	if err := writer.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.later(2 * time.Second)
	f.want("after the sweep", 0, 1)
	if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND start_failed AND retry_alerted_at IS NOT NULL`, worker) != 1 {
		t.Fatal("the delivered start failure should now be retired")
	}
}

func TestRequestUndoBeforePassRecoversHandOn(t *testing.T) {
	t.Parallel()
	for _, busy := range []bool{false, true} {
		checkRequestUndo(t, busy)
	}
}

func checkRequestUndo(t *testing.T, busy bool) {
	t.Helper()
	f := newAskedFixture(t)
	worker := f.hand(DelegateOptions{})
	f.does(worker, "agent-worker", "")
	f.clock.Add(time.Minute)
	var writer pgx.Tx
	if busy {
		writer = f.requestWriter()
		f.requestSQL(writer, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 AND state='open' FOR UPDATE`, f.asked.ID)
	}
	f.archive("chief")
	if writer != nil {
		if err := writer.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if busy {
		// Even if the old turn ages out, Undo itself is recent.
		f.clock.Add(silentWithin)
	} else {
		f.clock.Add(time.Minute)
	}
	f.unarchive("chief", "")
	f.later(silentAfter)
	f.want("undone before reconciliation", 0, 1)
	f.requestState(f.asked.ID, "open")
	if f.count(`SELECT count(*) FROM bot_unseen_request_drops`) != 0 {
		t.Fatal("the undone archive was reported as a drop")
	}
	f.does(f.heard(), "agent-report", "The path is open.")
	f.pass()
	f.requestState(f.asked.ID, "done/answer")
}

func TestRequestArchiveWithoutUndoEndsUnansweredHandOn(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.does(f.hand(DelegateOptions{}), "agent-worker", "")
	f.archive("chief")
	f.pass()
	f.requestState(f.asked.ID, "dropped/archive")
	f.want("still archived", 0, 0)
}

func TestRequestBusyDropStaysVisibleUntilShown(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the trail", "agent-first")
	if err := f.s.DecideRequest(f.ctx, f.ann, "host-1", m.TurnID, m.ID, "drop", "Trail closed"); err != nil {
		t.Fatal(err)
	}
	writer := f.requestWriter()
	f.requestSQL(writer, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, m.ID)
	f.traceRequestReads()
	f.says(m.TurnID, "I checked.")
	if err := writer.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MarkRead(f.ctx, f.ann, "chief"); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM bot_unseen_request_drops WHERE asked_message_id=$1 AND why='Trail closed'`, m.ID) != 1 {
		t.Fatal("reading an answer without the reason hid the drop")
	}
	next, _ := f.startChat("chief", "Check the bridge", "agent-next")
	f.says(next.TurnID, "It is open.")
	if f.count(`SELECT count(*) FROM bot_requests q JOIN bot_messages m ON m.id=q.shown_message_id
 WHERE q.asked_message_id=$1 AND m.turn_id=$2`, m.ID, next.TurnID) != 1 {
		t.Fatal("the next available answer should carry the reason")
	}
	if _, err := f.s.MarkRead(f.ctx, f.ann, "chief"); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM bot_unseen_request_drops`) != 0 {
		t.Fatal("the owner read the explanation")
	}
}

func (f *engineFixture) requestWriter() pgx.Tx {
	f.t.Helper()
	tx, err := f.s.DB.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = tx.Rollback(f.ctx) })
	if _, err := tx.Exec(f.ctx, `SET LOCAL lock_timeout='500ms'`); err != nil {
		f.t.Fatal(err)
	}
	return tx
}

func (f *engineFixture) requestSQL(tx pgx.Tx, sql string, args ...any) {
	f.t.Helper()
	if tag, err := tx.Exec(f.ctx, sql, args...); err != nil || tag.RowsAffected() == 0 {
		f.t.Fatalf("%s: %v (%v)", sql, tag, err)
	}
}

func TestRequestCarrierSkipsBusyPost(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	m := f.post("chief", "Check the route")
	first, second := f.requestWriter(), f.requestWriter()
	f.requestSQL(first, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, m.ID)
	f.requestSQL(second, `SELECT 1 FROM bots WHERE id=$1 FOR UPDATE`, f.scout.ID)
	f.requestSQL(second, `WITH channel AS (INSERT INTO comms_channels(account_id,slug,name)
 VALUES($1,'general','General') RETURNING *), topic AS (INSERT INTO comms_topics(account_id,channel_id,title)
 SELECT account_id,id,'Check' FROM channel RETURNING id)
 INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,lane_id,topic_id,asked_message_id)
 SELECT $1,$2,$3,'comms',id,id,$4 FROM topic`, f.ann, f.scout.ID, f.scout.BackgroundThreadID, m.ID)
	if err := second.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.requestSQL(first, `SELECT 1 FROM bots WHERE id=$1 FOR UPDATE NOWAIT`, f.scout.ID)
	if err := first.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.reconcileRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.str(`SELECT carrier_bot_id::text FROM bot_requests WHERE asked_message_id=$1`, m.ID) != f.scout.ID {
		t.Fatal("the pass lost the skipped topic hand-on")
	}
}

func TestRequestArchiveSkipsBusyDecision(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	m, _ := f.startChat("chief", "Check the route", "agent-main")
	f.exec(`UPDATE bot_requests SET historical=true WHERE asked_message_id=$1`, m.ID)
	decision, archive := f.requestWriter(), f.requestWriter()
	f.requestSQL(decision, `SELECT 1 FROM bot_turns WHERE id=$1 FOR UPDATE`, m.TurnID)
	f.requestSQL(archive, `UPDATE bots SET status='archived',is_primary=false,deleted_at=$2 WHERE id=$1`, f.chief.ID, f.clock.Now())
	f.requestSQL(decision, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE NOWAIT`, m.ID)
	// Hold the request through the deferred trigger as well.
	if err := archive.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := decision.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.requestState(m.ID, "open")
	if _, err := f.e.reconcileRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.requestState(m.ID, "dropped/archive")
	if f.count(`SELECT count(*) FROM bot_unseen_request_drops WHERE asked_message_id=$1 AND why='Bot archived'`, m.ID) != 1 {
		t.Fatal("the archive needs an explanation")
	}
}

func TestRequestConcurrentArchivesSkipBusyRequests(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	a, b := f.post("chief", "Check the route"), f.post("scout", "Check the fare")
	f.exec(`UPDATE bot_requests SET carrier_bot_id=CASE WHEN bot_id=$1 THEN $2::uuid ELSE $1 END`, f.chief.ID, f.scout.ID)
	first, second := f.requestWriter(), f.requestWriter()
	f.requestSQL(first, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, a.ID)
	f.requestSQL(second, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, b.ID)
	const archive = `UPDATE bots SET status='archived',is_primary=false,deleted_at=$2 WHERE id=$1`
	f.requestSQL(first, archive, f.chief.ID, f.clock.Now())
	f.requestSQL(second, archive, f.scout.ID, f.clock.Now())
	for _, tx := range []pgx.Tx{first, second} {
		if err := tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.e.reconcileRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.requestState(a.ID, "dropped/archive")
	f.requestState(b.ID, "dropped/archive")
}

func TestRequestSilentEndSkipsClosingRequest(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.silentRecovery(f.hand(DelegateOptions{}))
	f.clock.Add(2 * silentAfter)
	writer := f.requestWriter()
	f.requestSQL(writer, `UPDATE bot_requests SET state='done',ended_by_kind='bot',ended_by_id=$2,
 why='Already answered',ended_at=$3 WHERE asked_message_id=$1 AND state='open'`, f.asked.ID, f.asked.TurnID, f.clock.Now())
	f.traceRequestReads()
	if err := f.e.tellSilentEnds(f.ctx, []int64{f.asked.ID}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.want("closed during recovery", 0, 1)
}

func TestRequestClosedBeforeFirstRecovery(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.hand(DelegateOptions{})
	if err := f.s.DismissRequest(f.ctx, f.ann, "chief", f.asked.ID); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
		_, err := wakeAskedTx(f.ctx, tx, f.ann, f.asked.ID, "Nothing came back", f.clock.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.want("already closed", 0, 0)
}

func TestRequestRetrySkipsBusyTurn(t *testing.T) {
	t.Parallel()
	f, m := requestDueForRetry(t)
	f.traceRequestReads()
	writer := f.requestWriter()
	f.requestSQL(writer, `SELECT 1 FROM bot_turns WHERE id=$1 FOR UPDATE`, m.TurnID)
	if err := f.e.requestPass(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID) != 0 {
		t.Fatal("retried the locked turn")
	}
	f.requestSQL(writer, `SELECT 1 FROM bots WHERE id=$1 FOR UPDATE NOWAIT`, m.BotID)
	if err := writer.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.e.requestPass(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID) != 1 {
		t.Fatal("the next pass should take the retry")
	}
}

func TestRequestFactsReadsPerPass(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	r := f.traceRequestReads()
	f.pass()
	if r.bulk.Load() != 0 || r.single.Load() != 0 {
		t.Fatal("read facts on an empty pass")
	}
	f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,created_at)
 SELECT $1,$2,$3,'user','owner','Check the route',$4 FROM generate_series(1,25)`, f.ann, f.b.ID, f.b.DefaultThreadID, f.clock.Now())
	f.clock.Add(7 * time.Hour)
	f.pass()
	if r.bulk.Load() != 1 || r.single.Load() != 0 {
		t.Fatalf("reads = %d bulk, %d single", r.bulk.Load(), r.single.Load())
	}
}

func TestRequestRechecksBeforeNotice(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	run := f.startedFor("Check access")[0]
	f.ends(run, "failed", "Blocked")
	f.settled()
	turn := f.str(`SELECT turn_id::text FROM bot_messages WHERE id IN (SELECT message_id FROM bot_run_outcomes)`)
	f.does(turn, "agent-recover", "")
	f.clock.Add(11 * time.Minute)
	r := f.traceRequestReads()
	// The other connection starts work on the question after the
	// candidate was selected. The request row itself does not change.
	r.beforeCheck = func() {
		f.exec(`UPDATE workflow_runs SET status='running', finished_at=NULL WHERE id=$1`, run)
	}
	f.pass()
	if r.bulk.Load() != 1 || r.single.Load() != 1 || f.toldAlerts() != "" {
		t.Fatalf("reads = %d bulk, %d single, alerts %q", r.bulk.Load(), r.single.Load(), f.toldAlerts())
	}
}

func TestRequestListSkipsDeliveryButKeepsDecision(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	runs := f.startedFor("First", "Second")
	f.ends(runs[0], "failed", "Stopped")
	if f.count(`WITH ids AS (SELECT array_agg(asked_message_id) AS a FROM bot_requests)
 SELECT count(*) FROM public.bot_request_facts_for((SELECT a FROM ids)) full_row
 JOIN public.bot_request_facts_for((SELECT a FROM ids), false) list USING (asked_message_id)
 JOIN bot_open_requests page USING (asked_message_id)
 WHERE full_row.untold_run_ids=ARRAY[$1::uuid] AND list.untold_run_ids IS NULL
   AND list.had_job IS NULL AND full_row.had_job
   AND list.run_id=$2 AND page.run_id=list.run_id AND full_row.run_id=list.run_id
   AND list.ended_by_kind IS NULL AND list.set_for_later_at IS NULL`, runs[0], runs[1]) != 1 {
		t.Fatal("list must preserve the live sibling without loading delivery keys")
	}
}

func TestRequestListKeepsScheduleAndFreshAnswer(t *testing.T) {
	t.Parallel()
	f, m, _ := scheduledRequest(t, true)
	if f.count(`SELECT count(*) FROM public.bot_request_facts_for(ARRAY[$1::bigint], false) list
 JOIN bot_requests_set_for_later page USING (asked_message_id)
 WHERE list.set_for_later_at=page.set_for_later_at AND list.ended_by_kind IS NULL`, m.ID) != 1 {
		t.Fatal("list lost the scheduled result")
	}
	// A visible reply can arrive before the pass updates the record.
	f.exec(`UPDATE bot_routines SET status='ended',next_at=NULL WHERE asked_message_id=$1`, m.ID)
	f.clock.Add(2 * time.Minute)
	f.requestPost(m.ID, m.TurnID)
	if f.count(`SELECT count(*) FROM public.bot_request_facts_for(ARRAY[$1::bigint], false) list
 JOIN bot_request_facts engine USING (asked_message_id)
 WHERE list.ended_by_kind='answer' AND engine.ended_by_kind=list.ended_by_kind
   AND NOT EXISTS (SELECT 1 FROM bot_pending_requests WHERE asked_message_id=$1)`, m.ID) != 1 {
		t.Fatal("list must check for answers even before reconciliation")
	}
}

func TestRequestReconcileRechecksHandOn(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	m, _ := f.startChat("chief", "Check the route", "agent-main")
	f.clock.Add(time.Second)
	f.requestPost(m.ID, m.TurnID)
	f.exec(`UPDATE bot_turns SET status='succeeded',finished_at=$2,settled_at=$2 WHERE id=$1`, m.TurnID, f.clock.Now())
	if f.count(`SELECT count(*) FROM bot_request_facts WHERE decision='done'`) != 1 {
		t.Fatal("expected a candidate for closing")
	}
	r := f.traceRequestReads()
	handed := false
	r.afterBatch = func() {
		// Commit the hand-on as soon as the candidates are read.
		handed = true
		f.exec(`WITH worker AS (
 INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,asked_message_id)
 VALUES($1,$2,$3,'message',$4) RETURNING *)
 INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,asked_message_id,role,origin_class,body)
 SELECT account_id,bot_id,thread_id,id,asked_message_id,'user','bot','Check access' FROM worker`,
			f.ann, f.scout.ID, f.scout.BackgroundThreadID, m.ID)
	}
	if _, err := f.e.reconcileRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	if !handed {
		t.Fatal("the hand-on hook did not run")
	}
	if f.count(`SELECT count(*) FROM bot_requests
 WHERE asked_message_id=$1 AND state='open' AND carrier_bot_id=$2`, m.ID, f.scout.ID) != 1 {
		t.Fatal("reconciliation overwrote a committed hand-on")
	}
	if r.bulk.Load() != 1 || r.single.Load() != 1 {
		t.Fatalf("reads %d bulk and %d single", r.bulk.Load(), r.single.Load())
	}
	r.afterBatch = nil
	f.exec(`UPDATE bot_turns SET host='host-1',status='succeeded',finished_at=$2,settled_at=$2 WHERE bot_id=$1`, f.scout.ID, f.clock.Now())
	if _, err := f.e.reconcileRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	if r.single.Load() != 2 || f.count(`SELECT count(*) FROM bot_requests WHERE carrier_bot_id=$1`, f.chief.ID) != 1 {
		t.Fatal("the next carrier change needs one fresh read")
	}
}

func TestRequestReconcileSkipsBusyHandOn(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	m, _ := f.startChat("chief", "Check the route", "agent-main")
	f.clock.Add(time.Second)
	f.requestPost(m.ID, m.TurnID)
	f.exec(`UPDATE bot_turns SET status='succeeded',finished_at=$2,settled_at=$2 WHERE id=$1`, m.TurnID, f.clock.Now())
	// A multi-recipient post holds the request after the first wake.
	// Its next target is the carrier that reconciliation will lock.
	writer, err := f.s.DB.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(f.ctx) }()
	if _, err := writer.Exec(f.ctx, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, m.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
	defer cancel()
	if _, err := f.e.reconcileRequests(ctx); err != nil {
		t.Fatalf("pass waited for writer: %v", err)
	}
	f.requestState(m.ID, "open")
	if _, err := writer.Exec(f.ctx, `SELECT 1 FROM bots WHERE id=$1 FOR UPDATE NOWAIT`, f.chief.ID); err != nil {
		t.Fatal(err)
	}
	if err := writer.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.reconcileRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.requestState(m.ID, "done/answer")
}
