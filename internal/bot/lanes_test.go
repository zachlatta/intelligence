package bot

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// laneHosts says every host gives each thread and routine its own folder (bot_lanes of hosts.features), as a
// current host client reports. A fixture's hosts are older ones until then.
func (f *engineFixture) laneHosts() {
	f.t.Helper()
	f.exec(`UPDATE hosts SET features = array_append(features, 'bot_lanes')`)
}

// busyBot is a bot of account that runs three turns at once: a goal, a routine and a chat. A bot runs
// one at a time until its owner says so.
func (f *engineFixture) busyBot(account int64, slug string) Bot {
	f.t.Helper()
	f.botOff(account, slug)
	n := 3
	b, err := f.s.Update(f.ctx, account, owner, slug, Patch{MaxTurns: &n})
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// started is the newest bot_turn_start of turn id, or false when it has not started (again).
func (f *engineFixture) started(id string) (cmd, hostclient.BotTurnStartArgs, bool) {
	f.t.Helper()
	var newest string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(start_command_id::text, '') FROM bot_turns WHERE id = $1`, id).Scan(&newest); err != nil {
		f.t.Fatal(err)
	}
	for _, c := range f.commands(hostclient.BotTurnStartKind) {
		if a := startArgs(f.t, c); c.ID == newest {
			return c, a, true
		}
	}
	return cmd{}, hostclient.BotTurnStartArgs{}, false
}

// run takes the started turn id to running on agent and returns what it was started with.
func (f *engineFixture) run(id, agent string) hostclient.BotTurnStartArgs {
	f.t.Helper()
	c, a, ok := f.started(id)
	if !ok {
		f.t.Fatalf("turn %s has not started", id)
	}
	f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: agent}, "")
	f.agent(agent, "running", 0, "")
	return a
}

// end ends the running turn id with done and reports what its agent changed in its folder.
func (f *engineFixture) end(id string, changed map[string]string, deleted ...string) {
	f.t.Helper()
	f.done(id)
	f.collect(id, changed, deleted...)
}

// done ends the running turn id with done, and has its agent stop: only then are its files synced.
func (f *engineFixture) done(id string) {
	f.t.Helper()
	t, err := f.s.Done(f.ctx, f.ann, "host-1", id, "done")
	if err != nil {
		f.t.Fatal(err)
	}
	if t.AgentID != "" {
		now := f.clock.Now()
		f.report(t.AgentID, "closed", &now)
		f.synced(t.AgentID) // as it was before it closed
	}
	f.clock.Add(2 * time.Second)
	f.pass()
}

// collect reports turn id's workspace sync, which must be queued.
func (f *engineFixture) collect(id string, changed map[string]string, deleted ...string) {
	f.t.Helper()
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		var a hostclient.BotWorkspaceCollectArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			f.t.Fatal(err)
		}
		if a.TurnID != id {
			continue
		}
		r := hostclient.BotFilesResult{Changed: []hostclient.BotFileChange{}, Deleted: deleted}
		for p, content := range changed {
			kind, _ := hostclient.BotWorkspaceKind(p)
			r.Changed = append(r.Changed, hostclient.BotFileChange{Path: p, Kind: kind, Content: content, SHA256: SHA256(content)})
		}
		f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &r}, "")
		return
	}
	f.t.Fatalf("turn %s has no workspace sync queued", id)
}

func (f *engineFixture) file(slug, path string) string {
	f.t.Helper()
	fl, err := f.s.ReadFile(f.ctx, f.ann, slug, path)
	if err != nil {
		f.t.Fatalf("%s: %v", path, err)
	}
	return fl.Content
}

func (f *engineFixture) say(slug, thread, text string) string {
	f.t.Helper()
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, slug, thread, text)
	if err != nil {
		f.t.Fatal(err)
	}
	return m.TurnID
}

func (f *engineFixture) thread(slug, title string) string {
	f.t.Helper()
	th, err := f.s.CreateThread(f.ctx, f.ann, owner, slug, title)
	if err != nil {
		f.t.Fatal(err)
	}
	return th.ID
}

// goalRound makes a goal and runs its first round on agent; it returns the goal and the turn.
func (f *engineFixture) goalRound(slug, objective, agent string) (Goal, string) {
	f.t.Helper()
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, slug, CreateGoalInput{Objective: objective})
	if err != nil {
		f.t.Fatal(err)
	}
	f.pass()
	var turn string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE goal_id = $1 ORDER BY created_at LIMIT 1`, g.ID).Scan(&turn); err != nil {
		f.t.Fatal(err)
	}
	f.run(turn, agent)
	return g, turn
}

// A chat message starts, is answered and synced while a goal's round is still running.
func TestAChatReplyFinishesWhileAGoalRoundRuns(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	b := f.busyBot(f.ann, "chief")
	g, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	if g.ThreadID == b.DefaultThreadID {
		t.Fatal("the goal has no thread of its own")
	}

	chat := f.say("chief", "", "Quick question?")
	f.pass()
	a := f.run(chat, "agent-chat")
	if a.LaneID != "" {
		t.Errorf("the main chat left the bot's folder: lane %q", a.LaneID)
	}
	if _, ga, _ := f.started(round); ga.LaneID != g.ThreadID {
		t.Errorf("the goal's round ran in lane %q, not its thread's %q", ga.LaneID, g.ThreadID)
	}
	if !strings.Contains(a.TurnPrompt, "Rewrite every guide") {
		t.Errorf("the chat turn is not told what else is running:\n%s", a.TurnPrompt)
	}
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", chat, "Quick answer."); err != nil {
		t.Fatal(err)
	}
	f.end(chat, nil)
	if c, _ := f.turn(chat); c.Status != TurnSucceeded {
		t.Fatalf("chat = %+v", c)
	}
	if r, _ := f.turn(round); r.Status != TurnRunning {
		t.Fatalf("round = %+v", r)
	}
	// and a second one, on the chat's warm agent
	again := f.say("chief", "", "One more?")
	f.pass()
	if _, a2, ok := f.started(again); !ok || a2.ReuseAgentID != "agent-chat" {
		t.Fatalf("second chat turn started %v on %q", ok, a2.ReuseAgentID)
	}
}

// One thread runs one turn at a time, whatever else runs.
func TestAThreadRunsOneTurnAtATime(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	g, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	reply := f.say("chief", g.ThreadID, "How far are you?")
	f.pass()
	if _, _, ok := f.started(reply); ok {
		t.Fatal("two turns of one thread run at once")
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, reply, "host-1", ""); Status(err) != 409 {
		t.Fatalf("StartTurn beside the thread's running turn: %v", err)
	}
	f.end(round, nil)
	f.pass()
	if _, _, ok := f.started(reply); !ok {
		t.Fatal("the reply did not start after the round")
	}
}

// A routine and the main chat run at once, and the routine still posts to the main chat.
func TestARoutineRunsDuringAChat(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	b := f.busyBot(f.ann, "chief")
	chat := f.say("chief", "", "Think about this for a while.")
	f.pass()
	f.run(chat, "agent-chat")

	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Sweep"), Instructions: str("Sweep."), Every: str("1h")})
	if err != nil {
		t.Fatal(err)
	}
	sweep, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if a := f.run(sweep, "agent-sweep"); a.LaneID != r.ID {
		t.Fatalf("the routine ran in lane %q, not its own %q", a.LaneID, r.ID)
	}
	// the overlap policy is still per routine
	if _, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID); Status(err) != 409 {
		t.Fatalf("an overlapping firing: %v", err)
	}
	m, err := f.s.Reply(f.ctx, f.ann, "host-1", sweep, "Found one thing.")
	if err != nil || m.ThreadID != b.DefaultThreadID {
		t.Fatalf("the routine posted to %s (%v)", m.ThreadID, err)
	}
	f.end(sweep, nil)
	if c, _ := f.turn(chat); c.Status != TurnRunning {
		t.Fatalf("chat = %+v", c)
	}
}

// At most maxTurns run at once, and work other than chat always leaves a place for chat.
func TestABotsTurnsAreCappedWithAPlaceForChat(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	var routines []string
	for i := range 3 {
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str(fmt.Sprintf("R%d", i)), Instructions: str("Go."), Every: str("1h")})
		if err != nil {
			t.Fatal(err)
		}
		turn, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID)
		if err != nil {
			t.Fatal(err)
		}
		routines = append(routines, turn)
		f.clock.Add(time.Second)
	}
	active := func() int {
		return f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('starting', 'running')`)
	}
	f.pass()
	f.pass()
	if n := active(); n != 2 {
		t.Fatalf("%d routine turns run, want 2 of 3 places", n)
	}
	chat := f.say("chief", "", "Hi")
	side := f.say("chief", f.thread("chief", "Side"), "Hi there")
	f.pass()
	f.pass()
	if n := active(); n != 3 {
		t.Fatalf("%d turns run, want 3", n)
	}
	_, _, c1 := f.started(chat)
	_, _, c2 := f.started(side)
	if c1 == c2 {
		t.Fatalf("chat turns started: %v %v, want one", c1, c2)
	}
	if _, _, ok := f.started(routines[2]); ok {
		t.Fatal("the third routine took the chat's place")
	}
}

// High max_turns (6–8+) spreads concurrent lanes across fleet hosts via BotRoomsTx while keeping one
// slot reserved for chat so owner messages are never starved.
func TestMaxTurnsScalingAcrossFleetHosts(t *testing.T) {
	t.Parallel()
	for name, ownerMain := range map[string]bool{"shared main": false, "owner main": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			f.mayRunBots("host-3", true)
			f.minute("host-1", calm, 0)
			f.minute("host-2", calm, 0)
			f.minute("host-3", calm, 0)
			if ownerMain {
				on := true
				if _, err := f.s.Update(f.ctx, f.ann, owner, "rover", Patch{OwnerMain: &on}); err != nil {
					t.Fatal(err)
				}
			}
			f.maxTurns("rover", 8)
			var routines []string
			for i := range 8 {
				r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "rover", RoutineSpec{
					Name: str(fmt.Sprintf("R%d", i)), Instructions: str("Go."), Every: str("1h"),
				})
				if err != nil {
					t.Fatal(err)
				}
				turn, err := f.s.RunRoutine(f.ctx, f.ann, owner, "rover", r.ID)
				if err != nil {
					t.Fatal(err)
				}
				routines = append(routines, turn)
				f.clock.Add(time.Second)
			}
			f.pass()
			active := func() int {
				return f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('starting', 'running')`)
			}
			if n := active(); n != 7 {
				t.Fatalf("%d routine turns started, want 7 of 8 places", n)
			}
			if _, _, ok := f.started(routines[7]); ok {
				t.Fatal("the 8th routine took the slot reserved for chat")
			}
			hostsUsed := map[string]int{}
			for i := range 7 {
				c, a, ok := f.started(routines[i])
				if !ok {
					t.Fatalf("routine %d did not start", i)
				}
				if a.LaneID == "" {
					t.Fatalf("routine %d had empty LaneID", i)
				}
				hostsUsed[c.Host]++
			}
			if len(hostsUsed) < 2 {
				t.Fatalf("7 concurrent turns concentrated on %v, want spread across fleet hosts", hostsUsed)
			}
			// Chat starts immediately in the 8th slot without waiting on the 7 running routines.
			chat := f.say("rover", "", "Urgent question")
			f.pass()
			if _, _, ok := f.started(chat); !ok {
				t.Fatal("chat was starved while 7 routines were running")
			}
			if n := active(); n != 8 {
				t.Fatalf("%d turns active, want 8", n)
			}
		})
	}
}

// A legacy bot whose max_turns is NULL runs one turn at a time: a chat message queued while a
// goal's round runs starts no second turn.
func TestABotWithNoLimitSetRunsNoChatBesideAGoalRound(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.botOff(f.ann, "chief")
	f.maxTurns("chief", 0)
	if n := f.count(`SELECT count(*) FROM bots WHERE max_turns IS NULL`); n != 1 {
		t.Fatal("the bot has a limit of its own")
	}
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	chat := f.say("chief", "", "What is on today?")
	for range 3 {
		f.pass()
		f.clock.Add(time.Minute)
		f.agent("agent-goal", "running", 0, "")
	}
	if _, _, ok := f.started(chat); ok {
		t.Fatal("the chat started a second turn beside the goal's round")
	}
	if c, _ := f.turn(chat); c.Status != TurnQueued {
		t.Fatalf("chat = %+v, want it queued", c)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('starting', 'running')`); n != 1 {
		t.Fatalf("%d turns run at once, want 1", n)
	}
	f.end(round, nil)
	f.pass()
	if _, _, ok := f.started(chat); !ok {
		t.Fatal("the chat never started")
	}
}

// With maxTurns 1 a bot runs one turn at a time in its one folder, as before lanes.
func TestMaxTurnsOneIsOneTurnInTheBotsFolder(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.botOff(f.ann, "chief")
	f.maxTurns("chief", 1)
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	if _, a, _ := f.started(round); a.LaneID != "" {
		t.Fatalf("lane %q", a.LaneID)
	}
	chat := f.say("chief", "", "Hi")
	f.pass()
	if _, _, ok := f.started(chat); ok {
		t.Fatal("two turns at once")
	}
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", round, ""); err != nil {
		t.Fatal(err)
	}
	now := f.clock.Now()
	f.report("agent-goal", "closed", &now)
	f.clock.Add(2 * time.Second)
	f.pass()
	f.pass()
	if _, _, ok := f.started(chat); ok {
		t.Fatal("the next turn started before the last one's files came back")
	}
	f.collect(round, nil)
	f.pass()
	if _, _, ok := f.started(chat); !ok {
		t.Fatal("the chat never started")
	}
}

// An older host (it has not said it keeps lane folders) gets no field it would refuse, and one turn
// at a time in the bot's one folder.
func TestAnOlderHostRunsOneTurnAtATime(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.busyBot(f.ann, "chief")
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	c, _, _ := f.started(round)
	if strings.Contains(string(c.Args), "laneId") {
		t.Fatalf("an older host was sent laneId: %s", c.Args)
	}
	chat := f.say("chief", "", "Hi")
	f.pass()
	if _, _, ok := f.started(chat); ok {
		t.Fatal("two turns share the older host's one folder")
	}
	// The host updates itself while the round runs: the chat needs the folder the round is in, and
	// waits for it; a thread with its own folder does not.
	f.laneHosts()
	side := f.say("chief", f.thread("chief", "Side"), "Hi")
	f.pass()
	if _, _, ok := f.started(chat); ok {
		t.Fatal("the chat started in a folder in use")
	}
	if _, a, ok := f.started(side); !ok || a.LaneID == "" {
		t.Fatalf("the side thread: started %v in lane %q", ok, a.LaneID)
	}
	f.end(round, nil)
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		if strings.Contains(string(c.Args), "laneId") {
			t.Fatalf("the round's sync names a folder it did not run in: %s", c.Args)
		}
	}
	f.pass()
	if _, _, ok := f.started(chat); !ok {
		t.Fatal("the chat never started")
	}
}

// Two turns of a bot with an attached repository never work at once: they share its checkout.
func TestABotWithARepositoryRunsOneTurnAtATime(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	b := f.busyBot(f.ann, "chief")
	f.exec(`UPDATE bots SET repo = '/srv/example' WHERE id = $1`, b.ID)
	_, round := f.goalRound("chief", "Fix the build", "agent-goal")
	chat := f.say("chief", "", "Hi")
	f.pass()
	if _, _, ok := f.started(chat); ok {
		t.Fatal("two turns of a bot with a repository run at once")
	}
	f.end(round, nil)
	f.pass()
	if _, _, ok := f.started(chat); !ok {
		t.Fatal("the chat never started")
	}
}

// Edits two turns made to one file at once are all kept.
func TestTwoTurnsEditsToOneFileAreMerged(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	note := "memory/2026-12-21.md"
	put := func(p, c string) {
		t.Helper()
		if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", p, c, ""); err != nil {
			t.Fatal(err)
		}
	}
	put(note, "# Notes\n- start\n")
	put("MEMORY.md", "# Memory\n\n## People\n- one\n\n## Projects\n- alpha\n")
	put("state/seen.json", `{"seen": {"a": 1}, "cursor": 5}`)
	put("state/same.json", `{"n": 1}`)
	put("pages/plan.md", "# Plan\nline\n")
	put("pages/old.md", "# Old\n")
	put("pages/gone.md", "# Gone\n")

	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	chat := f.say("chief", "", "Note this down.")
	f.pass()
	f.run(chat, "agent-chat")

	f.end(chat, map[string]string{
		note:              "# Notes\n- start\n- from chat\n",
		"MEMORY.md":       "# Memory\n\n## People\n- one\n- two (chat)\n\n## Projects\n- alpha\n",
		"state/seen.json": `{"seen": {"a": 1, "b": 2}, "cursor": 5}`,
		"state/same.json": `{"n": 2}`,
		"pages/plan.md":   "# Plan\nline by chat\n",
		"pages/old.md":    "# Old\nedited by chat\n",
	}, "pages/gone.md")
	f.end(round, map[string]string{
		note:              "# Notes\n- start\n- from goal\n",
		"MEMORY.md":       "# Memory\n\n## People\n- one\n\n## Projects\n- alpha\n- beta (goal)\n",
		"state/seen.json": `{"seen": {"a": 1, "c": 3}, "cursor": 6}`,
		"state/same.json": `{"n": 3}`,
		"pages/plan.md":   "# Plan\nline by goal\n",
		"pages/gone.md":   "# Gone\nedited by goal\n",
	}, "pages/old.md")

	if got, want := f.file("chief", note), "# Notes\n- start\n- from chat\n- from goal\n"; got != want {
		t.Errorf("daily note = %q, want %q", got, want)
	}
	if got, want := f.file("chief", "MEMORY.md"), "# Memory\n\n## People\n- one\n- two (chat)\n\n## Projects\n- alpha\n- beta (goal)\n"; got != want {
		t.Errorf("MEMORY.md = %q, want %q", got, want)
	}
	var seen struct {
		Seen   map[string]int
		Cursor int
	}
	if err := json.Unmarshal([]byte(f.file("chief", "state/seen.json")), &seen); err != nil || len(seen.Seen) != 3 || seen.Cursor != 6 {
		t.Errorf("seen.json = %+v (%v)", seen, err)
	}
	// true conflicts keep what was saved first, and store the other version beside it
	for p, want := range map[string]string{"state/same.json": `{"n": 2}`, "pages/plan.md": "# Plan\nline by chat\n", "pages/old.md": "# Old\nedited by chat\n"} {
		if got := f.file("chief", p); got != want {
			t.Errorf("%s = %q, want the saved version %q", p, got, want)
		}
	}
	if _, err := f.s.ReadFile(f.ctx, f.ann, "chief", "pages/gone.md"); Status(err) != 404 {
		t.Errorf("a file deleted first came back: %v", err)
	}
	stored := func(p string) string {
		t.Helper()
		var at string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT stored_path FROM bot_file_conflicts WHERE path = $1 AND turn_id = $2`, p, round).Scan(&at); err != nil {
			t.Fatalf("no conflict recorded for %s: %v", p, err)
		}
		return at
	}
	for p, want := range map[string]string{"state/same.json": `{"n": 3}`, "pages/plan.md": "# Plan\nline by goal\n", "pages/gone.md": "# Gone\nedited by goal\n"} {
		if got := f.file("chief", stored(p)); got != want {
			t.Errorf("stored %s = %q, want %q", p, got, want)
		}
	}
	if at := stored("pages/old.md"); at != "" {
		t.Errorf("a deletion stored a version at %q", at)
	}

	// the bot hears of them once, on its next turn
	next := f.say("chief", "", "Next?")
	f.pass()
	_, a, ok := f.started(next)
	if !ok {
		t.Fatal("the next turn did not start")
	}
	for _, p := range []string{"state/same.json", "pages/plan.md", "pages/gone.md", "pages/old.md", stored("pages/plan.md")} {
		if !strings.Contains(a.TurnPrompt, p) {
			t.Errorf("the next turn is not told about %s:\n%s", p, a.TurnPrompt)
		}
	}
	f.run(next, "agent-chat")
	f.end(next, nil)
	last := f.say("chief", "", "And now?")
	f.pass()
	if _, a, _ := f.started(last); strings.Contains(a.TurnPrompt, "pages/plan.md") {
		t.Error("the bot is told of a conflict twice")
	}
}

// intelligence bot file write merges too: a turn that names no --expect never overwrites what
// another turn saved since it began.
func TestATurnsFileWriteMergesWithAnotherTurns(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", "MEMORY.md", "one\ntwo\nthree\nfour\n", ""); err != nil {
		t.Fatal(err)
	}
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	chat := f.say("chief", "", "Note this.")
	f.pass()
	f.run(chat, "agent-chat")
	write := func(turn, content string) error {
		_, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", turn, "MEMORY.md", content, "")
		return err
	}
	if err := write(chat, "ONE\ntwo\nthree\nfour\n"); err != nil {
		t.Fatal(err)
	}
	if err := write(round, "one\ntwo\nthree\nFOUR\n"); err != nil {
		t.Fatal(err)
	}
	if got := f.file("chief", "MEMORY.md"); got != "ONE\ntwo\nthree\nFOUR\n" {
		t.Fatalf("MEMORY.md = %q", got)
	}
	// a turn's own later write replaces its earlier one
	if err := write(round, "one\ntwo\nthree\nFOUR!\n"); err != nil {
		t.Fatal(err)
	}
	if err := write(round, "uno\ntwo\nthree\nFOUR!\n"); Status(err) != 409 {
		t.Fatalf("a true conflict: %v", err)
	}
	if err := f.s.HostDeleteFile(f.ctx, f.ann, "host-1", chat, "MEMORY.md"); Status(err) != 409 {
		t.Fatalf("deleting a file another turn edited: %v", err)
	}
}

// Each turn acts only as itself: a chat turn cannot checkpoint a goal whose round is running, and
// a goal's round only its own goal.
func TestOnlyAGoalsRoundCheckpointsIt(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	g, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	chat := f.say("chief", "", "Hi")
	f.pass()
	f.run(chat, "agent-chat")
	for _, id := range []string{"", g.ID} {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", chat, CheckpointInput{GoalID: id, Decision: GoalDecisionComplete, Progress: "done"}); Status(err) != 409 {
			t.Fatalf("a chat turn checkpointed the running round's goal (%q): %v", id, err)
		}
	}
	if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", round, CheckpointInput{Decision: GoalDecisionContinue, Progress: "half"}); err != nil {
		t.Fatal(err)
	}
}

// A server that restarts with two turns running (a new engine, no memory of them) starts neither
// again and ends each on its own.
func TestARestartWithTwoTurnsRunningStartsNeitherTwice(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	chat := f.say("chief", "", "Hi")
	f.pass()
	c, _, _ := f.started(chat)
	f.exec(`UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`, c.ID,
		[]byte(`{"workspaceId":"wks-bot","agentId":"agent-chat"}`), f.clock.Now()) // its result came as the server went down

	f.e = NewEngine(f.s)
	f.e.Logf = t.Logf
	f.agent("agent-chat", "running", 0, "")
	f.pass()
	f.pass()
	if n := len(f.commands(hostclient.BotTurnStartKind)); n != 2 {
		t.Fatalf("%d starts after a restart, want 2", n)
	}
	for _, id := range []string{chat, round} {
		if x, _ := f.turn(id); x.Status != TurnRunning {
			t.Fatalf("turn = %+v", x)
		}
	}
	f.end(chat, map[string]string{"pages/a.md": "a\n"})
	f.end(round, map[string]string{"pages/b.md": "b\n"})
	if f.file("chief", "pages/a.md") != "a\n" || f.file("chief", "pages/b.md") != "b\n" {
		t.Fatal("a turn's files were lost")
	}
}

// An older server (a rolling deploy, or a revert) that settles a turn that ran in its own folder
// asks the host for the bot's main folder. What that returns is never the turn's: the database does
// not attach it, and a current server fetches the turn's real edits when it is back.
func TestAnOlderServerNeverSyncsTheWrongFolder(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", round, ""); err != nil {
		t.Fatal(err)
	}
	// what the older settleTurn writes
	f.exec(`UPDATE bot_turns SET collect_command_id = gen_random_uuid() WHERE id = $1`, round)
	f.exec(`UPDATE bot_turns SET settled_at = $2 WHERE id = $1`, round, f.clock.Now())
	if _, extra := f.turn(round); extra["collect_command_id"] != nil {
		t.Fatalf("the main folder's sync was attached to the turn: %v", extra["collect_command_id"])
	}
	f.clock.Add(25 * time.Hour)
	f.pass()
	f.collect(round, map[string]string{"pages/late.md": "late\n"})
	if f.file("chief", "pages/late.md") != "late\n" {
		t.Fatal("the turn's edits were lost")
	}
}

// An older server's inserts name no lane: the database gives each its own.
func TestTheDatabaseGivesEveryTurnItsLane(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.busyBot(f.ann, "chief")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("R"), Instructions: str("Go."), Every: str("1h")})
	if err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string]string{"message": b.DefaultThreadID, "routine": r.ID} {
		var routine any
		if kind == "routine" {
			routine = r.ID
		}
		var lane string
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id) VALUES ($1, $2, $3, $4, $5) RETURNING lane_id::text`,
			f.ann, b.ID, b.DefaultThreadID, kind, routine).Scan(&lane); err != nil || lane != want {
			t.Errorf("%s turn's lane = %s (%v), want %s", kind, lane, err, want)
		}
	}
}

// A goal's news reaches the main chat as short linked notes; its own words stay in its thread.
func TestAGoalTellsTheMainChatWithALink(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	b := f.busyBot(f.ann, "chief")
	g, round := f.goalRound("chief", "Plan the offsite", "agent-goal")
	notes := func() []string {
		t.Helper()
		rows, err := f.d.Owner.Query(f.ctx, `SELECT body FROM bot_messages WHERE thread_id = $1 AND author = 'goal-engine' ORDER BY id`, b.DefaultThreadID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	link := "/bots/chief?thread=" + g.ThreadID
	if n := notes(); len(n) != 1 || !strings.Contains(n[0], link) || !strings.Contains(n[0], "Started") {
		t.Fatalf("after the start: %q", n)
	}
	if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", round, CheckpointInput{Decision: GoalDecisionNeedsInput, Progress: "Need a budget", Reason: "What is the budget?"}); err != nil {
		t.Fatal(err)
	}
	f.end(round, nil)
	if n := notes(); len(n) != 2 || !strings.Contains(n[1], link) || !strings.Contains(n[1], "What is the budget?") {
		t.Fatalf("after the question: %q", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE thread_id = $1 AND body LIKE '%What is the budget?%'`, g.ThreadID); n != 1 {
		t.Fatalf("the question is in the goal's thread %d times", n)
	}
	var qMsgID int64
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id FROM bot_messages WHERE thread_id = $1 AND body LIKE '%What is the budget?%'`, g.ThreadID).Scan(&qMsgID); err != nil {
		t.Fatalf("question message not found: %v", err)
	}
	wantNoticeURL := fmt.Sprintf("%s&message=%d", link, qMsgID)
	if url := ""; f.d.Owner.QueryRow(f.ctx, `SELECT url FROM notices WHERE kind = 'bot_alert' ORDER BY id DESC LIMIT 1`).Scan(&url) != nil || url != wantNoticeURL {
		t.Fatalf("the notice links to %q, not %q", url, wantNoticeURL)
	}
	// a reply in the goal's thread answers it
	resumed := f.say("chief", g.ThreadID, "Two thousand.")
	if x, _ := f.turn(resumed); x.Kind != "goal" || x.GoalID == nil || *x.GoalID != g.ID || x.ThreadID != g.ThreadID {
		t.Fatalf("the reply's turn = %+v", x)
	}
	for _, d := range []string{GoalDecisionComplete, GoalDecisionComplete} { // the work round, then its audit
		f.clock.Add(5 * time.Second)
		f.pass()
		f.pass()
		var id string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE goal_id = $1 AND status = 'starting'`, g.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		f.run(id, "agent-"+id[:8])
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", id, CheckpointInput{Decision: d, Progress: "Booked it"}); err != nil {
			t.Fatal(err)
		}
		f.end(id, nil)
	}
	if n := notes(); len(n) != 3 || !strings.Contains(n[2], link) || !strings.Contains(n[2], "Booked it") {
		t.Fatalf("after it finished: %q", n)
	}
}

// Stopping a turn stops its agent, so it cannot work on beside the thread's next turn, and leaves
// the bot's other turns alone.
func TestStoppingATurnStopsItsAgentOnly(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	chat := f.say("chief", "", "Hi")
	f.pass()
	f.run(chat, "agent-chat")
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", chat); err != nil {
		t.Fatal(err)
	}
	stops := f.commands(hostclient.CancelAgentKind)
	if len(stops) != 1 || !strings.Contains(string(stops[0].Args), "agent-chat") {
		t.Fatalf("stops = %+v", stops)
	}
	if x, _ := f.turn(round); x.Status != TurnRunning {
		t.Fatalf("round = %+v", x)
	}
	// one stopped while its host was still starting it is stopped as soon as it has an agent
	next := f.say("chief", "", "Again")
	f.pass()
	c, _, ok := f.started(next)
	if !ok {
		t.Fatal("the next turn did not start")
	}
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", next); err != nil {
		t.Fatal(err)
	}
	f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-late"}, "")
	if stops := f.commands(hostclient.CancelAgentKind); len(stops) != 2 || !strings.Contains(string(stops[0].Args)+string(stops[1].Args), "agent-late") {
		t.Fatalf("stops = %+v", stops)
	}
}

// A routine's gate runs in the routine's own folder with the bot's files as they are now, and its
// command keeps no copy of them once it is done.
func TestARoutinesGateSeesTheBotsCurrentFiles(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "watch")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("PRs"), Instructions: str("Check."), Every: str("1h"), GateCommand: str("./check")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "watch", "state/seen.json", `{"n":7}`, ""); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Hour + time.Minute)
	f.pass()
	gates := f.commands(hostclient.BotGateRunKind)
	var a hostclient.BotGateRunArgs
	if len(gates) != 1 || json.Unmarshal(gates[0].Args, &a) != nil || a.LaneID != r.ID {
		t.Fatalf("gates = %+v", gates)
	}
	found := false
	for _, fl := range a.Files {
		found = found || fl.Path == "state/seen.json" && fl.Content == `{"n":7}`
	}
	if !found {
		t.Fatalf("the gate was not sent the bot's files: %+v", a.Files)
	}
	f.finish(gates[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{}}, "")
	if n := f.count(`SELECT count(*) FROM commands WHERE id = $1 AND args ? 'files'`, gates[0].ID); n != 0 {
		t.Error("the finished gate's command still holds the bot's files")
	}
}

// The way back needs no deploy, restart or migration: maxTurns 1, set while two turns are active,
// lets both end and starts nothing beside them; then turns run one at a time in the main folder, and
// the older server's index, which cannot be made while two are active, can be.
func TestMaxTurnsOneDrainsABotWithTwoTurnsActive(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	f.busyBot(f.ann, "chief")
	_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
	chat := f.say("chief", "", "Hi")
	f.pass()
	f.run(chat, "agent-chat")
	active := func() int {
		return f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('starting', 'running')`)
	}
	if n := active(); n != 2 {
		t.Fatalf("%d turns active, want 2", n)
	}
	const oldIndex = `CREATE UNIQUE INDEX old_one_active ON bot_turns (bot_id) WHERE status IN ('starting', 'running')`
	if _, err := f.d.Owner.Exec(f.ctx, oldIndex); err == nil || !strings.Contains(err.Error(), "23505") {
		t.Fatalf("the old index with two active: %v, want a unique violation", err)
	}

	f.maxTurns("chief", 1)
	side := f.say("chief", f.thread("chief", "Side"), "And this?")
	steps := []struct {
		what string
		do   func()
	}{
		{"both still active", func() {}},
		{"the chat ended, the round active", func() {
			if _, err := f.s.Reply(f.ctx, f.ann, "host-1", chat, "Hello!"); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.Done(f.ctx, f.ann, "host-1", chat, ""); err != nil {
				t.Fatal(err)
			}
			now := f.clock.Now()
			f.report("agent-chat", "closed", &now)
		}},
		{"the chat's files back, the round active", func() { f.collect(chat, map[string]string{"notes/chat.md": "chat"}) }},
		{"the round ended, its files not back", func() {
			if _, err := f.s.Done(f.ctx, f.ann, "host-1", round, ""); err != nil {
				t.Fatal(err)
			}
			now := f.clock.Now()
			f.report("agent-goal", "closed", &now)
		}},
	}
	for _, s := range steps {
		s.do()
		f.clock.Add(2 * time.Second)
		f.pass()
		f.pass()
		if _, _, ok := f.started(side); ok {
			t.Fatalf("a turn started with %s", s.what)
		}
	}
	f.collect(round, map[string]string{"notes/goal.md": "goal"})
	f.pass()
	_, a, ok := f.started(side)
	if !ok || a.LaneID != "" {
		t.Fatalf("the waiting turn started %v in lane %q, want it in the main folder", ok, a.LaneID)
	}
	has := map[string]bool{}
	for _, file := range a.Files {
		has[file.Path] = true
	}
	if !has["notes/chat.md"] || !has["notes/goal.md"] {
		t.Errorf("it lacks a file the two turns wrote: %v", has)
	}
	if n := active(); n != 1 {
		t.Errorf("%d turns active, want 1", n)
	}
	if _, err := f.d.Owner.Exec(f.ctx, oldIndex); err != nil {
		t.Errorf("the old index once drained: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status = 'failed'`); n != 0 {
		t.Errorf("%d turns failed", n)
	}
	f.maxTurns("chief", 0)
	if n := f.count(`SELECT count(*) FROM bots WHERE max_turns IS NULL`); n != 1 {
		t.Error("0 is not the default again")
	}
	for _, bad := range []int{-1, 21} {
		if _, err := f.s.Update(f.ctx, f.ann, owner, "chief", Patch{MaxTurns: &bad}); err == nil {
			t.Errorf("maxTurns %d was taken", bad)
		}
	}
}

// maxTurns sets how many of the bot's turns run at once, as the owner does.
func (f *engineFixture) maxTurns(slug string, n int) {
	f.t.Helper()
	b, err := f.s.Update(f.ctx, f.ann, owner, slug, Patch{MaxTurns: &n})
	if err != nil || b.MaxTurns != n {
		f.t.Fatalf("maxTurns %d: %d %v", n, b.MaxTurns, err)
	}
}

// Two turns that add at the end of a file each keep their own line, also when the version saved
// first has no newline at its end: through the folders' sync and through intelligence bot file write.
func TestTwoTurnsAdditionsNeverShareALine(t *testing.T) {
	t.Parallel()
	const start = "- a\n"
	for _, c := range []struct{ name, first, second, want string }{
		{"first without", "- a\n- from chat", "- a\n- from goal\n", "- a\n- from chat\n- from goal\n"},
		{"second without", "- a\n- from chat\n", "- a\n- from goal", "- a\n- from chat\n- from goal"},
		{"both without", "- a\n- from chat", "- a\n- from goal", "- a\n- from chat\n- from goal"},
	} {
		for _, cli := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, cli %v", c.name, cli), func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				f.laneHosts()
				f.busyBot(f.ann, "chief")
				if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", "MEMORY.md", start, ""); err != nil {
					t.Fatal(err)
				}
				_, round := f.goalRound("chief", "Rewrite every guide", "agent-goal")
				chat := f.say("chief", "", "Note this down.")
				f.pass()
				f.run(chat, "agent-chat")
				for _, x := range [][2]string{{chat, c.first}, {round, c.second}} {
					if !cli {
						f.end(x[0], map[string]string{"MEMORY.md": x[1]})
					} else if _, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", x[0], "MEMORY.md", x[1], ""); err != nil {
						t.Fatal(err)
					}
				}
				if got := f.file("chief", "MEMORY.md"); got != c.want {
					t.Errorf("MEMORY.md = %q, want %q", got, c.want)
				}
				if n := f.count(`SELECT count(*) FROM bot_file_conflicts`); n != 0 {
					t.Errorf("%d conflicts", n)
				}
			})
		}
	}
}

// A turn saves a file with intelligence bot file write and also edits its folder's copy. The copy
// may have the save in it or not: either way nothing of either is lost or doubled, the later change
// of one line wins, and the turn never conflicts with itself.
func TestATurnsFolderEditBuildsOnItsOwnSave(t *testing.T) {
	t.Parallel()
	const note = "memory/2026-12-21.md"
	for _, c := range []struct {
		name, path, start, save, folder string // start "": the turn makes the file
		other                           string // what the owner saves between, or ""
		want                            string
	}{
		// the folder's copy has the save in it
		{"memory, included", "MEMORY.md", "- a\n", "- a\n- one\n", "- a\n- one\n- two\n", "", "- a\n- one\n- two\n"},
		{"memory, included, no last newline", "MEMORY.md", "- a\n", "- a\n- one", "- a\n- one\n- two", "", "- a\n- one\n- two"},
		{"memory, included, then a saved line taken out", "MEMORY.md", "- a\n", "- a\n- one\n- two\n- three\n", "- a\n- one\n- two\n- four\n", "", "- a\n- one\n- two\n- four\n"},
		{"note, included", note, "- a\n", "- a\n- one\n", "- a\n- one\n- two\n", "", "- a\n- one\n- two\n"},
		{"new note, included", note, "", "# Day\n- one\n", "# Day\n- one\n- two\n", "", "# Day\n- one\n- two\n"},
		{"one line, included", "pages/p.md", "# P\nstatus: todo\n", "# P\nstatus: half\n", "# P\nstatus: done\n", "", "# P\nstatus: done\n"},
		{"new page, included", "pages/p.md", "", "status: half\n", "status: done\n", "", "status: done\n"},
		{"JSON, included", "state/s.json", `{"n":1}`, `{"n":2,"x":1}`, `{"n":3,"x":1}`, "", `{"n":3,"x":1}`},
		// it never did
		{"memory, never included", "MEMORY.md", "- a\n", "- a\n- one\n", "- a\n- two\n", "", "- a\n- one\n- two\n"},
		{"memory, never included, a heading both add", "MEMORY.md", "- a\n", "- a\n## New\n- one\n", "- a\n## New\n- two\n", "", "- a\n## New\n- one\n## New\n- two\n"},
		{"note, never included", note, "- a\n", "- a\n- one\n", "- a\n- two\n", "", "- a\n- one\n- two\n"},
		{"new note, never included", note, "", "- one\n", "- two\n", "", "- one\n- two\n"},
		{"one line, never included", "pages/p.md", "# P\nstatus: todo\nowner: a\nend\n", "# P\nstatus: done\nowner: a\nend\n", "# P\nstatus: todo\nowner: a\nEND\n", "", "# P\nstatus: done\nowner: a\nEND\n"},
		{"JSON, never included", "state/s.json", `{"n":1,"old":1}`, `{"n":1,"old":1,"x":{"a":1}}`, `{"n":2,"x":{"b":2}}`, "", `{"n":2,"x":{"a":1,"b":2}}`},
		// the copy has the save in it, and rewords part of it
		{"memory, half of the save reworded", "MEMORY.md", "- a\n", "- a\n- one\n- two\n", "- a\n- one\n- two fixed\n", "", "- a\n- one\n- two fixed\n"},
		{"note, half of the save reworded", note, "- a\n", "- a\n- one\n- two\n", "- a\n- one\n- two fixed\n", "", "- a\n- one\n- two fixed\n"},
		{"memory, most of the save reworded", "MEMORY.md", "- a\n", "- a\n- one\n- two\n- three\n", "- a\n- one\n- two fixed\n- three fixed\n", "", "- a\n- one\n- two fixed\n- three fixed\n"},
		{"memory, the whole save reworded", "MEMORY.md", "- a\n", "- a\n- one\n", "- a\n- one fixed\n", "", "- a\n- one fixed\n"},
		// it never did, and changed a line beside the save's
		{"memory, the save edits the last line, the folder adds", "MEMORY.md", "- top\n- a\n", "- top\n- a saved\n", "- top\n- a\n- two\n", "", "- top\n- a saved\n- two\n"},
		{"note, the save edits the last line, the folder adds", note, "- top\n- a\n", "- top\n- a saved\n", "- top\n- a\n- two\n", "", "- top\n- a saved\n- two\n"},
		{"memory, neighbouring lines", "MEMORY.md", "- a\n- b\n- c\n", "- a saved\n- b\n- c\n", "- a\n- b folder\n- c\n", "", "- a saved\n- b folder\n- c\n"},
		{"memory, neighbouring lines, the folder's first", "MEMORY.md", "- a\n- b\n- c\n", "- a\n- b saved\n- c\n", "- a folder\n- b\n- c\n", "", "- a folder\n- b saved\n- c\n"},
		{"page, neighbouring lines", "pages/p.md", "status: todo\nowner: a\n", "status: done\nowner: a\n", "status: todo\nowner: b\n", "", "status: done\nowner: b\n"},
		{"memory, the save adds, the folder edits the last line", "MEMORY.md", "- top\n- a\n", "- top\n- a\n- one\n", "- top\n- a folder\n", "", "- top\n- a folder\n- one\n"},
		{"memory, the save adds two and edits, the folder has the same two", "MEMORY.md", "- top\n- a\n", "- top saved\n- a\n- one\n- two\n", "- top\n- a\n- one\n- two\n- three\n", "", "- top saved\n- a\n- one\n- two\n- three\n"},
		// the start has no last newline: its last line is untouched when a copy adds one and goes on
		{"memory, no last newline, the save edits the last line", "MEMORY.md", "- top\n- a", "- top\n- a saved", "- top\n- a\n- two", "", "- top\n- a saved\n- two\n"},
		{"memory, no last newline at the start only", "MEMORY.md", "- top\n- a", "- top\n- a saved\n", "- top\n- a\n- two\n", "", "- top\n- a saved\n- two\n"},
		{"page, no last newline", "pages/p.md", "status: todo\nowner: a", "status: todo\nowner: b", "status: todo\nowner: a\nvenue: x", "", "status: todo\nowner: b\nvenue: x\n"},
		{"memory, no last newline, both add", "MEMORY.md", "- a", "- a\n- one saved", "- a\n- two", "", "- a\n- one saved\n- two\n"},
		// and the owner saved the file too
		{"memory, included, and the owner's", "MEMORY.md", "- top\n- a\n", "- top\n- a\n- one\n", "- top\n- a\n- one\n- two\n", "- TOP\n- a\n- one\n", "- TOP\n- a\n- one\n- two\n"},
		{"memory, never included, and the owner's", "MEMORY.md", "- top\n- a\n", "- top\n- a\n- one\n", "- top\n- a\n- two\n", "- TOP\n- a\n- one\n", "- TOP\n- a\n- one\n- two\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.busyBot(f.ann, "chief")
			put := func(content string) {
				t.Helper()
				if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", c.path, content, ""); err != nil {
					t.Fatal(err)
				}
			}
			if c.start != "" {
				put(c.start)
			}
			turn := f.say("chief", "", "Note this down.")
			f.pass()
			f.run(turn, "agent-chat")
			if _, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", turn, c.path, c.save, ""); err != nil {
				t.Fatal(err)
			}
			if c.other != "" {
				put(c.other)
			}
			f.end(turn, map[string]string{c.path: c.folder})
			got := f.file("chief", c.path)
			if strings.HasSuffix(c.path, ".json") && sameJSON([]byte(got), []byte(c.want)) {
				got = c.want
			}
			if got != c.want {
				t.Errorf("%s = %q, want %q", c.path, got, c.want)
			}
			if n := f.count(`SELECT count(*) FROM bot_file_conflicts`); n != 0 {
				t.Errorf("the turn conflicts with itself: %d", n)
			}
		})
	}
}

// Deleting in the folder a file the turn itself saved is no conflict; one the owner saved since is.
func TestATurnDeletesWhatItSaved(t *testing.T) {
	t.Parallel()
	for _, owned := range []bool{false, true} {
		f := newEngineFixture(t)
		f.busyBot(f.ann, "chief")
		put := func(content string) {
			t.Helper()
			if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", "pages/p.md", content, ""); err != nil {
				t.Fatal(err)
			}
		}
		put("a\n")
		turn := f.say("chief", "", "Tidy up.")
		f.pass()
		f.run(turn, "agent-chat")
		if _, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", turn, "pages/p.md", "b\n", ""); err != nil {
			t.Fatal(err)
		}
		want := 0
		if owned {
			put("mine\n")
			want = 1
		}
		f.end(turn, nil, "pages/p.md")
		if n := f.count(`SELECT count(*) FROM bot_file_conflicts`); n != want {
			t.Errorf("owner saved %v: %d conflicts, want %d", owned, n, want)
		}
		if n := f.count(`SELECT count(*) FROM bot_files WHERE path = 'pages/p.md'`); n != want {
			t.Errorf("owner saved %v: %d files left, want %d", owned, n, want)
		}
	}
}

// Where it cannot be told which of a turn's own two edits a line is from, neither is dropped: the
// save stays and the folder's version is stored beside it, as any conflict.
func TestATurnsUnclearEditsAreBothKept(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.busyBot(f.ann, "chief")
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", "pages/p.md", "status: todo\nend\n", ""); err != nil {
		t.Fatal(err)
	}
	turn := f.say("chief", "", "Note this down.")
	f.pass()
	f.run(turn, "agent-chat")
	save, folder := "status: half\nblocked by the venue\nend\n", "status: done\nend\n"
	if _, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", turn, "pages/p.md", save, ""); err != nil {
		t.Fatal(err)
	}
	f.end(turn, map[string]string{"pages/p.md": folder})
	if got := f.file("chief", "pages/p.md"); got != save {
		t.Errorf("the page = %q, want the save", got)
	}
	var at string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT stored_path FROM bot_file_conflicts WHERE path = 'pages/p.md'`).Scan(&at); err != nil {
		t.Fatalf("no conflict recorded: %v", err)
	}
	if got := f.file("chief", at); got != folder {
		t.Errorf("stored = %q, want the folder's", got)
	}
}
