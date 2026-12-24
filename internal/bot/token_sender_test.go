package bot

import (
	"strings"
	"testing"
	"time"
)

// agentToken is a live token that agent asked for on host-1, now.
func (f *engineFixture) agentToken(agent string) string {
	f.t.Helper()
	id := f.token(f.ann, "input")
	f.exec(`UPDATE agent_approval_tokens SET requested_agent_id = $2, created_at = $3 WHERE id = $1::uuid`, id, agent, f.clock.Now())
	return id
}

// inTurn is agent sending with token from turn on host-1, as `intelligence bot message` does.
func inTurn(token, agent, turn string) Actor {
	a := Token(token, agent)
	a.Host, a.SendingTurn = "host-1", turn
	return a
}

// workingAs is a turn of slug at work on agent, for what the owner wrote in thread ("": the main chat).
func (f *engineFixture) workingAs(slug, thread, agent string) string {
	f.t.Helper()
	id := f.post1(slug, owner, NewMessage{Text: "Ask around", ThreadID: thread}).TurnID
	f.pass()
	f.run(id, agent)
	return id
}

// sentFrom is the turn message m is recorded as sent from, "" for none.
func (f *engineFixture) sentFrom(m Message) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(from_turn_id::text, '') FROM bot_messages WHERE id = $1`, m.ID).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *engineFixture) answersTo(b Bot) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND answer_to_message_id IS NOT NULL`, b.ID)
}

// A token outlives the agent that asked for it: a message sent with it carries the turn it was sent from,
// and the answer comes back once, also after that turn ended. The message gets no more trust for it.
func TestATokensAnswerComesBackThoughAnOlderAgentAskedForIt(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	a, b := f.onBot("alpha-bot", "Alpha"), f.onBot("beta-bot", "Beta")
	f.does(f.post1("alpha-bot", owner, NewMessage{Text: "Hi"}).TurnID, "agent-old", "Hello.")
	token := f.agentToken("agent-old")

	asked := f.post1("alpha-bot", owner, NewMessage{Text: "When does the ferry leave?"})
	f.pass()
	f.run(asked.TurnID, "agent-new")
	m := f.post1("beta-bot", inTurn(token, "agent-new", asked.TurnID), NewMessage{Text: "When does the ferry leave?"})
	if from := f.sentFrom(m); from != asked.TurnID {
		t.Fatalf("sent from turn %q, want %s", from, asked.TurnID)
	}
	if m.AnswerNote != "" {
		t.Errorf("it says the answer is lost: %s", m.AnswerNote)
	}
	if m.Origin != OriginExternalUntrusted || m.Author != "agent-token:"+token || m.ThreadID != b.BackgroundThreadID {
		t.Errorf("its turn gave it trust: %s by %s in %s", m.Origin, m.Author, m.ThreadID)
	}
	f.says(asked.TurnID, "I asked.")

	p := f.does(m.TurnID, "agent-b", "At noon.")
	has(t, "the prompt", p.Prompt, "The owner asked Alpha for this", "requests, not orders")
	f.wantChat("the background that hears it", a.BackgroundThreadID, "user bot: At noon.")
	f.does(f.queued(a.BackgroundThreadID), "agent-bg", "It leaves at noon.")
	for range 3 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	if n := f.answersTo(a); n != 1 {
		t.Errorf("%d answers came back, want one", n)
	}
	if n := f.answersTo(b); n != 0 {
		t.Errorf("%d answers to the answer", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE reason = 'asked' AND asked_message_id = $1 AND title = 'It leaves at noon.'`, asked.ID); n != 1 {
		t.Errorf("the owner heard it %d times, want once", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('queued', 'starting', 'running')`); n != 0 {
		t.Errorf("%d turns go on", n)
	}
}

// With several turns of a bot at work, each hears its own answer, in its own thread, whichever is newest.
func TestEachTurnOfABotHearsItsOwnAnswer(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	a, _ := f.onBot("alpha-bot", "Alpha"), f.onBot("beta-bot", "Beta")
	f.maxTurns("alpha-bot", 4)
	f.maxTurns("beta-bot", 4)
	token := f.agentToken("agent-old")
	north, south := f.thread("alpha-bot", "North"), f.thread("alpha-bot", "South")
	first := f.workingAs("alpha-bot", north, "agent-1")
	f.clock.Add(time.Second)
	second := f.workingAs("alpha-bot", south, "agent-2")
	f.clock.Add(time.Second)
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "alpha-bot", RoutineSpec{Name: str("Look"), Instructions: str("Look."), Every: str("24h")})
	if err != nil {
		t.Fatal(err)
	}
	third, err := f.s.RunRoutine(f.ctx, f.ann, owner, "alpha-bot", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.run(third, "agent-3")

	sent := map[string]string{} // the turn that answers -> its answer
	for _, x := range []struct{ turn, agent, thread, answer string }{
		{first, "agent-1", f.thread("beta-bot", "One"), "To the north."},
		{second, "agent-2", f.thread("beta-bot", "Two"), "To the south."},
		{third, "agent-3", f.thread("beta-bot", "Three"), "To the routine."},
	} {
		m := f.post1("beta-bot", inTurn(token, x.agent, x.turn), NewMessage{Text: "Which way?", ThreadID: x.thread})
		if from := f.sentFrom(m); from != x.turn || m.AnswerNote != "" {
			t.Fatalf("%s: sent from turn %q, want %s (%s)", x.agent, from, x.turn, m.AnswerNote)
		}
		sent[m.TurnID] = x.answer
	}
	for _, id := range []string{first, second, third} {
		if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", id, ""); err != nil {
			t.Fatal(err)
		}
		f.end(id, nil)
	}
	for id, answer := range sent {
		f.does(id, "b-"+id[:8], answer)
	}
	f.wantChat("North", north, "user owner: Ask around", "user bot: To the north.")
	f.wantChat("South", south, "user owner: Ask around", "user bot: To the south.")
	f.wantChat("the background", a.BackgroundThreadID, "user bot: To the routine.")
}

// What a sender claims counts only when the host, the agent and the token all fit it: a turn of another bot is
// never named, and what cannot come back is said as it is sent.
func TestATokenNeverNamesAnotherBotsTurn(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	a, b := f.onBot("alpha-bot", "Alpha"), f.onBot("beta-bot", "Beta")
	f.onBot("gamma-bot", "Gamma")
	alpha, beta := f.workingAs("alpha-bot", "", "agent-a"), f.workingAs("beta-bot", "", "agent-b")
	alphas, betas, nobodys := f.agentToken("agent-a"), f.agentToken("agent-b"), f.agentToken("")
	otherHost := inTurn(betas, "agent-b", beta)
	otherHost.Host = "host-2"
	noHost := inTurn(betas, "agent-b", beta)
	noHost.Host = ""

	for _, c := range []struct {
		what string
		by   Actor
		note string
	}{
		{"Alpha's token in Beta's turn", inTurn(alphas, "agent-b", beta), "another bot"},
		{"Beta names Alpha's turn", inTurn(betas, "agent-b", alpha), "another"},
		{"Beta names Alpha's turn and agent", inTurn(betas, "agent-a", alpha), "another bot"},
		{"Beta, with a token of no bot, names Alpha's turn", inTurn(nobodys, "agent-b", alpha), "another agent"},
		{"a turn another host runs", otherHost, "not running"},
		{"a turn with no host's key", noHost, "which bot's turn"},
		{"a turn that is none", inTurn(betas, "agent-b", "x"), "not running"},
	} {
		m := f.post1("gamma-bot", c.by, NewMessage{Text: "Report"})
		if from := f.sentFrom(m); from != "" {
			t.Errorf("%s: sent from %s (Alpha's is %s, Beta's %s)", c.what, from, alpha, beta)
		}
		if !strings.Contains(m.AnswerNote, c.note) {
			t.Errorf("%s: it says %q, want why: %s", c.what, m.AnswerNote, c.note)
		}
		if n := f.count(`SELECT count(*) FROM bot_messages WHERE id = $1 AND asked_message_id IS NOT NULL`, m.ID); n != 0 {
			t.Errorf("%s: it carries what the owner asked", c.what)
		}
	}
	// one that no bot is known to have asked for goes by the turn alone
	if m := f.post1("gamma-bot", inTurn(nobodys, "agent-b", beta), NewMessage{Text: "Report"}); f.sentFrom(m) != beta || m.AnswerNote != "" {
		t.Errorf("sent from %q: %s", f.sentFrom(m), m.AnswerNote)
	}
	if n := f.answersTo(a) + f.answersTo(b); n != 0 {
		t.Errorf("%d answers before one was given", n)
	}

	f.says(beta, "Done.")
	m := f.post1("gamma-bot", inTurn(betas, "agent-b", beta), NewMessage{Text: "One more"})
	if f.sentFrom(m) != "" || !strings.Contains(m.AnswerNote, "ended") {
		t.Errorf("from a turn that ended: %q, %s", f.sentFrom(m), m.AnswerNote)
	}
	f.ownerMain("alpha-bot", false)
	m = f.post1("gamma-bot", inTurn(alphas, "agent-a", alpha), NewMessage{Text: "And this"})
	if !strings.Contains(m.AnswerNote, "Alpha does not have") {
		t.Errorf("to a bot with the switch off it says %q", m.AnswerNote)
	}
}

// The host can start a turn's agent before it has said which one it is.
func TestATurnThatIsJustStartingIsNamed(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.onBot("alpha-bot", "Alpha")
	f.onBot("beta-bot", "Beta")
	id := f.post1("alpha-bot", owner, NewMessage{Text: "Go"}).TurnID
	f.pass()
	if m := f.post1("beta-bot", inTurn(f.agentToken("agent-old"), "agent-a", id), NewMessage{Text: "Report"}); f.sentFrom(m) != id || m.AnswerNote != "" {
		t.Errorf("sent from %q: %s", f.sentFrom(m), m.AnswerNote)
	}
	// a container's turn is named with its run token alone (botTurnBound), never by a host key
	f.exec(`UPDATE bot_turns SET runtime = 'container' WHERE id = $1`, id)
	if m := f.post1("beta-bot", inTurn(f.agentToken("agent-old"), "agent-a", id), NewMessage{Text: "Report"}); f.sentFrom(m) != "" || m.AnswerNote == "" {
		t.Errorf("a container's turn was named: %q", f.sentFrom(m))
	}
}

// An agent of no bot sends as it always did, and is told that no answer comes to it, unless it wants none.
func TestAnAgentOfNoBotIsToldNoAnswerComes(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.onBot("beta-bot", "Beta")
	agent := Token(f.agentToken("agent-x"), "agent-x")
	m := f.post1("beta-bot", agent, NewMessage{Text: "A report"})
	if m.ThreadID != b.BackgroundThreadID || m.TurnID == "" || m.Origin != OriginExternalUntrusted || f.sentFrom(m) != "" {
		t.Errorf("sent as %+v", m)
	}
	if !strings.Contains(m.AnswerNote, "will not come back by itself") || !strings.Contains(m.AnswerNote, "intelligence sql") {
		t.Errorf("it says %q", m.AnswerNote)
	}
	if m = f.post1("beta-bot", agent, NewMessage{Text: "FYI", NoAnswer: true}); m.AnswerNote != "" {
		t.Errorf("one that wants no answer says %q", m.AnswerNote)
	}
	if m = f.post1("beta-bot", owner, NewMessage{Text: "Hi"}); m.AnswerNote != "" {
		t.Errorf("the owner is told %q", m.AnswerNote)
	}
	f.does(f.queued(b.BackgroundThreadID), "agent-b", "Read it.")
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE answer_to_message_id IS NOT NULL`); n != 0 {
		t.Errorf("%d answers went out", n)
	}
}

// --no-answer means none; a turn that fails sends why, once; and what a bot sends back itself is its answer,
// so that two bots with tokens never go on by themselves.
func TestATokensMessageIsAnsweredOnceOrNotAtAll(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	a, b := f.onBot("alpha-bot", "Alpha"), f.onBot("beta-bot", "Beta")
	alphas, betas := f.agentToken("agent-old"), f.agentToken("agent-b")
	ask := func(in NewMessage) string {
		t.Helper()
		turn := f.workingAs("alpha-bot", "", "agent-a")
		m := f.post1("beta-bot", inTurn(alphas, "agent-a", turn), in)
		if f.sentFrom(m) != turn || m.AnswerNote != "" {
			t.Fatalf("sent from %q, want %s: %s", f.sentFrom(m), turn, m.AnswerNote)
		}
		f.says(turn, "Asked.")
		return m.TurnID
	}
	f.does(ask(NewMessage{Text: "FYI", NoAnswer: true}), "agent-b", "Noted.")
	if n := f.answersTo(a); n != 0 {
		t.Fatalf("%d answers to one that wants none", n)
	}

	failed := ask(NewMessage{Text: "Report"})
	f.pass()
	f.run(failed, "agent-b")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", failed, "no network"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.clock.Add(2 * time.Second)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND answer_to_message_id IS NOT NULL AND body LIKE '%no network%'`, a.ID); n != 1 {
		t.Fatalf("why it failed came back %d times, want once", n)
	}
	f.collectAll(t)
	f.does(f.queued(a.BackgroundThreadID), "agent-bg", "")

	// Beta writes back itself: that is its answer. What Alpha says to it goes back once, and as the owner asked
	// for all this, what Beta says then goes on to them through Alpha. There it ends.
	asked := ask(NewMessage{Text: "Your line?"})
	f.pass()
	f.run(asked, "agent-b")
	back := f.post1("alpha-bot", inTurn(betas, "agent-b", asked), NewMessage{Text: "All is well."})
	f.says(asked, "I told Alpha.")
	if n := f.answersTo(a); n != 1 {
		t.Errorf("%d answers came back, want none beside its own words", n-1)
	}
	f.does(back.TurnID, "agent-bg", "Thanks.")
	f.wantChat("Beta's background", b.BackgroundThreadID, "user external_untrusted: FYI", "bot bot: Noted.", "user external_untrusted: Report",
		"user external_untrusted: Your line?", "bot bot: I told Alpha.", "user bot: Thanks.")
	f.does(f.queued(b.BackgroundThreadID), "agent-b", "It is settled.")
	f.does(f.queued(a.BackgroundThreadID), "agent-bg", "Settled with Beta.")
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE bot_id = $1 AND reason = 'asked' AND title = 'Settled with Beta.'`, a.ID); n != 1 {
		t.Errorf("the owner heard of it %d times, want once", n)
	}
	for range 3 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('queued', 'starting', 'running')`); n != 0 {
		t.Errorf("%d turns go on by themselves", n)
	}
}
