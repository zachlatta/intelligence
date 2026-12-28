package bot

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A plain reply that asks for what is settled (ask_reply.go). Every name, text and time here is invented.

// chatted is alpha-bot's running turn that answers the owner, and its agent.
func (f *askFixture) chatted() string {
	f.t.Helper()
	m, _ := f.startChat("alpha-bot", "How is it going?", "agent-1")
	f.agent("agent-1", "running", 0, "")
	return m.TurnID
}

func (f *askFixture) reply(turn, text string) error {
	_, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, text)
	return err
}

func (f *askFixture) wantSaid(when, turn string, want ...string) {
	f.t.Helper()
	if got := f.said(turn); !slices.Equal(got, append([]string{}, want...)) {
		f.t.Errorf("%s: the owner sees %q, want %q", when, got, want)
	}
}

// kept is what is on record of replies: "path rule verdict", with no words of theirs.
func (f *askFixture) kept(want ...string) {
	f.t.Helper()
	got := f.one(`SELECT coalesce(string_agg(path || ' ' || rule || ' ' || verdict, ', ' ORDER BY id), '') FROM bot_reply_asks`)
	f.t.Logf("trace: %s", f.one(`SELECT coalesce(string_agg(path || ': ' || target_kind || ' by ' || rule || ' => ' || verdict, ' ; ' ORDER BY id), '') FROM bot_reply_asks`))
	if got != strings.Join(want, ", ") {
		f.t.Errorf("on record is %q, want %q", got, strings.Join(want, ", "))
	}
}

func (f *askFixture) lands() { f.exec(`UPDATE repo_queue_settings SET mode = 'land'`) }

// Two permissions that were granted while the turn worked: its reply, with no card, is sent back once, and goes out without them.
func TestAReplyThatAsksForGrantedPermissionsIsSentBackOnce(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	other := f.one(`INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
		SELECT account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, 'claim-two', request_expires_at, created_at FROM agent_approval_tokens WHERE id = $1 RETURNING id::text`, f.permission)
	turn := f.chatted()
	f.approves(f.permission)
	f.approves(other)
	text := "All quiet.\n\n**Next for you** is to approve [run access](https://app.example.com/agent-tokens#token-" + f.permission + ") and [messages](https://app.example.com/agent-tokens#token-" + other + ") when you have a moment."
	err := f.reply(turn, text)
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), hostclient.ReplySentBack, "permission:"+f.permission, "permission:"+other, "the owner approved it", "The next one is posted as it is")
	f.wantSaid("sent back", turn)
	if err := f.reply(turn, "All quiet."); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.wantSaid("the second", turn, "All quiet.")
	f.kept("reply link sent_back", "reply link sent_back")
}

// The merge queue is set to land already. A bot that asks all the same is let through, and that is on record without a word of it.
func TestAReplyIsNeverSentBackTwice(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.chatted()
	f.lands()
	text := "The queue has an emergency stop. Please set `/queue` going: activate it, so that changes land. Purple walrus."
	wantStatus(t, f.reply(turn, text), 422)
	if err := f.reply(turn, text); err != nil {
		t.Fatal(err)
	}
	if err := f.reply(turn, "And another: approve it on `/queue`, so that it lands."); err != nil {
		t.Errorf("another reply of the turn: %v", err)
	}
	f.end(turn, nil)
	f.wantSaid("in the end", turn, text, "And another: approve it on `/queue`, so that it lands.")
	f.kept("reply queue sent_back", "reply queue missed", "reply queue missed")
	if n := f.count(`SELECT count(*) FROM bot_reply_asks a WHERE to_jsonb(a)::text ILIKE '%walrus%' OR to_jsonb(a)::text ILIKE '%activate%'`); n != 0 {
		t.Error("the words of a reply are on record")
	}
	if n := f.count(`SELECT count(*) FROM bot_reply_asks WHERE verdict = 'missed' AND message_id IS NULL`); n != 0 {
		t.Error("a miss does not say which message it was")
	}
}

// Sent back and not sent again, it is posted once: as the turn ends, however it does, or after a while.
func TestAReplyThatWasSentBackIsNeverLost(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(f *askFixture, turn string){
		"done": func(f *askFixture, turn string) { f.end(turn, nil) },
		"failed": func(f *askFixture, turn string) {
			if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "broke"); err != nil {
				f.t.Fatal(err)
			}
		},
		"canceled": func(f *askFixture, turn string) {
			if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "alpha-bot", turn); err != nil {
				f.t.Fatal(err)
			}
		},
		"working on": func(f *askFixture, turn string) { f.clock.Add(replyHeldFor + time.Second); f.pass() },
		"turned off": func(f *askFixture, turn string) { f.s.CheckAsks = false; f.end(turn, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGateFixture(t)
			turn := f.chatted()
			f.lands()
			text := "Please activate it on /queue so that it lands."
			wantStatus(t, f.reply(turn, text), 422)
			end(f, turn)
			f.pass()
			f.wantSaid(name, turn, text)
			f.kept("reply queue sent_back", "held queue missed")
		})
	}
}

// What needs an answer, what only reports, and what has to reach the owner now goes out as it is.
func TestRepliesThatGoOutUntouched(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		text func(f *askFixture) string
		do   string
		kept []string
	}{
		"a new ask":                {func(f *askFixture) string { return "Please approve " + link("workflow-proposals", f.proposal) + "." }, "", []string{"reply wording looks_like_an_ask"}},
		"a question of no request": {func(*askFixture) string { return "Should I book the boat for $20?" }, "", []string{"reply wording looks_like_an_ask"}},
		"a status report": {func(f *askFixture) string {
			return "You approved " + link("agent-tokens", f.permission) + " at noon, and it works.\n\nNothing needs your approval: " + link("agent-tokens", f.permission) + " is done."
		}, "approve", nil},
		"a new question about a settled run": {func(f *askFixture) string {
			return "Should I run it again? " + link("workflow-runs", f.run) + " failed after your sign-off."
		}, "approve", []string{"reply wording looks_like_an_ask"}},
		"a stopped release to clear": {func(*askFixture) string {
			return "Only one thing needs you: clear the stopped release on /queue, so that changes land."
		}, "land", []string{"reply wording looks_like_an_ask"}},
		"a queue that is stopped": {func(*askFixture) string {
			return "Please turn on /queue so that changes land."
		}, "stopped", []string{"reply queue unread"}},
		"a sign-off yet to come": {func(f *askFixture) string {
			return "It will need your sign-off again after its rebase: " + link("workflow-runs", f.run) + "."
		}, "signed", []string{"reply wording looks_like_an_ask"}},
		"another sentence's": {func(f *askFixture) string {
			return "The other is done: " + link("agent-tokens", f.permission) + ". Please approve " + link("workflow-proposals", f.proposal) + "."
		}, "approve", []string{"reply wording looks_like_an_ask"}},
		"a quote": {func(f *askFixture) string {
			return "You wrote:\n\n> Please approve " + link("agent-tokens", f.permission) + "\n\nThat is done."
		}, "approve", nil},
		"an emergency": {func(f *askFixture) string {
			return "A pipe burst in the hall. Shut the water off now. Please approve " + link("agent-tokens", f.permission) + "."
		}, "approve", []string{"reply link missed"}},
		"with an urgent notice": {func(f *askFixture) string {
			return "The hall. Please approve " + link("agent-tokens", f.permission) + "."
		}, "urgent", []string{"reply link missed"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGateFixture(t)
			turn := f.chatted()
			if c.do != "" {
				f.approves(f.permission)
			}
			switch c.do {
			case "land":
				f.lands()
			case "stopped":
				f.exec(`UPDATE repo_queue_settings SET mode = 'land', stopped = true, stopped_at = now(), stopped_reason = 'a check failed'`)
			case "signed":
				f.exec(`INSERT INTO workflow_run_events (run_id, account_id, kind, at) SELECT id, account_id, 'signoff_approved', now() FROM workflow_runs`)
			case "urgent":
				f.exec(`UPDATE bot_turns SET urgent_notified = true WHERE id = $1`, turn)
			}
			text := c.text(f)
			if err := f.reply(turn, text); err != nil {
				t.Fatal(err)
			}
			f.wantSaid(name, turn, text)
			f.kept(c.kept...)
		})
	}
}

func TestOldPromptSettingDoesNotExemptReplies(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.chatted()
	f.exec(`UPDATE bots SET legacy_prompt = true`)
	f.approves(f.permission)
	wantStatus(t, f.reply(turn, "Please approve "+link("agent-tokens", f.permission)+"."), 422)
	f.wantSaid("sent back", turn)
	f.kept("reply link sent_back")
}

// What cannot be read, or not told apart, holds nothing up.
func TestAReplyWhoseTargetCannotBeReadGoesOut(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ do, undo, text string }{
		"the queue is away":  {`ALTER TABLE repo_queue_settings RENAME TO away`, `ALTER TABLE away RENAME TO repo_queue_settings`, "Please activate it on /queue so that it lands."},
		"tokens are away":    {`ALTER TABLE agent_approval_tokens RENAME TO away`, `ALTER TABLE away RENAME TO agent_approval_tokens`, "Please approve " + link("agent-tokens", "11111111-1111-4111-8111-111111111111") + "."},
		"one of two queues":  {`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) SELECT account_id, 'example.com/acme/gadget', 'land', 'land' FROM repo_queue_settings`, ``, "Please activate it on /queue so that it lands."},
		"no record of it is": {`ALTER TABLE bot_reply_asks RENAME TO away`, `ALTER TABLE away RENAME TO bot_reply_asks`, "Please activate it on /queue so that it lands."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGateFixture(t)
			turn := f.chatted()
			if !strings.HasPrefix(name, "no record") {
				f.lands()
			}
			f.exec(c.do)
			if err := f.reply(turn, c.text); err != nil {
				t.Fatalf("not posted: %v", err)
			}
			if c.undo != "" {
				f.exec(c.undo)
			}
			f.wantSaid(name, turn, c.text)
			if n := f.count(`SELECT count(*) FROM bot_reply_asks WHERE verdict = 'unread'`); (n == 1) == strings.HasPrefix(name, "no record") {
				t.Errorf("%d on record as unread", n)
			}
		})
	}
	// with the queue named, the right one of two is read
	f := newGateFixture(t)
	turn := f.chatted()
	f.lands()
	f.exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) SELECT account_id, 'example.com/acme/gadget', 'shadow', 'land' FROM repo_queue_settings`)
	if err := f.reply(turn, "Please activate acme/gadget on /queue so that it lands."); err != nil {
		t.Errorf("the one in shadow: %v", err)
	}
}

// A run or a request is also known by its first 8 characters or its exact title, when that fits exactly one.
func TestAReplyNamesARequestByItsIDOrTitle(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		text func(f *askFixture) string
		do   string
		back string // the rule it is sent back by
	}{
		"its first 8":  {func(f *askFixture) string { return "Please approve `" + f.permission[:8] + "`." }, "", ruleID},
		"its whole id": {func(f *askFixture) string { return "Please approve " + f.permission + "." }, "", ruleID},
		"in a list": {func(f *askFixture) string {
			return "**Please approve these two:**\n\n- " + f.proposal[:8] + "\n- " + f.permission[:8]
		}, "", ruleID},
		"9 of its characters": {func(f *askFixture) string {
			return "Please approve " + strings.ReplaceAll(f.permission, "-", "")[:9] + "."
		}, "", ""},
		"its first 7": {func(f *askFixture) string { return "Please approve " + f.permission[:7] + "." }, "", ""},
		"a prefix of two": {func(f *askFixture) string { return "Please approve " + f.permission[:8] + "." },
			`UPDATE workflow_proposals SET id = (left($1, 8) || right(id::text, 28))::uuid`, ""},
		"its title":         {func(*askFixture) string { return "Please sign off **Deploy release**, and we are done." }, "signed", ruleTitle},
		"a proposal's":      {func(*askFixture) string { return "Please approve “Ship docs update”." }, "rejected", ruleTitle},
		"part of a word":    {func(*askFixture) string { return "Please sign off Deploy releases." }, "signed", ""},
		"a title of two":    {func(*askFixture) string { return "Please sign off Deploy release." }, "twice", ""},
		"inside another":    {func(*askFixture) string { return "Please sign off Deploy release notes today." }, "longer", ""},
		"a title in a note": {func(*askFixture) string { return "Deploy release went out after your sign-off." }, "signed", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGateFixture(t)
			turn := f.chatted()
			f.approves(f.permission)
			const signed = `INSERT INTO workflow_run_events (run_id, account_id, kind, at) SELECT id, account_id, 'signoff_approved', now() FROM workflow_runs`
			const again = `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at) SELECT account_id, workflow_id, version, host, `
			switch c.do {
			case "":
			case "signed":
				f.exec(signed)
			case "rejected":
				f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = now()`)
			case "twice":
				f.exec(again + `title, input, step, status, created_at, updated_at FROM workflow_runs`)
				f.exec(signed)
			case "longer":
				f.exec(signed)
				f.exec(again + `'Deploy release notes', input, step, status, created_at, updated_at FROM workflow_runs`)
			default:
				f.exec(c.do, f.permission)
			}
			err := f.reply(turn, c.text(f))
			if c.back == "" {
				if err != nil {
					t.Errorf("sent back: %v", err)
				}
				return
			}
			wantStatus(t, err, 422)
			f.kept("reply " + c.back + " sent_back")
		})
	}
}

// A final text that does not go through the command is sent back once too: its agent is asked to write it again, and only the second is posted.
func TestAFinalTextThatAsksForWhatIsSettledIsWrittenAgain(t *testing.T) {
	t.Parallel()
	const first, better = "All quiet. Please activate it on /queue so that it lands.", "All quiet. The queue lands already."
	for name, c := range map[string]struct {
		then func(f *askFixture, turn, command string)
		want string
		kept []string
	}{
		"better": {func(f *askFixture, _, command string) {
			f.finish(command, hostclient.CommandSucceeded, nil, "")
			f.entry("agent-1", 5, f.clock.Now(), map[string]any{"type": "user_message", "text": "again", "clientMessageId": command})
			f.clock.Add(steerGrace)
			f.agent("agent-1", "idle", 6, better)
		}, better, []string{"final queue sent_back"}},
		"the same": {func(f *askFixture, _, command string) {
			f.finish(command, hostclient.CommandSucceeded, nil, "")
			f.entry("agent-1", 5, f.clock.Now(), map[string]any{"type": "user_message", "text": "again", "clientMessageId": command})
			f.clock.Add(steerGrace)
			f.agent("agent-1", "idle", 6, first)
		}, first, []string{"final queue sent_back", "final queue missed"}},
		"with a reply": {func(f *askFixture, turn, command string) {
			f.finish(command, hostclient.CommandSucceeded, nil, "")
			f.entry("agent-1", 5, f.clock.Now(), map[string]any{"type": "user_message", "text": "again", "clientMessageId": command})
			if err := f.reply(turn, better); err != nil {
				f.t.Fatal(err)
			}
			f.clock.Add(steerGrace)
			f.agent("agent-1", "idle", 0, "")
		}, better, []string{"final queue sent_back"}},
		"nothing": {func(f *askFixture, _, command string) {
			f.finish(command, hostclient.CommandSucceeded, nil, "")
			f.entry("agent-1", 5, f.clock.Now(), map[string]any{"type": "user_message", "text": "again", "clientMessageId": command})
			f.clock.Add(steerGrace)
			f.agent("agent-1", "idle", 0, "")
		}, first, []string{"final queue sent_back", "held queue missed"}},
		"an error": {func(f *askFixture, _, command string) {
			f.finish(command, hostclient.CommandSucceeded, nil, "")
			f.entry("agent-1", 5, f.clock.Now(), map[string]any{"type": "user_message", "text": "again", "clientMessageId": command})
			f.clock.Add(steerGrace)
			f.agent("agent-1", "error", 6, "API Error: 500 Internal Server Error")
		}, first, []string{"final queue sent_back", "held queue missed"}},
		"an error, and idle": {func(f *askFixture, _, command string) {
			f.finish(command, hostclient.CommandSucceeded, nil, "")
			f.entry("agent-1", 5, f.clock.Now(), map[string]any{"type": "user_message", "text": "again", "clientMessageId": command})
			f.clock.Add(steerGrace)
			f.agent("agent-1", "idle", 6, "API Error: 500 Internal Server Error")
		}, first, []string{"final queue sent_back", "held queue missed"}},
		"it never heard": {func(f *askFixture, _, command string) {
			f.finish(command, hostclient.CommandFailed, nil, "no such agent")
			f.agent("agent-1", "idle", 0, "")
		}, first, []string{"final queue sent_back", "held queue missed"}},
		"too late": {func(f *askFixture, _, command string) {
			f.finish(command, hostclient.CommandSucceeded, nil, "")
			f.entry("agent-1", 5, f.clock.Now(), map[string]any{"type": "user_message", "text": "again", "clientMessageId": command})
			f.agent("agent-1", "running", 0, "")
			f.clock.Add(replyHeldFor + time.Second)
			f.pass()
			f.agent("agent-1", "idle", 6, better)
		}, first, []string{"final queue sent_back", "held queue missed"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGateFixture(t)
			turn := f.chatted()
			f.lands()
			f.agent("agent-1", "idle", 1, first)
			for range 3 {
				f.pass()
				f.clock.Add(time.Second)
			}
			texts, commands := f.steers("agent-1")
			if len(texts) != 1 {
				t.Fatalf("its agent was told %q, want one message", texts)
			}
			has(t, "what it was told", texts[0], "not posted yet", "queue:"+queueRepo, "is set to land", "whole final answer again")
			f.wantSaid("meanwhile", turn)
			c.then(f, turn, commands[0])
			for range 5 {
				f.pass()
				f.clock.Add(steerGrace)
			}
			f.wantSaid("in the end", turn, c.want)
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND status = 'succeeded'`, turn); n != 1 {
				t.Error("the turn did not succeed")
			}
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id = $1`, turn); n != 0 {
				t.Error("the turn is tried again")
			}
			if texts, _ := f.steers("agent-1"); len(texts) != 1 {
				t.Errorf("sent back %d times", len(texts))
			}
			f.kept(c.kept...)
		})
	}
}

// A turn that ended itself, or replied already, posts what it says last as it is, and a container's does: on record.
func TestAFinalTextThatCannotBeSentBackGoesOut(t *testing.T) {
	t.Parallel()
	const text = "Please activate it on /queue so that it lands."
	f := newGateFixture(t)
	turn := f.chatted()
	f.lands()
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", turn, ""); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, text)
	for range 4 {
		f.pass()
		f.clock.Add(time.Minute)
	}
	f.wantSaid("done", turn, text)
	f.kept("final queue missed")

	f = newGateFixture(t)
	f.lands()
	turn = f.chatted()
	f.exec(`UPDATE bot_turns SET runtime = 'container' WHERE id = $1`, turn)
	if _, err := f.s.FinishContainer(f.ctx, f.ann, "host-1", turn, hostclient.BotContainerFinish{Answer: text}); err != nil {
		t.Fatal(err)
	}
	f.wantSaid("a container's", turn, text)
	f.kept("final queue missed")
}

// Too long as well, it is sent back once for both.
func TestALongReplyThatAsksIsSentBackOnceForBoth(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	f.s.ReplyWords = ReplyWords
	turn := f.chatted()
	f.lands()
	text := "Please activate it on /queue so that it lands. " + words(ReplyWords)
	err := f.reply(turn, text)
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), "words at once", "needs no answer any more")
	if err := f.reply(turn, text); err != nil {
		t.Fatal(err)
	}
	f.wantSaid("the second", turn, text)
	f.kept("reply queue sent_back", "reply queue missed")
}

// An ack, and a reply that promises to come back, are never held up; one between bots is not the owner's.
func TestAcksAndPromisesGoOut(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.chatted()
	f.lands()
	const text = "Please activate it on /queue so that it lands."
	if _, err := f.s.AckReply(f.ctx, f.ann, "host-1", turn, text); err != nil {
		t.Fatal(err)
	}
	f.replyLater(turn, "2h")
	f.wantSaid("both", turn, text, f.said(turn)[1])
	other := f.background("beta-bot")
	if err := f.reply(other, text); err != nil {
		t.Fatal(err)
	}
	f.kept("reply queue missed")
}

// With the checks off nothing is sent back, read or kept.
func TestPlainRepliesWithTheChecksOff(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	f.s.CheckAsks = false
	turn := f.chatted()
	f.lands()
	const text = "Please activate it on /queue so that it lands."
	if err := f.reply(turn, text); err != nil {
		t.Fatal(err)
	}
	f.end(turn, nil)
	turn = f.chatted()
	f.agent("agent-1", "idle", 1, text)
	for range 3 {
		f.pass()
		f.clock.Add(time.Second)
	}
	f.wantSaid("a final text", turn, text)
	f.kept()
}

func TestUrgentWords(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"Emergency: the guest is locked out.": true, "This is an emergency.": true, "A pipe burst.": true, "The house is flooding": true,
		"The queue has an emergency stop.": false, "All quiet.": false,
	} {
		if got := urgentRe.MatchString(text); got != want {
			t.Errorf("%q = %v", text, got)
		}
	}
}

func TestDecisions(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]int{
		"Please approve it.":                                             1,
		"Approve here: x":                                                1,
		"It needs your approval.":                                        1,
		"It is waiting for you.":                                         1,
		"Say \"yes\" and I start.":                                       1,
		"If the boat hasn't left, approve it.":                           1,
		"**Needs you:**\n\n- one\n- two\n\nAll else runs":                3,
		"Approve it here:\nhttps://app.example.com/x\nThen rest.":        2,
		"Tap **Approve** on the card.":                                   1,
		"My session lets me approve, deny, answer and launch.":           0,
		"**Your decision needed: 2 pending** (as before):\n- one\n- two": 3,
		"It is off your Needs you list now.":                             0,
		"\"Needs you\" is empty.":                                        0,
		"It waits for your other run.":                                   0,
		"Please confirm that it is saved.":                               0,
		"All went well. Please approve it. More later.":                  1,
		"Press Undo on it.":                                              0,
		"Please approve that it is relaunched: retry it.":                0,
		"- It tells you what needs you.\n- It said no.":                  1,
		"You approved it.":                                               0,
		"Nothing needs you.":                                             0,
		"It no longer needs your approval.":                              0,
		"You don't need to approve it.":                                  0,
		"Don't approve it yet.":                                          0,
		"I went on without waiting for you.":                             0,
		"> Please approve it.":                                           0,
		"```\nPlease approve it.\n```":                                   0,
		"The approval went through.":                                     0,
		"It landed after your sign-off.":                                 0,
		"I approve what fits, and tell you of it":                        0,
	} {
		if got := decisions(text); len(got) != want {
			t.Errorf("%q asks in %d sentences, want %d: %q", text, len(got), want, got)
		}
	}
}
