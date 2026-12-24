package bot

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
)

func (f *engineFixture) addBotReplyToolCall(agent string, seq int, cmd string) {
	f.t.Helper()
	f.addToolCallEntry("host-1", agent, seq, map[string]any{
		"type":   "tool_call",
		"name":   "Bash",
		"status": "completed",
		"detail": map[string]any{"type": "shell", "command": cmd},
	})
}

func (f *engineFixture) addAssistantEntry(agent string, seq int, text string) {
	f.t.Helper()
	item, err := json.Marshal(map[string]any{"type": "assistant_message", "text": text})
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', $1, 'e1', $2) ON CONFLICT DO NOTHING`, agent, f.clock.Now())
	f.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, at, item, received_at) VALUES ('host-1', $1, $2, $2, $3, $4, $3)
		ON CONFLICT (host, agent_id, seq_start) DO UPDATE SET item = excluded.item, at = excluded.at, received_at = excluded.received_at`,
		agent, seq, f.clock.Now(), item)
}

func (f *engineFixture) turnReplies(turnID string) []string {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot' ORDER BY id`, turnID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// saidAfterReply is what a container turn's host sends when its agent wrote text after its one reply.
func saidAfterReply(text string) hostclient.BotContainerFinish {
	return hostclient.BotContainerFinish{Answer: text, AnswerAfterBoundary: text, ExitCodeReplyCalls: 1, HasReplyMeta: true}
}

// A host whose client is older than reply placement sends only its agent's last words, which may be from before
// the turn's reply: after a reply they are not posted, and without one they are the reply, as ever.
func TestAnOlderHostsLastWordsAreNotPostedAfterAReply(t *testing.T) {
	t.Parallel()
	for name, replied := range map[string]bool{"replied": true, "not replied": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.e.Container = ContainerLauncher{}
			f.containerHost(f.ann, "box-1")
			f.publishImage()
			sp := spec("boxed")
			sp.Runtime = RuntimeContainer
			if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
				t.Fatal(err)
			}
			m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Check the pump.")
			if err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
			want := []string{"Let me write that up."}
			if replied {
				want = []string{"The pump is fine."}
				if _, err := f.s.Reply(f.ctx, f.ann, "box-1", m.TurnID, want[0]); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, hostclient.BotContainerFinish{Answer: "Let me write that up."}); err != nil {
				t.Fatal(err)
			}
			f.pass()
			if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
				t.Fatalf("replies = %q, want %q", got, want)
			}
		})
	}
}

// Part B core: early line via `bot reply`, then the real answer as final text, on Paseo (idle
// finalize), Paseo with `bot done`, Container (`FinishContainer`), and Container with `bot done`.
func TestFinalTextAfterBotReplyReachesChatOnBothRuntimesAndBotDone(t *testing.T) {
	t.Parallel()

	t.Run("paseo finalize posts final text after bot reply", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "How many boxes arrived?", "ag-1")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Checking the manifest now..."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-1", 1, `intelligence bot reply --text "Checking the manifest now..."`)
		f.agent("ag-1", "idle", 2, "Fourteen boxes arrived this morning.")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		want := []string{"Checking the manifest now...", "Fourteen boxes arrived this morning."}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
			t.Fatalf("replies = %q, want %q", got, want)
		}
		if turn, _ := f.turn(m.TurnID); turn.Status != TurnSucceeded || turn.Outcome != "replied" {
			t.Fatalf("turn = %+v", turn)
		}
	})

	t.Run("paseo bot done posts final text after bot reply", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Check the invoice.", "ag-1")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Looking at the invoice..."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-1", 1, `intelligence bot reply --text "Looking at the invoice..."`)
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
			t.Fatal(err)
		}
		f.addAssistantEntry("ag-1", 2, "Invoice #402 is paid in full.")
		f.pass() // inside settle window
		f.clock.Add(2 * time.Second)
		f.pass() // settles and posts final text

		want := []string{"Looking at the invoice...", "Invoice #402 is paid in full."}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
			t.Fatalf("replies = %q, want %q", got, want)
		}
	})

	t.Run("container FinishContainer posts final text after bot reply", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.e.Container = ContainerLauncher{}
		f.containerHost(f.ann, "box-1")
		f.publishImage()
		sp := spec("boxed")
		sp.Runtime = RuntimeContainer
		if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
			t.Fatal(err)
		}
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Check the greenhouse.")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
		if _, err := f.s.Reply(f.ctx, f.ann, "box-1", m.TurnID, "Checking now..."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, saidAfterReply("All vents are open and temp is 70F.")); err != nil {
			t.Fatal(err)
		}
		f.pass()

		want := []string{"Checking now...", "All vents are open and temp is 70F."}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
			t.Fatalf("replies = %q, want %q", got, want)
		}
	})

	t.Run("container bot done then FinishContainer posts final text after bot reply", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.e.Container = ContainerLauncher{}
		f.containerHost(f.ann, "box-1")
		f.publishImage()
		sp := spec("boxed")
		sp.Runtime = RuntimeContainer
		if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
			t.Fatal(err)
		}
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Check the pump.")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
		if _, err := f.s.Reply(f.ctx, f.ann, "box-1", m.TurnID, "On it..."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, "box-1", m.TurnID, ""); err != nil {
			t.Fatal(err)
		}
		// Pass right after bot done does not prematurely settle before container finish arrives.
		f.pass()
		if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, saidAfterReply("Pump pressure is steady at 40 PSI.")); err != nil {
			t.Fatal(err)
		}
		f.pass()

		want := []string{"On it...", "Pump pressure is steady at 40 PSI."}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
			t.Fatalf("replies = %q, want %q", got, want)
		}
	})
}

func TestFinalTextDedupOrderingQuietAndErrors(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		beforeText string // assistant_message written BEFORE bot reply
		posted     string // posted via bot reply
		afterText  string // assistant_message written AFTER bot reply (empty = none)
		wantExtra  bool
	}{
		"same words again": {
			posted:    "All 42 checks passed.",
			afterText: "All 42 checks passed.",
		},
		"part of posted text": {
			posted:    "Summary:\nAll 42 checks passed and deployed cleanly.",
			afterText: "All 42 checks passed",
		},
		"only spaces and line breaks differ": {
			posted:    "Line one.\n\n  Line   two.\nLine three.",
			afterText: "Line one. Line two.   Line\nthree.",
		},
		"text before bot reply and none after": {
			beforeText: "Let me check that for you first.",
			posted:     "Done: everything is ready.",
		},
		"NO_REPLY after reply": {
			posted:    "Done: everything is ready.",
			afterText: NoReply,
		},
		"HEARTBEAT_OK after reply": {
			posted:    "Done: everything is ready.",
			afterText: HeartbeatOK,
		},
		"new answer after reply": {
			beforeText: "Let me check...",
			posted:     "Checking now...",
			afterText:  "Everything is ready: 12 items shipped.",
			wantExtra:  true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			m, _ := f.startChat("chief", "Status?", "ag-1")
			seq := 1
			if tc.beforeText != "" {
				f.addAssistantEntry("ag-1", seq, tc.beforeText)
				seq++
			}
			if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, tc.posted); err != nil {
				t.Fatal(err)
			}
			f.addBotReplyToolCall("ag-1", seq, `intelligence bot reply --text "..."`)
			seq++
			f.agent("ag-1", "idle", seq, tc.afterText)
			f.pass()
			f.clock.Add(lateGrace + 2*time.Second)
			f.pass()

			got := f.turnReplies(m.TurnID)
			want := []string{tc.posted}
			if tc.wantExtra {
				want = append(want, tc.afterText)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s: replies = %q, want %q", name, got, want)
			}
			if turn, _ := f.turn(m.TurnID); turn.Status != TurnSucceeded || turn.Outcome != "replied" {
				t.Fatalf("%s: turn = %+v, want succeeded/replied", name, turn)
			}
		})
	}

	t.Run("provider error after reply stays a failed turn on paseo", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Check status.", "ag-1")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Working on it..."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-1", 1, `intelligence bot reply --text "Working on it..."`)
		f.agent("ag-1", "idle", 2, "API Error: 503 Service Unavailable")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		if turn, _ := f.turn(m.TurnID); turn.Status != TurnFailed {
			t.Fatalf("turn = %+v, want failed", turn)
		}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, []string{"Working on it..."}) {
			t.Fatalf("provider error was posted as reply: %q", got)
		}
	})

	t.Run("provider error after reply stays a failed turn on container", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.e.Container = ContainerLauncher{}
		f.containerHost(f.ann, "box-1")
		f.publishImage()
		sp := spec("boxed")
		sp.Runtime = RuntimeContainer
		if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
			t.Fatal(err)
		}
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Check status.")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
		if _, err := f.s.Reply(f.ctx, f.ann, "box-1", m.TurnID, "Working on it..."); err != nil {
			t.Fatal(err)
		}
		turn, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, saidAfterReply("API Error: 503 Service Unavailable"))
		if err != nil {
			t.Fatal(err)
		}
		if turn.Status != TurnFailed {
			t.Fatalf("container turn = %+v, want failed", turn)
		}
	})
}

func TestFinalTextGoalAndRoutineTurnsAndIdempotency(t *testing.T) {
	t.Parallel()

	t.Run("goal turn posts final text after bot reply", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.laneHosts()
		f.bot(f.ann, "chief")
		_, round := f.goalRound("chief", "Audit water lines", "ag-goal")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", round, "Starting audit..."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-goal", 1, `intelligence bot reply --text "Starting audit..."`)
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", round, CheckpointInput{Decision: GoalDecisionContinue, Progress: "Checked sector 1"}); err != nil {
			t.Fatal(err)
		}
		f.agent("ag-goal", "idle", 2, "Sector 1 has no leaks; moving to sector 2.")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		want := []string{"Starting audit...", "Sector 1 has no leaks; moving to sector 2."}
		if got := f.turnReplies(round); !slices.Equal(got, want) {
			t.Fatalf("goal replies = %q, want %q", got, want)
		}
	})

	t.Run("routine turn posts final text after bot reply", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.laneHosts()
		f.bot(f.ann, "chief")
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
			Name: str("Morning sweep"), Instructions: str("Sweep."), Every: str("1h"),
		})
		if err != nil {
			t.Fatal(err)
		}
		tid, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.run(tid, "ag-r")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", tid, "Running sweep..."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-r", 1, `intelligence bot reply --text "Running sweep..."`)
		f.agent("ag-r", "idle", 2, "Sweep complete: 3 warnings cleared.")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		want := []string{"Running sweep...", "Sweep complete: 3 warnings cleared."}
		if got := f.turnReplies(tid); !slices.Equal(got, want) {
			t.Fatalf("routine replies = %q, want %q", got, want)
		}
	})

	t.Run("two passes and a restart never post final text twice", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Count items.", "ag-1")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Counting..."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-1", 1, `intelligence bot reply --text "Counting..."`)
		f.agent("ag-1", "idle", 2, "Counted 99 items.")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()
		// Second pass.
		f.clock.Add(2 * time.Second)
		f.pass()
		// Simulated server restart where settled_at was not yet stamped and settleTurn runs again.
		f.exec(`UPDATE bot_turns SET settled_at = NULL WHERE id = $1`, m.TurnID)
		f.clock.Add(2 * time.Second)
		f.pass()

		want := []string{"Counting...", "Counted 99 items."}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
			t.Fatalf("replies after multiple passes & restart = %q, want %q", got, want)
		}
	})

	t.Run("turn that kept quiet stays quiet", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.laneHosts()
		f.bot(f.ann, "chief")
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
			Name: str("Quiet check"), Instructions: str("Check."), Every: str("1h"),
		})
		if err != nil {
			t.Fatal(err)
		}
		tid, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.run(tid, "ag-q")
		if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", tid, "nothing changed"); err != nil {
			t.Fatal(err)
		}
		f.agent("ag-q", "idle", 1, "All quiet, nothing to report.")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()
		if got := f.turnReplies(tid); len(got) != 0 {
			t.Fatalf("quiet turn posted replies: %q", got)
		}
		if turn, _ := f.turn(tid); turn.Status != TurnSucceeded || turn.Outcome != "no_change" {
			t.Fatalf("quiet turn = %+v, want succeeded/no_change", turn)
		}
	})

	t.Run("container FinishContainer twice never posts final text twice", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.e.Container = ContainerLauncher{}
		f.containerHost(f.ann, "box-1")
		f.publishImage()
		sp := spec("boxed")
		sp.Runtime = RuntimeContainer
		if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
			t.Fatal(err)
		}
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Check pump.")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
		if _, err := f.s.Reply(f.ctx, f.ann, "box-1", m.TurnID, "Checking pump..."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, saidAfterReply("Pump is nominal.")); err != nil {
			t.Fatal(err)
		}
		// Retry of FinishContainer before settle AND after settle must not post twice.
		if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, saidAfterReply("Pump is nominal.")); err != nil {
			t.Fatalf("second FinishContainer before settle: %v", err)
		}
		f.pass()
		if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, saidAfterReply("Pump is nominal.")); err != nil {
			t.Fatalf("third FinishContainer after settle: %v", err)
		}
		want := []string{"Checking pump...", "Pump is nominal."}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
			t.Fatalf("container replies after duplicate FinishContainer = %q, want %q", got, want)
		}
	})
}

// Requirement 5: phone notice (still one notice), bot list, Needs you / asked report, answer handed
// back to another bot, and MCP cards all use the LAST reply, not the early line.
func TestConsumersUseLastReplyAndEmitOneNotice(t *testing.T) {
	t.Parallel()

	t.Run("phone notice, bot list, and MCP cards use last reply with one notice", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		_, _, _, tokID := f.seedPendingTargets(f.ann)
		b := f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Request a token and summarize.", "ag-1")

		// MCP tool call happens BEFORE the early bot reply, so Reply attaches it to the early message.
		out := strings.ReplaceAll(agentTokenStdout(), exampleTokenID, tokID)
		f.addToolCallEntry("host-1", "ag-1", 1, map[string]any{
			"type":   "tool_call",
			"name":   "run_command",
			"status": "completed",
			"detail": map[string]any{
				"type":    "shell",
				"command": `pdw call intelligence__show_agent_token --data '{"id":"` + tokID + `"}'`,
				"output":  "Command exited with code 0.\n\nCommand output:\n" + crlf(out),
			},
		})
		early, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Working on that now...")
		if err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-1", 2, `intelligence bot reply --text "Working on that now..."`)
		f.agent("ag-1", "idle", 3, "Ready for your approval: 2-hour read token.")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		// 1. Phone notice: still ONE notice, carrying the final reply.
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann); n != 1 {
			t.Fatalf("bot_reply notices = %d, want 1", n)
		}
		var noticeBody string
		var noticeMsgID int64
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT body, message_id FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann).Scan(&noticeBody, &noticeMsgID); err != nil {
			t.Fatal(err)
		}
		var finalID int64
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot' ORDER BY id DESC LIMIT 1`, m.TurnID).Scan(&finalID); err != nil {
			t.Fatal(err)
		}
		if finalID == early.ID || noticeMsgID != finalID || !strings.Contains(noticeBody, "Ready for your approval") {
			t.Fatalf("notice = (msg %d, %q), want final msg %d with real answer", noticeMsgID, noticeBody, finalID)
		}

		// 2. Bot list (bot_status.last_message_preview) shows the final reply.
		var preview string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT last_message_preview FROM bot_status WHERE id = $1`, b.ID).Scan(&preview); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(preview, "Ready for your approval") {
			t.Fatalf("bot_status.last_message_preview = %q, want final answer", preview)
		}

		// 3. MCP card is attached to the final reply, with none left on the early reply.
		if earlyCards := f.messageInvocations(early.ID); len(earlyCards) != 0 {
			t.Fatalf("early reply still has %d MCP cards, want 0", len(earlyCards))
		}
		if finalCards := f.messageInvocations(finalID); len(finalCards) != 1 {
			t.Fatalf("final reply has %d MCP cards, want 1", len(finalCards))
		}
	})

	t.Run("bot that asked gets the last reply, not the early line", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.laneHosts()
		chief := f.bot(f.ann, "chief")
		f.primary(chief)
		f.bot(f.ann, "scout")

		asked := f.post1("chief", owner, NewMessage{Text: "Have scout check the fence."})
		f.pass()
		f.run(asked.TurnID, "ag-chief")
		del, err := f.s.Delegate(f.ctx, f.ann, "host-1", asked.TurnID, "scout", "Check the north fence.")
		if err != nil {
			t.Fatal(err)
		}
		f.says(asked.TurnID, "Asked scout.")

		f.pass()
		f.run(del.TurnID, "ag-scout")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", del.TurnID, "On my way to check..."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-scout", 1, `intelligence bot reply --text "On my way to check..."`)
		f.agent("ag-scout", "idle", 2, "The north fence gate latch needs a bolt.")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		// Chief's background receives the LAST reply from scout, not "On my way to check...".
		var returned string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE bot_id = $1 AND answer_to_message_id = $2`, chief.ID, del.ID).Scan(&returned); err != nil {
			t.Fatalf("no returned answer to chief: %v", err)
		}
		if returned != "The north fence gate latch needs a bolt." {
			t.Fatalf("returned answer to asking bot = %q, want final answer", returned)
		}
	})

	t.Run("Needs you goal decision and asked outcome post reference the last reply", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.laneHosts()
		chief := f.bot(f.ann, "chief")

		// A goal round asks for input after an early reply + final answer: the Needs you decision
		// post links to the LAST reply, not the early line.
		_, round := f.goalRound("chief", "Pick a vendor", "ag-g")
		early, err := f.s.Reply(f.ctx, f.ann, "host-1", round, "Comparing quotes now...")
		if err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-g", 1, `intelligence bot reply --text "Comparing quotes now..."`)
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", round, CheckpointInput{
			Decision: GoalDecisionNeedsInput,
			Progress: "Compared 2 vendors",
			Reason:   "Approve Vendor A ($400) or Vendor B ($450)?",
		}); err != nil {
			t.Fatal(err)
		}
		f.agent("ag-g", "idle", 2, "Vendor A is $400 with next-day delivery; Vendor B is $450.")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		var finalID int64
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot' ORDER BY id DESC LIMIT 1`, round).Scan(&finalID); err != nil {
			t.Fatal(err)
		}
		if finalID == early.ID {
			t.Fatalf("expected a new final reply after early %d", early.ID)
		}
		var about []int64
		var postID string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text, about_message_ids FROM bot_owner_posts WHERE bot_id = $1 AND turn_id = $2 AND reason = 'decision'`, chief.ID, round).Scan(&postID, &about); err != nil {
			t.Fatalf("missing decision post for goal: %v", err)
		}
		if !slices.Equal(about, []int64{finalID}) {
			t.Fatalf("Needs you decision post about_message_ids = %v, want [%d] (not early %d)", about, finalID, early.ID)
		}
		if n := f.count(`SELECT count(*) FROM needs_you WHERE kind = 'decision' AND id = $1`, postID); n != 1 {
			t.Fatalf("needs_you rows for decision post = %d, want 1", n)
		}
		// Still only one notice for the turn (the goal needs-input alert, not a second reply notice).
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND conversation_id = $2`, f.ann, "bot-"+chief.ID); n != 1 {
			t.Fatalf("notices for goal needs_input turn = %d, want 1", n)
		}
	})
}

// M1: Text written before `bot reply` is NEVER posted, regardless of shell syntax (heredocs or
// comments with odd apostrophes, timeout/if wrappers, compound commands that later exit non-zero,
// or an opaque script that cannot be placed in the transcript).
func TestPreReplyTextNeverPostedAcrossShellForms(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		cmd        string
		status     string
		exitCode   int
		withOutput bool
		afterText  string
		wantSecond string
	}{
		"heredoc with odd apostrophe": {
			cmd:      "cat > r.md <<'EOF'\nIt's ready.\nEOF\nintelligence bot reply --text @r.md",
			status:   "completed",
			exitCode: 0,
		},
		"comment with odd apostrophe": {
			cmd:      "# don't wait\nintelligence bot reply --text \"It's ready.\"",
			status:   "completed",
			exitCode: 0,
		},
		"timeout wrapper": {
			cmd:      `timeout 60 intelligence bot reply --text "It's ready."`,
			status:   "completed",
			exitCode: 0,
		},
		"if then wrapper": {
			cmd:      `if true; then intelligence bot reply --text "It's ready."; fi`,
			status:   "completed",
			exitCode: 0,
		},
		"reply succeeded then later grep failed, no text after": {
			cmd:      `intelligence bot reply --text "It's ready."; grep -q nope r.md`,
			status:   "failed",
			exitCode: 1,
		},
		"reply succeeded then later grep failed, real answer after with output proof": {
			cmd:        `intelligence bot reply --text "It's ready."; grep -q nope r.md`,
			status:     "failed",
			exitCode:   1,
			withOutput: true,
			afterText:  "Follow-up: all 4 sensors checked.",
			wantSecond: "Follow-up: all 4 sensors checked.",
		},
		"opaque script cannot be placed fails safe": {
			cmd:      `./send-reply.sh >/dev/null`,
			status:   "completed",
			exitCode: 0,
		},
	}

	for name, tc := range cases {
		t.Run("paseo/"+name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			m, _ := f.startChat("chief", "Status?", "ag-1")
			f.addAssistantEntry("ag-1", 1, "Let me write that up for you.")
			replyMsg, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "It's ready.")
			if err != nil {
				t.Fatal(err)
			}
			detail := map[string]any{"type": "shell", "command": tc.cmd, "exitCode": tc.exitCode}
			if tc.withOutput {
				raw, err := json.Marshal(replyMsg)
				if err != nil {
					t.Fatal(err)
				}
				detail["output"] = string(raw) + "\n"
			}
			f.addToolCallEntry("host-1", "ag-1", 2, map[string]any{
				"type":   "tool_call",
				"name":   "Bash",
				"status": tc.status,
				"detail": detail,
			})
			f.agent("ag-1", "idle", 3, tc.afterText)
			f.pass()
			f.clock.Add(lateGrace + 2*time.Second)
			f.pass()

			want := []string{"It's ready."}
			if tc.wantSecond != "" {
				want = append(want, tc.wantSecond)
			}
			if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
				t.Fatalf("paseo/%s: replies = %q, want %q", name, got, want)
			}
		})

		t.Run("container/"+name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.e.Container = ContainerLauncher{}
			f.containerHost(f.ann, "box-1")
			f.publishImage()
			sp := spec("boxed")
			sp.Runtime = RuntimeContainer
			if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
				t.Fatal(err)
			}
			m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Status?")
			if err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
			replyMsg, err := f.s.Reply(f.ctx, f.ann, "box-1", m.TurnID, "It's ready.")
			if err != nil {
				t.Fatal(err)
			}
			mkEntry := func(seq int, item map[string]any) paseo.TimelineEntry {
				b, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				return paseo.TimelineEntry{SeqStart: seq, SeqEnd: seq, Item: b}
			}
			detail := map[string]any{"type": "shell", "command": tc.cmd, "exitCode": tc.exitCode}
			if tc.withOutput {
				raw, err := json.Marshal(replyMsg)
				if err != nil {
					t.Fatal(err)
				}
				detail["output"] = string(raw) + "\n"
			}
			entries := []paseo.TimelineEntry{
				mkEntry(1, map[string]any{"type": "user_message", "text": "Status?"}),
				mkEntry(2, map[string]any{"type": "assistant_message", "text": "Let me write that up for you."}),
				mkEntry(3, map[string]any{
					"type":   "tool_call",
					"name":   "Bash",
					"status": tc.status,
					"detail": detail,
				}),
			}
			if tc.afterText != "" {
				entries = append(entries, mkEntry(4, map[string]any{"type": "assistant_message", "text": tc.afterText}))
			}
			fin := hostclient.SummarizeContainerTimeline(entries, m.TurnID)
			if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, fin); err != nil {
				t.Fatal(err)
			}
			f.pass()

			want := []string{"It's ready."}
			if tc.wantSecond != "" {
				want = append(want, tc.wantSecond)
			}
			if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
				t.Fatalf("container/%s: replies = %q, want %q (fin=%+v)", name, got, want, fin)
			}
		})
	}
}

// M2: After `intelligence bot done`, both Paseo and Container wait until the agent is idle and its
// transcript has caught up (up to a sensible upper limit) before settling, notifying, or collecting.
func TestBotDoneWaitsForRunningAgentOnBothRuntimes(t *testing.T) {
	t.Parallel()

	t.Run("paseo waits while agent stays running seconds after bot done", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Check the invoice.", "ag-1")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Looking..."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-1", 1, `intelligence bot reply --text "Looking..."`)
		f.agent("ag-1", "running", 2, "")
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
			t.Fatal(err)
		}
		// 2 seconds later, agent is still running: must NOT settle or notify yet.
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()
		if _, extra := f.turn(m.TurnID); extra["settled_at"] != nil {
			t.Fatalf("turn settled while agent was still running: %v", extra)
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann); n != 0 {
			t.Fatalf("notice sent while agent was still running: %d", n)
		}

		// 3 more seconds later (5s after bot done), agent writes final answer and goes idle.
		f.clock.Add(3 * time.Second)
		f.agent("ag-1", "idle", 3, "The invoice is paid in full.")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		want := []string{"Looking...", "The invoice is paid in full."}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
			t.Fatalf("replies = %q, want %q", got, want)
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann); n != 1 {
			t.Fatalf("bot_reply notices = %d, want 1", n)
		}
		var body string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann).Scan(&body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body, "The invoice is paid in full.") {
			t.Fatalf("notice body = %q, want final answer", body)
		}
	})

	t.Run("paseo stops waiting after upper limit if agent never idles", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Check.", "ag-1")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "All set."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-1", 1, `intelligence bot reply --text "All set."`)
		f.agent("ag-1", "running", 2, "")
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(3 * time.Minute)
		f.pass()
		if _, extra := f.turn(m.TurnID); extra["settled_at"] == nil {
			t.Fatalf("turn never settled after upper wait limit: %v", extra)
		}
	})

	t.Run("container waits for FinishContainer arriving 30s after bot done", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.e.Container = ContainerLauncher{}
		f.containerHost(f.ann, "box-1")
		f.publishImage()
		sp := spec("boxed")
		sp.Runtime = RuntimeContainer
		if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
			t.Fatal(err)
		}
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Inspect pump.")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
		if _, err := f.s.Reply(f.ctx, f.ann, "box-1", m.TurnID, "On it..."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, "box-1", m.TurnID, ""); err != nil {
			t.Fatal(err)
		}
		// 25 seconds later: container agent is still finishing & polling idle twice. Must NOT settle or collect yet.
		f.clock.Add(25 * time.Second)
		f.pass()
		if _, extra := f.turn(m.TurnID); extra["settled_at"] != nil {
			t.Fatalf("container turn settled too early at 25s: %v", extra)
		}
		if c := f.collectOf(m.TurnID); c != "" {
			t.Fatalf("container collected too early at 25s: %s", c)
		}

		// At 30s, watcher reports the final answer via FinishContainer; turn posts it and settles immediately.
		f.clock.Add(5 * time.Second)
		if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, saidAfterReply("Pump pressure is steady at 40 PSI.")); err != nil {
			t.Fatal(err)
		}
		f.pass()
		want := []string{"On it...", "Pump pressure is steady at 40 PSI."}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
			t.Fatalf("container replies = %q, want %q", got, want)
		}
		if _, extra := f.turn(m.TurnID); extra["settled_at"] == nil {
			t.Fatalf("container turn did not settle after FinishContainer: %v", extra)
		}
		if c := f.collectOf(m.TurnID); c == "" {
			t.Fatal("container collect was not queued after FinishContainer")
		}
	})

	t.Run("container stops waiting after upper limit if FinishContainer never arrives", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.e.Container = ContainerLauncher{}
		f.containerHost(f.ann, "box-1")
		f.publishImage()
		sp := spec("boxed")
		sp.Runtime = RuntimeContainer
		if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
			t.Fatal(err)
		}
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Inspect pump.")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
		if _, err := f.s.Reply(f.ctx, f.ann, "box-1", m.TurnID, "All set."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, "box-1", m.TurnID, ""); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(doneWaitMax + time.Second)
		f.pass()
		if _, extra := f.turn(m.TurnID); extra["settled_at"] == nil {
			t.Fatalf("container turn did not settle after upper wait limit: %v", extra)
		}
		if c := f.collectOf(m.TurnID); c == "" {
			t.Fatal("container collect was not queued after upper wait limit")
		}
	})
}

// M1a & M1b: Failed replies without output proof never count as placing a recorded reply (even when
// hidden by `| tail -5`), and multi-reply shell commands (`&&` or `for` loops) count every reply so
// real final text is never dropped. Tested on both Paseo and Container.
func TestReplyPlacementM1aAndM1bOnBothRuntimes(t *testing.T) {
	t.Parallel()

	type toolSpec struct {
		cmd          string
		status       string
		exitCode     int
		outputMsgIdx []int // indices into postedReplies whose JSON should appear in detail.output
	}
	type step struct {
		asst string
		tool *toolSpec
	}

	cases := map[string]struct {
		postedReplies []string
		steps         []step
		wantFinal     string
	}{
		"M1a failed first try then until retry posts no pre-reply text": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `intelligence bot reply --text @r.md`, status: "failed", exitCode: 1}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `until intelligence bot reply --text @r.md >/dev/null; do sleep 2; done`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a failed first try then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `intelligence bot reply --text @r.md`, status: "failed", exitCode: 1}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a failed first try hidden by pipe tail then failing compound reply": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `intelligence bot reply --text @r.md | tail -5`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `intelligence bot reply --text @r.md >/dev/null; grep -q nope r.md`, status: "failed", exitCode: 1}},
			},
			wantFinal: "",
		},
		"M1a failed first try hidden by pipe tail then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `intelligence bot reply --text @r.md | tail -5`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a and-chain masked by or-true then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `intelligence bot reply --text @r.md && echo sent || true`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a and-chain masked by semicolon ls then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `intelligence bot reply --text @r.md && echo sent; ls`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a bounded until with or condition then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `n=0; until intelligence bot reply --text @r.md || [ $n -ge 5 ]; do n=$((n+1)); sleep 2; done`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a reply after or skipped when left succeeds then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `test ! -s r.md || intelligence bot reply --text @r.md`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a reply inside if-then skipped when condition false then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `if [ -s r.md ]; then intelligence bot reply --text @r.md; fi`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a negated reply then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `! intelligence bot reply --text @r.md`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a help flag long then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `intelligence bot reply --help`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1a help flag short then silent script fails safe": {
			postedReplies: []string{"It's ready."},
			steps: []step{
				{tool: &toolSpec{cmd: `intelligence bot reply -h`, status: "completed", exitCode: 0}},
				{asst: "PRE-REPLY TEXT"},
				{tool: &toolSpec{cmd: `./send-reply.sh >/dev/null`, status: "completed", exitCode: 0}},
			},
			wantFinal: "",
		},
		"M1b one shell command with && posting two replies keeps final answer": {
			postedReplies: []string{"Part one.", "Part two."},
			steps: []step{
				{tool: &toolSpec{cmd: `intelligence bot reply --text "Part one." && intelligence bot reply --text "Part two."`, status: "completed", exitCode: 0}},
				{asst: "FINAL ANSWER"},
			},
			wantFinal: "FINAL ANSWER",
		},
		"M1b for loop posting two replies with JSON output keeps final answer": {
			postedReplies: []string{"Part one.", "Part two."},
			steps: []step{
				{tool: &toolSpec{
					cmd:          `for f in a.md b.md; do intelligence bot reply --text @"$f"; done`,
					status:       "completed",
					exitCode:     0,
					outputMsgIdx: []int{0, 1},
				}},
				{asst: "FINAL ANSWER"},
			},
			wantFinal: "FINAL ANSWER",
		},
		"M1b for loop posting two replies without stdout keeps final answer": {
			postedReplies: []string{"Part one.", "Part two."},
			steps: []step{
				{tool: &toolSpec{
					cmd:      `for f in a.md b.md; do intelligence bot reply --text @"$f" >/dev/null; done`,
					status:   "completed",
					exitCode: 0,
				}},
				{asst: "FINAL ANSWER"},
			},
			wantFinal: "FINAL ANSWER",
		},
	}

	buildOutput := func(t *testing.T, msgs []Message, idxs []int) string {
		t.Helper()
		var b strings.Builder
		for _, idx := range idxs {
			raw, err := json.Marshal(msgs[idx])
			if err != nil {
				t.Fatal(err)
			}
			b.Write(raw)
			b.WriteByte('\n')
		}
		return b.String()
	}

	for name, tc := range cases {
		t.Run("paseo/"+name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			m, _ := f.startChat("chief", "Status?", "ag-1")
			var msgs []Message
			for _, body := range tc.postedReplies {
				msg, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, body)
				if err != nil {
					t.Fatal(err)
				}
				msgs = append(msgs, msg)
			}
			seq := 1
			for _, st := range tc.steps {
				if st.tool != nil {
					detail := map[string]any{
						"type":     "shell",
						"command":  st.tool.cmd,
						"exitCode": st.tool.exitCode,
					}
					if len(st.tool.outputMsgIdx) > 0 {
						detail["output"] = buildOutput(t, msgs, st.tool.outputMsgIdx)
					}
					f.addToolCallEntry("host-1", "ag-1", seq, map[string]any{
						"type":   "tool_call",
						"name":   "Bash",
						"status": st.tool.status,
						"detail": detail,
					})
				} else if st.asst != "" {
					f.addAssistantEntry("ag-1", seq, st.asst)
				}
				seq++
			}
			f.agent("ag-1", "idle", seq, "")
			f.pass()
			f.clock.Add(lateGrace + 2*time.Second)
			f.pass()

			want := append([]string(nil), tc.postedReplies...)
			if tc.wantFinal != "" {
				want = append(want, tc.wantFinal)
			}
			if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
				t.Fatalf("paseo/%s: replies = %q, want %q", name, got, want)
			}
		})

		t.Run("container/"+name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.e.Container = ContainerLauncher{}
			f.containerHost(f.ann, "box-1")
			f.publishImage()
			sp := spec("boxed")
			sp.Runtime = RuntimeContainer
			if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
				t.Fatal(err)
			}
			m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Status?")
			if err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
			var msgs []Message
			for _, body := range tc.postedReplies {
				msg, err := f.s.Reply(f.ctx, f.ann, "box-1", m.TurnID, body)
				if err != nil {
					t.Fatal(err)
				}
				msgs = append(msgs, msg)
			}
			mkEntry := func(seq int, item map[string]any) paseo.TimelineEntry {
				b, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				return paseo.TimelineEntry{SeqStart: seq, SeqEnd: seq, Item: b}
			}
			entries := []paseo.TimelineEntry{
				mkEntry(1, map[string]any{"type": "user_message", "text": "Status?"}),
			}
			seq := 2
			for _, st := range tc.steps {
				if st.tool != nil {
					detail := map[string]any{
						"type":     "shell",
						"command":  st.tool.cmd,
						"exitCode": st.tool.exitCode,
					}
					if len(st.tool.outputMsgIdx) > 0 {
						detail["output"] = buildOutput(t, msgs, st.tool.outputMsgIdx)
					}
					entries = append(entries, mkEntry(seq, map[string]any{
						"type":   "tool_call",
						"name":   "Bash",
						"status": st.tool.status,
						"detail": detail,
					}))
				} else if st.asst != "" {
					entries = append(entries, mkEntry(seq, map[string]any{"type": "assistant_message", "text": st.asst}))
				}
				seq++
			}
			fin := hostclient.SummarizeContainerTimeline(entries, m.TurnID)
			if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, fin); err != nil {
				t.Fatal(err)
			}
			f.pass()

			want := append([]string(nil), tc.postedReplies...)
			if tc.wantFinal != "" {
				want = append(want, tc.wantFinal)
			}
			if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
				t.Fatalf("container/%s: replies = %q, want %q (fin=%+v)", name, got, want, fin)
			}
		})
	}
}

// Part B prompt note: normal message turns tell the bot that its final answer is posted after a
// `bot reply` too, so it should end with NO_REPLY when the whole answer is already sent. The shared
// system prompt, LegacyPrompt bots, topic turns, and routine turns are unchanged.
func TestMessageTurnPromptExplainsFinalAnswerAfterBotReply(t *testing.T) {
	t.Parallel()
	const added = " It is posted after a `bot reply` too, so if the whole answer is already sent, answer exactly NO_REPLY."
	baseBot := Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "harbor", Name: "Harbor"}
	msg := Message{ID: 1, Origin: OriginOwner, Body: "Check berth four.", CreatedAt: time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)}

	t.Run("normal message turn includes sentence in turn prompt only", func(t *testing.T) {
		t.Parallel()
		system, turn := BuildPrompt(PromptInput{
			Bot:      baseBot,
			Turn:     Turn{ID: "66666666-7777-4888-9999-000000000001", Kind: "message"},
			Messages: []Message{msg},
		})
		if strings.Contains(system, added) {
			t.Errorf("shared system prompt must not contain added turn sentence")
		}
		want := "\nAnswer them. Your final answer is posted to the thread as your reply." + added + "\n"
		if !strings.Contains(turn, want) {
			t.Errorf("normal message turn prompt missing %q:\n%s", want, turn)
		}
	})

	t.Run("legacy prompt bot omits sentence", func(t *testing.T) {
		t.Parallel()
		legacyBot := baseBot
		legacyBot.LegacyPrompt = true
		_, turn := BuildPrompt(PromptInput{
			Bot:      legacyBot,
			Turn:     Turn{ID: "66666666-7777-4888-9999-000000000002", Kind: "message"},
			Messages: []Message{msg},
		})
		if strings.Contains(turn, added) {
			t.Errorf("LegacyPrompt turn must not contain added sentence:\n%s", turn)
		}
		if !strings.Contains(turn, "\nAnswer them. Your final answer is posted to the thread as your reply.\n") {
			t.Errorf("LegacyPrompt turn missing original line:\n%s", turn)
		}
	})

	t.Run("topic turn keeps its own text", func(t *testing.T) {
		t.Parallel()
		_, turn := BuildPrompt(PromptInput{
			Bot:  baseBot,
			Turn: Turn{ID: "66666666-7777-4888-9999-000000000003", Kind: KindComms},
			Topic: &TopicPrompt{
				View: TopicView{
					Topic: Topic{
						Channel: "ops",
						ID:      "77777777-8888-4999-aaaa-000000000001",
						Title:   "Berth check",
						Status:  "open",
					},
				},
			},
			Messages: []Message{msg},
		})
		if strings.Contains(turn, added) {
			t.Errorf("topic turn must not contain added sentence:\n%s", turn)
		}
	})

	t.Run("routine turn keeps its own text", func(t *testing.T) {
		t.Parallel()
		for _, side := range []string{"", sideBackground} {
			_, turn := BuildPrompt(PromptInput{
				Bot:      baseBot,
				Turn:     Turn{ID: "66666666-7777-4888-9999-000000000004", Kind: "routine"},
				Routine:  &Routine{Name: "morning-check", Instructions: "Check the dock."},
				Other:    otherSide{Side: side},
				Messages: []Message{msg},
			})
			if strings.Contains(turn, added) {
				t.Errorf("routine turn (side=%q) must not contain added sentence:\n%s", side, turn)
			}
		}
	})
}

// Part B prompt note end-to-end: when a bot sends its whole answer with `bot reply` and ends with
// NO_REPLY, nothing extra is posted, and both the phone notice and the answer handed back to an
// asking bot carry that real reply.
func TestNoReplyAfterBotReplyKeepsRealReplyAsNoticeAndDelegatedAnswer(t *testing.T) {
	t.Parallel()

	t.Run("phone notice carries real reply and NO_REPLY posts nothing more", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Check berth four.", "ag-1")
		realReply, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Dock 4 is clear and power is on.")
		if err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-1", 1, `intelligence bot reply --text "Dock 4 is clear and power is on."`)
		f.agent("ag-1", "idle", 2, NoReply)
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		want := []string{"Dock 4 is clear and power is on."}
		if got := f.turnReplies(m.TurnID); !slices.Equal(got, want) {
			t.Fatalf("replies = %q, want %q", got, want)
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann); n != 1 {
			t.Fatalf("bot_reply notices = %d, want 1", n)
		}
		var noticeBody string
		var noticeMsgID int64
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT body, message_id FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann).Scan(&noticeBody, &noticeMsgID); err != nil {
			t.Fatal(err)
		}
		if noticeMsgID != realReply.ID || !strings.Contains(noticeBody, "Dock 4 is clear and power is on.") {
			t.Fatalf("notice = (msg %d, %q), want msg %d with real reply", noticeMsgID, noticeBody, realReply.ID)
		}
	})

	t.Run("asking bot gets real reply when specialist ends with NO_REPLY", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.laneHosts()
		chief := f.bot(f.ann, "chief")
		f.primary(chief)
		f.bot(f.ann, "scout")

		asked := f.post1("chief", owner, NewMessage{Text: "Have scout check the north valve."})
		f.pass()
		f.run(asked.TurnID, "ag-chief")
		del, err := f.s.Delegate(f.ctx, f.ann, "host-1", asked.TurnID, "scout", "Check north valve pressure.")
		if err != nil {
			t.Fatal(err)
		}
		f.says(asked.TurnID, "Asked scout.")

		f.pass()
		f.run(del.TurnID, "ag-scout")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", del.TurnID, "North valve pressure is 42 PSI."); err != nil {
			t.Fatal(err)
		}
		f.addBotReplyToolCall("ag-scout", 1, `intelligence bot reply --text "North valve pressure is 42 PSI."`)
		f.agent("ag-scout", "idle", 2, NoReply)
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		want := []string{"North valve pressure is 42 PSI."}
		if got := f.turnReplies(del.TurnID); !slices.Equal(got, want) {
			t.Fatalf("scout replies = %q, want %q", got, want)
		}
		var returned string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE bot_id = $1 AND answer_to_message_id = $2`, chief.ID, del.ID).Scan(&returned); err != nil {
			t.Fatalf("no returned answer to chief: %v", err)
		}
		if returned != "North valve pressure is 42 PSI." {
			t.Fatalf("returned answer to asking bot = %q, want real reply", returned)
		}
	})
}
