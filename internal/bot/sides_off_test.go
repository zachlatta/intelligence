package bot

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Existing bots (and the column default) stay off until the owner turns the switch on,
// and a new bot explicitly created with OwnerMain=false stays off too.
func TestTheOwnerMainSwitchIsOffForEveryBot(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.botOff(f.ann, "helper")
	f.exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES ($1, 'older', 'Older', 'claude', 'm', 'claude', 'm')`, f.ann) // as the migration finds one
	for _, slug := range []string{"helper", "older"} {
		b, err := f.s.Get(f.ctx, f.ann, slug)
		if err != nil || b.OwnerMain || b.BackgroundThreadID != "" {
			t.Errorf("%s: %v %q (%v)", slug, b.OwnerMain, b.BackgroundThreadID, err)
		}
	}
	name := "Older one"
	if b, err := f.s.Update(f.ctx, f.ann, owner, "older", Patch{Name: &name}); err != nil || b.OwnerMain {
		t.Errorf("another change turned it on: %+v (%v)", b, err)
	}
	if n := f.count(`SELECT count(*) FROM bots WHERE owner_main`) + f.count(`SELECT count(*) FROM bot_threads WHERE is_background`); n != 0 {
		t.Errorf("%d bots or threads are on", n)
	}
	var def string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT column_default FROM information_schema.columns WHERE table_name = 'bots' AND column_name = 'owner_main'`).Scan(&def); err != nil || def != "false" {
		t.Errorf("default = %q (%v)", def, err)
	}
}

// With the switch off messages, routines, goals and turns are exactly as before it: all in the main chat, the
// oldest first, one at a time, in the main folder, on one session, with the prompts of before, and nothing new recorded.
func TestWithOwnerMainOffABotIsExactlyAsBefore(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()
	b := f.botOff(f.ann, "helper")
	f.maxTurns("helper", 1)
	agent := Token(f.token(f.ann, "input"), "")
	fresh := []string{"ackground thread", "--reason", "--pass-on", "only the owner and you", "side by side", "What your background work did"}
	first := f.post1("helper", agent, NewMessage{Text: "A report", Urgent: true})
	a := f.does(first.TurnID, "agent-1", "Thanks.")
	hasNot(t, "the prompt", asks(a.Prompt), fresh...)
	if first.ThreadID != b.DefaultThreadID || a.LaneID != "" {
		t.Errorf("thread %s, lane %q", first.ThreadID, a.LaneID)
	}

	// a routine and a goal's round queued first go before the owner's later message no more than they did
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "helper", RoutineSpec{Name: str("Sweep"), Instructions: str("Sweep."), Every: str("1h")})
	if err != nil {
		t.Fatal(err)
	}
	sweep, err := f.s.RunRoutine(f.ctx, f.ann, owner, "helper", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Second)
	plain := f.post1("helper", agent, NewMessage{Text: "Plain", ThreadID: f.thread("helper", "Shed")})
	f.clock.Add(time.Second)
	mine := f.post1("helper", owner, NewMessage{Text: "Mine"})
	urgent := f.post1("helper", agent, NewMessage{Text: "Urgent", Urgent: true})
	if mine.ThreadID != b.DefaultThreadID || urgent.TurnID != mine.TurnID {
		t.Error("the messages of the main chat are not one turn")
	}
	for _, next := range []string{plain.TurnID, mine.TurnID, sweep} { // chat first, the oldest first, one at a time
		f.pass()
		if n := f.count(`SELECT count(*) FROM bot_turns WHERE status = 'starting'`); n != 1 {
			t.Fatalf("%d turns start", n)
		}
		a := f.run(next, map[string]string{plain.TurnID: "agent-2", mine.TurnID: "agent-1", sweep: "agent-3"}[next])
		hasNot(t, "the prompt", asks(a.Prompt)+a.TurnPrompt, fresh...)
		if a.LaneID != "" {
			t.Errorf("lane %q", a.LaneID)
		}
		if next == mine.TurnID && a.ReuseAgentID != "agent-1" {
			t.Errorf("the chat goes on with %q", a.ReuseAgentID)
		}
		if next == mine.TurnID {
			if n := f.notify(next, Notice{Title: "Look", Reason: "asked"}); !n.Notified || n.PostID != "" {
				t.Errorf("notice = %+v", n)
			}
		}
		f.says(next, "Done.")
	}
	f.wantChat("main chat", b.DefaultThreadID, "user external_untrusted: A report", "bot bot: Thanks.", "user owner: Mine", "user external_untrusted: Urgent", "bot bot: Done.", "bot routine: Done.")
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "helper", CreateGoalInput{Objective: "Sort the shed"})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.chat(b.DefaultThreadID); !strings.HasPrefix(got[len(got)-1], "bot bot: Started goal") || g.ThreadID == b.DefaultThreadID {
		t.Errorf("the goal's note: %q", got[len(got)-1])
	}
	if n := f.unread(b.ID); n != 3 { // the answer to the owner, the routine's post, the goal's note
		t.Errorf("unread = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_owner_posts`) + f.count(`SELECT count(*) FROM bot_turns WHERE main_seen_id IS NOT NULL OR note_command_id IS NOT NULL OR reports`); n != 0 {
		t.Errorf("%d posts or turns of the other kind", n)
	}
}

// The statement README gives for turning every bot off with no server running loses nothing: what waited to be
// asked is in the main chat, and each bot is as before.
func TestTheRollbackStatementTurnsEveryBotOff(t *testing.T) {
	t.Parallel()
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	stmt := regexp.MustCompile(`(?s)Turn every bot off without a server.*?UPDATE bots[^;]*;`).FindString(string(readme))
	_, stmt, ok := strings.Cut(stmt, "```sql\n")
	if !ok {
		t.Fatal("README does not give the statement")
	}
	f := newEngineFixture(t)
	b := f.onBot("helper", "Helper")
	never := f.bot(f.ann, "never")
	agent := Token(f.token(f.ann, "input"), "")
	for _, title := range []string{"Sell it?", "Keep the [old] *one*?"} {
		w := f.post1("helper", agent, NewMessage{Text: "Work"}).TurnID
		f.pass()
		f.run(w, "agent-bg")
		f.notify(w, Notice{Title: title, Body: "For 40.", Reason: ReasonDecision})
		f.says(w, "Asked.")
	}
	before := f.count(`SELECT count(*) FROM bot_messages`)
	f.exec(stmt)
	if n := f.count(`SELECT count(*) FROM bots WHERE owner_main`); n != 0 {
		t.Fatalf("%d bots are on", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages`); n != before+1 {
		t.Errorf("%d messages, had %d", n, before)
	}
	f.wantChat("main chat", b.DefaultThreadID, "bot bot: **Sell it?**\n\nFor 40.", `bot bot: **Keep the \[old\] \*one\*?**`+"\n\nFor 40.")
	for _, x := range []Bot{b, never} {
		m := f.post1(x.Slug, agent, NewMessage{Text: "After"})
		if m.ThreadID != x.DefaultThreadID {
			t.Errorf("%s: an agent's message is not in the main chat", x.Slug)
		}
		if a := f.does(m.TurnID, "agent-"+x.Slug, "Yes."); a.LaneID != "" {
			t.Errorf("%s: lane %q", x.Slug, a.LaneID)
		}
	}
}
