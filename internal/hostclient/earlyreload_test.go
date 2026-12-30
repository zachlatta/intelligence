package hostclient

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

const earlyLane = "cccccccc-0000-4000-8000-00000000000"

// earlyRig is a host with leased Antigravity logins whose clock the test moves.
type earlyRig struct {
	*testing.T
	d      *paseotest.Daemon
	w      *Watcher
	offset atomic.Int64
}

func newEarlyRig(t *testing.T) *earlyRig {
	t.Helper()
	return newEarlyRigWith(t, nil)
}

// newEarlyRigWith is newEarlyRig with set applied to its host client before that runs.
func newEarlyRigWith(t *testing.T, set func(w *Watcher)) *earlyRig {
	t.Helper()
	r := &earlyRig{T: t, d: daemon(t)}
	r.d.SetAgents()
	r.w = &Watcher{
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: r.d.URL(), Token: tok, ClientID: "test"})
		},
		RetryEvery: 50 * time.Millisecond, TurnPoll: 20 * time.Millisecond,
		BotsDir: filepath.Join(t.TempDir(), "bots"), Credentials: &devboxsecrets.Dir{Path: t.TempDir()},
		Now:        func() time.Time { return time.Now().Add(time.Duration(r.offset.Load())) },
		earlyGrace: 80 * time.Millisecond, logf: func(string, ...any) {},
	}
	if set != nil {
		set(r.w)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.w.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, r.w, "connected", func(s PaseoStatus) bool { return s.Connected })
	return r
}

func (r *earlyRig) args(lane int, extra map[string]any) string {
	a := map[string]any{"provider": "antigravity", "model": "gemini-4-neon", "laneId": fmt.Sprint(earlyLane, lane),
		"labels": map[string]string{BotTurnKindLabel: "message"}}
	maps.Copy(a, extra)
	return botStartArgs(r.T, nil, a)
}

// agent starts lane's agent, whose turn then runs.
func (r *earlyRig) agent(lane int, extra map[string]any) string {
	r.Helper()
	res, err := r.w.Execute(r.Context(), Command{ID: fmt.Sprint("first-", lane, extra), Kind: BotTurnStartKind, Args: json.RawMessage(r.args(lane, extra))})
	if err != nil {
		r.Fatal(err)
	}
	agentIs(r.T, r.w, res.AgentID, "running")
	return res.AgentID
}

func (r *earlyRig) move(agent, status string) {
	r.Helper()
	r.d.MoveAgent(agent, status)
	agentIs(r.T, r.w, agent, status)
}

// turn gives lane's warm agent its next turn.
func (r *earlyRig) turn(id string, lane int, agent string) (CommandResult, time.Duration) {
	r.Helper()
	began := time.Now()
	res, err := r.w.Execute(r.Context(), Command{ID: id, Kind: BotTurnStartKind, Args: json.RawMessage(r.args(lane, map[string]any{"reuseAgentId": agent}))})
	if err != nil {
		r.Fatal(err)
	}
	return res, time.Since(began)
}

func (r *earlyRig) reloads() []string {
	var out []string
	for _, m := range r.d.Requests("refresh_agent_request") {
		out = append(out, fmt.Sprint(m["agentId"]))
	}
	return out
}

// awaitReload returns as soon as the daemon has been asked for n reloads.
func (r *earlyRig) awaitReload(n int) {
	r.Helper()
	for deadline := time.Now().Add(3 * time.Second); len(r.reloads()) < n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			r.Fatalf("reloads = %v, want %d", r.reloads(), n)
		}
	}
}

func (r *earlyRig) wantReloads(what string, n int) {
	r.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(r.reloads()) < n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // past earlyGrace: no more come
	if got := r.reloads(); len(got) != n {
		r.Fatalf("%s: reloads = %v, want %d", what, got, n)
	}
}

// A rotation can happen while the host is disconnected, when its list of agents is empty.
func TestReconnectRecoversMissedEarlyReload(t *testing.T) {
	t.Parallel()
	r := newEarlyRig(t)
	id := r.agent(1, nil)
	r.d.WriteTo(id, time.Now().Add(-10*time.Minute))
	r.move(id, "idle")
	busyID := r.agent(2, nil)
	r.d.WriteTo(busyID, time.Now().Add(-10*time.Minute))
	const delay = 250 * time.Millisecond
	r.d.Delay("refresh_agent_request", delay)
	w := &Watcher{Dial: r.w.Dial, BotsDir: r.w.BotsDir, Credentials: r.w.Credentials, earlyGrace: 50 * time.Millisecond}
	w.NoteAntigravityRotated()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	r.awaitReload(1)
	for deadline := time.Now().Add(3 * time.Second); w.antigravityAgentStale(id); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("missed reload never finished")
		}
	}
	res, err := w.Execute(ctx, Command{ID: "resumed", Kind: BotTurnStartKind, Args: json.RawMessage(r.args(1, map[string]any{"reuseAgentId": id}))})
	if err != nil || !res.Reused || res.BotStart.ReloadReason != ReloadNone || res.BotStart.ReloadMs != 0 || !slices.Equal(r.reloads(), []string{id}) {
		t.Fatalf("start = %+v, err %v, reloads %v", res.BotStart, err, r.reloads())
	}
	t.Logf("reload of %v completed before dispatch, start took %dms", delay, res.BotStart.TotalMs)
}

func TestRotationReloadsAWarmBotAgentBeforeItsNextTurn(t *testing.T) {
	t.Parallel()
	const reload = 400 * time.Millisecond
	r := newEarlyRig(t)
	id := r.agent(1, nil)
	r.move(id, "idle")
	r.d.Delay("refresh_agent_request", reload)
	r.w.NoteAntigravityRotated()
	r.wantReloads("after a rotation", 1)
	time.Sleep(reload)
	res, after := r.turn("t2", 1, id)
	if !res.Reused || after >= reload {
		t.Fatalf("the turn after an early reload = %+v, in %s", res, after)
	}
	r.wantReloads("the turn itself reloads nothing", 1)

	// An agent an older server started carries no turn kind: it is reloaded with its turn, as before.
	old := newEarlyRig(t)
	oldID := old.agent(1, map[string]any{"labels": map[string]string{}})
	old.move(oldID, "idle")
	old.d.Delay("refresh_agent_request", reload)
	old.w.NoteAntigravityRotated()
	old.wantReloads("no turn kind", 0)
	res, before := old.turn("t2", 1, oldID)
	if !res.Reused || before < reload {
		t.Fatalf("a stale agent's turn = %+v, in %s", res, before)
	}
	old.wantReloads("the turn's own", 1)
	t.Logf("a stale warm agent whose reload takes %s: its turn's start took %s without the early reload, %s after it",
		reload, before.Round(time.Millisecond), after.Round(time.Millisecond))
}

// In gateway mode an agent's environment names its bot and lane's relay route. It is reloaded early all the same, and its next
// turn goes on with it: the route is the same for every turn of the lane.
func TestAnAgentWithARelayRouteIsReloadedEarly(t *testing.T) {
	t.Parallel()
	env, err := GatewayAgentEnv("127.0.0.1:13128", "https://intelligence.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	r := newEarlyRigWith(t, func(w *Watcher) { w.AgentEnv, w.GatewayRelayAddr = env, "127.0.0.1:13128" })
	id := r.agent(1, nil)
	sent, _ := r.d.Requests("agent.create.request")[0]["env"].(map[string]any)
	if want := (botLane{testBotID, fmt.Sprint(earlyLane, 1)}).key(); sent[sandbox.BotRouteEnv] != want {
		t.Fatalf("the agent's route = %v, want %s", sent[sandbox.BotRouteEnv], want)
	}
	r.move(id, "idle")
	r.w.NoteAntigravityRotated()
	r.wantReloads("after a rotation", 1)
	if res, _ := r.turn("t2", 1, id); !res.Reused {
		t.Fatalf("the next turn = %+v, want it to go on with the agent", res)
	}
	r.wantReloads("the turn itself reloads nothing", 1)
}

func TestRotationWhileATurnRunsReloadsAtItsEnd(t *testing.T) {
	t.Parallel()
	r := newEarlyRig(t)
	id := r.agent(1, nil)
	r.w.NoteAntigravityRotated()
	r.wantReloads("while the turn runs", 0)
	r.move(id, "initializing")
	r.w.NoteAntigravityRotated()
	r.wantReloads("while it initializes", 0)
	r.move(id, "running")
	r.move(id, "idle")
	r.wantReloads("once the turn ended", 1)

	// A turn during which nothing rotated is followed by no reload.
	r.turn("t2", 1, id)
	r.move(id, "idle")
	r.wantReloads("after a turn with no rotation", 1)
}

// The daemon's own state decides, not what the host last heard.
func TestEarlyReloadChecksTheLiveState(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"running", "initializing", "closed", "error"} {
		r := newEarlyRig(t)
		id := r.agent(1, nil)
		r.move(id, "idle")
		ag := maps.Clone(r.d.Requests("agent.create.request")[0])
		r.d.SetAgents(map[string]any{"id": id, "provider": "antigravity", "status": status, "labels": ag["labels"],
			"cwd": ag["config"].(map[string]any)["cwd"]}) // tells no one
		seen := len(r.d.Requests("fetch_agent_request"))
		r.w.NoteAntigravityRotated()
		r.wantReloads("live "+status, 0)
		if len(r.d.Requests("fetch_agent_request")) == seen {
			t.Errorf("%s: the daemon was not asked", status)
		}
	}
}

func TestTurnDuringAnEarlyReloadWaitsOnlyForItsRest(t *testing.T) {
	t.Parallel()
	const reload = 1500 * time.Millisecond
	r := newEarlyRig(t)
	id := r.agent(1, nil)
	r.move(id, "idle")
	r.d.Delay("refresh_agent_request", reload)
	r.w.NoteAntigravityRotated()
	r.awaitReload(1)
	time.Sleep(reload / 3)
	var users atomic.Int64
	time.AfterFunc(reload/3, func() {
		r.w.mu.Lock()
		defer r.w.mu.Unlock()
		if e := r.w.agentLocks[id]; e != nil {
			users.Store(int64(e.refs))
		}
	})
	res, took := r.turn("t2", 1, id)
	if n := users.Load(); n != 2 {
		t.Errorf("%d hold or wait for the agent's lock during the reload, want it and the turn", n)
	}
	if !res.Reused || res.AgentID != id || took >= reload {
		t.Fatalf("the turn = %+v in %s, want it in the same agent after less than %s", res, took, reload)
	}
	r.wantReloads("one reload serves both", 1)
	if n := len(r.d.Requests("send_agent_message_request")); n != 1 {
		t.Fatalf("the turn was sent %d times", n)
	}
}

func TestFailedEarlyReloadLosesNoTurn(t *testing.T) {
	t.Parallel()
	const reload = 1500 * time.Millisecond
	r := newEarlyRig(t)
	id := r.agent(1, nil)
	r.move(id, "idle")
	r.d.FailRequest("refresh_agent_request", "no")
	r.w.NoteAntigravityRotated()
	r.wantReloads("a failed reload is not repeated by itself", 1)

	// The next turn finds the agent still stale, and reloads it as before.
	r.d.FailRequest("refresh_agent_request", "")
	if res, _ := r.turn("t2", 1, id); !res.Reused {
		t.Fatalf("the turn after a failed early reload = %+v", res)
	}
	r.wantReloads("the turn's own", 2)

	// A turn that waited for the reload that failed takes that as its own: it starts a new agent
	// rather than waiting for a second reload.
	r.move(id, "idle")
	r.d.FailRequest("refresh_agent_request", "no")
	r.d.Delay("refresh_agent_request", reload)
	r.w.NoteAntigravityRotated()
	r.awaitReload(3)
	time.Sleep(reload / 3)
	res, took := r.turn("t3", 1, id)
	if res.Reused || res.AgentID == id || res.ReuseSkipReason != "refresh_failed" || took >= reload {
		t.Fatalf("the turn during a failing early reload = %+v in %s", res, took)
	}
	r.wantReloads("no second reload", 3)
	if n := len(r.d.Requests("send_agent_message_request")); n != 1 { // t2's alone
		t.Fatalf("sends = %d, want 1", n)
	}
	if n := len(r.d.Requests("agent.create.request")); n != 2 {
		t.Fatalf("creates = %d, want the first agent's and t3's", n)
	}
}

// The hour counts from the last turn's end, so reloads never keep an agent loaded by themselves.
func TestEarlyReloadsStopAnHourAfterTheLastTurn(t *testing.T) {
	t.Parallel()
	r := newEarlyRig(t)
	id := r.agent(1, nil)
	r.move(id, "idle")
	r.offset.Store(int64(20 * time.Minute))
	r.w.NoteAntigravityRotated()
	r.wantReloads("20 minutes after the turn", 1)
	r.offset.Store(int64(59 * time.Minute))
	r.w.NoteAntigravityRotated()
	r.wantReloads("59 minutes after the turn", 2)
	// What a reload shows is no turn, whoever asked for it.
	r.move(id, "initializing")
	r.move(id, "idle")
	for _, m := range []int{60, 100, 141} {
		r.offset.Store(int64(m) * int64(time.Minute))
		r.w.NoteAntigravityRotated()
		r.wantReloads(fmt.Sprint(m, " minutes after the turn"), 2)
	}
	// Its next turn opens it, and starts the hour again.
	if res, _ := r.turn("t2", 1, id); !res.Reused {
		t.Fatalf("start = %+v", res)
	}
	r.wantReloads("the turn's own", 3)
	r.move(id, "idle")
	r.w.NoteAntigravityRotated()
	r.wantReloads("after a new turn", 4)
}

func TestOnlyAgentsABotWouldGoOnWithAreReloadedEarly(t *testing.T) {
	t.Parallel()
	kind := func(k string) map[string]any {
		return map[string]any{"labels": map[string]string{BotTurnKindLabel: k}}
	}
	for name, tc := range map[string]struct {
		extra  map[string]any
		status string
		then   func(r *earlyRig, id string)
		want   int
	}{
		"a goal's":           {extra: kind("goal"), want: 1},
		"a routine's":        {extra: kind("routine")},
		"a heartbeat's":      {extra: kind("heartbeat")},
		"a topic's":          {extra: kind("comms")},
		"an isolated turn's": {extra: map[string]any{"isolatedSession": true}},
		"Claude's":           {extra: map[string]any{"provider": "claude", "model": "claude-opus-5-5"}},
		"closed":             {status: "closed"},
		"errored":            {status: "error"},
		"archived": {then: func(r *earlyRig, id string) {
			if _, err := execute(r.T, r.w, ArchiveAgentKind, `{"agentId":"`+id+`"}`); err != nil {
				r.Fatal(err)
			}
		}},
		"replaced in its folder": {then: func(r *earlyRig, _ string) {
			newer, at := r.agent(1, map[string]any{"model": "gemini-4-neon-high"}), time.Now().Truncate(time.Millisecond)
			r.d.WriteTo(newer, at)
			eventually(r.T, r.w, "the newer agent's message", func(s PaseoStatus) bool {
				return slices.ContainsFunc(s.Agents, func(a Agent) bool { return a.ID == newer && a.LastUserMessageAt.Equal(at) })
			})
		}},
		"launched with another environment": {then: func(r *earlyRig, id string) {
			r.d.MoveAgent(id, "running")
			if err := paseoLabels(r, id, map[string]string{botEnvHashLabel: "0000000000000000"}); err != nil {
				r.Fatal(err)
			}
			r.d.MoveAgent(id, "idle")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newEarlyRig(t)
			id := r.agent(1, tc.extra)
			r.move(id, "idle")
			if tc.status != "" {
				r.move(id, tc.status)
			}
			if tc.then != nil {
				tc.then(r, id)
			}
			r.w.NoteAntigravityRotated()
			r.wantReloads(name, tc.want)
		})
	}
}

func paseoLabels(r *earlyRig, id string, labels map[string]string) error {
	r.w.mu.Lock()
	c := r.w.client
	r.w.mu.Unlock()
	return c.SetAgentLabels(r.Context(), id, labels)
}

func TestTheNextTurnGoesBeforeAnEarlyReload(t *testing.T) {
	t.Parallel()
	const grace = time.Second // long enough for the turn to come within it on a busy machine
	r := newEarlyRig(t)
	id := r.agent(1, nil)
	r.w.mu.Lock()
	r.w.earlyGrace = grace
	r.w.mu.Unlock()
	r.w.NoteAntigravityRotated()
	r.move(id, "idle") // its reload waits the grace
	if res, took := r.turn("t2", 1, id); !res.Reused || took >= grace {
		t.Fatalf("the next turn = %+v in %s, want it to go first", res, took)
	}
	time.Sleep(grace)
	r.wantReloads("the turn's own alone", 1)

	// A start still writing its files, before it has the agent's lock, goes first too.
	r.w.NoteAntigravityRotated()
	defer r.w.noteBotStart(id)()
	r.move(id, "idle")
	time.Sleep(grace)
	r.wantReloads("while a start is under way", 1)
}

// The wait counts from the newest turn's end, also when the agent was queued at an earlier one's.
func TestASecondTurnPutsOffAQueuedEarlyReload(t *testing.T) {
	t.Parallel()
	for name, second := range map[string]func(r *earlyRig, id string){
		// The agent woke by itself, or was written to in Paseo: the host started no turn.
		"a turn of its own": func(r *earlyRig, id string) { r.move(id, "running") },
		"the login rotates again during a bot turn": func(r *earlyRig, id string) {
			r.turn("t2", 1, id) // reloads the agent, which is then stale again
			agentIs(r.T, r.w, id, "running")
			r.w.NoteAntigravityRotated()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const grace = 2 * time.Second
			r := newEarlyRig(t)
			id := r.agent(1, nil)
			r.w.mu.Lock()
			r.w.earlyGrace = grace
			r.w.mu.Unlock()
			r.w.NoteAntigravityRotated()
			r.move(id, "idle") // queued for a grace from now
			time.Sleep(grace / 2)
			second(r, id)
			before := len(r.reloads())
			ended := time.Now()
			r.move(id, "idle")
			for len(r.reloads()) == before {
				if time.Since(ended) > 3*grace {
					t.Fatal("the agent was never reloaded")
				}
				time.Sleep(time.Millisecond)
			}
			if waited := time.Since(ended); waited < grace {
				t.Fatalf("reloaded %s after the second turn's end, want at least %s", waited, grace)
			}
			r.wantReloads("once", before+1)
		})
	}
}

// A turn may come and go while the host asks the daemon for the agent's state.
func TestATurnDuringTheLiveCheckPutsOffTheEarlyReload(t *testing.T) {
	t.Parallel()
	const grace = time.Second
	r := newEarlyRig(t)
	id := r.agent(1, nil)
	r.move(id, "idle")
	r.w.mu.Lock()
	r.w.earlyGrace = grace
	r.w.mu.Unlock()
	time.Sleep(grace)
	r.d.Delay("fetch_agent_request", 600*time.Millisecond)
	seen := len(r.d.Requests("fetch_agent_request"))
	r.w.NoteAntigravityRotated()
	for len(r.d.Requests("fetch_agent_request")) == seen {
		time.Sleep(time.Millisecond)
	}
	r.move(id, "running")
	ended := time.Now()
	r.move(id, "idle")
	r.awaitReload(1)
	if waited := time.Since(ended); waited < grace {
		t.Fatalf("reloaded %s after the turn's end, want at least %s", waited, grace)
	}
	r.wantReloads("once", 1)
}

// The daemon may know of a message the host has not heard of yet: that is no reason to ask it over and over.
func TestAMessageOnlyTheDaemonKnowsPutsOffTheEarlyReload(t *testing.T) {
	t.Parallel()
	const grace = time.Second
	r := newEarlyRig(t)
	id := r.agent(1, nil)
	r.move(id, "idle")
	r.w.mu.Lock()
	r.w.earlyGrace = grace
	r.w.mu.Unlock()
	time.Sleep(grace)
	req := r.d.Requests("agent.create.request")[0]
	at := time.Now()
	r.d.SetAgents(map[string]any{"id": id, "provider": "antigravity", "status": "idle", "labels": req["labels"],
		"cwd": req["config"].(map[string]any)["cwd"], "lastUserMessageAt": at.UTC().Format(time.RFC3339Nano)}) // tells no one
	seen := len(r.d.Requests("fetch_agent_request"))
	r.w.NoteAntigravityRotated()
	r.awaitReload(1)
	if waited := time.Since(at); waited < grace {
		t.Fatalf("reloaded %s after the message, want at least %s", waited, grace)
	}
	if n := len(r.d.Requests("fetch_agent_request")) - seen; n != 2 {
		t.Fatalf("asked for the agent %d times, want 2", n)
	}
}

func TestEarlyReloadsGoOneAtATime(t *testing.T) {
	t.Parallel()
	r := newEarlyRig(t)
	const agents = 4
	for i := range agents {
		r.move(r.agent(i+1, nil), "idle")
	}
	r.d.Delay("refresh_agent_request", 60*time.Millisecond)
	r.w.NoteAntigravityRotated()
	most := 0
	for deadline := time.Now().Add(3 * time.Second); len(r.reloads()) < agents && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		r.w.mu.Lock()
		most = max(most, len(r.w.early))
		r.w.mu.Unlock()
	}
	r.wantReloads("every warm agent", agents)
	if most != 1 {
		t.Fatalf("%d reloads at once, want 1", most)
	}
}
