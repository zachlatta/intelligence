package grimm

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func parsePostedSeq(t *testing.T, out string) int64 {
	t.Helper()
	var seq int64
	if _, err := fmt.Sscanf(out, "posted #%d", &seq); err != nil {
		t.Fatalf("unexpected post output %q: %v", out, err)
	}
	return seq
}

func TestBusReplyToAndThread(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	r.started(id, "hermes", "w2")

	// Root question from athena to grimm.
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "question", Text: "Use v1 or v2 schema?",
	})
	if err != nil {
		t.Fatal(err)
	}
	rootID := parsePostedSeq(t, out)

	// Unrelated post to make sure bus thread excludes it.
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{
		Verb: "bus-post", To: "all", Kind: "chat", Text: "Unrelated chatter.",
	})
	if err != nil {
		t.Fatal(err)
	}
	unrelatedID := parsePostedSeq(t, out)

	// Manager replies omitting --to: defaults to parent sender (athena).
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "bus-post", ReplyTo: rootID, Kind: "chat", Text: "Use v2 schema.",
	})
	if err != nil {
		t.Fatalf("manager reply without --to: %v", err)
	}
	reply1ID := parsePostedSeq(t, out)
	if !strings.Contains(out, "to athena") {
		t.Errorf("reply without --to went to %q, want athena", out)
	}

	// Verify reply_to column in Postgres.
	var storedReplyTo int64
	if err := r.s.DB.QueryRow(ctx, `SELECT coalesce(reply_to, 0) FROM grimm_messages WHERE id = $1`, reply1ID).Scan(&storedReplyTo); err != nil {
		t.Fatal(err)
	}
	if storedReplyTo != rootID {
		t.Errorf("reply_to = %d, want %d", storedReplyTo, rootID)
	}

	// Peer delivery text includes bare --reply <id> hint (never unquoted #, which starts a shell comment).
	c := r.take("send_message")
	if text, _ := c.Args["text"].(string); !strings.Contains(text, fmt.Sprintf("--reply %d ", reply1ID)) || strings.Contains(text, "--reply #") {
		t.Errorf("peer delivery hint = %q, want bare --reply %d without #", text, reply1ID)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// Nested reply: athena replies to reply1ID, and hermes also replies to rootID.
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", ReplyTo: reply1ID, Kind: "chat", Text: "Got it, using v2.",
	})
	if err != nil {
		t.Fatal(err)
	}
	reply2ID := parsePostedSeq(t, out)

	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{
		Verb: "bus-post", To: "all", ReplyTo: rootID, Kind: "chat", Text: "I will match v2 too.",
	})
	if err != nil {
		t.Fatal(err)
	}
	branchID := parsePostedSeq(t, out)

	// bus show shows (reply to #N) on replies.
	shown, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "bus-show", Args: []string{fmt.Sprint(reply2ID)}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(shown, fmt.Sprintf("(reply to #%d)", reply1ID)) {
		t.Errorf("bus show lacks reply_to header:\n%s", shown)
	}

	// Manager wakeup for a reply mentions (reply to #N).
	wake := r.wakeText(id)
	if !strings.Contains(wake, fmt.Sprintf("(reply to #%d)", reply1ID)) {
		t.Errorf("wakeup lacks (reply to #%d):\n%s", reply1ID, wake)
	}

	// bus thread #N works from root, intermediate reply, nested reply, or branch reply,
	// returning the whole thread in chronological order without unrelated posts.
	for _, queryID := range []string{
		fmt.Sprintf("#%d", rootID),
		fmt.Sprint(reply1ID),
		fmt.Sprintf("#%d", reply2ID),
		fmt.Sprint(branchID),
	} {
		got, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-thread", Args: []string{queryID}})
		if err != nil {
			t.Fatalf("bus-thread %s: %v", queryID, err)
		}
		iRoot := strings.Index(got, "Use v1 or v2 schema?")
		iR1 := strings.Index(got, "Use v2 schema.")
		iR2 := strings.Index(got, "Got it, using v2.")
		iBr := strings.Index(got, "I will match v2 too.")
		if iRoot < 0 || iR1 < 0 || iR2 < 0 || iBr < 0 {
			t.Errorf("bus-thread %s missing messages:\n%s", queryID, got)
		}
		if !(iRoot < iR1 && iR1 < iR2 && iR2 < iBr) {
			t.Errorf("bus-thread %s not chronological:\n%s", queryID, got)
		}
		if strings.Contains(got, "Unrelated chatter.") {
			t.Errorf("bus-thread %s included unrelated post:\n%s", queryID, got)
		}
	}

	// Single post with no replies returns just that post.
	solo, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "bus-thread", Args: []string{fmt.Sprint(unrelatedID)}})
	if err != nil || !strings.Contains(solo, "Unrelated chatter.") || strings.Contains(solo, "Use v1 or v2") {
		t.Errorf("solo thread = %q, %v", solo, err)
	}

	// Invalid reply_to and bus-thread targets are refused.
	var threadMsgID int64
	if err := r.s.DB.QueryRow(ctx, `SELECT id FROM grimm_messages WHERE session_id = $1 AND channel = 'thread' LIMIT 1`, id).Scan(&threadMsgID); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []int64{-5, 999999999, threadMsgID} {
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
			Verb: "bus-post", To: "grimm", ReplyTo: bad, Kind: "chat", Text: "nope",
		}); err == nil {
			t.Errorf("bus-post with reply_to=%d was allowed", bad)
		}
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
			Verb: "bus-thread", Args: []string{fmt.Sprint(bad)},
		}); err == nil {
			t.Errorf("bus-thread %d was allowed", bad)
		}
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-thread", Args: []string{"abc"}}); err == nil {
		t.Error("bus-thread abc was allowed")
	}

	// Cross-session isolation: a bus message from another session cannot be replied to or threaded.
	otherID := r.ready()
	r.started(otherID, "iris", "w3")
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w3", Call{
		Verb: "bus-post", To: "grimm", ReplyTo: rootID, Kind: "chat", Text: "cross-session",
	}); err == nil {
		t.Error("cross-session reply_to was allowed")
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w3", Call{
		Verb: "bus-thread", Args: []string{fmt.Sprint(rootID)},
	}); err == nil {
		t.Error("cross-session bus-thread was allowed")
	}
}

func TestBusReadCursorsShowUnreadFirstAndMarkRead(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	r.started(id, "hermes", "w2")

	// Empty bus returns "(the bus is empty)".
	r.exec(`DELETE FROM grimm_messages WHERE session_id = $1 AND channel = 'bus'`, id)
	empty, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-read"})
	if err != nil || empty != "(the bus is empty)" {
		t.Fatalf("empty bus read = %q, %v", empty, err)
	}

	// Post 3 messages.
	var seqs []int64
	for i, msg := range []string{"MSG-1", "MSG-2", "MSG-3"} {
		out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
			Verb: "bus-post", To: "all", Kind: "chat", Text: msg,
		})
		if err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
		seqs = append(seqs, parsePostedSeq(t, out))
	}

	// Athena reads with limit 2: gets MSG-1 and MSG-2 as unread, cursor advances to seqs[1] (NOT seqs[2]).
	got, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-read", Lines: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "== Unread (2) ==") || !strings.Contains(got, "MSG-1") || !strings.Contains(got, "MSG-2") || strings.Contains(got, "MSG-3") {
		t.Errorf("first limited read:\n%s", got)
	}
	if !strings.Contains(got, "1 more unread") {
		t.Errorf("limited read lacks remaining unread hint:\n%s", got)
	}
	if cur := r.one(`SELECT last_id FROM grimm_bus_reads WHERE session_id = $1 AND reader = 'athena'`, id); cur != seqs[1] {
		t.Errorf("athena cursor = %v, want %d", cur, seqs[1])
	}

	// Athena reads again (default limit): sees MSG-3 in Unread FIRST, then MSG-1 & MSG-2 in Earlier.
	got, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-read"})
	if err != nil {
		t.Fatal(err)
	}
	iUnread := strings.Index(got, "== Unread (1) ==")
	iMsg3 := strings.Index(got, "MSG-3")
	iEarlier := strings.Index(got, "== Earlier (2) ==")
	iMsg1 := strings.Index(got, "MSG-1")
	if iUnread < 0 || iMsg3 < 0 || iEarlier < 0 || iMsg1 < 0 || !(iUnread < iMsg3 && iMsg3 < iEarlier && iEarlier < iMsg1) {
		t.Errorf("second read did not show unread first then earlier:\n%s", got)
	}
	if cur := r.one(`SELECT last_id FROM grimm_bus_reads WHERE session_id = $1 AND reader = 'athena'`, id); cur != seqs[2] {
		t.Errorf("athena cursor = %v, want %d", cur, seqs[2])
	}

	// Athena reads a third time with no new posts: no unread, earlier shown.
	got, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-read"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "(no unread messages)") || !strings.Contains(got, "== Earlier (3) ==") {
		t.Errorf("third read:\n%s", got)
	}

	// With --unread, only "(no unread messages)" is shown when caught up.
	got, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-read", Unread: true})
	if err != nil {
		t.Fatal(err)
	}
	if got != "(no unread messages)" {
		t.Errorf("--unread when caught up = %q", got)
	}

	// Per-reader independence: hermes has not read yet, so all 3 are unread for hermes!
	got, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{Verb: "bus-read"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "== Unread (3) ==") || strings.Contains(got, "== Earlier") {
		t.Errorf("hermes first read:\n%s", got)
	}
	if cur := r.one(`SELECT last_id FROM grimm_bus_reads WHERE session_id = $1 AND reader = 'hermes'`, id); cur != seqs[2] {
		t.Errorf("hermes cursor = %v, want %d", cur, seqs[2])
	}

	// Manager ("grimm") also has its own independent cursor.
	got, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "bus-read"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "== Unread (3) ==") {
		t.Errorf("manager first read:\n%s", got)
	}
	if cur := r.one(`SELECT last_id FROM grimm_bus_reads WHERE session_id = $1 AND reader = 'grimm'`, id); cur != seqs[2] {
		t.Errorf("grimm cursor = %v, want %d", cur, seqs[2])
	}

	// New message arrives: --unread shows only the new unread message (no Earlier section) and marks read.
	out4, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{
		Verb: "bus-post", To: "athena", Kind: "handoff", Text: "MSG-4-FOR-ATHENA",
	})
	if err != nil {
		t.Fatal(err)
	}
	seq4 := parsePostedSeq(t, out4)
	got, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-read", Args: []string{"mine"}, Unread: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "== Unread (1) ==") || !strings.Contains(got, "MSG-4-FOR-ATHENA") || strings.Contains(got, "== Earlier") {
		t.Errorf("athena --mine --unread:\n%s", got)
	}
	if cur := r.one(`SELECT last_id FROM grimm_bus_reads WHERE session_id = $1 AND reader = 'athena'`, id); cur != seq4 {
		t.Errorf("athena cursor after --mine --unread = %v, want %d", cur, seq4)
	}
}

func TestManagerWakeupListsUnansweredQuestionsUntilReplied(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	r.started(id, "hermes", "w2")
	r.setAgent("mgr", "idle")

	// Athena posts a question -> wakes manager immediately.
	// It is in the current wakeup batch, so it should NOT be duplicated in "Unanswered bus questions:".
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "question", Text: "Should we keep the legacy table?",
	})
	if err != nil {
		t.Fatal(err)
	}
	qID := parsePostedSeq(t, out)
	r.reconcile(id)
	up1 := r.take("send_message")
	text1, _ := up1.Args["text"].(string)
	if strings.Contains(text1, "Unanswered bus questions:") {
		t.Errorf("question duplicated in its own wakeup:\n%s", text1)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// Later, hermes posts a result, while athena's question is still unanswered.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{
		Verb: "bus-post", To: "grimm", Kind: "result", Text: "Parser refactor complete.",
	}); err != nil {
		t.Fatal(err)
	}
	r.later(5 * time.Second)
	r.reconcile(id)
	up2 := r.take("send_message")
	text2, _ := up2.Args["text"].(string)
	if !strings.Contains(text2, "Unanswered bus questions:") ||
		!strings.Contains(text2, fmt.Sprintf("#%d", qID)) ||
		!strings.Contains(text2, "Should we keep the legacy table?") ||
		!strings.Contains(text2, fmt.Sprintf("bus thread %d", qID)) ||
		strings.Contains(text2, "bus thread #") {
		t.Errorf("wakeup did not list unanswered question #%d with bare thread id:\n%s", qID, text2)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// Manager replies to the question with --reply #qID.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "bus-post", ReplyTo: qID, Kind: "chat", Text: "Yes, keep it for now.",
	}); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// Next wakeup no longer lists the answered question.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{
		Verb: "bus-post", To: "grimm", Kind: "result", Text: "Tests green.",
	}); err != nil {
		t.Fatal(err)
	}
	r.later(5 * time.Second)
	r.reconcile(id)
	up3 := r.take("send_message")
	text3, _ := up3.Args["text"].(string)
	if strings.Contains(text3, "Unanswered bus questions:") {
		t.Errorf("answered question still listed:\n%s", text3)
	}
}

func TestCLIThreadsAndUnreadFlags(t *testing.T) {
	t.Parallel()
	c, err := ParseCLI([]string{"bus", "post", "--to", "athena", "--reply", "#12", "Use v2."}, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	g, _ := json.Marshal(c)
	w, _ := json.Marshal(Call{Verb: "bus-post", To: "athena", ReplyTo: 12, Text: "Use v2."})
	if string(g) != string(w) {
		t.Errorf("post --reply = %s, want %s", g, w)
	}

	// --reply without --to is allowed (server defaults --to to parent sender).
	c, err = ParseCLI([]string{"bus", "post", "--reply=12", "Use v2."}, strings.NewReader(""))
	if err != nil || c.Verb != "bus-post" || c.ReplyTo != 12 || c.To != "" || c.Text != "Use v2." {
		t.Errorf("post --reply without --to = %+v, %v", c, err)
	}

	// bus thread #N
	c, err = ParseCLI([]string{"bus", "thread", "#12"}, strings.NewReader(""))
	if err != nil || c.Verb != "bus-thread" || len(c.Args) != 1 || c.Args[0] != "12" {
		t.Errorf("thread = %+v, %v", c, err)
	}

	// bus read --unread --limit 5
	c, err = ParseCLI([]string{"bus", "read", "--unread", "--limit", "5"}, strings.NewReader(""))
	if err != nil || c.Verb != "bus-read" || !c.Unread || c.Lines != 5 {
		t.Errorf("read --unread = %+v, %v", c, err)
	}

	for _, bad := range [][]string{
		{"bus", "thread"},
		{"bus", "thread", "1", "2"},
		{"bus", "post", "--reply"},
		{"bus", "post", "--reply", "abc", "hi"},
		{"bus", "post", "--reply", "0", "hi"},
		{"bus", "post", "no to or reply"},
	} {
		if _, err := ParseCLI(bad, strings.NewReader("")); err == nil {
			t.Errorf("%v was allowed", bad)
		}
	}

	for _, want := range []string{"bus thread <id>", "--reply <id>", "--unread"} {
		if !strings.Contains(CLIUsage, want) {
			t.Errorf("CLIUsage lacks %q", want)
		}
	}
}

func TestShellCommandsNeverUseUnquotedHashIDs(t *testing.T) {
	t.Parallel()
	// In bash and zsh, an unquoted word starting with # starts a comment, truncating the command
	// (and turning a trailing heredoc's body lines into shell commands).
	forbidden := []string{
		"--reply #",
		"--reply-to #",
		"bus show #",
		"bus thread #",
	}
	check := func(label, s string) {
		t.Helper()
		for _, bad := range forbidden {
			if strings.Contains(s, bad) {
				t.Errorf("%s contains unquoted shell comment %q:\n%s", label, bad, s)
			}
		}
	}

	check("CLIUsage", CLIUsage)
	check("managerPrompt", managerPrompt(Session{Repo: "/r", Branch: "b", Host: "h", MaxWorkers: 4}, nil, nil))
	check("workerPrompt", workerPrompt(Session{Repo: "/r", Branch: "b"}, "athena", "researcher", "check it", nil, nil))
	check("workerTreePrompt", workerTreePrompt(Session{Repo: "/r", Branch: "b"}, Spot{Name: "leaf", Role: "researcher", Task: "subtask", Parent: "lead", Depth: 1}, nil, nil))

	// Refused long post hint must not suggest unquoted `bus show #N`.
	_, err := busPostData("grimm", "result", "", nil, strings.Repeat("x", MaxUnsummarizedPost+1))
	if err == nil {
		t.Fatal("expected refusal for long unsummarized post")
	}
	check("long post refusal", err.Error())

	// wakeDetailTo with summary must use bare id in `bus show <id>`.
	wake := wakeDetailTo(42, "athena", "you", "result", "full body", busData{Summary: "short"}, 0)
	check("wakeDetailTo", wake)
	if !strings.Contains(wake, "bus show 42") {
		t.Errorf("wakeDetailTo lacks bare `bus show 42`:\n%s", wake)
	}

	// CLI parser still accepts both bare numbers and #N (e.g. when quoted or from API).
	for _, args := range [][]string{
		{"bus", "post", "--to", "athena", "--reply", "12", "ok"},
		{"bus", "post", "--to", "athena", "--reply", "#12", "ok"},
		{"bus", "thread", "12"},
		{"bus", "thread", "#12"},
		{"bus", "show", "12"},
		{"bus", "show", "#12"},
	} {
		if _, err := ParseCLI(args, strings.NewReader("")); err != nil {
			t.Errorf("ParseCLI(%v) failed: %v", args, err)
		}
	}
}
