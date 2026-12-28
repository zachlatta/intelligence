package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/needshistory"
)

func TestRequestStoppedRunAndRestart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status      string
		main, owner bool
	}{
		"failed recovery": {"failed", true, false}, "late progress": {"failed", true, false},
		"failed": {"failed", true, false}, "canceled": {"canceled", true, false},
		"single thread": {"failed", false, false}, "owner canceled": {"canceled", true, true}, "owner canceled in one chat": {"canceled", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRunsFixture(t, tc.main)
			run := f.startedFor("North wall")[0]
			f.ends(run, tc.status, "Interrupted")
			if tc.owner {
				f.exec(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,text,caller) VALUES($1,$2,$3,'cancel','Stop','{"kind":"browser"}')`, run, f.ann, f.clock.Now())
			}
			restart := func() { f.e = NewEngine(f.s); f.e.Logf = t.Logf; f.pass() }
			f.clock.Add(7 * time.Hour)
			restart()
			f.settled()
			restart()
			if tc.owner {
				if f.deliveries(run) != 1 || f.count(`SELECT count(*) FROM bot_open_requests WHERE owner_stopped_at IS NOT NULL`) != 1 {
					t.Fatal("expected one cancellation and the stop marker")
				}
				return
			}
			f.wantWakes("a linked stop", 0)
			n, _ := f.outcomes()
			if n != 1 {
				t.Fatalf("woken %d times", n)
			}
			turn := f.str(`SELECT m.turn_id::text FROM bot_messages m JOIN bot_run_outcomes o ON m.id=o.message_id`)
			body := f.str(`SELECT m.body FROM bot_messages m JOIN bot_run_outcomes o ON m.id=o.message_id`)
			has(t, "recovery", body, "Paint the house", run, "try again")
			if name == "failed recovery" || name == "late progress" {
				f.run(turn, "agent-recover")
				if name == "late progress" {
					// A post from the launcher while the reporter is working.
					asked := int64(f.count(`SELECT asked_message_id FROM bot_turns WHERE id=$1`, turn))
					f.clock.Add(time.Second)
					f.requestPost(asked, f.str(`SELECT turn_id::text FROM bot_messages WHERE id=$1`, asked))
					f.clock.Add(time.Second)
				}
				if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "Could not finish"); err != nil {
					t.Fatal(err)
				}
				f.clock.Add(2 * time.Second)
				f.pass()
				f.collect(turn, nil)
			} else {
				f.does(turn, "agent-recover", "")
			}
			f.clock.Add(11 * time.Minute)
			restart()
			restart()
			if name == "late progress" {
				f.requestState(int64(f.count(`SELECT asked_message_id FROM bot_turns WHERE id=$1`, turn)), "open")
			}
			if got := f.toldAlerts(); strings.Count(got, " | ") != 1 {
				t.Fatalf("expected one notice for an empty recovery, got %q", got)
			}
		})
	}
}

func TestRequestOwnerCancelAndFailedSibling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		stopLast, failTurn bool
		wantAlerts         int
	}{
		{"sibling fails later", false, false, 1},
		{"sibling and recovery fail later", false, true, 1},
		{"owner stops the last run", true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunsFixture(t, true)
			runs := f.startedFor("East", "West")
			if tc.stopLast {
				f.ends(runs[1], "failed", "Blocked")
				f.clock.Add(time.Second)
				f.cancelByOwner(runs[0])
			} else {
				f.cancelByOwner(runs[0])
				f.clock.Add(time.Second)
				f.ends(runs[1], "failed", "Blocked")
			}
			f.settled()
			if f.deliveries(runs[0]) != 1 || f.deliveries(runs[1]) != 1 {
				t.Fatal("both endings should reach the bot")
			}
			turn := f.str(`SELECT m.turn_id::text FROM bot_run_outcomes o JOIN bot_messages m ON m.id=o.message_id WHERE o.run_id=$1`, runs[1])
			stop := f.str(`SELECT m.turn_id::text FROM bot_run_outcomes o JOIN bot_messages m ON m.id=o.message_id WHERE o.run_id=$1`, runs[0])
			if _, _, started := f.started(stop); started {
				f.does(stop, "agent-cancel", "")
				f.pass()
			}
			if tc.failTurn {
				f.run(turn, "agent-result")
				if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "Cannot finish"); err != nil {
					t.Fatal(err)
				}
				f.clock.Add(2 * time.Second)
				f.pass()
				f.collect(turn, nil)
			} else {
				f.does(turn, "agent-result", "")
			}
			f.passesAfter(20 * time.Minute)
			if got := strings.Count(f.toldAlerts(), " | "); got != tc.wantAlerts {
				t.Fatalf("alerts = %d, want %d", got, tc.wantAlerts)
			}
			if f.count(`SELECT count(*) FROM bot_open_requests WHERE (owner_stopped_at IS NOT NULL)=$1`, tc.stopLast) != 1 {
				t.Fatal("the stop marker must follow the last run")
			}
		})
	}
}

func TestRequestQuietAfterCancel(t *testing.T) {
	t.Parallel()
	const why = "The backup route is ready."
	for _, tc := range []struct {
		name, actor, summary string
		main, mixed, exempt  bool
	}{
		{"own in chat", "self", why, false, false, true},
		{"own in background", "self", why, true, false, true},
		{"quiet without why", "self", "", true, false, false},
		{"different bot", "other", why, true, false, false},
		{"unattributed", "", why, true, false, false},
		{"failed sibling", "self", why, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunsFixture(t, tc.main)
			titles := []string{"North route"}
			if tc.mixed {
				titles = append(titles, "South route")
			}
			runs := f.startedFor(titles...)
			f.ends(runs[0], "canceled", "")
			// Identical words regardless of who canceled. Only the latest
			// event's credential can establish that the owner bot did it.
			var token any
			switch tc.actor {
			case "self":
				token = f.str(`SELECT id::text FROM agent_approval_tokens WHERE bot_id=$1 LIMIT 1`, f.b.ID)
			case "other":
				other := f.botOff(f.ann, "guide")
				token = f.token(f.ann, "input")
				f.exec(`UPDATE agent_approval_tokens SET bot_id=$1 WHERE id=$2`, other.ID, token)
			}
			f.exec(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,text,agent_token_id)
 VALUES($1,$2,$3,'cancel','I stopped my own run',$4)`, runs[0], f.ann, f.clock.Now(), token)
			if tc.mixed {
				f.ends(runs[1], "failed", "Blocked")
			}
			f.settled()
			turn := f.queued(f.b.workThread())
			f.run(turn, "agent-result")
			if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", turn, tc.summary); err != nil {
				t.Fatal(err)
			}
			f.end(turn, nil)
			f.e = NewEngine(f.s)
			f.passesAfter(20 * time.Minute)
			if n := f.count(`SELECT count(*) FROM bot_open_requests`); n != 1 {
				t.Fatalf("open requests = %d", n)
			}
			want := ""
			if tc.actor == "self" {
				want = tc.summary
			}
			if got := f.str(`SELECT coalesce(quiet_reason,'') FROM bot_request_run_stops WHERE run_id=$1`, runs[0]); got != want {
				t.Fatalf("quiet reason %q, want %q", got, want)
			}
			alerts := f.toldAlerts()
			if tc.exempt && alerts != "" || !tc.exempt && strings.Count(alerts, " | ") != 1 {
				t.Fatalf("alerts %q, exempt %t", alerts, tc.exempt)
			}
		})
	}
}

func TestRequestStoppedAfterInterimReply(t *testing.T) {
	t.Parallel()
	f, m := repliedOnTheWay(t)
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Cannot finish"); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.landCollects()
	f.clock.Add(silentAfter)
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID); n != 0 {
		t.Fatalf("retried after a reply %d times", n)
	}
	if got := f.toldAlerts(); strings.Count(got, " | ") != 1 || !strings.Contains(got, "stopped before finishing") {
		t.Fatalf("alerts %q", got)
	}
}

func TestRequestNoRetryAfterMoreInTheThread(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"owner wrote", "owner wrote and got an answer", "another turn answered"} {
		t.Run(name, func(t *testing.T) {
			f := chief(t, false)
			var before Message
			if name == "another turn answered" {
				before, _ = f.startChat("chief", "When is the next train?", "agent-a")
				f.says(before.TurnID, "At noon.")
			}
			m, _ := f.startChat("chief", "Check the trail", "agent-1")
			if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Lost connection"); err != nil {
				t.Fatal(err)
			}
			f.agent("agent-1", "idle", 1, "")
			f.clock.Add(2 * time.Second)
			f.pass()
			f.landCollects()
			if before.ID != 0 {
				f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body)
 SELECT account_id,bot_id,thread_id,id,'bot','bot','The trail is open.' FROM bot_turns WHERE id=$1`, before.TurnID)
			} else {
				next := f.post("chief", "Check the trail")
				if name == "owner wrote and got an answer" {
					f.does(next.TurnID, "agent-2", "Open.")
				}
			}
			f.clock.Add(silentAfter)
			f.pass()
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID); n != 0 {
				t.Fatalf("retried %d times", n)
			}
		})
	}
}

func TestRequestFailureWithPromiseHasOneRecovery(t *testing.T) {
	t.Parallel()
	f := chief(t, false)
	m, _ := f.startChat("chief", "Reserve a seat", "agent-1")
	f.agent("agent-1", "running", 0, "")
	f.replyLater(m.TurnID, "2h")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Could not finish"); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.landCollects()
	f.thenBroken()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID); n != 0 {
		t.Fatalf("also queued %d retries", n)
	}
	if got := f.toldAlerts(); strings.Count(got, " | ") != 1 {
		t.Fatalf("alerts %q", got)
	}
	f.requestState(m.ID, "open")
}

func TestRequestRecoveryBlockedByPolicyIsSettled(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	run := f.startedFor("Check access")[0]
	f.ends(run, "canceled", "Superseded")
	f.settled()
	turn := f.str(`SELECT turn_id::text FROM bot_messages WHERE id IN (SELECT message_id FROM bot_run_outcomes)`)
	f.does(turn, "agent-recover", "")
	f.exec(`UPDATE bots SET notify_policy='none'`)
	f.clock.Add(11 * time.Minute)
	f.pass()
	if f.count(`SELECT count(*) FROM bot_requests WHERE alert_suppressed_at IS NOT NULL AND alerted_at IS NULL AND state='open'`) != 1 {
		t.Fatal("policy did not settle the notice")
	}
	f.exec(`UPDATE bots SET notify_policy='all'`)
	f.pass()
	if got := f.toldAlerts(); got != "" {
		t.Fatalf("late alert %q", got)
	}
}

func TestRequestRetryErrorDoesNotBlockNextBot(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.post("chief", "Check tickets")
	f.post("scout", "Check the platform")
	f.exec(`UPDATE bot_turns SET status='failed',finished_at=$1,settled_at=$1,error='Lost connection'`, f.clock.Now())
	f.exec(`CREATE FUNCTION reject_first_retry() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
 IF NEW.retry_of_turn_id=(SELECT id FROM bot_turns WHERE status='failed' ORDER BY id LIMIT 1) THEN
 RAISE EXCEPTION 'first retry blocked';
 END IF;
 RETURN NEW;
 END $$;
 CREATE TRIGGER reject_first_retry BEFORE INSERT ON bot_turns FOR EACH ROW EXECUTE FUNCTION reject_first_retry()`)
	f.clock.Add(silentAfter)
	if err := f.e.requestPass(f.ctx); err == nil || !strings.Contains(err.Error(), "first retry blocked") {
		t.Fatalf("missing error %v", err)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id IS NOT NULL`); n != 1 {
		t.Fatalf("other retries = %d", n)
	}
}

func TestRequestTimeoutLeavesRetryToOwner(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"day", "quiet hours"} {
		t.Run(when, func(t *testing.T) {
			f := chief(t, true)
			if when == "quiet hours" {
				f.quietFor(time.Hour)
			}
			m, _ := f.startChat("chief", "Check the timetable", "agent-1")
			f.works("agent-1", 22*time.Minute)
			if turn, _ := f.turn(m.TurnID); !turn.TimedOut || turn.Status != TurnFailed {
				t.Fatal("expected a failed turn at its time limit")
			}
			f.landCollects()
			f.clock.Add(silentAfter + time.Minute)
			f.pass()
			if when == "quiet hours" && len(f.alerted()) != 0 {
				t.Fatal("the stop notice did not wait for quiet hours to end")
			}
			f.requestState(m.ID, "open")
			f.passesAfter(time.Hour)
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID); n != 0 {
				t.Fatalf("automatic retries after timeout = %d", n)
			}
			if n := f.count(`SELECT count(*) FROM needs_you_candidates WHERE kind='failed' AND id=$1`, m.TurnID); n != 1 {
				t.Fatal("the owner lost the option to retry")
			}
			if a := f.alerted(); len(a) != 1 || !strings.Contains(a[0], "stopped after 20 minutes") {
				t.Fatalf("expected one stop notice, got %q", a)
			}
			f.requestState(m.ID, "open")
		})
	}
}

func TestRequestOwnerRetryTimeoutGetsNewNotice(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the crossing", "agent-1")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Lost connection"); err != nil {
		t.Fatal(err)
	}
	if a := f.alerted(); len(a) != 1 || !strings.Contains(a[0], "Lost connection") {
		t.Fatalf("expected the original failure alert, got %q", a)
	}
	retry, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.landCollects()
	f.pass()
	f.run(retry.ID, "agent-2")
	f.works("agent-2", 22*time.Minute)
	if turn, _ := f.turn(retry.ID); !turn.TimedOut {
		t.Fatal("expected the owner's retry to reach its time limit")
	}
	f.passesAfter(time.Hour)
	if a := f.alerted(); len(a) != 2 || !strings.Contains(a[1], "stopped after 20 minutes") {
		t.Fatalf("expected one new alert for the owner's retry, got %q", a)
	}
	f.requestState(m.ID, "open")
}

func TestRequestRetrySharesFailureAlert(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"no host", "retry times out", "held notice"} {
		t.Run(path, func(t *testing.T) {
			f := chief(t, true)
			if path == "held notice" {
				f.quietFor(time.Hour)
			}
			m, _ := f.startChat("chief", "Check the crossing", "agent-1")
			if _, err := f.s.AckReply(f.ctx, f.ann, "host-1", m.TurnID, "Checking."); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Lost connection"); err != nil {
				t.Fatal(err)
			}
			f.agent("agent-1", "idle", 1, "")
			f.clock.Add(2 * time.Second)
			f.pass()
			f.landCollects()
			f.clock.Add(silentAfter)
			f.pass()
			if path == "held notice" {
				if len(f.alerted()) != 0 {
					t.Fatal("notified in quiet hours")
				}
				if f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID) != 0 {
					t.Fatal("retried before the held notice could be sent")
				}
				f.clock.Add(time.Hour)
				f.pass()
			}
			id := f.count1(`SELECT id::text FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID)
			if path == "no host" {
				f.exec(`UPDATE hosts SET connected=false`)
			}
			f.pass()
			switch path {
			case "no host":
				f.clock.Add(alertAfter + time.Minute)
				f.pass()
				if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND start_delayed_since IS NOT NULL`, id) != 1 {
					t.Fatal("expected a delayed retry")
				}
			case "retry times out":
				f.run(id, "agent-2")
				f.works("agent-2", 22*time.Minute)
				if turn, _ := f.turn(id); !turn.TimedOut {
					t.Fatal("expected the retry to reach its limit")
				}
			case "held notice":
				f.run(id, "agent-2")
				f.says(id, "The crossing is open.")
			}
			f.passesAfter(2 * alertAfter)
			if a := f.alerted(); len(a) != 1 || !strings.Contains(a[0], "Lost connection") {
				t.Fatalf("expected only the original failure alert, got %q", a)
			}
		})
	}
}

func TestRequestClosedBeforeTimeoutStillReportsStop(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the timetable", "agent-1")
	if err := f.s.DecideRequest(f.ctx, f.ann, "host-1", m.TurnID, m.ID, "done", "Already checked"); err != nil {
		t.Fatal(err)
	}
	f.works("agent-1", 21*time.Minute)
	f.pass()
	f.requestState(m.ID, "done/bot")
	if alerts := f.alerted(); len(alerts) != 1 || !strings.Contains(alerts[0], "stopped after 20 minutes") {
		t.Fatalf("expected one timeout notice, got %q", alerts)
	}
}

func requestDueForRetry(t *testing.T) (*engineFixture, Message) {
	t.Helper()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the trail", "agent-1")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Lost connection"); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.landCollects()
	f.clock.Add(silentAfter)
	return f, m
}

func TestRequestNoAutomaticRetryAfterLongPause(t *testing.T) {
	t.Parallel()
	f, m := requestDueForRetry(t)
	f.exec(`UPDATE bots SET status='paused',is_primary=false WHERE id=$1`, m.BotID)
	f.pass()
	f.clock.Add(72 * time.Hour)
	f.exec(`UPDATE bots SET status='active' WHERE id=$1`, m.BotID)
	f.pass()
	f.requestState(m.ID, "open")
	if f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID) != 0 {
		t.Fatal("resuming the bot replayed an old instruction")
	}
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
		t.Fatal(err)
	}
}

func TestRequestRetryOnlyOpenMessageOfSharedTurn(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"automatic", "owner", "late steer", "withdraw queued retry", "answered"} {
		t.Run(how, func(t *testing.T) {
			f := chief(t, true)
			file, ref := f.upload(f.ann, "trail.csv", "text/csv", []byte("distance"))
			m, _ := f.startChat("chief", "Check the trail "+ref, "agent-first")
			var second int64
			var pendingSend string
			if how == "owner" || how == "late steer" {
				f.agent("agent-first", "running", 0, "")
				second = f.post("chief", "Check the return route").ID
				command := f.str(`SELECT steer_command_id::text FROM bot_messages WHERE id=$1 AND turn_id=$2`, second, m.TurnID)
				if how == "owner" {
					f.finish(command, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
				} else {
					pendingSend = command
				}
			} else {
				_, other := f.upload(f.ann, "return.csv", "text/csv", []byte("time"))
				second = f.joinOwnerTurn(m.TurnID, "Check the return route "+other)
			}
			if err := f.s.DismissRequest(f.ctx, f.ann, "chief", second); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Lost connection"); err != nil {
				t.Fatal(err)
			}
			f.agent("agent-first", "idle", 1, "")
			f.clock.Add(2 * time.Second)
			f.pass()
			f.landCollects()
			if f.count(`SELECT count(*) FROM needs_you WHERE kind='failed' AND id=$1`, m.TurnID) != 1 {
				t.Fatal("missing Retry before the messages move")
			}
			if err := needshistory.Shown(f.ctx, f.d.Owner, f.ann, []needshistory.Card{{Kind: "failed", ID: m.TurnID}}); err != nil {
				t.Fatal(err)
			}
			manual := how == "owner" || how == "late steer"
			if manual {
				if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
					t.Fatal(err)
				}
			} else {
				f.clock.Add(silentAfter)
				f.pass()
			}
			if len(f.alerted()) != 1 {
				t.Fatalf("want one alert for the first message, got %v", f.alerted())
			}
			retry := f.str(`SELECT id::text FROM bot_turns WHERE retry_of_turn_id=$1 AND asked_message_id=$2`, m.TurnID, m.ID)
			if f.count(`SELECT count(*) FROM bot_messages WHERE turn_id=$1 AND id IN ($2,$3)`, retry, m.ID, second) != 2 {
				t.Fatal("the messages must move together")
			}
			if f.count(`SELECT count(*) FROM needs_you_history WHERE kind='failed' AND id=$1 AND close_reason='retried'`, m.TurnID) != 1 {
				t.Fatal("the failure must be recorded as retried")
			}
			f.requestState(second, "dropped/owner")
			f.requestState(m.ID, "open")
			if f.count(`SELECT count(*) FROM bot_open_requests`) != 1 {
				t.Fatal("only the outstanding request belongs in the open count")
			}
			if f.count(`SELECT count(*) FROM needs_you WHERE kind='failed' AND id=$1`, m.TurnID) != 0 {
				t.Fatal("closed message left a dead Retry card")
			}
			if how == "withdraw queued retry" {
				f.clock.Add(time.Second)
				if _, err := f.s.DismissTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
					t.Fatal(err)
				}
				f.requestState(m.ID, "dropped/owner")
				if f.count(`SELECT count(*) FROM bot_requests WHERE asked_message_id=$1 AND ended_at=$2`, m.ID, f.clock.Now()) != 1 {
					t.Fatal("withdrawal was dated by the transfer")
				}
				return
			}
			f.pass()
			a := f.run(retry, "agent-second")
			if pendingSend != "" {
				f.finish(pendingSend, hostclient.CommandFailed, hostclient.CommandResult{AgentGone: true}, "Agent gone")
				if f.count(`SELECT count(*) FROM bot_messages WHERE id=$1 AND turn_id=$2`, second, retry) != 1 {
					t.Fatal("a late send failure moved the withdrawn follow-up off the retry")
				}
			}
			for _, prompt := range []string{a.Prompt, a.TurnPrompt} {
				has(t, "retry", prompt, "Check the trail")
				hasNot(t, "retry", prompt, "Check the return route", "return.csv", "Still open (context only)")
			}
			if len(a.Attachments) != 1 || a.Attachments[0].ID != file {
				t.Fatal("only the open message's attachment should reach the host")
			}
			if how != "answered" {
				if _, err := f.s.Fail(f.ctx, f.ann, "host-1", retry, "Lost again"); err != nil {
					t.Fatal(err)
				}
				f.agent("agent-second", "idle", 1, "")
				f.clock.Add(2 * time.Second)
				f.pass()
				f.landCollects()
				f.requestState(m.ID, "open")
				f.requestState(second, "dropped/owner")
				if f.count(`SELECT count(*) FROM needs_you WHERE kind='failed'`) != 1 ||
					f.str(`SELECT id::text FROM needs_you WHERE kind='failed'`) != retry {
					t.Fatal("expected just the retry's failure card")
				}
				if f.str(`SELECT title FROM needs_you WHERE kind='failed' AND id=$1`, retry) != m.Body {
					t.Fatal("card names the withdrawn message")
				}
				want := 1
				if manual {
					want = 2
				}
				if got := len(f.alerted()); got != want {
					t.Fatalf("got %d notices, want %d", got, want)
				}
				if _, err := f.s.DismissTurn(f.ctx, f.ann, owner, "chief", retry); err != nil {
					t.Fatal(err)
				}
				f.requestState(m.ID, "dropped/owner")
				f.requestState(second, "dropped/owner")
				return
			}
			f.says(retry, "The trail is open.")
			f.pass()
			f.requestState(m.ID, "done/answer")
			f.requestState(second, "dropped/owner")
			if f.count(`SELECT count(*) FROM needs_you WHERE kind='failed' AND id=$1`, m.TurnID) != 0 {
				t.Fatal("the original failure resurfaced after the retry answered")
			}
			next := f.post("chief", "Which path is shorter?")
			f.pass()
			history := f.run(next.TurnID, "agent-third")
			hasNot(t, "later chat history", history.Prompt, "Check the return route")
		})
	}
}

func TestRequestRetryRechecksInputAtStart(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the trail", "agent-first")
	older := f.joinOwnerTurn(m.TurnID, "Look at the crossing")
	f.exec(`UPDATE bot_requests SET state='unknown', historical=true WHERE asked_message_id=$1`, older)
	newer := f.joinOwnerTurn(m.TurnID, "Check the return route")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Lost connection"); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-first", "idle", 1, "")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.landCollects()
	retry, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID)
	if err != nil || retry.AskedMessageID != newer {
		t.Fatalf("retry question = %d, want %d (%v)", retry.AskedMessageID, newer, err)
	}
	if err := f.s.DismissRequest(f.ctx, f.ann, "chief", newer); err != nil {
		t.Fatal(err)
	}
	f.pass()
	a := f.run(retry.ID, "agent-second")
	has(t, "retry", a.TurnPrompt, "Check the trail", "Look at the crossing")
	hasNot(t, "retry", a.Prompt, "Check the return route")
	if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND asked_message_id=$2`, retry.ID, older) != 1 {
		t.Fatal("the latest remaining message, even if historical and unknown, must be the question")
	}
}

func TestRequestRetryWithoutOpenInput(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"before queue", "before dispatch"} {
		t.Run(when, func(t *testing.T) {
			f, m := requestDueForRetry(t)
			if when == "before dispatch" {
				f.pass()
				if f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1 AND status='queued'`, m.TurnID) != 1 {
					t.Fatal("expected a queued retry")
				}
			}
			if err := f.s.DismissRequest(f.ctx, f.ann, "chief", m.ID); err != nil {
				t.Fatal(err)
			}
			if when == "before queue" {
				if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
					t.Fatalf("expected Retry to refuse a closed request, got %v", err)
				}
			}
			f.pass()
			if f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1 AND (status<>'canceled' OR start_command_id IS NOT NULL)`, m.TurnID) != 0 {
				t.Fatal("retried a withdrawn instruction")
			}
		})
	}
}

func TestRequestClosedFollowUpCannotBeSteered(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"done", "drop"} {
		t.Run(op, func(t *testing.T) {
			f, running, first, second := waitingFixture(t)
			if err := f.s.DecideRequest(f.ctx, f.ann, "host-1", running.TurnID, second.ID, op, "Already checked"); err != nil {
				t.Fatal(err)
			}
			_, err := f.s.SendWaitingNow(f.ctx, f.ann, owner, "chief", second.ID)
			if waitingReason(t, err) != WaitingNotNow || len(f.commands(hostclient.SendMessageKind)) != 0 {
				t.Fatal("the closed message was sent to the running agent")
			}
			f.says(running.TurnID, "Ready.")
			f.pass()
			a := f.run(first.TurnID, "agent-next")
			has(t, "queued turn", a.TurnPrompt, first.Body)
			hasNot(t, "queued turn", a.Prompt, second.Body)
		})
	}
}

func TestRequestProviderRetryWithoutOpenInput(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the trail", "agent-first")
	if err := f.s.DecideRequest(f.ctx, f.ann, "host-1", m.TurnID, m.ID, "done", "Already checked"); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-first", "idle", 1, "API Error: 503 Service Unavailable")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	if f.str(`SELECT status FROM bot_turns WHERE id=$1`, m.TurnID) != "failed" ||
		f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID) != 0 {
		t.Fatal("a provider failure must not retry a closed request")
	}
}

func TestRequestRetryAfterPostedAnswerDoesNotClaimSilence(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "helper")
	m, _ := f.startChat("helper", "When is the crossing?", "agent-1")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "At noon."); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND status='failed' AND replied`, m.TurnID) != 1 {
		t.Fatal("expected a provider failure after the first reply")
	}
	f.landCollects()
	f.clock.Add(time.Second)
	f.pass()
	retry := f.str(`SELECT id::text FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID)
	f.run(retry, "agent-2")
	// Hold the normal reply push so it cannot mask a false failure alert.
	f.quietFor(time.Hour)
	f.end(retry, nil)
	f.clock.Add(time.Hour + silentAfter)
	f.pass()
	f.requestState(m.ID, "open")
	if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND status='succeeded'
 AND settled_at IS NOT NULL AND from_owner AND asked_message_id=$2 AND NOT replied AND notify_count=0`, retry, m.ID) != 1 {
		t.Fatal("expected an empty, settled retry with no notice")
	}
	if strings.Contains(f.toldAlerts(), "there was no answer") {
		t.Fatal("the first attempt had answered")
	}
}

func TestRequestDismissFailureAfterRetryQueued(t *testing.T) {
	t.Parallel()
	f, m := requestDueForRetry(t)
	if err := f.e.requestPass(f.ctx); err != nil {
		t.Fatal(err)
	}
	retry := f.str(`SELECT t.id::text FROM bot_turns t JOIN bot_messages m ON m.turn_id=t.id
 WHERE t.retry_of_turn_id=$1 AND t.status='queued' AND m.id=$2`, m.TurnID, m.ID)
	for range 2 {
		if _, err := f.s.DismissTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
			t.Fatal(err)
		}
	}
	f.requestState(m.ID, "dropped/owner")
	f.pass()
	if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND status='canceled' AND started_at IS NULL`, retry) != 1 {
		t.Fatal("Never mind left the retry able to start")
	}
}

func TestRequestFailedTurnRetriesOnce(t *testing.T) {
	t.Parallel()
	f, m := requestDueForRetry(t)
	f.pass()
	f.e = NewEngine(f.s)
	f.pass()
	id := f.count1(`SELECT id::text FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID)
	a := f.run(id, "agent-2")
	has(t, "retry", a.TurnPrompt, "Lost connection", "Check the trail")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", id, "Lost again"); err != nil {
		t.Fatal(err)
	}
	f.passesAfter(12 * time.Minute)
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id IS NOT NULL`); n != 1 {
		t.Fatalf("retries = %d", n)
	}
	if got := f.toldAlerts(); strings.Count(got, " | ") != 1 {
		t.Fatalf("expected one failure notice, got %q", got)
	}
	if _, err := f.s.DismissTurn(f.ctx, f.ann, owner, "chief", id); err != nil {
		t.Fatal(err)
	}
	f.requestState(m.ID, "dropped/owner")
}
