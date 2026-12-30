package bot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/redact"
)

// madeUpPair has the shape of a T3 pairing code, and pairs with nothing.
const madeUpPair = "QX7ZQX7ZQX7Z"

// pairLinks are made-up links of each form, and safeLinks ones that must stay as they are.
var (
	pairLinks = []string{
		"https://box.example.com:3773/pair#token=" + madeUpPair,
		"https://box.example.com/pair?a=1&token=" + madeUpPair + "&b=2",
		"t3code://pair?token=" + madeUpPair + "&label=desk",
		"t3code://pair?pairingUrl=https%3A%2F%2Fbox.example.com%2Fpair%23token%3D" + madeUpPair + "&label=desk",
	}
	safeLinks = "https://example.com/docs?token=kept#top and https://app.example.com/workflow-proposals/00000000-0000-4000-8000-000000000001"
	withPairs = "Pair: " + strings.Join(pairLinks, " or ") + " but see " + safeLinks
	asStored  = strings.ReplaceAll(withPairs, madeUpPair, redact.Marker)
)

// noPairIn fails for each table that holds the made-up token anywhere, but for those left out.
func (f *engineFixture) noPairIn(when string, but ...string) {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT relname::text FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r' ORDER BY 1`)
	if err != nil {
		f.t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || !slices.Contains(tables, "bot_messages") || !slices.Contains(tables, "comms_messages") {
		f.t.Fatalf("tables %v, %v", tables, err)
	}
	for _, table := range tables {
		if slices.Contains(but, table) {
			continue
		}
		if n := f.count(`SELECT count(*) FROM `+pgx.Identifier{table}.Sanitize()+` t WHERE strpos(t::text, $1) > 0`, madeUpPair); n != 0 {
			f.t.Errorf("%s: %d rows of %s hold the token", when, n, table)
		}
	}
}

func (f *engineFixture) body(id int64) string {
	f.t.Helper()
	var s string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE id = $1`, id).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *engineFixture) wantStored(what, got string) {
	f.t.Helper()
	if got != asStored {
		f.t.Errorf("%s = %q\nwant %q", what, got, asStored)
	}
}

// What the owner writes is kept, given back and sent to the bot without the token.
func TestAnOwnersMessageIsKeptWithoutPairingTokens(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	post := NewMessage{Text: withPairs, ClientID: "try-1"}
	m, _, err := f.s.Post(f.ctx, f.ann, owner, "chief", post)
	if err != nil {
		t.Fatal(err)
	}
	f.wantStored("the answer to the sender", m.Body)
	f.wantStored("the stored message", f.body(m.ID))
	if again, created, err := f.s.Post(f.ctx, f.ann, owner, "chief", post); err != nil || created || again.ID != m.ID {
		t.Errorf("sent again: %d created %v, %v", again.ID, created, err)
	}
	// one stored before tokens were hidden is still the same message when its client tries again
	f.exec(`UPDATE bot_messages SET body = $2 WHERE id = $1`, m.ID, withPairs)
	if again, created, err := f.s.Post(f.ctx, f.ann, owner, "chief", post); err != nil || created || again.ID != m.ID {
		t.Errorf("sent again, stored before: %d created %v, %v", again.ID, created, err)
	}
	if _, err := f.s.EditWaiting(f.ctx, f.ann, owner, "chief", m.ID, withPairs, "Also: "+withPairs); err != nil {
		t.Fatal(err)
	}
	if got := f.body(m.ID); got != "Also: "+asStored {
		t.Errorf("edited = %q", got)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 1 || !strings.Contains(startArgs(t, starts[0]).Prompt, "https://box.example.com:3773/pair#token="+redact.Marker) {
		t.Errorf("the bot was not told of the link: %d starts", len(starts))
	}
	f.noPairIn("after the owner's message")
}

// A pairing link beside an ordinary one leaves that one as it is.
func TestALinkBesideAPairingLinkKeepsItsToken(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	const pair, docs = "[Pair](https://box.example.com:3773/pair#token=", "),[Docs](https://example.com/docs?token=kept)"
	m, _, err := f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{Text: pair + madeUpPair + docs})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := f.body(m.ID), pair+redact.Marker+docs; got != want {
		t.Errorf("stored %q\nwant   %q", got, want)
	}
}

// What is said of a channel, a goal and a post when each is made or ended is kept without tokens too.
func TestReasonsAndDescriptionsAreKeptWithoutPairingTokens(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	c, err := f.s.CreateChannel(f.ctx, f.ann, owner, "desk", "Desk", withPairs)
	if err != nil {
		t.Fatal(err)
	}
	f.wantStored("the channel's description", c.Description)
	f.noPairIn("after a channel was made")

	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Title: "Sort", Objective: "Sort the attic"})
	if err != nil {
		t.Fatal(err)
	}
	why := "Wait: " + pairLinks[3]
	if got, err := f.s.PauseGoal(f.ctx, f.ann, owner, b.ID, g.ID, why); err != nil || got.PauseReason != strings.ReplaceAll(why, madeUpPair, redact.Marker) {
		t.Errorf("pause: %q, %v", got.PauseReason, err)
	}
	f.noPairIn("after a goal was paused")
	if got, err := f.s.CancelGoal(f.ctx, f.ann, owner, b.ID, g.ID, why); err != nil || got.PauseReason != strings.ReplaceAll(why, madeUpPair, redact.Marker) {
		t.Errorf("cancel: %q, %v", got.PauseReason, err)
	}
	f.noPairIn("after a goal was canceled")

	f.ownerMain("chief", true)
	turn := f.working("chief")
	var post string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, urgency, created_at)
		VALUES ($1, $2, 'decision', 'waiting', 'Which day?', '', 'normal', now()) RETURNING id::text`, f.ann, b.ID).Scan(&post); err != nil {
		t.Fatal(err)
	}
	if err := f.s.WithdrawPostWithReason(f.ctx, f.ann, "host-1", turn, post, why); err != nil {
		t.Fatal(err)
	}
	f.noPairIn("after a post was withdrawn")
}

// Why a bot stopped a goal of the owner's goes to a post and to the phone as well: without the token in each.
func TestABotsReasonToStopAGoalIsToldWithoutPairingTokens(t *testing.T) {
	t.Parallel()
	const why = "t3code://pair?token=" + madeUpPair + "&label=desk"
	for what, stop := range map[string]func(f *engineFixture, turn, goal string) error{
		"Paused": func(f *engineFixture, turn, goal string) error {
			_, err := f.s.HostPauseGoal(f.ctx, f.ann, "host-1", turn, goal, "", why)
			return err
		},
		"Canceled": func(f *engineFixture, turn, goal string) error {
			_, err := f.s.HostCancelGoal(f.ctx, f.ann, "host-1", turn, goal, why)
			return err
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newEngineFixture(t)
			b := f.onBot("chief", "Chief")
			f.post1("chief", owner, NewMessage{Text: "/goal Sort the attic"})
			g := f.goal(b, f.count1(`SELECT id::text FROM bot_goals WHERE title = 'Sort the attic'`), GoalActive)
			f.pass()
			turn := f.queuedGoal(g)
			f.run(turn, "agent-goal")
			if err := stop(f, turn, g.ID); err != nil {
				t.Fatal(err)
			}
			f.noPairIn("after the bot stopped its goal")
			told := false
			for _, msg := range f.push.msgs {
				if strings.Contains(msg.Title+msg.Body, madeUpPair) {
					t.Errorf("pushed %q, %q", msg.Title, msg.Body)
				}
				told = told || strings.Contains(msg.Body, what+": Sort the attic") && strings.Contains(msg.Body, "t3code://pair?token="+redact.Marker+"&label=desk")
			}
			if !told {
				t.Errorf("the phone was not told why: %+v", f.push.msgs)
			}
		})
	}
}

// Why a request was closed or opened again, in each way a turn can say so, is kept without the token.
func TestARequestsReasonIsKeptWithoutPairingTokens(t *testing.T) {
	t.Parallel()
	const link = "Paired with t3code://pair?token="
	for _, c := range []struct {
		op            string
		old           bool
		state, column string
	}{
		{"done", false, "done", "why"},
		{"drop", false, "dropped", "why"},
		{"done", true, "done", "settled_why"},
		{"link", true, "done", "settled_why"},
		{"open", true, "open", "settled_why"},
	} {
		name := "carrier's " + c.op
		if c.old {
			name = "old request's " + c.op
		}
		t.Run(name, func(t *testing.T) {
			f := chief(t, true)
			in := RequestDecision{Op: c.op, Why: " " + link + madeUpPair + "&label=desk "}
			var turn string
			if c.old {
				turn, in.ID = f.reader(), f.oldRequest("chief", "Set up the desk").ID
			} else {
				m, _ := f.startChat("chief", "Set up the desk", "agent-c")
				turn, in.ID = m.TurnID, m.ID
			}
			switch c.op {
			case "link":
				in.Answer = f.wrote("chief", "", "bot", "turn:1", "It is set up.", false)
			case "open":
				in.Carrier = "chief"
			}
			f.settlesRequest(turn, in, false)
			f.noPairIn("after the decision")
			want := link + redact.Marker + "&label=desk"
			if got := f.str(`SELECT state || ': ' || `+c.column+` FROM bot_requests WHERE asked_message_id = $1`, in.ID); got != c.state+": "+want {
				t.Errorf("kept %q, want %q", got, c.state+": "+want)
			}
			if got := f.str(`SELECT why FROM bot_requests WHERE asked_message_id = $1`, in.ID); c.op != "open" && got != want {
				t.Errorf("why = %q, want %q", got, want)
			}
		})
	}
}

// Each way a bot's words get to its chat, none of which posts them twice for the token that was hidden.
func TestABotsRepliesAreKeptWithoutPairingTokens(t *testing.T) {
	t.Parallel()
	t.Run("ack, reply, and the same final text", func(t *testing.T) {
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Set it up", "agent-1")
		ack, err := f.s.AckReply(f.ctx, f.ann, "host-1", m.TurnID, "On it: "+pairLinks[0])
		if err != nil {
			t.Fatal(err)
		}
		if want := "On it: https://box.example.com:3773/pair#token=" + redact.Marker; ack.Body != want || f.body(ack.ID) != want {
			t.Errorf("ack = %q, stored %q", ack.Body, f.body(ack.ID))
		}
		r, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, withPairs)
		if err != nil {
			t.Fatal(err)
		}
		f.wantStored("the reply", r.Body)
		f.agent("agent-1", "idle", 1, withPairs)
		f.pass()
		f.clock.Add(15 * time.Second)
		f.pass()
		f.wantSaid("after the same final text", m.TurnID, ack.Body, asStored)
		f.noPairIn("after a reply", "transcript_entries") // this fixture writes that itself: fleet's tests cover it
	})
	t.Run("final text", func(t *testing.T) {
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Set it up"); err != nil {
			t.Fatal(err)
		}
		turn := f.runTurn("agent-1", 1, withPairs)
		f.pass()
		f.clock.Add(15 * time.Second)
		f.pass()
		f.wantSaid("final text", turn, asStored)
		f.noPairIn("after a final text", "transcript_entries")
	})
	t.Run("sent back for its length, then posted", func(t *testing.T) {
		f, turn := lengthFixture(t)
		long := withPairs + ". " + words(ReplyWords)
		f.refused(turn, long)
		f.noPairIn("while it is held")
		f.exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, turn) // the trigger posts it
		f.wantSaid("held reply", turn, asStored+". "+words(ReplyWords))
		f.noPairIn("after a held reply")
	})
	t.Run("container", func(t *testing.T) {
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Set it up", "agent-1")
		if _, err := f.s.FinishContainer(f.ctx, f.ann, "host-1", m.TurnID, hostclient.BotContainerFinish{Answer: withPairs}); err != nil {
			t.Fatal(err)
		}
		f.wantSaid("container answer", m.TurnID, asStored)
		f.noPairIn("after a container's answer")
	})
	t.Run("summary and error", func(t *testing.T) {
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Set it up", "agent-1")
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, withPairs); err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.noPairIn("after a failure")
	})
	t.Run("notice, delegation and goals", func(t *testing.T) {
		f := newEngineFixture(t)
		on := true
		chief, scout := f.bot(f.ann, "chief"), f.bot(f.ann, "scout")
		if _, err := f.s.Update(f.ctx, f.ann, owner, chief.ID, Patch{Primary: &on}); err != nil {
			t.Fatal(err)
		}
		m, _ := f.startChat("chief", "Set it up", "agent-1")
		if _, err := f.s.Notify(f.ctx, f.ann, "host-1", m.TurnID, Notice{Title: "Pair " + pairLinks[0], Body: withPairs, Reason: ReasonUrgent}); err != nil {
			t.Fatal(err)
		}
		for _, msg := range f.push.msgs {
			if strings.Contains(msg.Title+msg.Body, madeUpPair) {
				t.Errorf("pushed %q, %q", msg.Title, msg.Body)
			}
		}
		if _, err := f.s.DelegateWithOptions(f.ctx, f.ann, "host-1", m.TurnID, "scout", withPairs, DelegateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.DelegateWithOptions(f.ctx, f.ann, "host-1", m.TurnID, "scout", withPairs, DelegateOptions{AsGoal: true, Title: pairLinks[0], Criteria: withPairs}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.PostMessage(f.ctx, f.ann, owner, scout.ID, "", "/goal "+withPairs); err != nil {
			t.Fatal(err)
		}
		f.noPairIn("after a notice, a delegation and goals")
	})
}

// A topic of Channels keeps no token, in its title, its messages or what it decided, whoever writes there.
func TestChannelsAreKeptWithoutPairingTokens(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	p := f.asks("Pair "+pairLinks[0], withPairs)
	turn := f.working("alpha-bot")
	if _, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", turn, CommsPost{Topic: p.Topic.ID, Text: withPairs}); err != nil {
		t.Fatal(err)
	}
	asked := f.tells(f.working("beta-bot"), "Pair the desk "+pairLinks[2], "@owner "+withPairs)
	v := f.topic(p.Topic.ID)
	if v.Topic.Title != "Pair https://box.example.com:3773/pair#token="+redact.Marker || len(v.Messages) != 2 {
		t.Fatalf("topic %q with %d messages", v.Topic.Title, len(v.Messages))
	}
	for _, m := range v.Messages {
		f.wantStored("a message by "+m.Sender, m.Body)
	}
	if got := f.topic(asked.Topic.ID).Messages[0].Body; got != "@owner "+asStored {
		t.Errorf("question = %q", got)
	}
	if _, err := f.s.ResolveTopic(f.ctx, f.ann, p.Topic.ID, withPairs); err != nil {
		t.Fatal(err)
	}
	f.noPairIn("after posts in topics")
	// what the owner is shown to approve is what gets posted
	if err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
		payload, _ := json.Marshal(ProposedPost{Channel: "general", Topic: "Other " + pairLinks[1], Text: withPairs})
		raw, err := f.s.PreparePostTx(f.ctx, tx, f.ann, payload)
		if err != nil {
			return err
		}
		var snap PostSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			return err
		}
		f.wantStored("the proposed post", snap.Text)
		if strings.Contains(string(raw), madeUpPair) {
			t.Errorf("the proposal holds the token: %s", raw)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An approval card next to a pairing link stays as it is, and the link's token is not kept.
func TestApprovalCardsStayBesidePairingLinks(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	prop, _, _, tok := f.seedPendingTargets(f.ann)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Review pending items", "agent-1")
	card := func(name, id, field, url string) map[string]any {
		return map[string]any{"type": "tool_call", "name": "mcp__intelligence__" + name, "mcp": map[string]any{"server": "intelligence", "tool": name}, "status": "completed",
			"detail": map[string]any{"type": "unknown", "output": map[string]any{"output": map[string]any{"id": id, field: url}}}}
	}
	approval, token := "https://app.example.com/workflow-proposals/"+prop, "https://app.example.com/agent-tokens#token-"+tok
	f.addToolCallEntry("host-1", "agent-1", 1, card("show_proposal", prop, "approvalURL", approval))
	f.addToolCallEntry("host-1", "agent-1", 2, card("show_agent_token", tok, "agentTokenURL", token))
	r, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Approve "+approval+" and "+token+", then "+withPairs)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := f.body(r.ID), "Approve "+approval+" and "+token+", then "+asStored; got != want {
		t.Errorf("reply = %q\nwant %q", got, want)
	}
	got := f.messageInvocations(r.ID)
	if len(got) != 2 {
		t.Fatalf("%d cards, want 2", len(got))
	}
	cards := string(got[0].ToolResult) + string(got[1].ToolResult) // of one moment, so in either order
	for _, want := range []string{approval, token} {
		if !strings.Contains(cards, `"`+want+`"`) {
			t.Errorf("cards = %s, want %s in them", cards, want)
		}
	}
	f.noPairIn("after a reply with cards")
}

// Every statement that writes the words of a message hides tokens itself, so that a new caller cannot forget.
func TestEveryWriteOfAMessageHidesPairingTokens(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("../*/*.go")
	if err != nil {
		t.Fatal(err)
	}
	write := regexp.MustCompile("(?s)`[^`]*(?:INSERT INTO (?:bot_messages|comms_messages|bot_owner_posts|comms_topics)|UPDATE (?:bot_messages|comms_messages) SET body|UPDATE bot_owner_posts SET title|SET held_reply = \\$)[^`]*`[^`]{0,600}")
	n := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range write.FindAllString(string(src), -1) {
			n++
			args, _, _ := strings.Cut(m[strings.LastIndex(m, "`"):], "err != nil")
			if !strings.Contains(args, "hidePairing(") {
				t.Errorf("%s writes a message without hidePairing: %.120s", file, m)
			}
		}
	}
	if n < 18 {
		t.Errorf("found only %d writes", n)
	}
}
