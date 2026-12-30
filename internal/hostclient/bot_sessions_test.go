package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/promptcache"
	"github.com/zachlatta/intelligence/internal/runner"
)

const (
	testSession  = "0123abcd-0000-4000-8000-0000000b0901"
	otherSession = "0123abcd-0000-4000-8000-0000000b0902"
	sessionTurn  = "0123abcd-0000-4000-8000-0000000b0903"
	sessionLane  = "0123abcd-0000-4000-8000-0000000b0904"
)

// sessionContainers is a host's runner whose one container has the daemon d.
type sessionContainers struct {
	fakeBotContainers
	d *paseotest.Daemon

	mu       sync.Mutex
	kept     *runner.BotSession
	put      []string // turn:session
	drops    []string
	putErr   error
	keep     *runner.BotSession
	finished chan BotContainerFinish
}

func (f *sessionContainers) Paseo(ctx context.Context, _ string) (*paseo.Client, error) {
	return paseo.Dial(ctx, paseo.Target{URL: f.d.URL(), Token: tok, ClientID: "test"})
}

func (f *sessionContainers) FinishBotTurn(_ context.Context, _ string, x BotContainerFinish) error {
	f.finished <- x
	return nil
}

func (f *sessionContainers) PutBotSession(turn string, s runner.BotSession) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return f.putErr
	}
	if f.kept == nil || *f.kept != s {
		return runner.ErrNoBotSession
	}
	f.put, f.kept = append(f.put, turn+":"+s.SessionID), nil
	return nil
}

func (f *sessionContainers) KeepBotSession(s runner.BotSession) error { f.keep = &s; return nil }

func (f *sessionContainers) BotSessionKept(s runner.BotSession) (bool, string) {
	if f.keep == nil || *f.keep != s || len(f.removed) == 0 {
		return false, "too_large"
	}
	return true, ""
}

func (f *sessionContainers) DropBotSession(bot, lane, turn string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drops = append(f.drops, bot+"/"+lane+"/"+turn)
	return nil
}

func newSessionContainers(t *testing.T) (*sessionContainers, *Watcher) {
	d := paseotest.New(t, tok)
	d.Live()
	f := &sessionContainers{fakeBotContainers: fakeBotContainers{dir: t.TempDir()}, d: d, finished: make(chan BotContainerFinish, 4)}
	f.kept = &runner.BotSession{BotID: testBotID, LaneID: sessionLane, TurnID: sessionTurn, Provider: "claude", Model: "claude-opus-5-5", SessionID: testSession}
	d.OnImport(func(map[string]any) (map[string]any, []map[string]any, string) { return nil, oldTurns(), "" })
	return f, &Watcher{RunContainers: f, BotsDir: t.TempDir(), BotContainerPoll: 10 * time.Millisecond}
}

func oldTurns() []map[string]any {
	old := []map[string]any{paseotest.Entry(1, 1, paseotest.Message("user_message", "Turn one.")), paseotest.Entry(2, 2, paseotest.ToolCall("Bash", "completed")),
		paseotest.Entry(3, 3, paseotest.Message("assistant_message", "The old answer."))}
	for _, e := range old {
		e["turnId"] = ""
	}
	return old
}

// resumeArgs start a turn that is to go on with testSession.
func resumeArgs(t *testing.T, change func(container map[string]any)) string {
	c := map[string]any{"image": "ghcr.io/acme/runtime@sha256:x", "session": map[string]any{"laneId": sessionLane, "resume": map[string]any{"turnId": sessionTurn, "sessionId": testSession}}}
	if change != nil {
		change(c)
	}
	return botStartArgs(t, nil, map[string]any{"container": c, "thinking": "high"})
}

func (f *sessionContainers) finish(t *testing.T) BotContainerFinish {
	t.Helper()
	select {
	case x := <-f.finished:
		return x
	case <-time.After(30 * time.Second):
		t.Fatal("the turn never finished")
		return BotContainerFinish{}
	}
}

func TestAContainerTurnGoesOnWithItsLanesSession(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
	if err != nil || !res.Reused || res.ReuseSkipReason != "" || res.AgentID == "" {
		t.Fatalf("start = %+v, %v", res, err)
	}
	if want := []string{testTurnID + ":" + testSession}; !slices.Equal(f.put, want) {
		t.Errorf("put %v, want %v", f.put, want)
	}
	if n := len(f.d.Requests("agent.create.request")); n != 0 {
		t.Errorf("%d new agents beside it", n)
	}
	imp := f.d.Requests("import_agent_request")[0]
	if imp["cwd"] != runner.BotWorkDir || imp["providerHandleId"] != testSession || imp["labels"].(map[string]any)[botTurnLabel] != testTurnID {
		t.Errorf("import = %v", imp)
	}
	sent := f.d.Requests("send_agent_message_request")
	if len(sent) != 1 || sent[0]["text"] != "New turn." { // not the whole prompt
		t.Errorf("sent %v", sent)
	}
	f.d.Write(res.AgentID, paseotest.Message("assistant_message", "The new answer."))
	ag := f.d.Agents()[0]
	if ag["model"] != "claude-opus-5-5" || ag["thinkingOptionId"] != "high" || ag["currentModeId"] != "bypassPermissions" {
		t.Errorf("its settings = %v", ag)
	}
	f.setUsage(res.AgentID, 12_000.0, 200_000.0)
	f.d.MoveAgent(res.AgentID, "idle")
	got := f.finish(t)
	if got.Answer != "The new answer." || got.Error != "" || got.Session == nil || *got.Session != (runner.BotTurnSession{ID: testSession, ContextTokens: 12_000, ContextWindow: 200_000}) {
		t.Errorf("finish = %+v %+v", got, got.Session)
	}
}

type timedContainerStart struct{ *sessionContainers }

func (c timedContainerStart) Create(ctx context.Context, s runner.CreateSpec) (runner.CreateResult, error) {
	out, err := c.sessionContainers.Create(ctx, s)
	time.Sleep(10 * time.Millisecond)
	out.RunBegan = time.Now()
	time.Sleep(15 * time.Millisecond)
	out.RunEnded = time.Now()
	if s.BotSession && s.ResumeBot {
		out.StandbyMs = 11
	}
	time.Sleep(20 * time.Millisecond)
	return out, err
}

func TestContainerStartTimings(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	w.RunContainers = timedContainerStart{f}
	for _, step := range []string{"import_agent_request", "fetch_agent_timeline_request", "set_agent_mode_request", "send_agent_message_request"} {
		f.d.Delay(step, 15*time.Millisecond)
	}
	before := time.Now().UnixMilli()
	res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
	if err != nil || !res.Reused {
		t.Fatalf("resume: %v, reused %v", err, res.Reused)
	}
	if res.BotStart == nil {
		t.Fatal("missing botStart on a resumed container turn")
	}
	b, err := json.Marshal(res.BotStart)
	if err != nil {
		t.Fatal(err)
	}
	var times struct {
		Container       map[string]int64
		SendMs, TotalMs int64
	}
	if err := json.Unmarshal(b, &times); err != nil {
		t.Fatal(err)
	}
	c := times.Container
	if c["standbyMs"] != 11 {
		t.Fatalf("missing claim timing: %s", b)
	}
	if c["prepareMs"] < 10 || c["runMs"] < 15 || c["daemonMs"] < 20 || c["runEndedUnixMs"] < before+25 ||
		c["handoffUnixMs"] < c["runEndedUnixMs"]+65 {
		t.Fatalf("missing engine boundaries: %s", b)
	}
	if _, ok := c["sessionWriteMs"]; !ok || c["sessionImportMs"] < 15 || c["historyMs"] < 15 || c["settingsMs"] < 15 ||
		times.SendMs < 15 || times.TotalMs < 60 || c["startedUnixMs"] < before || c["handoffUnixMs"] < before+45 || c["handoffUnixMs"] > time.Now().UnixMilli() {
		t.Fatalf("incomplete timings: %s", b)
	}
	for _, private := range []string{"New turn.", "Turn one.", testSession, testTurnID, testBotID} {
		if strings.Contains(string(b), private) {
			t.Fatalf("turn data in botStart: %s", b)
		}
	}
	f.d.Write(res.AgentID, paseotest.Message("assistant_message", "Done."))
	f.d.MoveAgent(res.AgentID, "idle")
	f.finish(t)
}

func (f *sessionContainers) setUsage(agent string, tokens, window any) {
	for _, a := range f.d.Agents() {
		if a["id"] == agent {
			a["lastUsage"] = map[string]any{"contextWindowUsedTokens": tokens, "contextWindowMaxTokens": window}
			f.d.SetAgents(a)
		}
	}
}

// Whatever is wrong with the session, the same turn has a new agent with the whole prompt, once.
func TestAContainerTurnWhoseSessionIsNoGoodStartsAnew(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		spoil func(f *sessionContainers)
		why   string
	}{
		"gone":          {func(f *sessionContainers) { f.kept = nil }, skipSessionMissing},
		"another bot's": {func(f *sessionContainers) { f.kept.BotID = sessionTurn }, skipSessionMissing},
		"unreadable":    {func(f *sessionContainers) { f.putErr = errors.New("disk full") }, skipSessionPut},
		"refused":       {func(f *sessionContainers) { f.importAs(nil, nil, "no such session") }, skipImport},
		"import fails":  {func(f *sessionContainers) { f.d.FailRequest("import_agent_request", "unknown request") }, skipImport},
		"nothing in it": {func(f *sessionContainers) { f.importAs(nil, nil, "") }, skipWrongSession},
		"another session": {func(f *sessionContainers) {
			f.importAs(map[string]any{"persistence": map[string]any{"sessionId": otherSession}}, oldTurns(), "")
		}, skipWrongSession},
		"model refused":     {func(f *sessionContainers) { f.d.FailRequest("set_agent_model_request", "no such model") }, skipSettings},
		"mode refused":      {func(f *sessionContainers) { f.d.FailRequest("set_agent_mode_request", "no such mode") }, skipSettings},
		"message refused":   {func(f *sessionContainers) { f.d.FailRequest("send_agent_message_request", "it is gone") }, skipSend},
		"timeline refused":  {func(f *sessionContainers) { f.d.FailRequest("fetch_agent_timeline_request", "no") }, skipImport},
		"not even archived": {func(f *sessionContainers) { f.importAs(nil, nil, ""); f.d.FailRequest("archive_agent_request", "no") }, skipWrongSession},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, w := newSessionContainers(t)
			tc.spoil(f)
			res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
			if err != nil || res.Reused || res.ReuseSkipReason != tc.why || res.AgentID == "" {
				t.Fatalf("start = %+v, %v, want a new agent for %s", res, err, tc.why)
			}
			made := f.d.Requests("agent.create.request")
			if len(made) != 1 || !strings.Contains(made[0]["initialPrompt"].(string), "You are Chief.") {
				t.Fatalf("new agents = %v", made)
			}
			if len(f.removed) != 0 {
				t.Error("its container was removed")
			}
			if name == "timeline refused" {
				return
			}
			f.d.Write(res.AgentID, paseotest.Message("assistant_message", "The new answer."))
			f.d.MoveAgent(res.AgentID, "idle")
			if got := f.finish(t); got.Answer != "The new answer." || got.Error != "" {
				t.Errorf("finish = %+v", got)
			}
		})
	}
}

func (f *sessionContainers) importAs(agent map[string]any, timeline []map[string]any, refusal string) {
	f.d.OnImport(func(map[string]any) (map[string]any, []map[string]any, string) { return agent, timeline, refusal })
}

// A message whose delivery is unknown may be at work already: no second agent gets the turn.
func TestAContainerTurnIsNotStartedTwiceAfterAnUnknownSend(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	f.d.Delay("send_agent_message_request", time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { // it has the message, and has not said so
		for len(f.d.Requests("send_agent_message_request")) == 0 && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	res, err := w.Execute(ctx, Command{ID: "s", Kind: BotTurnStartKind, Args: json.RawMessage(resumeArgs(t, nil))})
	if err == nil || res.NotStarted || len(f.d.Requests("agent.create.request")) != 0 {
		t.Errorf("start = %+v, %v", res, err)
	}
	if len(f.removed) != 1 {
		t.Error("the container it may run in is still there")
	}
}

// A session that its provider will not go on with shows only once it has the message. The agent did nothing, so a new
// one does the whole turn.
func TestAContainerTurnWhoseSessionFailsAtItsFirstMessageStartsAnew(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(f *sessionContainers, agent string){
		"error": func(f *sessionContainers, agent string) {
			f.d.Write(agent, paseotest.Message("assistant_message", "[System Error] No conversation found"))
			f.d.MoveAgent(agent, "error")
		},
		"refused by the provider": func(f *sessionContainers, agent string) {
			f.d.Write(agent, paseotest.Message("assistant_message", "API Error: 400 messages.3: invalid"))
			f.d.MoveAgent(agent, "idle")
		},
		"the message is lost": func(f *sessionContainers, agent string) {
			f.d.SetTimeline(agent, "e-"+agent, oldTurns()...)
			f.d.MoveAgent(agent, "idle")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, w := newSessionContainers(t)
			res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
			if err != nil || !res.Reused {
				t.Fatalf("start = %+v, %v", res, err)
			}
			fail(f, res.AgentID)
			var next string
			for deadline := time.Now().Add(30 * time.Second); next == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				for _, a := range f.d.Agents() {
					if id := a["id"].(string); id != res.AgentID {
						next = id
					}
				}
			}
			if next == "" {
				t.Fatal("no new agent")
			}
			made := f.d.Requests("agent.create.request")
			if len(made) != 1 || !strings.Contains(made[0]["initialPrompt"].(string), "You are Chief.") {
				t.Fatalf("new agents = %v", made)
			}
			if f.d.AgentStatus(res.AgentID) != "" {
				t.Error("the first agent is still there")
			}
			f.d.Write(next, paseotest.Message("assistant_message", "The new answer."))
			f.d.MoveAgent(next, "idle")
			got := f.finish(t)
			if got.Answer != "The new answer." || got.Error != "" || got.Session == nil || got.Session.AgentID != next || got.Session.ResumeFailed != skipSessionFailed {
				t.Errorf("finish = %+v %+v", got, got.Session)
			}
		})
	}
}

// An agent that did something is never followed by another in the same turn, and one that starts anew does so once.
func TestAContainerTurnThatDidSomethingIsNotDoneTwice(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	f.d.Write(res.AgentID, paseotest.ToolCall("Bash", "completed"))
	f.d.MoveAgent(res.AgentID, "error")
	got := f.finish(t)
	if got.Error != BotAgentErrored || len(f.d.Requests("agent.create.request")) != 0 || got.Session != nil {
		t.Errorf("finish = %+v, %d new agents", got, len(f.d.Requests("agent.create.request")))
	}
}

func TestAContainerTurnStartsAnewOnlyOnce(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	f.d.RefuseCreateAgent(func(map[string]any) string { return "provider unavailable" })
	f.d.MoveAgent(res.AgentID, "error")
	if got := f.finish(t); !strings.Contains(got.Error, "provider unavailable") || got.Session == nil || got.Session.ResumeFailed == "" {
		t.Errorf("finish = %+v", got)
	}
}

// A timeline counted anew has the turns before among its entries: their answers are not this turn's.
func TestAResumedTimelineCountedAnewHasOnlyTheTurnsOwn(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	f.d.SetTimeline(res.AgentID, "another", append(oldTurns(), paseotest.Entry(4, 4, paseotest.Message("user_message", "New turn.")))...)
	f.d.MoveAgent(res.AgentID, "idle")
	if got := f.finish(t); got.Answer != "" || got.Error != "" {
		t.Errorf("finish = %+v", got)
	}
}

// A turn that is to leave a session but go on with none begins one, and what its lane had goes.
func TestAContainerTurnThatBeginsASession(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, func(c map[string]any) { c["session"] = map[string]any{"laneId": sessionLane} }))
	if err != nil || res.Reused || res.ReuseSkipReason != "" {
		t.Fatalf("start = %+v, %v", res, err)
	}
	if len(f.put) != 0 || !slices.Contains(f.drops, testBotID+"/"+sessionLane+"/") {
		t.Errorf("put %v, dropped %v", f.put, f.drops)
	}
	f.d.Write(res.AgentID, paseotest.Message("assistant_message", "Hi."))
	f.d.MoveAgent(res.AgentID, "idle")
	if got := f.finish(t); got.Answer != "Hi." || got.Session != nil { // this agent's session and context are not known
		t.Errorf("finish = %+v %+v", got, got.Session)
	}
}

// A server that asks for no session gets none, nor any field it does not know.
func TestAContainerTurnOfAnOlderServerIsAsBefore(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, func(c map[string]any) { delete(c, "session") }))
	if err != nil || res.Reused {
		t.Fatalf("start = %+v, %v", res, err)
	}
	f.setUsage(res.AgentID, 1000.0, 2000.0)
	f.d.MoveAgent(res.AgentID, "idle")
	if got := f.finish(t); got.Session != nil || len(f.drops)+len(f.put) != 0 {
		t.Errorf("finish = %+v, drops %v", got, f.drops)
	}
}

func TestACollectKeepsTheSessionAsTheContainerGoes(t *testing.T) {
	t.Parallel()
	collect := func(f *sessionContainers, w *Watcher, extra string) CommandResult {
		t.Helper()
		res, err := execute(t, w, BotWorkspaceCollectKind, `{"botId":"`+testBotID+`","turnId":"`+testTurnID+`","container":true`+extra+`}`)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	keep := `,"keepSession":{"laneId":"` + sessionLane + `","provider":"claude","model":"m","sessionId":"` + testSession + `"}`
	f, w := newSessionContainers(t)
	if res := collect(f, w, keep); res.BotSession == nil || !res.BotSession.Kept {
		t.Errorf("result = %+v", res.BotSession)
	}
	f, w = newSessionContainers(t)
	if res := collect(f, w, ""); res.BotSession != nil || f.keep != nil {
		t.Errorf("kept unasked: %+v", res.BotSession)
	}
	if res := collect(f, w, keep+`,"discard":true`); res.BotSession != nil || f.keep != nil {
		t.Errorf("a canceled turn's was kept: %+v", res.BotSession)
	}
	if res := collect(f, &Watcher{RunContainers: &fakeBotContainers{dir: t.TempDir()}}, keep); res.BotSession == nil || res.BotSession.Kept {
		t.Errorf("by a host that keeps none: %+v", res.BotSession)
	}
}

func TestDropBotSessionCommand(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	if _, err := execute(t, w, BotSessionDropKind, `{"botId":"`+testBotID+`","lane":"`+sessionLane+`","turnId":"`+sessionTurn+`"}`); err != nil {
		t.Fatal(err)
	}
	if want := []string{testBotID + "/" + sessionLane + "/" + sessionTurn}; !slices.Equal(f.drops, want) {
		t.Errorf("drops %v", f.drops)
	}
	// A host whose runner is off now may still have the file, and cannot delete it.
	w.RunContainers = nil
	if _, err := execute(t, w, BotSessionDropKind, `{"botId":"`+testBotID+`","lane":"`+sessionLane+`","turnId":"`+sessionTurn+`"}`); err == nil || !strings.Contains(err.Error(), "HOST_RUNNER") {
		t.Errorf("with no runner: %v", err)
	}
}

func TestParseBotSessionArgs(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(a, c map[string]any){
		"isolated":       func(a, _ map[string]any) { a["isolatedSession"] = true },
		"no turn prompt": func(a, _ map[string]any) { a["turnPrompt"] = " " },
		"a path as lane": func(_, c map[string]any) { c["session"].(map[string]any)["laneId"] = "../x" },
		"no session id": func(_, c map[string]any) {
			c["session"].(map[string]any)["resume"] = map[string]any{"turnId": sessionTurn}
		},
		"an unknown word": func(_, c map[string]any) { c["session"].(map[string]any)["fromTheFuture"] = 1 },
	} {
		var a map[string]any
		if err := json.Unmarshal([]byte(resumeArgs(t, nil)), &a); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseCommand(BotTurnStartKind, json.RawMessage(resumeArgs(t, nil))); err != nil {
			t.Fatal(err)
		}
		change(a, a["container"].(map[string]any))
		b, _ := json.Marshal(a)
		if _, err := ParseCommand(BotTurnStartKind, b); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	for _, args := range []string{
		`{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","keepSession":{"laneId":"` + sessionLane + `","provider":"claude","model":"m","sessionId":"` + testSession + `"}}`,
		`{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","container":true,"keepSession":{"laneId":"` + sessionLane + `","provider":"claude","model":"m","sessionId":"../x"}}`,
	} {
		if _, err := ParseCommand(BotWorkspaceCollectKind, json.RawMessage(args)); err == nil {
			t.Errorf("parsed %s", args)
		}
	}
	if _, err := ParseCommand(BotSessionDropKind, json.RawMessage(`{"botId":"`+testBotID+`","lane":"..","turnId":"`+sessionTurn+`"}`)); err == nil {
		t.Error("a drop of a path parsed")
	}
}

// Only a container turn whose session may go on pays for the long prompt cache.
func TestAContainerTurnsPromptCache(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		a    BotTurnStartArgs
		want string
	}{
		"on the host":    {BotTurnStartArgs{}, promptcache.Long},
		"isolated":       {BotTurnStartArgs{IsolatedSession: true}, promptcache.Short},
		"goes on":        {BotTurnStartArgs{Container: &BotContainerSpec{Session: &BotContainerSession{LaneID: sessionLane}}}, promptcache.Long},
		"ends with it":   {BotTurnStartArgs{Container: &BotContainerSpec{}}, promptcache.Short},
		"isolated there": {BotTurnStartArgs{IsolatedSession: true, Container: &BotContainerSpec{}}, promptcache.Short},
	} {
		tc.a.Provider = "claude"
		if got := botAgentEnv(tc.a, "/work/bot")[promptcache.MainEnv]; got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

func TestTokenCount(t *testing.T) {
	t.Parallel()
	for v, want := range map[float64]int64{0: 0, -5: 0, 199_999.9: 199_999, 200_000: 200_000, 1e300: 0} {
		if got := tokenCount(v); got != want {
			t.Errorf("%v: %d, want %d", v, got, want)
		}
	}
}

// An answer is not kept waiting: a container's agent that has answered and rests is done in about the time a host's own is.
func TestAContainerTurnsAnswerIsSentSoon(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	w.BotContainerPoll = 0
	res, err := execute(t, w, BotTurnStartKind, resumeArgs(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	f.d.Write(res.AgentID, paseotest.Message("assistant_message", "The new answer."))
	f.d.MoveAgent(res.AgentID, "idle")
	began := time.Now()
	if got := f.finish(t); got.Answer != "The new answer." {
		t.Fatalf("finish = %+v", got)
	}
	if d := time.Since(began); d > 8*time.Second {
		t.Fatalf("its answer was sent after %s", d)
	}
}

// An agent that is idle because it has not begun is not done.
func TestAContainerTurnThatHasNotBegunIsNotOver(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	w.BotContainerPoll = 200 * time.Millisecond
	res, err := execute(t, w, BotTurnStartKind, botStartArgs(t, nil, map[string]any{"container": map[string]any{"image": "ghcr.io/acme/runtime@sha256:x"}}))
	if err != nil {
		t.Fatal(err)
	}
	f.d.MoveAgent(res.AgentID, "idle")
	select {
	case got := <-f.finished:
		t.Fatalf("over before it began: %+v", got)
	case <-time.After(700 * time.Millisecond):
	}
	f.d.Write(res.AgentID, paseotest.Message("assistant_message", "The answer."))
	if got := f.finish(t); got.Answer != "The answer." {
		t.Fatalf("finish = %+v", got)
	}
}
