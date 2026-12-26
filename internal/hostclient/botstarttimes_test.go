package hostclient

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

// startWarm runs a bot turn that continues agent.
func startWarm(t *testing.T, w *Watcher, id, agent string, extra map[string]any) CommandResult {
	t.Helper()
	args := map[string]any{"reuseAgentId": agent}
	for k, v := range extra {
		args[k] = v
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := w.Execute(ctx, Command{ID: id, Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil, args))})
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	if res.BotStart == nil {
		t.Fatalf("%s: the result has no botStart: %+v", id, res)
	}
	return res
}

func TestBotTurnStartRecordsHowLongEachStepTook(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	d.Delay("agent.create.request", 60*time.Millisecond)
	first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"MEMORY.md": "m"}, nil))
	if err != nil {
		t.Fatal(err)
	}
	b := first.BotStart
	if b == nil || b.CreateMs < 60 || b.SendMs != 0 || b.TotalMs < b.CreateMs || b.ReloadReason != ReloadNone || b.IdleMs != nil {
		t.Fatalf("a new agent's start = %+v, want its create time, no reload and no idle time", b)
	}

	d.MoveAgent(first.AgentID, "closed")
	agentIs(t, w, first.AgentID, "closed")
	d.Delay("fetch_agent_request", 20*time.Millisecond)
	d.Delay("refresh_agent_request", 80*time.Millisecond)
	d.Delay("send_agent_message_request", 40*time.Millisecond)
	unlock, err := w.lockAgent(t.Context(), first.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	go func() { // hold the lock for 50 ms from when the turn waits for it
		defer unlock()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			w.mu.Lock()
			waits := w.agentLocks[first.AgentID].refs > 1
			w.mu.Unlock()
			if waits {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}()
	b = startWarm(t, w, "warm", first.AgentID, nil).BotStart
	if b.LockMs < 30 || b.InspectMs < 40 || b.ReloadMs < 80 || b.SendMs < 40 || b.CreateMs != 0 {
		t.Errorf("a warm start = %+v, want lock, inspect, reload and send apart", b)
	}
	if sum := b.FilesMs + b.ConnectMs + b.LockMs + b.InspectMs + b.ReloadMs + b.SendMs; b.TotalMs < sum {
		t.Errorf("total %d ms is less than its steps' %d", b.TotalMs, sum)
	}
}

func TestBotTurnStartSaysWhyItReloaded(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	w.Credentials = &devboxsecrets.Dir{Path: t.TempDir()}
	agy := map[string]any{"provider": "antigravity", "model": "gemini-4-neon"}
	first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, nil, agy))
	if err != nil {
		t.Fatal(err)
	}
	id := first.AgentID
	for _, tc := range []struct {
		want  string
		setup func()
	}{
		{ReloadNone, func() { d.MoveAgent(id, "idle"); agentIs(t, w, id, "idle") }},
		{ReloadStale, func() { d.MoveAgent(id, "idle"); agentIs(t, w, id, "idle"); w.NoteAntigravityRotated() }},
		{ReloadClosed, func() { d.MoveAgent(id, "closed"); agentIs(t, w, id, "closed") }},
		{ReloadClosed, func() { d.MoveAgent(id, "closed"); agentIs(t, w, id, "closed"); w.NoteAntigravityRotated() }},
		{ReloadArchived, func() {
			if _, err := execute(t, w, ArchiveAgentKind, `{"agentId":"`+id+`"}`); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		tc.setup()
		res := startWarm(t, w, "turn-"+tc.want, id, agy)
		if !res.Reused || res.BotStart.ReloadReason != tc.want {
			t.Errorf("reload reason = %q (reused %v), want %q", res.BotStart.ReloadReason, res.Reused, tc.want)
		}
	}
	// An agent in Paseo's error state is replaced, not reloaded: the reason says why this start was slow.
	d.MoveAgent(id, "error")
	res := startWarm(t, w, "turn-errored", id, agy)
	if res.Reused || res.BotStart.ReloadReason != ReloadError || res.BotStart.ReloadMs != 0 || res.ReuseSkipReason != "agent_errored" {
		t.Errorf("an errored agent's start = %+v / %+v", res, res.BotStart)
	}
}

func TestBotTurnStartSaysHowLongItsAgentWasIdle(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	id := first.AgentID
	agentIs(t, w, id, "running")

	// It still runs: it was not idle.
	if b := startWarm(t, w, "steer", id, nil).BotStart; b.IdleMs != nil {
		t.Errorf("a running agent was idle %d ms", *b.IdleMs)
	}
	d.MoveAgent(id, "idle")
	agentIs(t, w, id, "idle")
	time.Sleep(60 * time.Millisecond)
	// A reload shows as initializing, then idle: no turn ended there.
	d.MoveAgent(id, "initializing")
	d.MoveAgent(id, "idle")
	agentIs(t, w, id, "idle")
	b := startWarm(t, w, "after-turn", id, nil).BotStart
	if b.IdleMs == nil || *b.IdleMs < 60 || *b.IdleMs > 5000 || b.IdleFrom != IdleFromTurnEnd {
		t.Fatalf("idle = %+v, want at least 60 ms since the turn's end", b)
	}

	// A host client that started after the turn ended counts from the turn's message instead, and says so.
	d.WriteTo(id, time.Now().Add(-10*time.Minute))
	d.MoveAgent(id, "idle")
	w2 := watcher(t, d)
	w2.BotsDir = w.BotsDir
	agentIs(t, w2, id, "idle")
	b = startWarm(t, w2, "after-restart", id, nil).BotStart
	if b.IdleMs == nil || *b.IdleMs < 9*60*1000 || b.IdleFrom != IdleFromLastMessage {
		t.Fatalf("idle after a restart = %+v, want about 10 minutes since the last message", b)
	}
}

func TestSlowBotTurnStartIsLoggedWithoutItsText(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	var mu sync.Mutex
	var lines []string
	w.logf = func(f string, a ...any) { mu.Lock(); lines = append(lines, fmt.Sprintf(f, a...)); mu.Unlock() }
	secret := map[string]any{"prompt": "PRIVATE-WORDS", "turnPrompt": "PRIVATE-WORDS", "title": "PRIVATE-WORDS"}
	first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"MEMORY.md": "PRIVATE-WORDS"}, secret))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 0 {
		t.Fatalf("a quick start was logged: %q", lines)
	}
	w.slowBotStart = 30 * time.Millisecond
	d.Delay("send_agent_message_request", 50*time.Millisecond)
	res := startWarm(t, w, "slow", first.AgentID, secret)
	mu.Lock()
	defer mu.Unlock()
	if len(lines) != 1 || !strings.Contains(lines[0], testTurnID) || !strings.Contains(lines[0], "send ") || !strings.Contains(lines[0], "reload none") {
		t.Fatalf("log = %q, want one line with the turn, its steps and its reload reason", lines)
	}
	b, _ := json.Marshal(res)
	if strings.Contains(lines[0]+string(b), "PRIVATE-WORDS") {
		t.Fatalf("message text in the log or the result: %q %s", lines[0], b)
	}
}

// A start that fails says how long it took too; an old server's reader of results, which knows none
// of the new fields, still reads the rest, and an old host's result has no botStart.
func TestBotStartTimesWithOldServersAndHosts(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	d.FailRequest("agent.create.request", "no")
	res := startBot(t, w, "fails", 5*time.Second, nil)
	if res.BotStart == nil || !res.NotStarted {
		t.Fatalf("a failed start = %+v", res)
	}
	d.FailRequest("agent.create.request", "")
	ok, err := execute(t, w, BotTurnStartKind, botStartArgs(t, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(ok)
	var old struct {
		AgentID     string `json:"agentId"`
		WorkspaceID string `json:"workspaceId"`
		Reused      bool   `json:"reused"`
	}
	if err := json.Unmarshal(b, &old); err != nil || old.AgentID != ok.AgentID || old.WorkspaceID != ok.WorkspaceID {
		t.Fatalf("an old server reads %s as %+v (%v)", b, old, err)
	}
	var fromOld CommandResult
	if err := json.Unmarshal([]byte(`{"agentId":"a","reused":true}`), &fromOld); err != nil || fromOld.BotStart != nil || !fromOld.Reused {
		t.Fatalf("an old host's result = %+v (%v)", fromOld, err)
	}
}
