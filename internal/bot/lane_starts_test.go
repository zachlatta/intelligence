package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The start of a turn that fails, is retried, comes late or is replaced, for a bot that runs several
// turns at once: what is true of one lane's start is nothing to its other lanes.

// startCmd is the start command of turn id, which must be under way.
func (f *engineFixture) startCmd(id string) string {
	f.t.Helper()
	var cmd string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT start_command_id::text FROM bot_turns WHERE id = $1 AND status = 'starting'`, id).Scan(&cmd); err != nil {
		f.t.Fatalf("turn %s is not starting: %v", id, err)
	}
	return cmd
}

// refuseTurn has the host say that turn id's start failed with nothing started.
func (f *engineFixture) refuseTurn(id string) {
	f.t.Helper()
	cmd := f.startCmd(id)
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, cmd, f.clock.Now())
	f.finish(cmd, hostclient.CommandFailed, hostclient.CommandResult{WorkspaceID: "wks-bot", NotStarted: true}, noEnv)
}

// unheard has the host take turn id's start and never answer, until the engine gives up on it. The
// bot's other turns go on meanwhile.
func (f *engineFixture) unheard(id string) (start string) {
	f.t.Helper()
	start = f.startCmd(id)
	f.exec(`UPDATE commands SET status = 'sent', sent_at = $2, attempts = 1 WHERE id = $1`, start, f.clock.Now())
	f.clock.Add(startTTL + time.Second)
	f.pass()
	if turn, _ := f.turn(id); turn.Status != TurnFailed || !turn.StartUncertain {
		f.t.Fatalf("turn = %+v", turn)
	}
	return start
}

func (f *engineFixture) isRunning(id, agent, when string) {
	f.t.Helper()
	if turn, _ := f.turn(id); turn.Status != TurnRunning || turn.AgentID != agent {
		f.t.Fatalf("%s: turn = %+v, want it running on %s", when, turn, agent)
	}
}

// canceled are the agents a host was told to stop.
func (f *engineFixture) canceled(want ...string) {
	f.t.Helper()
	cs := f.commands(hostclient.CancelAgentKind)
	if len(cs) != len(want) {
		f.t.Fatalf("stopped agents: %+v, want %v", cs, want)
	}
	for i, w := range want {
		if !strings.Contains(string(cs[i].Args), `"`+w+`"`) {
			f.t.Fatalf("stopped agents: %+v, want %v", cs, want)
		}
	}
}

// An agent that started late does its turn's work if its own lane is free, whatever the bot's other
// lanes do; it is stopped if its lane runs another turn by then.
func TestALateStartIsStoppedOnlyForItsOwnLane(t *testing.T) {
	t.Parallel()
	for name, sameLane := range map[string]bool{"another lane works": false, "its own lane works": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.laneHosts()
			f.busyBot(f.ann, "chief")
			_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
			side := f.thread("chief", "Side")
			late := f.say("chief", side, "First.")
			f.pass()
			start := f.unheard(late)
			next := ""
			if sameLane {
				next = f.say("chief", side, "Second.")
				f.pass()
				f.run(next, "agent-next")
			}
			f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-late"}, "")
			f.isRunning(round, "agent-goal", "the goal's round")
			if !sameLane {
				f.isRunning(late, "agent-late", "the late one")
				f.canceled()
				return
			}
			if turn, _ := f.turn(late); turn.Status != TurnFailed {
				t.Fatalf("the late one = %+v, want it given up on", turn)
			}
			f.isRunning(next, "agent-next", "the lane's next turn")
			f.canceled("agent-late")
		})
	}
}

// Turns that work in the bot's one main folder are never revived beside each other, lanes or not: a
// bot that runs one turn at a time, and one with a repository, have only that.
func TestALateStartIsStoppedInAFolderInUse(t *testing.T) {
	t.Parallel()
	for name, repo := range map[string]bool{"one turn at a time": false, "an attached repository": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.laneHosts()
			f.botOff(f.ann, "chief")
			if repo {
				f.maxTurns("chief", 3)
				f.exec(`UPDATE bots SET repo = '/srv/checkout'`)
			} else {
				f.maxTurns("chief", 1)
			}
			late := f.say("chief", f.thread("chief", "Side"), "First.")
			f.pass()
			start := f.unheard(late)
			chat := f.say("chief", "", "Second.")
			f.pass()
			f.run(chat, "agent-chat")
			f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-late"}, "")
			if turn, _ := f.turn(late); turn.Status != TurnFailed {
				t.Fatalf("the late one = %+v", turn)
			}
			f.isRunning(chat, "agent-chat", "the chat")
			f.canceled("agent-late")
		})
	}
}

// Two lanes' turns wait to be tried again, each at its own time, while a third works and a fourth
// starts at once. A try of one is no try of the other.
func TestEachLaneRetriesItsOwnStart(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.bot(f.ann, "chief")
	f.maxTurns("chief", 4)
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	main := f.say("chief", "", "Main.")
	side := f.say("chief", f.thread("chief", "Side"), "Side.")
	f.pass()
	f.refuseTurn(main)
	f.refuseTurn(side)
	f.exec(`UPDATE bot_turns SET start_retry_at = $2 WHERE id = $1`, side, f.clock.Now().Add(4*time.Minute))

	other := f.say("chief", f.thread("chief", "Other"), "Other.")
	f.pass()
	f.run(other, "agent-other") // neither holds up another lane
	for _, id := range []string{main, side} {
		if turn, _ := f.turn(id); turn.Status != TurnQueued || turn.StartFailures != 1 {
			t.Fatalf("a turn was tried before its time: %+v", turn)
		}
	}
	f.clock.Add(startRetryFirst + time.Second)
	f.pass()
	f.run(main, "agent-main")
	if turn, _ := f.turn(side); turn.Status != TurnQueued || turn.StartRetryAt == nil {
		t.Fatalf("the other lane's turn = %+v, want it to wait for its own time", turn)
	}
	f.clock.Add(4 * time.Minute)
	f.pass()
	if a := f.run(side, "agent-side"); a.LaneID == "" {
		t.Error("the retry left its lane's folder")
	}
	f.isRunning(round, "agent-goal", "the goal's round")
	f.isRunning(main, "agent-main", "the main chat")
	f.isRunning(other, "agent-other", "the other thread")
	if n := f.starts(); n != 6 { // four turns, two of them twice
		t.Errorf("%d starts, want 6", n)
	}
	f.canceled()
}

// A turn that waits to be tried again holds up no later one of its own lane either.
func TestARunWaitingToRetryLetsItsLanesNextOneStart(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Digest"), Instructions: str("Go."), Every: str("24h"), OverlapPolicy: str(OverlapQueue)})
	if err != nil {
		t.Fatal(err)
	}
	runs := make([]string, 2)
	for i := range runs {
		if runs[i], err = f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(time.Second)
	}
	f.pass()
	f.refuseTurn(runs[0])
	f.pass()
	f.run(runs[1], "agent-2")
	f.clock.Add(time.Minute)
	f.pass()
	if turn, _ := f.turn(runs[0]); turn.Status != TurnQueued {
		t.Fatalf("two runs of one routine at once: %+v", turn)
	}
	f.end(runs[1], nil)
	f.pass()
	f.run(runs[0], "agent-1")
}

// A message in a goal's thread that waits to be tried again does not hold up the goal's next round.
func TestAMessageWaitingToRetryHoldsUpNoGoalRound(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	g, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, status, created_by, created_at, start_failures, start_retry_at)
		SELECT account_id, bot_id, thread_id, 'message', 'foreground', 'queued', 'owner', $2, 1, $3 FROM bot_turns WHERE id = $1`,
		round, f.clock.Now(), f.clock.Now().Add(time.Hour))
	f.end(round, nil)
	for range 3 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE goal_id = $1`, g.ID); n != 2 {
		t.Fatalf("the goal has %d rounds, want its next one too", n)
	}
}

// A lane that cannot start alerts the owner after 10 minutes though the bot's chat starts all the
// while, once, and the chat's starts neither put it off nor have it told again. Once the bot is
// whole, its next outage is a new one.
func TestALaneThatCannotStartAlertsWhileOthersDo(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	stuckThread := f.thread("chief", "Side")
	stuck := f.say("chief", stuckThread, "Stuck.")
	f.pass()
	// step passes a minute: the stuck lane's start is refused, a chat every three minutes works.
	minute := 0
	step := func(refuse bool) {
		if turn, _ := f.turn(stuck); refuse && turn.Status == TurnStarting {
			f.refuseTurn(stuck)
		}
		if minute++; minute%3 == 0 {
			chat := f.say("chief", "", "Hi")
			f.pass()
			f.finish(f.startCmd(chat), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-chat"}, "")
			f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'done', finished_at = $2, settled_at = $2, collected_at = $2 WHERE id = $1`, chat, f.clock.Now())
		}
		f.clock.Add(time.Minute)
		f.pass()
	}
	for range 9 {
		step(true)
	}
	f.alerts(0, "after 9 minutes")
	for range 3 {
		step(true)
	}
	f.alerts(1, "after 12 minutes")
	if u := f.push.msgs[0].URL; !strings.Contains(u, stuckThread) {
		t.Errorf("the alert links to %q, not to the thread that waits", u)
	}
	for range 60 {
		step(true)
	}
	f.alerts(1, "after an hour")

	for range 20 { // the lane recovers
		if turn, _ := f.turn(stuck); turn.Status == TurnStarting {
			break
		}
		step(false)
	}
	f.run(stuck, "agent-side")
	f.end(stuck, nil)
	stuck = f.say("chief", stuckThread, "Stuck again.")
	f.pass()
	for range 12 {
		step(true)
	}
	f.alerts(2, "in the next outage")
}

// A turn that could not start and then waits only for a place, or for its lane, is not one that
// cannot start: no alert says so however long the turns before it take.
func TestATurnWaitingForAPlaceIsNotAlerted(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.TurnTimeout = 24 * time.Hour // what works here works long
	f.laneHosts()
	f.bot(f.ann, "chief")
	f.maxTurns("chief", 2)
	f.exec(`UPDATE hosts SET connected = false`)
	one := f.say("chief", "", "One.")
	f.clock.Add(time.Second)
	two := f.say("chief", f.thread("chief", "Side"), "Two.")
	f.clock.Add(time.Second)
	three := f.say("chief", f.thread("chief", "More"), "Three.")
	f.pass()
	f.clock.Add(5 * time.Minute)
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE start_delayed_since IS NOT NULL`); n != 3 {
		t.Fatalf("%d turns are delayed, want 3", n)
	}
	f.exec(`UPDATE hosts SET connected = true`)
	f.pass()
	f.run(one, "agent-1")
	f.run(two, "agent-2")
	for range 40 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	f.alerts(0, "while the third waits for a place")
	f.end(one, nil)
	f.pass()
	f.run(three, "agent-3")
	f.alerts(0, "once it runs")
}

// A start that a retry replaced and that worked after all is stopped, and nothing else is: not the
// retry, nor what the bot's other lanes run.
func TestAReplacedStartTouchesNoOtherLane(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	side := f.say("chief", f.thread("chief", "Side"), "Pay the invoice.")
	f.pass()
	first := f.unheard(side)
	chat := f.say("chief", "", "Meanwhile?")
	f.pass()
	f.run(chat, "agent-chat")
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", side); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_turn_replaced_starts WHERE turn_id = $1`, side); n != 1 || f.count(`SELECT count(*) FROM bot_turn_replaced_starts`) != 1 {
		t.Fatalf("replaced starts of the turn: %d, want its own alone", n)
	}
	f.pass()
	f.finish(f.startCmd(side), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-side"}, "")
	f.finish(first, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-stray"}, "")
	f.pass()
	f.canceled("agent-stray")
	f.isRunning(round, "agent-goal", "the goal's round")
	f.isRunning(chat, "agent-chat", "the chat")
	f.isRunning(side, "agent-side", "the retry")
	if n := f.count(`SELECT count(*) FROM bot_turns`); n != 3 {
		t.Errorf("%d turns, want 3", n)
	}
}

// A one-time routine whose run waits to be tried again stays active beside a goal and a chat, holds
// neither up, and runs once, beside them, when its try is due.
func TestAOneTimeRoutinesRunWaitsBesideOtherLanes(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	r := f.oneTime("chief")
	f.clock.Add(time.Hour)
	f.pass()
	run := f.routineTurn(r.ID)
	f.refuseTurn(run)
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	chat := f.say("chief", "", "Hi")
	f.pass()
	f.run(chat, "agent-chat")
	if r = f.routine(r.ID); r.Status != RoutineActive || !strings.Contains(r.StatusReason, "being retried") {
		t.Fatalf("the routine = %+v, want it active: another lane's start is not its run", r)
	}
	if turn, _ := f.turn(run); turn.Status != TurnQueued || turn.StartRetryAt == nil {
		t.Fatalf("its run = %+v, want it to wait", turn)
	}
	f.end(chat, nil) // a place of the two that are not the chat's is free: the goal has the other
	f.clock.Add(startRetryFirst + time.Second)
	f.pass()
	f.run(run, "agent-routine")
	f.isRunning(round, "agent-goal", "the goal's round")
	if r = f.routine(r.ID); r.Status != RoutineEnded || r.StatusReason != "fired its one time" {
		t.Fatalf("the routine = %+v, want it ended", r)
	}
	f.end(run, nil)
	for range 3 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID); n != 1 {
		t.Fatalf("it ran %d times", n)
	}
}

// Stopping a turn whose start was still under way stops the agent that start turns out to have made.
func TestAStoppedTurnsLateAgentIsStopped(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	chat := f.say("chief", "", "Never mind")
	f.pass()
	start := f.startCmd(chat)
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", chat); err != nil {
		t.Fatal(err)
	}
	f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-chat"}, "")
	f.canceled("agent-chat")
	f.isRunning(round, "agent-goal", "the goal's round")
}

// An older server that queues a turn again, which this one had started in its lane's own folder,
// starts it in the main folder: the turn must not still be marked as the other's.
func TestAnOlderServersRetryForgetsTheLanesFolder(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	side := f.say("chief", f.thread("chief", "Side"), "Hi")
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE own_folder`); n != 1 {
		t.Fatal("the turn has no folder of its own")
	}
	// what the older server writes: it knows none of the lane columns
	f.exec(`UPDATE bot_turns SET status = 'queued', start_failures = 1, start_command_id = NULL, base_files = '{}' WHERE id = $1`, side)
	f.exec(`UPDATE bot_turns SET status = 'starting' WHERE id = $1`, side)
	f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'done', finished_at = $2, collect_command_id = gen_random_uuid() WHERE id = $1`, side, f.clock.Now())
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE NOT own_folder AND collect_command_id IS NOT NULL`); n != 1 {
		t.Fatal("the sync of the main folder it ran in was dropped")
	}
}
