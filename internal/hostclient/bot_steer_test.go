package hostclient

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
)

// steer sends text to the turn at work, as the server does: named by the agent that the start reported.
func (f *sessionContainers) steer(t *testing.T, w *Watcher, id, agent, text string, more string) (CommandResult, error) {
	t.Helper()
	args := fmt.Sprintf(`{"agentId":%q,"text":%q,"behavior":"steer","botTurnId":%q%s}`, agent, text, testTurnID, more)
	return w.Execute(t.Context(), Command{ID: id, Kind: SendMessageKind, Args: json.RawMessage(args), ExpiresAt: time.Now().Add(2 * time.Minute)})
}

// got are the texts that agent was sent under an id of a steer.
func (f *sessionContainers) got(agent string) (texts []string) {
	for _, m := range f.d.Requests("send_agent_message_request") {
		if text, _ := m["text"].(string); m["agentId"] == agent && text != "New turn." {
			texts = append(texts, text)
		}
	}
	return texts
}

func (f *sessionContainers) notFinished(t *testing.T, d time.Duration, when string) {
	t.Helper()
	select {
	case got := <-f.finished:
		t.Fatalf("%s: it finished: %+v", when, got)
	case <-time.After(d):
	}
}

func steeredTurn(t *testing.T, poll time.Duration) (*sessionContainers, *Watcher, string) {
	t.Helper()
	f, w := newSessionContainers(t)
	w.BotContainerPoll = poll
	res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	return f, w, res.AgentID
}

func undelivered(t *testing.T, res CommandResult, err error) {
	t.Helper()
	if err == nil || !res.NotDelivered {
		t.Fatalf("the steer = %+v, %v, want it not delivered", res, err)
	}
}

func TestASteerIntoAContainerTurnIsAnsweredInIt(t *testing.T) {
	t.Parallel()
	f, w, agent := steeredTurn(t, 10*time.Millisecond)
	f.d.Write(agent, paseotest.Message("assistant_message", "Looking."))
	if res, err := f.steer(t, w, "s1", agent, "Also the pump.", ""); err != nil || res.AgentID != agent {
		t.Fatalf("steer = %+v, %v", res, err)
	}
	sent := f.d.Requests("send_agent_message_request")
	if m := sent[len(sent)-1]; m["activeTurnBehavior"] != paseo.Steer || m["messageId"] != "s1" {
		t.Errorf("sent %v", m)
	}
	f.d.Write(agent, paseotest.Message("assistant_message", "The shed and the pump."))
	f.d.MoveAgent(agent, "idle")
	if got := f.finish(t); got.Answer != "The shed and the pump." || got.Error != "" || !slices.Equal(got.Steered, []string{"s1"}) {
		t.Errorf("finish = %+v", got)
	}
}

// A steer that comes as the agent rests, one look before its turn is over, keeps the turn open: until the agent has
// begun on it, however idle it looks, and until it settles again.
func TestASteerJustBeforeTheEndHoldsTheEnd(t *testing.T) {
	t.Parallel()
	const poll = 100 * time.Millisecond
	f, w, agent := steeredTurn(t, poll)
	f.d.Write(agent, paseotest.Message("assistant_message", "The shed."))
	f.d.MoveAgent(agent, "idle")
	time.Sleep(poll / 2)
	if _, err := f.steer(t, w, "s1", agent, "Also the pump.", ""); err != nil {
		t.Fatal(err)
	}
	f.d.MoveAgent(agent, "idle") // it has not begun yet
	f.notFinished(t, 5*poll, "before the agent began on the follow-up")
	f.d.MoveAgent(agent, "running")
	f.notFinished(t, 3*poll, "while it works on it")
	f.d.Write(agent, paseotest.Message("assistant_message", "The shed and the pump."))
	f.d.MoveAgent(agent, "idle")
	if got := f.finish(t); got.Answer != "The shed and the pump." || !slices.Equal(got.Steered, []string{"s1"}) {
		t.Errorf("finish = %+v", got)
	}
	f.notFinished(t, 3*poll, "a second time")
}

// The rest of the text that the agent was writing comes after the steer. That is no answer to it: the agent rests, and only
// then begins on it.
func TestTheRestOfAnAnswerIsNotTheAnswerToASteer(t *testing.T) {
	t.Parallel()
	const poll = 100 * time.Millisecond
	f, w, agent := steeredTurn(t, poll)
	f.d.Write(agent, part("msg-1", "The shed is"))
	if _, err := f.steer(t, w, "s1", agent, "Also the pump.", ""); err != nil {
		t.Fatal(err)
	}
	f.d.Write(agent, part("msg-1", " tidy."))
	for i, then := range []string{"The pump needs a part.", "The shed is tidy. The pump needs a part."} {
		f.d.MoveAgent(agent, "idle")
		f.notFinished(t, 6*poll, "as the agent rests")
		f.d.MoveAgent(agent, "running")
		f.notFinished(t, 3*poll, "while it works on the follow-up")
		f.d.Write(agent, part(fmt.Sprintf("msg-%d", i+2), then))
	}
	f.d.MoveAgent(agent, "idle")
	if got := f.finish(t); got.Answer != "The shed is tidy. The pump needs a part." || !slices.Equal(got.Steered, []string{"s1"}) {
		t.Errorf("finish = %+v", got)
	}
}

// A steer takes back nothing that the agent said before it.
func TestAnAnswerBeforeASteerIsKept(t *testing.T) {
	t.Parallel()
	said := func(text string) map[string]any { return paseotest.Message("assistant_message", text) }
	replied := paseotest.ToolCall("Bash", "completed")
	replied["detail"] = map[string]any{"type": "shell", "command": "intelligence bot reply --text @r.md", "output": `{"id": 42,`}
	for name, tc := range map[string]struct {
		before string
		after  []map[string]any
		want   string
		ids    []int64
		placed int
	}{
		"nothing more":        {before: "The shed.", want: "The shed."},
		"it thought":          {"The shed.", []map[string]any{paseotest.Message("reasoning", "Nothing to add.")}, "The shed.", nil, 0},
		"it called a tool":    {"The shed.", []map[string]any{paseotest.ToolCall("Bash", "completed")}, "The shed.", nil, 0},
		"it replied":          {"The shed.", []map[string]any{replied}, "The shed.", []int64{42}, 0}, // before that reply, so not posted
		"it replied and said": {"The shed.", []map[string]any{replied, said("All done.")}, "All done.", []int64{42}, 1},
		"a new text":          {"The shed.", []map[string]any{said("The shed and the pump.")}, "The shed and the pump.", nil, 0},
		"text after a tool":   {"The shed is", []map[string]any{paseotest.ToolCall("Bash", "completed"), said("Tidy now.")}, "Tidy now.", nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, w, agent := steeredTurn(t, 10*time.Millisecond)
			f.d.Write(agent, said(tc.before))
			if _, err := f.steer(t, w, "s1", agent, "Wrap up.", ""); err != nil {
				t.Fatal(err)
			}
			for _, item := range tc.after {
				f.d.Write(agent, item)
			}
			f.d.MoveAgent(agent, "idle")
			if got := f.finish(t); got.Answer != tc.want || !slices.Equal(got.ReplyIDs, tc.ids) || got.RepliesBefore != tc.placed {
				t.Errorf("finish = %+v, want %q", got, tc.want)
			}
		})
	}
}

// part is a text of the agent's, or a part of one, as Paseo has it for Claude and Codex.
func part(id, text string) map[string]any {
	m := paseotest.Message("assistant_message", text)
	if id != "" {
		m["messageId"] = id
	}
	return m
}

// Only the parts of one text, which have one messageId, are put together across steers. How texts look tells nothing.
func TestOnlyPartsOfOneTextAreJoinedAcrossASteer(t *testing.T) {
	t.Parallel()
	type text struct{ id, text string }
	const m, n = "msg-1", "msg-2"
	for name, tc := range map[string]struct {
		texts []text // a steer comes between each two
		want  string
	}{
		"cut in two":                     {[]text{{m, "The shed is"}, {m, " tidy."}}, "The shed is tidy."},
		"cut within a word":              {[]text{{m, "The sh"}, {m, "ED."}}, "The shED."},
		"cut in three":                   {[]text{{m, "The shed"}, {m, " is"}, {m, " tidy."}}, "The shed is tidy."},
		"cut, then another":              {[]text{{m, "The shed"}, {m, " is tidy"}, {n, "the pump too"}}, "the pump too"},
		"after NO_REPLY":                 {[]text{{m, "NO_REPLY"}, {n, "**The pump** is broken."}}, "**The pump** is broken."},
		"after HEARTBEAT_OK":             {[]text{{m, "HEARTBEAT_OK"}, {n, "The pump is broken."}}, "The pump is broken."},
		"after a list":                   {[]text{{m, "- the shed\n- the gate"}, {n, "The pump is broken too."}}, "The pump is broken too."},
		"a provider's error":             {[]text{{m, "The shed is tidy"}, {n, "API Error: 500"}}, "API Error: 500"},
		"a quiet last word":              {[]text{{m, "The shed is tidy "}, {n, "NO_REPLY"}}, "NO_REPLY"},
		"without ids, after NO_REPLY":    {[]text{{"", "NO_REPLY"}, {"", "The pump is broken."}}, "The pump is broken."},
		"without ids, after a heartbeat": {[]text{{"", "HEARTBEAT_OK"}, {"", " the pump is broken."}}, "the pump is broken."},
		"without ids, no full stop":      {[]text{{"", "The shed is"}, {"", " tidy."}}, "tidy."},
		"one without an id":              {[]text{{m, "The shed is"}, {"", " tidy."}}, "tidy."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, w, agent := steeredTurn(t, 10*time.Millisecond)
			for i, x := range tc.texts {
				if i > 0 {
					if _, err := f.steer(t, w, fmt.Sprintf("s%d", i), agent, "Also the pump.", ""); err != nil {
						t.Fatal(err)
					}
				}
				f.d.Write(agent, part(x.id, x.text))
			}
			f.d.MoveAgent(agent, "idle")
			if got := f.finish(t); got.Answer != tc.want || len(got.Steered) != len(tc.texts)-1 {
				t.Errorf("finish = %+v, want %q", got, tc.want)
			}
		})
	}
}

func TestASteerOnItsWayHoldsTheEnd(t *testing.T) {
	t.Parallel()
	const poll = 20 * time.Millisecond
	f, w, agent := steeredTurn(t, poll)
	f.d.Write(agent, paseotest.Message("assistant_message", "The shed."))
	f.d.Delay("send_agent_message_request", 500*time.Millisecond)
	done := make(chan error, 1)
	go func() { _, err := f.steer(t, w, "s1", agent, "Also the pump.", ""); done <- err }()
	for !w.busyTurn(testTurnID) {
		time.Sleep(time.Millisecond)
	}
	f.d.MoveAgent(agent, "idle")
	f.notFinished(t, 10*poll, "with a follow-up on its way")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.d.Write(agent, paseotest.Message("assistant_message", "The shed and the pump."))
	f.d.MoveAgent(agent, "idle")
	if got := f.finish(t); got.Answer != "The shed and the pump." {
		t.Errorf("finish = %+v", got)
	}
}

// busyTurn reports whether somebody has the turn just now.
func (w *Watcher) busyTurn(turn string) bool {
	v, ok := w.botLive.Load(turn)
	if !ok {
		return false
	}
	time.Sleep(50 * time.Millisecond) // a look is over by then
	return len(v.(*liveBotTurn).held) == 1
}

func TestASteerTooLateIsNotDelivered(t *testing.T) {
	t.Parallel()
	t.Run("the turn has ended", func(t *testing.T) {
		t.Parallel()
		f, w, agent := steeredTurn(t, 10*time.Millisecond)
		f.d.Write(agent, paseotest.Message("assistant_message", "The shed."))
		f.d.MoveAgent(agent, "idle")
		if got := f.finish(t); got.Answer != "The shed." || len(got.Steered) != 0 {
			t.Errorf("finish = %+v", got)
		}
		res, err := f.steer(t, w, "s1", agent, "Also the pump.", "")
		undelivered(t, res, err)
		if got := f.got(agent); len(got) != 0 {
			t.Errorf("the agent got %q", got)
		}
	})
	for _, status := range []string{"error", "closed"} {
		t.Run("its agent is "+status, func(t *testing.T) {
			t.Parallel()
			f, w, agent := steeredTurn(t, time.Hour) // the watcher has not seen it
			f.d.Write(agent, paseotest.ToolCall("Bash", "completed"))
			time.Sleep(50 * time.Millisecond)
			f.d.MoveAgent(agent, status)
			res, err := f.steer(t, w, "s1", agent, "Also the pump.", "")
			undelivered(t, res, err)
			if got := f.got(agent); len(got) != 0 {
				t.Errorf("the agent got %q", got)
			}
			if got := f.finish(t); got.Error == "" || len(got.Steered) != 0 {
				t.Errorf("finish = %+v", got)
			}
		})
	}
	t.Run("its container is gone", func(t *testing.T) {
		t.Parallel()
		w := &Watcher{RunContainers: &fakeBotContainers{paseoErr: runner.ErrNoRun}}
		w.botLive.Store(testTurnID, newLiveBotTurn("agent-1"))
		res, err := (&sessionContainers{}).steer(t, w, "s1", "agent-1", "Also the pump.", "")
		undelivered(t, res, err)
	})
	t.Run("a turn this host does not know", func(t *testing.T) {
		t.Parallel()
		for _, w := range []*Watcher{{}, {RunContainers: &fakeBotContainers{}}} {
			res, err := (&sessionContainers{}).steer(t, w, "s1", "agent-1", "Also the pump.", "")
			undelivered(t, res, err)
		}
	})
	t.Run("its command is about to expire", func(t *testing.T) {
		t.Parallel()
		f, w, agent := steeredTurn(t, 10*time.Millisecond)
		now := time.Now()
		args := fmt.Sprintf(`{"agentId":%q,"text":"Late.","behavior":"steer","botTurnId":%q}`, agent, testTurnID)
		// By the server's clock, which is an hour ahead of this host's.
		res, err := w.Execute(t.Context(), Command{ID: "s1", Kind: SendMessageKind, Args: json.RawMessage(args), ServerTime: now.Add(time.Hour), ExpiresAt: now.Add(time.Hour + time.Second)})
		undelivered(t, res, err)
		if got := f.got(agent); len(got) != 0 {
			t.Errorf("the agent got %q", got)
		}
	})
}

// Word to wrap up is for an agent at work: one that rests has said its last word.
func TestAWrapUpIsNotSentToAnIdleAgent(t *testing.T) {
	t.Parallel()
	f, w, agent := steeredTurn(t, 300*time.Millisecond)
	if _, err := f.steer(t, w, "s1", agent, "Wrap up.", `,"onlyIfRunning":true`); err != nil {
		t.Fatal(err)
	}
	f.d.Write(agent, paseotest.Message("assistant_message", "The shed."))
	f.d.MoveAgent(agent, "idle")
	res, err := f.steer(t, w, "s2", agent, "Wrap up now.", `,"onlyIfRunning":true`)
	undelivered(t, res, err)
	if got := f.finish(t); got.Answer != "The shed." || !slices.Equal(got.Steered, []string{"s1"}) {
		t.Errorf("finish = %+v", got)
	}
}

// A new agent that takes over the turn is told what the one before it was, once, and gets what comes after.
func TestSteersFollowTheTurnToItsNewAgent(t *testing.T) {
	t.Parallel()
	f, w, agent := steeredTurn(t, 10*time.Millisecond)
	if _, err := f.steer(t, w, "s1", agent, "Also the pump.", ""); err != nil {
		t.Fatal(err)
	}
	f.d.MoveAgent(agent, "error") // it did nothing: its session does not go on
	var next string
	for deadline := time.Now().Add(5 * time.Second); next == "" || len(f.got(next)) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the new agent %q got nothing", next)
		}
		for _, a := range f.d.Agents() {
			if a["id"] != agent {
				next = a["id"].(string)
			}
		}
	}
	if res, err := f.steer(t, w, "s2", agent, "And the gate.", ""); err != nil || res.AgentID != next {
		t.Fatalf("a steer that names the first agent = %+v, %v", res, err)
	}
	f.d.Write(next, paseotest.Message("assistant_message", "All three."))
	f.d.MoveAgent(next, "idle")
	if got := f.finish(t); got.Answer != "All three." || !slices.Equal(got.Steered, []string{"s1", "s2"}) {
		t.Errorf("finish = %+v", got)
	}
	if got, want := f.got(next), []string{"Also the pump.", "And the gate."}; !slices.Equal(got, want) {
		t.Errorf("the new agent got %q, want %q", got, want)
	}
}

// The connection breaks once the daemon has the message, before it answers.
func TestASteerWhoseConnectionBreaksArrivesOnce(t *testing.T) {
	t.Parallel()
	f, w, agent := steeredTurn(t, time.Hour)
	f.d.Delay("send_agent_message_request", 300*time.Millisecond)
	go func() {
		for len(f.got(agent)) == 0 {
			time.Sleep(time.Millisecond)
		}
		f.d.DropAll()
	}()
	if res, err := f.steer(t, w, "s1", agent, "Also the pump.", ""); err != nil || res.NotDelivered {
		t.Fatalf("steer = %+v, %v", res, err)
	}
	c, err := f.Paseo(t.Context(), testTurnID)
	if err != nil {
		t.Fatal(err)
	}
	tl, err := c.Timeline(t.Context(), agent, nil)
	if err != nil || !hasSteer(tl.Entries, "s1") {
		t.Fatalf("it is not in the agent's timeline: %v", err)
	}
	n := 0
	for _, e := range tl.Entries {
		if id, _ := messageID(e); id == "s1" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("it is there %d times", n)
	}
}

// Whenever a steer comes, it is either refused or part of the turn that ends after it: never both, never neither.
func TestASteerRacesTheEnd(t *testing.T) {
	t.Parallel()
	for i := range 24 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			f, w, agent := steeredTurn(t, 10*time.Millisecond)
			f.d.Write(agent, paseotest.Message("assistant_message", "The shed."))
			f.d.MoveAgent(agent, "idle")
			time.Sleep(time.Duration(2*i) * time.Millisecond)
			res, err := f.steer(t, w, "s1", agent, "Also the pump.", "")
			if err == nil {
				f.d.Write(agent, paseotest.Message("assistant_message", "The shed and the pump."))
				f.d.MoveAgent(agent, "idle")
			} else {
				undelivered(t, res, err)
			}
			got := f.finish(t)
			if took := slices.Contains(got.Steered, "s1"); took != (err == nil) || took != (got.Answer == "The shed and the pump.") || took != (len(f.got(agent)) == 1) {
				t.Errorf("the steer: %v; finish = %+v; the agent got %q", err, got, f.got(agent))
			}
			f.notFinished(t, 50*time.Millisecond, "a second time")
		})
	}
}

func TestParseBotTurnSteer(t *testing.T) {
	t.Parallel()
	const turn = `"botTurnId":"` + testTurnID + `"`
	ok := `{"agentId":"a","text":"Hi.","behavior":"steer",` + turn + `}`
	if _, err := ParseCommand(SendMessageKind, json.RawMessage(ok)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ kind, args string }{
		{SendMessageKind, `{"agentId":"a","text":"Hi.","behavior":"steer","botTurnId":"../x"}`},
		{SendMessageKind, `{"agentId":"a","text":"Hi.","behavior":"queue",` + turn + `}`},
		{SendMessageKind, `{"agentId":"a","text":"Hi.","behavior":"steer","onlyIfRunning":true}`},
		{SendMessageKind, `{"agentId":"a","text":"Hi.","behavior":"steer","unparkAgents":["b"],` + turn + `}`},
		{CancelAgentKind, `{"agentId":"a",` + turn + `}`},
	} {
		if _, err := ParseCommand(c.kind, json.RawMessage(c.args)); err == nil {
			t.Errorf("%s took %s", c.kind, c.args)
		}
	}
	// A host refuses an argument it does not know before it sends anything, as one from before botTurnId does with that.
	f, w, agent := steeredTurn(t, 10*time.Millisecond)
	if _, err := f.steer(t, w, "s1", agent, "Also the pump.", `,"fromTheFuture":1`); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("an unknown argument: %v", err)
	}
	if got := f.got(agent); len(got) != 0 {
		t.Errorf("the agent got %q", got)
	}
}
