package bot

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const noEnv = "bot agent: the agent's env is refused"

// refuse has the host say that the newest start failed with nothing started.
func (f *engineFixture) refuse(why string) {
	f.t.Helper()
	id := f.liveStart()
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
	f.finish(id, hostclient.CommandFailed, hostclient.CommandResult{WorkspaceID: "wks-bot", NotStarted: true}, why)
}

// liveStart is the start command of the turn that is starting. The clock stands still between a
// refused start and its retry, so their creation times cannot tell them apart.
func (f *engineFixture) liveStart() string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT start_command_id::text FROM bot_turns WHERE status IN ('starting', 'running')
		AND start_command_id IS NOT NULL ORDER BY started_at DESC LIMIT 1`).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// starts counts the starts in the database: each holds its whole prompt, and a day of retries looks
// after every step.
func (f *engineFixture) starts() int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM commands WHERE kind = $1`, hostclient.BotTurnStartKind)
}

// retryUntilFailed refuses every start of turn id until the engine gives up, and says how long
// that took and how many starts it made.
func (f *engineFixture) retryUntilFailed(id string) (time.Duration, int) {
	f.t.Helper()
	from, n := f.clock.Now(), f.starts()-1 // its first is under way
	for range 500 {
		if cur := f.starts(); cur > n {
			n = cur
			f.refuse(noEnv)
		}
		turn, _ := f.turn(id)
		if turn.Status == TurnFailed {
			return f.clock.Now().Sub(from), n
		}
		// on to its next try, in one step: it is a day's worth of passes otherwise
		step := time.Second
		if turn.StartRetryAt != nil {
			step = max(turn.StartRetryAt.Sub(f.clock.Now()), step)
		}
		f.clock.Add(step)
		f.pass()
	}
	f.t.Fatal("the engine never gave up")
	return 0, 0
}

// nearlyUp leaves turn id half an hour of its day of retries.
func (f *engineFixture) nearlyUp(id string) {
	f.t.Helper()
	f.exec(`UPDATE bot_turns SET start_retry_until = $2 WHERE id = $1`, id, f.clock.Now().Add(30*time.Minute))
}

func (f *engineFixture) post(slug, text string) Message {
	f.t.Helper()
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, slug, "", text)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// moves are the status changes of routine id the audit log says the server made.
func (f *fixture) moves(id string) []string {
	f.t.Helper()
	var moves []string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(array_agg(replace(action, 'bot_routine.', '') || ': ' || (summary->>'before') || ' to ' || (summary->>'after') ORDER BY id), '{}')
		FROM audit_events WHERE action LIKE 'bot_routine.auto%' AND object_id = $1 AND actor_kind = 'server' AND account_id = $2`, id, f.ann).Scan(&moves); err != nil {
		f.t.Fatal(err)
	}
	return moves
}

func (f *engineFixture) routine(id string) Routine {
	f.t.Helper()
	r, err := scanRoutine(f.d.Owner.QueryRow(f.ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1`, id))
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *engineFixture) oneTime(slug string) Routine {
	f.t.Helper()
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, slug, RoutineSpec{Name: str("Reminder"), Instructions: str("Remind me."),
		At: str(f.clock.Now().Add(time.Hour).Format(time.RFC3339))})
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *engineFixture) routineTurn(id string) string {
	f.t.Helper()
	var turn string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE routine_id = $1 ORDER BY created_at DESC LIMIT 1`, id).Scan(&turn); err != nil {
		f.t.Fatal(err)
	}
	return turn
}

func TestAMessageWhoseTurnCannotStartIsRetriedAndThenAnswered(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "What is on this week?")
	f.pass()
	f.refuse(noEnv)
	turn, extra := f.turn(m.TurnID)
	if turn.Status != TurnQueued || turn.Host != "" || turn.StartedAt != nil || turn.StartFailures != 1 || turn.StartRetryAt == nil ||
		turn.StartFailed || !strings.Contains(turn.Error, noEnv) || extra["start_command_id"] != nil {
		t.Fatalf("after a refused start = %+v %v", turn, extra)
	}
	f.pass()
	if n := f.starts(); n != 1 {
		t.Fatalf("retried at once: %d starts", n)
	}
	f.clock.Add(15 * time.Second)
	f.pass()
	if n := f.starts(); n != 2 {
		t.Fatalf("starts = %d, want a second", n)
	}
	starts := f.commands(hostclient.BotTurnStartKind)
	if a := startArgs(t, starts[1]); a.TurnID != m.TurnID || !strings.Contains(a.TurnPrompt, "What is on this week?") {
		t.Fatalf("second start = %+v", a)
	}
	f.finish(starts[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	if turn, _ = f.turn(m.TurnID); turn.Status != TurnRunning || turn.Error != "" || turn.StartRetryAt != nil {
		t.Fatalf("started = %+v", turn)
	}
	if n := f.count(`SELECT count(*) FROM notification_events`); n != 0 {
		t.Fatalf("notices = %d for a message that was only delayed", n)
	}
}

func TestStartRetriesAreLimitedThenTheOwnerIsToldAndMayRetry(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Book it.")
	f.pass()
	took, n := f.retryUntilFailed(m.TurnID)
	if took < 24*time.Hour || took > 24*time.Hour+10*time.Minute || n < 200 || n > 320 {
		t.Fatalf("gave up after %s and %d starts", took, n)
	}
	turn, _ := f.turn(m.TurnID)
	if !turn.StartFailed || turn.StartUncertain || turn.StartRetryAt != nil || turn.FinishedAt == nil || !strings.HasPrefix(turn.Error, "could not start: ") {
		t.Fatalf("given up = %+v", turn)
	}
	// One turn sends at most one notice: the 10-minute urgent start alert already notified for this turn,
	// linking directly to the waiting message.
	wantURL := fmt.Sprintf("/bots/chief?message=%d", m.ID)
	if k := f.count(`SELECT count(*) FROM notification_events WHERE kind = 'bot_alert' AND url = $1`, wantURL); k != 1 || len(f.push.msgs) != 1 || f.push.msgs[0].URL != wantURL {
		t.Fatalf("notices = %d, pushes = %+v, want 1 linking to %s", k, f.push.msgs, wantURL)
	}
	f.clock.Add(time.Hour)
	f.pass()
	if f.starts() != n {
		t.Fatal("started again with no retry asked")
	}

	other := f.bot(f.ann, "other")
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, other.Slug, m.TurnID); Status(err) != 404 {
		t.Fatalf("another bot's turn: %v", err)
	}
	if _, err := f.s.RetryTurn(f.ctx, f.bob, owner, "chief", m.TurnID); Status(err) != 404 {
		t.Fatalf("another account's turn: %v", err)
	}
	turn, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID)
	if err != nil || turn.Status != TurnQueued || turn.StartFailed || turn.FinishedAt != nil || turn.Outcome != "" || !strings.Contains(turn.Error, noEnv) {
		t.Fatalf("retry = %+v (%v)", turn, err)
	}
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
		t.Fatalf("a second retry: %v", err)
	}
	f.pass()
	if f.count(`SELECT count(*) FROM notification_events WHERE card_kind='failed' AND card_id=$1 AND card_closed_at IS NOT NULL`, m.TurnID) != 1 {
		t.Fatal("a requeued start still has a notice")
	}
	if len(f.push.closed) != 1 || f.push.closed[0] != f.push.msgs[0].CardKey {
		t.Fatalf("wrong close packet %v", f.push.closed)
	}
	if f.starts() != n+1 {
		t.Fatalf("starts = %d after the retry, want %d", f.starts(), n+1)
	}
	if turn, _ = f.turn(m.TurnID); turn.Status != TurnStarting || !strings.Contains(turn.Error, noEnv) {
		t.Fatalf("why it had failed is lost before it runs: %+v", turn)
	}
	f.refuse(noEnv) // and it is retried by itself for a while again
	if turn, _ = f.turn(m.TurnID); turn.Status != TurnQueued || turn.StartRetryAt == nil {
		t.Fatalf("refused after a retry = %+v", turn)
	}
}

// Work that may have started is never started again by itself.
func TestAnUncertainStartIsNeverRetriedByItself(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(f *engineFixture, id string){
		"a host that does not say": func(f *engineFixture, id string) {
			f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
			f.finish(id, hostclient.CommandFailed, nil, "deadline exceeded")
		},
		"a start delivered twice": func(f *engineFixture, id string) {
			f.exec(`UPDATE commands SET sent_at = $2, attempts = 2 WHERE id = $1`, id, f.clock.Now())
			f.finish(id, hostclient.CommandFailed, hostclient.CommandResult{NotStarted: true}, noEnv)
		},
		"sent, then no result": func(f *engineFixture, id string) {
			f.exec(`UPDATE commands SET status = 'sent', sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
			f.clock.Add(startTTL + time.Second)
			f.pass()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			m := f.post("chief", "Pay the invoice.")
			f.pass()
			end(f, f.commands(hostclient.BotTurnStartKind)[0].ID)
			turn, _ := f.turn(m.TurnID)
			if turn.Status != TurnFailed || !turn.StartFailed || !turn.StartUncertain {
				t.Fatalf("turn = %+v", turn)
			}
			f.clock.Add(time.Hour)
			f.pass()
			if f.starts() != 1 {
				t.Fatal("work that may have started was started again")
			}
		})
	}
}

// A host that notes what it gives to agents knows of every delivery, also after a restart.
func TestAStartThatWasNeverGivenIsRetriedHoweverOftenItWasDelivered(t *testing.T) {
	t.Parallel()
	for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
		t.Run(runtime, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			m := f.post("chief", "Pay the invoice.")
			f.pass()
			id := f.commands(hostclient.BotTurnStartKind)[0].ID
			f.exec(`UPDATE bot_turns SET runtime = $2 WHERE id = $1`, m.TurnID, runtime)
			f.exec(`UPDATE commands SET sent_at = $2, attempts = 3 WHERE id = $1`, id, f.clock.Now())
			f.finish(id, hostclient.CommandFailed, hostclient.CommandResult{NotStarted: true, NeverGiven: true}, noEnv)
			turn, _ := f.turn(m.TurnID)
			if turn.Status != TurnQueued || turn.StartFailures != 1 || turn.StartUncertain || turn.StartRetryAt == nil {
				t.Fatalf("turn = %+v", turn)
			}
			f.clock.Add(time.Minute)
			f.pass()
			if f.starts() != 2 {
				t.Fatalf("starts = %d, want the retry", f.starts())
			}
		})
	}
}

func TestAStartNoHostTookIsRetriedAndCannotBeTakenLater(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Hello?")
	f.pass()
	first := f.commands(hostclient.BotTurnStartKind)[0].ID
	f.clock.Add(startTTL + time.Second)
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnQueued || turn.StartFailures != 1 {
		t.Fatalf("turn = %+v", turn)
	}
	if n := f.count(`SELECT count(*) FROM commands WHERE id = $1 AND status = 'expired'`, first); n != 1 {
		t.Fatal("the undelivered start may still reach a host")
	}
	f.clock.Add(time.Minute)
	f.pass()
	if f.starts() != 2 {
		t.Fatalf("starts = %d", f.starts())
	}
}

// A result that arrives after its turn was given up on says what really happened.
func TestALateStartIsTheTurnsAgentAfterAll(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Pay the invoice.")
	f.pass()
	id := f.commands(hostclient.BotTurnStartKind)[0].ID
	f.exec(`UPDATE commands SET status = 'sent', sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
	f.clock.Add(startTTL + time.Second)
	f.pass()
	f.finish(id, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	turn, _ := f.turn(m.TurnID)
	if turn.Status != TurnRunning || turn.AgentID != "agent-1" || turn.StartFailed || turn.FinishedAt != nil {
		t.Fatalf("turn = %+v", turn)
	}
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
		t.Fatalf("retry of a running turn: %v", err)
	}
}

func TestALateStartBehindAnotherTurnIsStopped(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "First.")
	f.pass()
	id := f.commands(hostclient.BotTurnStartKind)[0].ID
	f.exec(`UPDATE commands SET status = 'sent', sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
	f.clock.Add(startTTL + time.Second)
	f.pass()
	f.post("chief", "Second.")
	f.pass()
	f.finish(id, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnFailed {
		t.Fatalf("turn = %+v", turn)
	}
	if c := f.commands(hostclient.CancelAgentKind); len(c) != 1 || !strings.Contains(string(c[0].Args), "agent-1") {
		t.Fatalf("cancels = %+v", c)
	}
}

// A turn waiting for its next try holds nothing else up, and a new message is its next try.
func TestATurnWaitingToRetryLetsOthersRunAndANewMessageTriesItNow(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "One.")
	f.pass()
	f.refuse(noEnv)
	th, err := f.s.CreateThread(f.ctx, f.ann, owner, "chief", "Other")
	if err != nil {
		t.Fatal(err)
	}
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", th.ID, "Elsewhere.")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if turn, _ := f.turn(m2.TurnID); turn.Status != TurnStarting {
		t.Fatalf("the other thread waits: %+v", turn)
	}
	m3 := f.post("chief", "Still there?")
	if m3.TurnID != m.TurnID {
		t.Fatal("the new message has a turn of its own")
	}
	if turn, _ := f.turn(m.TurnID); turn.StartRetryAt != nil {
		t.Fatalf("still waits: %+v", turn)
	}
}

func TestAOneTimeRoutineIsNotUsedUpByAStartThatFails(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	r := f.oneTime("chief")
	f.clock.Add(time.Hour)
	f.pass()
	id := f.routineTurn(r.ID)
	f.refuse(noEnv)
	if r = f.routine(r.ID); r.Status != RoutineActive || !strings.Contains(r.StatusReason, "could not start") || r.ConsecutiveFailures != 0 {
		t.Fatalf("routine = %+v", r)
	}
	f.pass() // it stays so: its turn, not a new slot, is its run
	if r = f.routine(r.ID); r.Status != RoutineActive {
		t.Fatalf("routine = %+v", r)
	}
	// It runs three hours late, and is told to check first.
	for f.clock.Now().Before(r.RunAt.Add(3 * time.Hour)) {
		n := f.starts()
		f.clock.Add(4 * time.Minute)
		f.pass()
		if f.starts() > n {
			f.refuse(noEnv)
		}
	}
	n := f.starts()
	f.clock.Add(16 * time.Minute)
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != n+1 || f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID) != 1 {
		t.Fatalf("starts = %d after %d", len(starts), n)
	}
	if p := startArgs(t, starts[n]).TurnPrompt; !strings.Contains(p, "late") || !strings.Contains(p, "still wanted") {
		t.Fatalf("a late one-time job's prompt = %q", p)
	}
	f.finish(starts[n].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	if r = f.routine(r.ID); r.Status != RoutineEnded || r.StatusReason != "fired its one time" {
		t.Fatalf("started: %+v", r)
	}
	if turn, _ := f.turn(id); turn.Status != TurnRunning {
		t.Fatalf("turn = %+v", turn)
	}
}

func TestAnOnTimeOneTimeRoutineIsNotCalledLate(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.oneTime("chief")
	f.clock.Add(time.Hour)
	f.pass()
	if p := startArgs(t, f.commands(hostclient.BotTurnStartKind)[0]).TurnPrompt; strings.Contains(p, "still wanted") {
		t.Fatalf("prompt = %q", p)
	}
}

func TestAOneTimeRoutineThatNeverStartsPausesAndCanBeRetried(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	r := f.oneTime("chief")
	f.clock.Add(time.Hour)
	f.pass()
	id := f.routineTurn(r.ID)
	if took, _ := f.retryUntilFailed(id); took < 24*time.Hour || took > 25*time.Hour {
		t.Fatalf("gave up after %s", took)
	}
	if r = f.routine(r.ID); r.Status != RoutinePaused || !strings.Contains(r.StatusReason, "not done") {
		t.Fatalf("routine = %+v", r)
	}
	if len(f.push.msgs) != 1 || !strings.Contains(f.push.msgs[0].Title, "cannot start") {
		t.Fatalf("pushes = %+v", f.push.msgs)
	}
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", id); err != nil {
		t.Fatal(err)
	}
	if r = f.routine(r.ID); r.Status != RoutineActive {
		t.Fatalf("retried: %+v", r)
	}
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
	if r = f.routine(r.ID); r.Status != RoutineEnded {
		t.Fatalf("ran: %+v", r)
	}
	if got, want := f.moves(r.ID), []string{"auto_pause: active to paused"}; !slices.Equal(got, want) {
		t.Errorf("the server is said to have made %q, want %q: not the retry, nor the routine's own one run", got, want)
	}
}

// A one-time routine that was paused ends when its run starts after all, and the log says so.
func TestAPausedOneTimeRoutineThatRunsAfterAllIsAuditedAsEnded(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	r := f.oneTime("chief")
	f.clock.Add(time.Hour)
	f.pass()
	f.exec(`UPDATE bot_routines SET status = 'paused' WHERE id = $1`, r.ID)
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
	if got := f.moves(r.ID); f.routine(r.ID).Status != RoutineEnded || !slices.Equal(got, []string{"auto_end: paused to ended"}) {
		t.Fatalf("routine %+v, audited %q", f.routine(r.ID), got)
	}
}

// Pausing, rescheduling or deleting a routine takes back its run that is waiting to be retried.
func TestARoutineTheOwnerChangesDropsItsWaitingRun(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(f *engineFixture, r Routine) error{
		"pause": func(f *engineFixture, r Routine) error {
			_, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "chief", r.ID, RoutineSpec{Status: str(RoutinePaused)})
			return err
		},
		"reschedule": func(f *engineFixture, r Routine) error {
			_, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "chief", r.ID, RoutineSpec{At: str(f.clock.Now().Add(time.Hour).Format(time.RFC3339))})
			return err
		},
		"delete": func(f *engineFixture, r Routine) error { return f.s.DeleteRoutine(f.ctx, f.ann, owner, "chief", r.ID) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			r := f.oneTime("chief")
			f.clock.Add(time.Hour)
			f.pass()
			id := f.routineTurn(r.ID)
			f.refuse(noEnv)
			if err := change(f, r); err != nil {
				t.Fatal(err)
			}
			if turn, _ := f.turn(id); turn.Status != TurnCanceled {
				t.Fatalf("turn = %+v", turn)
			}
			f.clock.Add(10 * time.Minute)
			f.pass()
			if f.starts() != 1 {
				t.Fatalf("starts = %d", f.starts())
			}
		})
	}
}

func TestStartFailuresAreNotARecurringRoutinesOwn(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Digest"), Instructions: str("Digest."),
		Every: str("3h"), MaxConsecutiveFailures: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.clock.Add(f.routine(r.ID).NextAt.Sub(f.clock.Now()))
		f.pass()
		f.nearlyUp(f.routineTurn(r.ID))
		f.retryUntilFailed(f.routineTurn(r.ID))
		if got := f.routine(r.ID); got.Status != RoutineActive || got.ConsecutiveFailures != 0 || got.NextAt == nil {
			t.Fatalf("routine = %+v", got)
		}
	}
	// One turn sends at most one notice: the 10-minute urgent start alert already notified for the first run.
	if n := f.count(`SELECT count(*) FROM notification_events`); n != 1 {
		t.Fatalf("notices = %d, want 1", n)
	}
}

func TestAGateThatCouldNotRunIsNotTheRoutinesFailure(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	hourly, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Hourly"), Instructions: str("x"),
		Every: str("1h"), GateCommand: str("true"), MaxConsecutiveFailures: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Hour)
	f.pass()
	f.finish(f.commands(hostclient.BotGateRunKind)[0].ID, hostclient.CommandFailed, nil, "not connected")
	if r := f.routine(hourly.ID); r.Status != RoutineActive || r.ConsecutiveFailures != 0 {
		t.Fatalf("routine = %+v", r)
	}
	if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id = $1 AND status = 'gate_failed' AND reason = 'not connected'`, hourly.ID); n != 1 {
		t.Fatalf("firings = %d", n)
	}
}

func TestAOneTimeRoutinesGateIsTriedAgainForADay(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Once"), Instructions: str("x"),
		At: str(f.clock.Now().Add(time.Hour).Format(time.RFC3339)), GateCommand: str("true")})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Hour)
	f.exec(`UPDATE hosts SET connected = false`) // no host at all, then one that cannot run it
	f.pass()
	if got := f.routine(r.ID); got.Status != RoutineActive || got.NextAt == nil {
		t.Fatalf("no host: %+v", got)
	}
	f.exec(`UPDATE hosts SET connected = true`)
	seen := 0
	for f.clock.Now().Before(r.RunAt.Add(26 * time.Hour)) {
		f.clock.Add(16 * time.Minute)
		f.pass()
		if g := f.commands(hostclient.BotGateRunKind); len(g) > seen {
			seen = len(g)
			f.finish(g[seen-1].ID, hostclient.CommandFailed, nil, "not connected")
		}
	}
	got := f.routine(r.ID)
	if seen < 10 || got.Status != RoutinePaused || !strings.Contains(got.StatusReason, "not done") || len(f.push.msgs) != 2 {
		t.Fatalf("after %d gates, %d pushes: %+v", seen, len(f.push.msgs), got)
	}
	if got := f.moves(r.ID); len(got) != 1 || !strings.HasPrefix(got[0], "auto_pause: ") {
		t.Errorf("audited %q, want its one pause", got)
	}
}

func TestAGoalsOwnerMessageSurvivesARoundThatCannotStart(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "chief", CreateGoalInput{Title: "Ship", Objective: "Ship it."})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_goals SET status = 'needs_input' WHERE id = $1`, g.ID)
	f.exec(`DELETE FROM bot_turns WHERE goal_id = $1`, g.ID)
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", g.ThreadID, "Use the blue one.")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.nearlyUp(m.TurnID)
	f.retryUntilFailed(m.TurnID)
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
		t.Fatalf("retry of a goal round: %v", err)
	}
	n := f.starts()
	f.clock.Add(time.Minute)
	f.pass()
	f.clock.Add(time.Minute)
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) <= n {
		t.Fatal("the goal has no next round")
	}
	if a := startArgs(t, starts[len(starts)-1]); a.TurnID == m.TurnID || !strings.Contains(a.TurnPrompt, "Use the blue one.") {
		t.Fatalf("next round = %+v", a)
	}
}

func TestAContainerTurnsNextStartHasANewGeneration(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.containerBot(t)
	m := f.post("boxed", "Hello")
	f.pass()
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bot_turns SET status = 'running', container_id = 'ir-x-g0', running_at = now() WHERE id = $1`, m.TurnID); err != nil {
		t.Fatal(err)
	}
	f.refuse("the bot turn's Paseo daemon: never ready")
	if turn, extra := f.turn(m.TurnID); turn.Status != TurnQueued || extra["container_id"] != "" {
		t.Fatalf("turn = %+v", turn)
	}
	f.clock.Add(15 * time.Second)
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 2 || startArgs(t, starts[0]).Container.Generation != 0 || startArgs(t, starts[1]).Container.Generation != 1 {
		t.Fatalf("starts = %+v", starts)
	}
}

// The next agent is told which earlier messages nobody answered.
func TestHistoryMarksMessagesNobodyAnswered(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.startChat("chief", "Hi.", "agent-1")
	f.agent("agent-1", "idle", 1, "Hello.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	f.landCollects()
	lost := f.post("chief", "Cancel the booking")
	f.exec(`UPDATE bot_messages SET body = body || ' [attachment:11111111-2222-4333-8444-555555555555]' WHERE id = $1`, lost.ID)
	f.exec(`UPDATE bot_turns SET status = 'failed', outcome = 'failed', finished_at = now(), settled_at = now(), start_failed = true, start_failures = 1 WHERE id = $1`, lost.TurnID)
	f.post("chief", "What is next?")
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	a := startArgs(t, starts[len(starts)-1])
	i, j := strings.Index(a.Prompt, "Cancel the booking"), strings.Index(a.Prompt, "NOT ANSWERED")
	if i < 0 || j < 0 || !strings.Contains(a.Prompt, "What is next?") {
		t.Fatalf("prompt = %q", a.Prompt)
	}
	if strings.Contains(a.Prompt, "They were answered already: they are") {
		t.Fatal("the prompt still says every message was answered")
	}
	if a.ReuseAgentID != "agent-1" || !strings.Contains(a.TurnPrompt, "Cancel the booking") || strings.Contains(a.TurnPrompt, "[attachment:11111111") {
		t.Fatalf("the warm agent's turn prompt = %q", a.TurnPrompt)
	}
}

// What the owner canceled is not offered to the next agent as still wanting an answer.
func TestHistorySaysToLeaveACanceledMessage(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Send the invitations")
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
		t.Fatal(err)
	}
	f.post("chief", "What is next?")
	f.pass()
	p := startArgs(t, f.commands(hostclient.BotTurnStartKind)[0]).Prompt
	if !strings.Contains(p, "; its turn was canceled: leave it, unless asked for it again]\nSend the invitations") {
		t.Fatalf("prompt = %q", p)
	}
}

// containerBot is ann's container bot "boxed", with a container host and an image to run on.
func (f *engineFixture) containerBot(t *testing.T) {
	t.Helper()
	f.e.Container = ContainerLauncher{}
	sp := spec("boxed")
	sp.Runtime = RuntimeContainer
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		t.Fatal(err)
	}
	f.containerHost(f.ann, "box-1")
	f.publishImage()
}

func TestAOneTimeRoutineSkippedByAPausedBotSaysSo(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	r := f.oneTime("chief")
	f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'chief'`)
	f.clock.Add(time.Hour)
	f.pass()
	if r = f.routine(r.ID); r.Status != RoutineEnded || r.StatusReason != "its one time was skipped: the bot is paused" {
		t.Fatalf("routine = %+v", r)
	}
}
