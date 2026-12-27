package bot

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// promises has chief's turn on the owner's message "Book the picnic" reply that it comes back by later, and end.
func promises(t *testing.T, f *engineFixture, later string) Message {
	t.Helper()
	m, _ := f.startChat("chief", "Book the picnic", "agent-1")
	f.agent("agent-1", "running", 0, "")
	f.replyLater(m.TurnID, later)
	f.end(m.TurnID, nil)
	return m
}

func (f *engineFixture) replyLater(turn, later string) Message {
	f.t.Helper()
	m, err := f.s.ReplyLater(f.ctx, f.ann, "host-1", turn, "I will come back with a table.", later)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func chief(t *testing.T, ownerMain bool) *engineFixture {
	t.Helper()
	f := newEngineFixture(t)
	if ownerMain {
		f.onBot("chief", "Chief")
	} else {
		f.botOff(f.ann, "chief")
		f.exec(`UPDATE bots SET name = 'Chief'`)
	}
	return f
}

// promised is the state of the promises, oldest first: open, woken, or what closed each.
func (f *engineFixture) promised() string {
	f.t.Helper()
	return f.count1(`SELECT coalesce(string_agg(CASE WHEN closed_by <> '' THEN closed_by WHEN woken_at IS NOT NULL THEN 'woken' ELSE 'open' END, ', ' ORDER BY created_at, id), '') FROM bot_followups`)
}

func (f *engineFixture) wantPromised(when, want string) {
	f.t.Helper()
	if got := f.promised(); got != want {
		f.t.Errorf("%s: the promises are %q, want %q", when, got, want)
	}
}

// reminders is how many times chief was woken for a promise.
func (f *engineFixture) reminders() int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM bot_messages WHERE role = 'user' AND origin_class = 'system' AND body LIKE 'You promised the owner%'`)
}

// Nothing comes: the bot is woken once as the time comes, and 10 minutes later the owner is told once, as an
// ordinary notice. A server that starts again in between goes on from there.
func TestABrokenPromiseWakesTheBotThenTellsTheOwner(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ ownerMain, restarts bool }{"one chat": {false, false}, "owner's main chat": {true, false}, "restarts": {false, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := chief(t, c.ownerMain)
			m := promises(t, f, "2h")
			again := func() {
				if c.restarts {
					f.s = &Store{DB: f.s.DB, Now: f.s.Now, Push: f.s.Push}
					f.e = NewEngine(f.s)
					f.e.Logf = t.Logf
				}
			}
			if n := f.count(`SELECT count(*) FROM bot_followups p JOIN bot_messages r ON r.id = p.promise_message_id AND r.role = 'bot' AND r.turn_id = p.turn_id WHERE p.asked_message_id = $1`, m.ID); n != 1 {
				t.Fatalf("%d promises are tied to the owner's message and the reply", n)
			}
			f.clock.Add(118 * time.Minute)
			again()
			f.pass()
			f.wantPromised("before it is due", "open")
			f.clock.Add(3 * time.Minute)
			again()
			f.pass()
			f.pass()
			f.wantPromised("due", "woken")
			if n := f.reminders(); n != 1 {
				t.Fatalf("woken %d times, want 1", n)
			}
			f.exec(`UPDATE bots SET status = 'paused'`) // it does nothing about it
			f.clock.Add(9 * time.Minute)
			f.pass()
			if got := f.toldAlerts(); got != "" {
				t.Errorf("told too early: %q", got)
			}
			f.clock.Add(90 * time.Second)
			again()
			f.pass()
			f.passesAfter(3 * time.Hour)
			f.wantPromised("10 minutes later", "alerted")
			got := f.toldAlerts()
			if strings.Count(got, "Chief has not come back to you | ") != 1 || !strings.Contains(got, "Book the picnic") {
				t.Errorf("alerts = %q, want one", got)
			}
			if u := f.count1(`SELECT string_agg(urgency || alert_level, ' ') FROM notification_events WHERE title LIKE '%not come back%'`); u != UrgencyNormal {
				t.Errorf("the notice is %q, want an ordinary one", u)
			}
			if n := f.reminders(); n != 1 {
				t.Errorf("woken %d times in all, want 1", n)
			}
			if n := f.count(`SELECT count(*) FROM bot_followups WHERE woken_at IS NOT NULL AND alerted_at = closed_at`); n != 1 {
				t.Error("the promise does not say when the owner was told")
			}
		})
	}
}

func TestOnlyATopicQuestionPostedInTheMainChatKeepsAPromise(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		ownerMain, behind bool
		post, promise     string
		reminders         int
	}{
		"posted":                  {true, false, PostPosted, "answer", 0},
		"behind another decision": {true, true, PostWaiting, "woken", 1},
		"one chat for all":        {false, false, PostReleased, "woken", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := chief(t, c.ownerMain)
			f.topicWakes("chief", true)
			if c.behind {
				turn := f.working("chief")
				f.tells(turn, "Supplies", "@owner buy plates?")
				f.endTurnNow(turn)
			}
			m, _ := f.startChat("chief", "Book the picnic", "agent-1")
			f.agent("agent-1", "running", 0, "")
			f.replyLater(m.TurnID, "2h")
			f.wantPromised("before the question", "open")
			f.clock.Add(time.Minute)
			q := f.tells(m.TurnID, "Picnic", "@owner reserve the park?")
			if q.record.Status != c.post {
				t.Fatalf("question is %q, want %q", q.record.Status, c.post)
			}
			f.end(m.TurnID, nil)
			f.clock.Add(2 * time.Hour)
			f.pass()
			f.wantPromised("when due", c.promise)
			if n := f.reminders(); n != c.reminders {
				t.Errorf("woken %d times, want %d", n, c.reminders)
			}
		})
	}
}

// The bot that was woken answers: that keeps the promise, and nobody is told that it did not.
func TestTheBotWokenForItsPromiseAnswers(t *testing.T) {
	t.Parallel()
	for name, ownerMain := range map[string]bool{"one chat": false, "owner's main chat": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := chief(t, ownerMain)
			promises(t, f, "2h")
			f.clock.Add(121 * time.Minute)
			f.pass()
			f.pass()
			turn := f.count1(`SELECT turn_id::text FROM bot_messages WHERE body LIKE 'You promised the owner%'`)
			a := f.does(turn, "agent-2", "Friday at noon.")
			has(t, "the turn", a.TurnPrompt, "Book the picnic", "come back about their message")
			f.passesAfter(time.Hour)
			f.wantPromised("after the answer", "answer")
			if got := f.toldAlerts(); strings.Contains(got, "not come back") {
				t.Errorf("alerts = %q", got)
			}
			said := f.count1(`SELECT string_agg(m.body, ' / ' ORDER BY m.id) FROM bot_messages m JOIN bot_threads h ON h.id = m.thread_id AND h.is_default WHERE m.role = 'bot'`)
			if !strings.Contains(said, "Friday at noon.") {
				t.Errorf("the owner's chat has %q", said)
			}
		})
	}
}

// launched has the turn of the owner's message m launch run n, which goes on.
func (f *engineFixture) launched(m Message, n int) string {
	f.t.Helper()
	const wf = "5b1f7c2e-0000-4000-8000-000000000099"
	id := fmt.Sprintf("5b1f7c2e-0000-4000-8000-%012d", n)
	f.exec(`INSERT INTO workflows (id, account_id, name, description, version, created_at, updated_at) VALUES ($1, $2, 'Task', '', 1, now(), now()) ON CONFLICT DO NOTHING`, wf, f.ann)
	f.exec(`INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at) VALUES ($1, $2, 1, '{"steps":[]}', now()) ON CONFLICT DO NOTHING`, f.ann, wf)
	f.exec(`INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at)
		VALUES ($1, $2, $3, 1, 'host-1', 'Picnic', 'Book it', 0, 'running', $4, $4)`, id, f.ann, wf, f.clock.Now())
	f.exec(`INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, action, agent_id, at, allowed, bot_turn_id) VALUES ($1, $2, $3, 'launch', 'agent-1', $4, true, $5)`,
		f.token(f.ann, "input"), f.ann, id, f.clock.Now(), m.TurnID)
	return id
}

// runEnds ends run id, and the bot is told once its runs were quiet for a while (untilRunsQuiet).
func (f *engineFixture) runEnds(id string) {
	f.t.Helper()
	f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, id, f.clock.Now())
	f.clock.Add(runWakeQuiet)
	f.pass()
}

// heardOfRun is the turn that was told of the end of run n.
func (f *engineFixture) heardOfRun(n int) string {
	f.t.Helper()
	return f.count1(`SELECT m.turn_id::text FROM bot_run_outcomes o JOIN bot_messages m ON m.id = o.message_id WHERE o.run_id = $1`, fmt.Sprintf("5b1f7c2e-0000-4000-8000-%012d", n))
}

// thenBroken goes on past the time of the 2 hour promise: it is still open, so the bot is woken, and the owner
// told once.
func (f *engineFixture) thenBroken() {
	f.t.Helper()
	f.pass()
	f.wantPromised("before it is due", "open")
	f.exec(`UPDATE bots SET status = 'paused'`) // nothing more is said
	f.clock.Add(2 * time.Hour)
	f.pass()
	f.wantPromised("due", "woken")
	f.passesAfter(20 * time.Minute)
	f.wantPromised("10 minutes later", "alerted")
	if n, got := f.reminders(), f.toldAlerts(); n != 1 || strings.Count(got, "not come back") != 1 {
		f.t.Errorf("woken %d times, alerts %q, want one of each", n, got)
	}
}

// The end of a run is told to the bot, not to the owner: until the bot says something of it to them, its promise
// stands, whether it keeps quiet, fails, or is told of one run while another goes on.
func TestARunThatEndsUnheardKeepsThePromiseOpen(t *testing.T) {
	t.Parallel()
	t.Run("the bot keeps quiet", func(t *testing.T) {
		t.Parallel()
		f := chief(t, true)
		f.runEnds(f.launched(promises(t, f, "2h"), 1))
		f.does(f.heardOfRun(1), "agent-2", "")
		f.thenBroken()
	})
	t.Run("its turn fails", func(t *testing.T) {
		t.Parallel()
		f := chief(t, true)
		f.runEnds(f.launched(promises(t, f, "2h"), 1))
		turn := f.heardOfRun(1)
		f.pass()
		f.run(turn, "agent-2")
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "the calendar is closed"); err != nil {
			t.Fatal(err)
		}
		f.thenBroken()
	})
	t.Run("what it says stays in its background", func(t *testing.T) {
		t.Parallel()
		f := chief(t, true)
		f.runEnds(f.launched(promises(t, f, "2h"), 1))
		turn := f.heardOfRun(1)
		f.pass()
		f.run(turn, "agent-2")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, "Looking at it."); err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.wantPromised("while the turn goes on", "open")
		f.end(turn, nil) // and now it is posted to the owner
		f.pass()
		f.wantPromised("once it is posted", "run")
	})
	t.Run("another run goes on", func(t *testing.T) {
		t.Parallel()
		f := chief(t, true)
		m := promises(t, f, "2h")
		first, second := f.launched(m, 1), f.launched(m, 2)
		f.runEnds(first)
		f.does(f.heardOfRun(1), "agent-2", "")
		f.pass()
		f.wantPromised("after the first", "open")
		f.clock.Add(time.Minute)
		f.runEnds(second)
		f.wantPromised("the second ended, unsaid", "open")
		f.does(f.heardOfRun(2), "agent-2", "Both tables are booked.")
		f.pass()
		f.wantPromised("once the owner is told", "run")
	})
}

// A goal for the message closes the promise when its end, pause or question is put to the owner, and not when only
// the goal's record has it: paused by the owner, stopped by a bot that says nothing, or a question that waits
// behind another.
func TestOnlyAGoalTheOwnerHearsOfClosesThePromise(t *testing.T) {
	t.Parallel()
	settles := func(decision string) func(f *engineFixture, b Bot, g Goal) {
		return func(f *engineFixture, b Bot, g Goal) {
			f.runGoalTurnToEnd(b.ID, func(turn string) {
				if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, CheckpointInput{GoalID: g.ID, Decision: decision, Progress: "Two tables are free", Reason: "Which one?"}); err != nil {
					f.t.Fatal(err)
				}
			}, "")
		}
	}
	for name, c := range map[string]struct {
		does func(f *engineFixture, b Bot, g Goal)
		want string
	}{
		"it is done": {settles(GoalDecisionComplete), "goal"},
		"it asks":    {settles(GoalDecisionNeedsInput), "goal"},
		"it is out of rounds": {func(f *engineFixture, b Bot, g Goal) {
			f.exec(`UPDATE bot_goals SET max_rounds = 1 WHERE id = $1`, g.ID)
			settles(GoalDecisionContinue)(f, b, g)
		}, "goal"},
		"it goes on": {settles(GoalDecisionContinue), "open"},
		"the owner pauses it": {func(f *engineFixture, _ Bot, g Goal) {
			if _, err := f.s.PauseGoal(f.ctx, f.ann, owner, "chief", g.ID, "Not now"); err != nil {
				f.t.Fatal(err)
			}
		}, "open"},
	} {
		for chat, ownerMain := range map[string]bool{"one chat": false, "owner's main chat": true} {
			t.Run(name+", "+chat, func(t *testing.T) {
				t.Parallel()
				f, b, g := goalFor(t, ownerMain)
				c.does(f, b, g)
				f.pass()
				f.wantPromised("after it", c.want)
			})
		}
	}
	t.Run("its question waits behind another", func(t *testing.T) {
		t.Parallel()
		f, b, g := goalFor(t, true)
		f.exec(`INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title) VALUES ($1, $2, 'decision', 'posted', 'Paint the fence?')`, f.ann, b.ID)
		settles(GoalDecisionNeedsInput)(f, b, g)
		f.pass()
		f.wantPromised("while it waits", "open")
		f.exec(`UPDATE bot_owner_posts SET status = 'answered', closed_at = $1 WHERE title = 'Paint the fence?'`, f.clock.Now())
		f.pass()
		f.pass()
		f.wantPromised("once it is asked", "goal")
	})
	for chat, ownerMain := range map[string]bool{"one chat": false, "owner's main chat": true} {
		t.Run("another bot reviews what it asks first, "+chat, func(t *testing.T) {
			t.Parallel()
			f, b, g := goalFor(t, ownerMain)
			id := f.assignedProposal()
			f.runGoalTurnToEnd(b.ID, func(turn string) {
				if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, CheckpointInput{GoalID: g.ID, Decision: GoalDecisionNeedsInput, Progress: "Asked", Reason: "Review /workflow-proposals/" + id}); err != nil {
					t.Fatal(err)
				}
			}, "")
			f.pass()
			f.goal(b, g.ID, GoalPaused)
			f.wantPromised("while the owner has heard nothing", "open")
			f.exec(`UPDATE workflow_proposal_routes SET released_at = now() WHERE proposal_id = $1`, id)
			f.pass()
			f.pass()
			f.wantPromised("once they are asked", "goal")
		})
	}
	for chat, ownerMain := range map[string]bool{"one chat": false, "owner's main chat": true} {
		t.Run("the bot stops it, "+chat, func(t *testing.T) {
			t.Parallel()
			f, _, g := goalFor(t, ownerMain)
			f.pass()
			turn := f.count1(`SELECT id::text FROM bot_turns WHERE goal_id = $1`, g.ID)
			f.run(turn, "agent-g")
			if _, err := f.s.HostCancelGoal(f.ctx, f.ann, "host-1", turn, g.ID, "No table is free"); err != nil {
				t.Fatal(err)
			}
			f.pass()
			want := "open" // nobody was told
			if ownerMain {
				want = "goal" // a post says so
			}
			f.wantPromised("after it", want)
		})
	}
}

// goalFor is chief with an open promise about the owner's message, and a goal of its own for that message.
func goalFor(t *testing.T, ownerMain bool) (*engineFixture, Bot, Goal) {
	t.Helper()
	f := chief(t, ownerMain)
	m := promises(t, f, "20h")
	b, err := f.s.Get(f.ctx, f.ann, "chief")
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "chief", CreateGoalInput{Objective: "Book the picnic", ThreadID: ""})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_goals SET asked_message_id = $2, audit_done = true WHERE id = $1`, g.ID, m.ID)
	f.exec(`UPDATE bot_turns SET asked_message_id = $2 WHERE goal_id = $1`, g.ID, m.ID)
	return f, b, g
}

// A reply that promises is posted at once, however long: sent back, it would lose its promise.
func TestALongReplyKeepsItsPromise(t *testing.T) {
	t.Parallel()
	f, turn := lengthFixture(t)
	f.exec(`UPDATE bots SET name = 'Chief'`)
	f.agent("agent-1", "running", 0, "")
	if _, err := f.s.ReplyLater(f.ctx, f.ann, "host-1", turn, longReply, "2h"); err != nil {
		t.Fatalf("a long reply that promises = %v, want it posted", err)
	}
	if got := f.said(turn); len(got) != 1 || got[0] != longReply {
		t.Fatalf("posted %q", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_followups f JOIN bot_messages m ON m.id = f.promise_message_id AND m.turn_id = $1`, turn); n != 1 {
		t.Fatalf("%d promises", n)
	}
	f.end(turn, nil)
	f.thenBroken()
}

// The second try of a reply that was sent back may promise too: the first is not posted then.
func TestTheSecondTryOfALongReplyMayPromise(t *testing.T) {
	t.Parallel()
	f, turn := lengthFixture(t)
	f.agent("agent-1", "running", 0, "")
	f.refused(turn, longReply)
	f.replyLater(turn, "2h")
	f.end(turn, nil)
	if got := f.said(turn); len(got) != 1 || got[0] == longReply {
		t.Errorf("posted %q", got)
	}
	f.wantPromised("after it", "open")
}

// What comes before the time keeps the promise: another reply about the message, or what a run for it came to. An
// ack, a reply about something else, and work that goes on or ended unsaid do not. An archived bot's is dropped.
func TestWhatClosesAPromise(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		does      func(f *engineFixture, m Message)
		ownerMain bool
		want      string
	}{
		"a reply about it": {does: func(f *engineFixture, m Message) {
			f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, asked_message_id) SELECT account_id, bot_id, thread_id, 'bot', 'bot', 'x', 'Done.', id FROM bot_messages WHERE id = $1`, m.ID)
		}, want: "answer"},
		"an ack about it": {does: func(f *engineFixture, m Message) {
			f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, asked_message_id, ack) SELECT account_id, bot_id, thread_id, 'bot', 'bot', 'x', 'Looking.', id, true FROM bot_messages WHERE id = $1`, m.ID)
		}, want: "open"},
		"a reply about something else": {does: func(f *engineFixture, _ Message) {
			f.landCollects()
			next, _ := f.startChat("chief", "What day is it?", "agent-1")
			f.agent("agent-1", "running", 0, "")
			f.says(next.TurnID, "Monday.")
		}, want: "open"},
		"a run that ended, of which the bot says what came": {does: func(f *engineFixture, m Message) {
			f.runEnds(f.launched(m, 1))
			f.does(f.heardOfRun(1), "agent-2", "The table is booked.")
		}, ownerMain: true, want: "run"},
		"a run that ended, of which only the bot was told": {does: func(f *engineFixture, m Message) { f.runEnds(f.launched(m, 1)) }, ownerMain: true, want: "open"},
		"a run that goes on":  {does: func(f *engineFixture, m Message) { f.launched(m, 1) }, ownerMain: true, want: "open"},
		"its bot is archived": {does: func(f *engineFixture, _ Message) { f.archive("chief") }, want: "dropped"},
		"archived by an old server": {does: func(f *engineFixture, _ Message) {
			f.exec(`UPDATE bots SET status = 'archived', deleted_at = $1`, f.clock.Now())
		}, want: "dropped"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := chief(t, c.ownerMain)
			m := promises(t, f, "2h")
			f.clock.Add(time.Minute)
			c.does(f, m)
			f.pass()
			f.wantPromised("after it", c.want)
			if c.want == "open" {
				return
			}
			f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = $1 WHERE status = 'queued'`, f.clock.Now())
			f.passesAfter(4 * time.Hour)
			if n := f.reminders(); n != 0 || strings.Contains(f.toldAlerts(), "not come back") {
				t.Errorf("woken %d times, alerts %q", n, f.toldAlerts())
			}
		})
	}
}

// The text that a turn ends with is posted after its reply. In the turn that promised it closes nothing, or any last
// remark would be taken for what was promised, and the bot never woken.
func TestALastRemarkDoesNotKeepThePromise(t *testing.T) {
	t.Parallel()
	for name, itself := range map[string]bool{"its agent stops": false, "it ends itself": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := chief(t, false)
			m, _ := f.startChat("chief", "Book the picnic", "agent-1")
			f.agent("agent-1", "running", 0, "")
			f.replyLater(m.TurnID, "2h")
			f.addBotReplyToolCall("agent-1", 1, `intelligence bot reply --later 2h --text "I will come back with a table."`)
			f.clock.Add(time.Second)
			if itself {
				if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
					t.Fatal(err)
				}
			}
			f.agent("agent-1", "idle", 2, "I told them so.")
			f.pass()
			f.clock.Add(2 * time.Second)
			f.pass()
			if got, want := f.turnReplies(m.TurnID), []string{"I will come back with a table.", "I told them so."}; !slices.Equal(got, want) {
				t.Fatalf("posted %q, want %q", got, want)
			}
			f.wantPromised("after its last remark", "open")
			f.clock.Add(2 * time.Hour)
			f.pass()
			f.wantPromised("due", "woken")
		})
	}
}

// A newer promise about the same message takes the place of the one before.
func TestANewerPromiseReplacesTheOneBefore(t *testing.T) {
	t.Parallel()
	f := chief(t, false)
	m, _ := f.startChat("chief", "Book the picnic", "agent-1")
	f.agent("agent-1", "running", 0, "")
	f.replyLater(m.TurnID, "1h")
	f.clock.Add(time.Second)
	at := f.clock.Now().Add(3 * time.Hour)
	if p := f.replyLater(m.TurnID, at.Format(time.RFC3339)); !strings.Contains(p.AnswerNote, at.Format(time.RFC3339)) {
		t.Errorf("the bot is told %q", p.AnswerNote)
	}
	f.end(m.TurnID, nil)
	f.wantPromised("after the second", "replaced, open")
	f.clock.Add(2 * time.Hour)
	f.pass()
	if n := f.reminders(); n != 0 {
		t.Errorf("woken for the first promise")
	}
	f.clock.Add(time.Hour)
	f.pass()
	f.wantPromised("the second is due", "replaced, woken")
}

// The notice waits for the end of quiet hours, and is not sent for a promise kept meanwhile; a bot whose
// notify policy lets nothing ordinary through sends none.
func TestABrokenPromiseRespectsQuietHours(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set, then, want string
		alerts          int
	}{
		"nothing comes":   {`quiet_hours = '{"start":"11:00","end":"20:00","tz":"UTC"}'`, "", "alerted", 1},
		"it answers":      {`quiet_hours = '{"start":"11:00","end":"20:00","tz":"UTC"}'`, "Done.", "answer", 0},
		"nothing let out": {`notify_policy = 'urgent_only'`, "", "dropped", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := chief(t, false)
			f.exec(`UPDATE bots SET ` + c.set)
			m := promises(t, f, "2h")
			f.clock.Add(121 * time.Minute)
			f.pass()
			f.exec(`UPDATE bots SET status = 'paused'`)
			f.passesAfter(3 * time.Hour) // to 17:01
			if got := f.toldAlerts(); got != "" {
				t.Fatalf("told in quiet hours: %q", got)
			}
			if c.then != "" {
				f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, asked_message_id) SELECT account_id, bot_id, thread_id, 'bot', 'bot', 'x', $2, id FROM bot_messages WHERE id = $1`, m.ID, c.then)
			}
			f.passesAfter(5 * time.Hour)
			f.wantPromised("after quiet hours", c.want)
			if got := strings.Count(f.toldAlerts(), "not come back"); got != c.alerts {
				t.Errorf("%d alerts, want %d", got, c.alerts)
			}
		})
	}
}

// A promise has a time ahead, within 30 days, and is made to the owner in a turn that has a message of theirs;
// what is refused posts nothing.
func TestAPromiseIsCheckedBeforeItIsPosted(t *testing.T) {
	t.Parallel()
	f := chief(t, false)
	m, _ := f.startChat("chief", "Book the picnic", "agent-1")
	f.agent("agent-1", "running", 0, "")
	now := f.clock.Now()
	for later, want := range map[string]string{
		"": "needs a time", "soon": "RFC 3339", "2": "RFC 3339", "-2h": "past", "0s": "past", now.Add(-time.Hour).Format(time.RFC3339): "past",
		"30s": "a minute", "721h": "30 days", "2000000h": "30 days", now.Add(31 * 24 * time.Hour).Format(time.RFC3339): "30 days",
	} {
		_, err := f.s.ReplyLater(f.ctx, f.ann, "host-1", m.TurnID, "Later.", later)
		wantStatus(t, err, 400)
		if err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", later, err, want)
		}
	}
	agent := f.bot(f.ann, "scout")
	other := f.post1("scout", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "Any news?"})
	f.pass()
	f.run(other.TurnID, "agent-2")
	_, err := f.s.ReplyLater(f.ctx, f.ann, "host-1", other.TurnID, "Later.", "2h")
	wantStatus(t, err, 409)
	if err != nil && !strings.Contains(err.Error(), "none of theirs") {
		t.Error(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE role = 'bot'`) + f.count(`SELECT count(*) FROM bot_followups WHERE bot_id = $1`, agent.ID); n != 0 {
		t.Errorf("%d replies and promises were kept of refused ones", n)
	}
	for _, later := range []string{"1m", "720h", now.Add(2 * time.Hour).In(time.FixedZone("", 3600)).Format(time.RFC3339)} {
		f.replyLater(m.TurnID, later)
	}
}

// One line of the turn's own prompt says how to promise, where a message of the owner's is; a bot with its legacy
// prompt is not told, and the rules that keep a session warm are as they were.
func TestThePromptSaysHowToPromise(t *testing.T) {
	t.Parallel()
	cases := promptCases()
	passed := cases["chat"]
	passed.Messages = []Message{{Origin: OriginSystem, Author: decisionAuthor, Body: "Yes", copyOf: 7}}
	cases["only a copy of the owner's words"] = passed
	for name, in := range cases {
		system, turn := BuildPrompt(in)
		want := 0
		if slices.ContainsFunc(in.Messages, func(m Message) bool { return m.Origin == OriginOwner }) && in.Turn.Kind == "message" && !in.Bot.LegacyPrompt {
			want = 1
		}
		if n := strings.Count(turn, laterPrompt); n != want || strings.Contains(system, "--later") {
			t.Errorf("%s: told %d times, want %d, and never in the rules", name, n, want)
		}
	}
	if strings.Contains(legacyPrompts(), "--later") {
		t.Error("a legacy prompt is told of --later")
	}
}
