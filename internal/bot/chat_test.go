package bot

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// startChat posts text to slug's default thread, starts its turn on agent and returns the message
// (its TurnID is the running turn) and the bot_turn_start args.
func (f *engineFixture) startChat(slug, text, agent string) (Message, hostclient.BotTurnStartArgs) {
	f.t.Helper()
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, slug, "", text)
	if err != nil {
		f.t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	c := starts[len(starts)-1]
	a := startArgs(f.t, c)
	if a.TurnID != m.TurnID {
		f.t.Fatalf("started %s, not %s", a.TurnID, m.TurnID)
	}
	f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: agent, Reused: a.ReuseAgentID == agent}, "")
	return m, a
}

// landCollects reports every queued workspace sync as done, so the bot's next turn may start.
func (f *engineFixture) landCollects() {
	f.t.Helper()
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		var status string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT status FROM commands WHERE id = $1`, c.ID).Scan(&status); err != nil {
			f.t.Fatal(err)
		}
		if status != hostclient.CommandSucceeded {
			f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
		}
	}
}

// A turn whose agent replied with intelligence bot reply settles after the 1s settle window
// (so a trailing provider error has time to arrive), then succeeds and queues its workspace sync.
func TestEngineEndsARepliedTurnAtOnceWhenItsAgentIdles(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Ping", "agent-1")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Pong."); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "Pong.")
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning {
		t.Fatalf("ended before settle window: %+v", turn)
	}
	f.clock.Add(time.Second)
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnSucceeded || turn.Outcome != "replied" {
		t.Fatalf("a replied turn did not finish after settle: %+v", turn)
	}
	if n := len(f.commands(hostclient.BotWorkspaceCollectKind)); n != 1 {
		t.Fatalf("workspace syncs = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, m.TurnID); n != 1 {
		t.Fatalf("bot messages = %d", n)
	}
}

// A turn that answers without replying settles one second after its agent idles (its final answer
// is read then), and the engine asks for its next pass that soon rather than at the next tick.
func TestEngineSettlesAnAnsweredTurnInASecond(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Ping", "agent-1")
	f.agent("agent-1", "idle", 1, "Pong.")
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning {
		t.Fatalf("ended before its agent settled: %+v", turn)
	}
	if d, ok := f.e.nextWake(); !ok || d > time.Second {
		t.Fatalf("next wake = %s %v, want within a second", d, ok)
	}
	f.clock.Add(time.Second)
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnSucceeded || turn.Outcome != "replied" {
		t.Fatalf("after a second idle: %+v", turn)
	}
}

// fakeChanges is the engine's view of fleet changes, woken by hand.
type fakeChanges struct {
	mu   sync.Mutex
	subs map[string][]chan struct{}
}

func (c *fakeChanges) Subscribe(topic string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	c.mu.Lock()
	if c.subs == nil {
		c.subs = map[string][]chan struct{}{}
	}
	c.subs[topic] = append(c.subs[topic], ch)
	c.mu.Unlock()
	return ch, func() {}
}

func (c *fakeChanges) wake(topic string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.subs[topic] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return len(c.subs[topic]) > 0
}

// A running engine follows the agents of the hosts its turns run on: a host's report that its
// agent is idle runs a pass at once, not at the next 15-second tick.
func TestEngineRunWakesWhenARunningTurnsHostReports(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Ping", "agent-1")
	changes := &fakeChanges{}
	f.e.Changes = changes
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); f.e.Run(ctx, time.Hour) }()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(10 * time.Second)
	for !changes.wake("agents:host-1") {
		if time.Now().After(deadline) {
			t.Fatal("the engine never followed host-1's agents")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Pong."); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "Pong.")
	changes.wake("agents:host-1")
	for {
		var idleSet bool
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT idle_since IS NOT NULL FROM bot_turns WHERE id = $1`, m.TurnID).Scan(&idleSet); err == nil && idleSet {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the engine did not wake on the host's report")
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.clock.Add(time.Second)
	for {
		if turn, _ := f.turn(m.TurnID); turn.Status == TurnSucceeded {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn did not end after settle")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A routine on the background model never evicts a chat thread's warm agent: the next chat turn
// continues the agent the thread's last turn used.
func TestEngineKeepsTheChatsWarmAgentAcrossABackgroundRoutine(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Ping", "agent-1")
	f.agent("agent-1", "idle", 1, "Pong.")
	f.pass()
	f.clock.Add(time.Second)
	f.pass()
	f.landCollects()

	// a shared-session routine on the background model runs on an agent of its own
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Sweep"), Instructions: str("Sweep."),
		Every: str("1h"), IsolatedSession: boolPtr(false)})
	if err != nil || r.IsolatedSession {
		t.Fatalf("routine %+v (%v)", r, err)
	}
	turnID, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	ra := startArgs(t, starts[len(starts)-1])
	if ra.TurnID != turnID || ra.Model != "claude-haiku-5-5" || ra.ReuseAgentID != "" {
		t.Fatalf("routine start = %+v", ra)
	}
	f.finish(starts[len(starts)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-2"}, "")
	f.agent("agent-2", "idle", 1, HeartbeatOK)
	f.pass()
	f.clock.Add(time.Second)
	f.pass()
	if turn, _ := f.turn(turnID); turn.Status != TurnSucceeded {
		t.Fatalf("routine turn = %+v", turn)
	}
	f.landCollects()

	_, a := f.startChat("chief", "Still there?", "agent-1")
	if a.ReuseAgentID != "agent-1" {
		t.Fatalf("the chat's warm agent was evicted: reuse %q", a.ReuseAgentID)
	}
	if strings.Contains(a.TurnPrompt, "## Recent conversation history") {
		t.Errorf("a warm agent was sent the history it has: %q", a.TurnPrompt)
	}
	_ = m
}

func boolPtr(b bool) *bool { return &b }

// A routine runs in a session of its own unless asked to share the bot's.
func TestRoutinesAreIsolatedByDefault(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Sweep"), Instructions: str("Sweep."), Every: str("1h")})
	if err != nil || !r.IsolatedSession {
		t.Fatalf("routine %+v (%v)", r, err)
	}
}

// A chat turn that starts a new agent (a model switch here) gets the thread's recent conversation
// in its prompt, the earlier messages only, so the bot keeps the thread's context.
func TestEngineGivesAColdChatTurnTheThreadsRecentHistory(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "My launch is on Thursday.", "agent-1")
	f.agent("agent-1", "idle", 1, "Noted: launch on Thursday.")
	f.pass()
	f.clock.Add(time.Second)
	f.pass()
	f.landCollects()
	if _, err := f.s.Update(f.ctx, f.ann, owner, "chief", Patch{Model: str("claude-sonnet-5-5")}); err != nil {
		t.Fatal(err)
	}
	m2, a := f.startChat("chief", "When is my launch?", "agent-3")
	if a.ReuseAgentID != "" {
		t.Fatalf("reused across a model switch: %+v", a)
	}
	hist, rest, ok := strings.Cut(a.Prompt, "## Recent conversation history")
	if !ok {
		t.Fatalf("no history in the cold prompt: %q", a.Prompt)
	}
	_ = hist
	for _, want := range []string{"My launch is on Thursday.", "Noted: launch on Thursday."} {
		if !strings.Contains(rest, want) {
			t.Errorf("history lacks %q", want)
		}
	}
	history, _, _ := strings.Cut(rest, "--- Turn")
	if strings.Contains(history, "When is my launch?") {
		t.Errorf("the new message is in the history too: %q", history)
	}
	if !strings.Contains(a.TurnPrompt, "When is my launch?") || m2.TurnID == m.TurnID {
		t.Fatalf("turn prompt = %q", a.TurnPrompt)
	}
}

// A follow-up posted while the thread's turn is running, its agent still working and nothing
// replied yet, is steered into that agent and joins the turn: no second turn.
func TestPostMessageSteersAFollowUpIntoTheRunningTurn(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Ping", "agent-1")
	f.agent("agent-1", "running", 0, "")
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Also: what is on today?")
	if err != nil {
		t.Fatal(err)
	}
	if m2.TurnID != m.TurnID {
		t.Fatalf("the follow-up got turn %s, not the running %s", m2.TurnID, m.TurnID)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status = 'queued'`); n != 0 {
		t.Fatalf("queued turns = %d", n)
	}
	sends := f.commands(hostclient.SendMessageKind)
	if len(sends) != 1 || sends[0].Host != "host-1" {
		t.Fatalf("sends = %+v", sends)
	}
	var args hostclient.AgentArgs
	if err := json.Unmarshal(sends[0].Args, &args); err != nil {
		t.Fatal(err)
	}
	if args.AgentID != "agent-1" || args.Behavior != hostclient.Steer || !strings.Contains(args.Text, "Also: what is on today?") ||
		!strings.Contains(args.Text, m.TurnID) {
		t.Fatalf("steer args = %+v", args)
	}
	// Until the host delivers it, the turn does not end on an idle agent.
	f.agent("agent-1", "idle", 1, "Pong.")
	f.pass()
	f.clock.Add(time.Minute)
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning {
		t.Fatalf("ended with a steer undelivered: %+v", turn)
	}
	f.finish(sends[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE id = $1 AND steered_at IS NOT NULL`, m2.ID); n != 1 {
		t.Fatal("the delivered steer is not recorded")
	}
	f.agent("agent-1", "running", 0, "")
	f.pass()
	f.agent("agent-1", "idle", 2, "Pong. Today: two meetings.")
	f.pass()
	f.clock.Add(steerGrace)
	f.pass()
	f.clock.Add(time.Second)
	f.pass()
	turn, _ := f.turn(m.TurnID)
	if turn.Status != TurnSucceeded {
		t.Fatalf("after the follow-up = %+v", turn)
	}
	var body string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, m.TurnID).Scan(&body); err != nil ||
		body != "Pong. Today: two meetings." {
		t.Fatalf("reply %q (%v)", body, err)
	}
}

// A steer the host could not deliver queues a turn for the message instead; a message to a thread
// whose turn already replied, or whose turn is still queued, never steers.
func TestASteerThatFailsQueuesATurn(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Ping", "agent-1")
	f.agent("agent-1", "running", 0, "")
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Follow-up")
	if err != nil {
		t.Fatal(err)
	}
	sends := f.commands(hostclient.SendMessageKind)
	f.finish(sends[0].ID, hostclient.CommandFailed, hostclient.CommandResult{AgentGone: true}, "agent not found")
	var turnID string
	var steer *string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT turn_id::text, steer_command_id::text FROM bot_messages WHERE id = $1`, m2.ID).Scan(&turnID, &steer); err != nil {
		t.Fatal(err)
	}
	if turnID == m.TurnID || steer != nil {
		t.Fatalf("failed steer left the message on turn %s (steer %v)", turnID, steer)
	}
	if turn, _ := f.turn(turnID); turn.Status != TurnQueued || turn.Kind != "message" {
		t.Fatalf("its new turn = %+v", turn)
	}
	// A second message joins that queued turn.
	m3, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "And another")
	if err != nil || m3.TurnID != turnID {
		t.Fatalf("m3 turn %s, want %s (%v)", m3.TurnID, turnID, err)
	}
	if n := len(f.commands(hostclient.SendMessageKind)); n != 1 {
		t.Fatalf("sends = %d", n)
	}

	// Once the running turn replied, a follow-up waits for a turn of its own.
	g := newEngineFixture(t)
	g.bot(g.ann, "chief")
	gm, _ := g.startChat("chief", "Ping", "agent-1")
	g.agent("agent-1", "running", 0, "")
	if _, err := g.s.Reply(g.ctx, g.ann, "host-1", gm.TurnID, "Pong."); err != nil {
		t.Fatal(err)
	}
	gm2, err := g.s.PostMessage(g.ctx, g.ann, owner, "chief", "", "Thanks")
	if err != nil || gm2.TurnID == gm.TurnID || len(g.commands(hostclient.SendMessageKind)) != 0 {
		t.Fatalf("a follow-up after the reply steered: %+v (%v)", gm2, err)
	}
}
