package bot

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// containerHost makes name an available, ready container host of account.
func (f *engineFixture) containerHost(account int64, name string) {
	f.t.Helper()
	f.host(account, name)
	f.exec(`UPDATE hosts SET runtime = 'container', stream_id = gen_random_uuid() WHERE name = $1`, name)
}

// publishImage publishes a runtime image. A newer image of a devbox is there too, which no container starts from.
func (f *engineFixture) publishImage() {
	f.t.Helper()
	f.exec(`INSERT INTO images (id, kind, ref, version, sha256, manifest, status, published_by, published_at)
		VALUES ('sha256:' || $1, 'runtime', 'ghcr.io/acme/intelligence-runtime@sha256:' || $1, 'test', $1, '{}', 'published', 'builder', now()),
			('v1', 'devbox', 'devbox/v1', 'v1', $1, '{}', 'active', 'builder', now() + interval '1 hour')`, strings.Repeat("b", 64))
}

// A container bot's turn goes to a ready container host as a bot_turn_start with its container:
// the newest runtime image, the bot's providers and the pdw route. With no image published the turn is tried again later; with no container
// host it waits; the reconciler leaves a running container turn to its host's watcher; its
// workspace sync collects the container.
func TestContainerLauncherStartsAndCollects(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.Container = ContainerLauncher{}
	sp := spec("boxed")
	sp.Runtime = RuntimeContainer
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		t.Fatal(err)
	}

	// No image yet: refused.
	f.containerHost(f.ann, "box-1")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Hi")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnQueued || turn.StartRetryAt == nil || !strings.Contains(turn.Error, "no runtime image") {
		t.Fatalf("imageless turn = %+v", turn)
	}

	// Only a paseo host: the turn waits.
	f.exec(`UPDATE hosts SET runtime = 'paseo' WHERE name = 'box-1'`)
	f.publishImage()
	m, err = f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Hi again")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnQueued {
		t.Fatalf("turn with no container host = %+v", turn)
	}

	f.exec(`UPDATE hosts SET runtime = 'container' WHERE name = 'box-1'`)
	f.pass()
	turn, _ := f.turn(m.TurnID)
	if turn.Status != TurnStarting || turn.Host != "box-1" {
		t.Fatalf("container turn = %+v", turn)
	}
	starts := f.commands(hostclient.BotTurnStartKind)
	a := startArgs(t, starts[len(starts)-1])
	if a.Container == nil || !strings.HasSuffix(a.Container.Image, "sha256:"+strings.Repeat("b", 64)) ||
		!slices.Equal(a.Container.Routes, []string{"pdw"}) || !slices.Equal(a.Container.Providers, []string{"claude"}) || a.ReuseAgentID != "" {
		t.Fatalf("container start = %+v %+v", a, a.Container)
	}
	if a.Container.ClaudeModels != nil { // the launcher knows no server version, so no host is known to take them
		t.Fatalf("container models = %+v", a.Container.ClaudeModels)
	}

	// Running: the reconciler leaves it alone (its agent is in the container, not the fleet).
	f.finish(starts[len(starts)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-c", WorkspaceID: "wks-c"}, "")
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning {
		t.Fatalf("running container turn after a pass = %+v", turn)
	}
	if _, err := f.s.Done(f.ctx, f.ann, "box-1", m.TurnID, "done"); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(doneWaitMax + time.Second)
	f.pass()
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	if len(collects) != 1 || !strings.Contains(string(collects[0].Args), `"container": true`) || collects[0].Host != "box-1" {
		t.Fatalf("collects = %+v", collects)
	}
}

// A container bot's gates, a scheduled slot's and a test's, saved or being written, go to a ready
// container host as a bot_gate_run with its container: the newest runtime image, the pdw route, no
// model provider and the bot's files as they are now. The verdict wakes the routine or does not.
func TestContainerGates(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.Container = ContainerLauncher{}
	f.e.GateTestWait = 10 * time.Second
	sp := spec("boxed")
	sp.Runtime = RuntimeContainer
	b, err := f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO bot_files (account_id, bot_id, path, content, sha256, origin_class) VALUES ($1, $2, 'state/seen.json', '{"n":1}', $3, 'owner')`,
		f.ann, b.ID, strings.Repeat("a", 64))
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "boxed", RoutineSpec{Name: str("PRs"), Instructions: str("Check PRs."),
		Every: str("15m"), GateCommand: str("./check")})
	if err != nil {
		t.Fatal(err)
	}
	// Neither a paseo host nor no image will do.
	f.host(f.ann, "plain")
	_, err = f.e.TestGate(f.ctx, f.ann, owner, "boxed", r.ID, "")
	wantStatus(t, err, 503)
	f.containerHost(f.ann, "box-1")
	_, err = f.e.TestGate(f.ctx, f.ann, owner, "boxed", r.ID, "")
	wantStatus(t, err, 409)
	f.publishImage()
	f.containerHost(f.ann, "box-2")

	check := func(c cmd, host, command string) {
		t.Helper()
		var a hostclient.BotGateRunArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			t.Fatal(err)
		}
		if a.Container == nil || c.Host != host || a.Command != command || a.BotID != b.ID || a.LaneID != "" ||
			!strings.HasSuffix(a.Container.Image, "sha256:"+strings.Repeat("b", 64)) || len(a.Container.Providers) != 0 ||
			!slices.Equal(a.Container.Routes, []string{"pdw"}) || a.Container.TTLSeconds != 120 {
			t.Fatalf("gate on %s = %+v %+v", c.Host, a, a.Container)
		}
		if !slices.ContainsFunc(a.Files, func(f hostclient.BotFile) bool { return f.Path == "state/seen.json" && f.Content == `{"n":1}` }) {
			t.Fatalf("gate files = %+v", a.Files)
		}
		if _, err := hostclient.ParseCommand(hostclient.BotGateRunKind, c.Args); err != nil {
			t.Fatalf("the host refuses it: %v", err)
		}
	}
	for i, g := range []hostclient.BotGateResult{{ValidJSON: true, Summary: "quiet"}, {ValidJSON: true, WakeAgent: true, Summary: "1 new"}} {
		f.clock.Add(16 * time.Minute)
		f.exec(`UPDATE hosts SET last_seen = $1`, f.clock.Now())
		if i == 1 {
			f.exec(`UPDATE bot_routines SET gate_good_host = 'box-2' WHERE id = $1`, r.ID) // preferred
		}
		f.pass()
		gates := f.commands(hostclient.BotGateRunKind)
		if len(gates) != i+1 {
			t.Fatalf("slot %d: %d gates", i, len(gates))
		}
		check(gates[i], []string{"box-1", "box-2"}[i], "./check")
		f.finish(gates[i].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &g}, "")
		if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID); n != i {
			t.Fatalf("slot %d: %d turns", i, n)
		}
	}

	f.answerGateTests(hostclient.BotGateResult{ValidJSON: true, WakeAgent: true, Summary: "2 new"})
	for i, c := range [][2]string{{r.ID, ""}, {"", "./draft"}} {
		f.clock.Add(time.Second)
		res, err := f.e.TestGate(f.ctx, f.ann, owner, "boxed", c[0], c[1])
		if err != nil || !res.OK || !res.WakeAgent || res.Summary != "2 new" {
			t.Fatalf("test %d = %+v (%v)", i, res, err)
		}
		gates := f.commands(hostclient.BotGateRunKind)
		check(gates[2+i], res.Host, []string{"./check", "./draft"}[i])
	}

	// The bot's own host and no other, when it has one.
	f.exec(`UPDATE bots SET host = 'plain' WHERE id = $1`, b.ID)
	_, err = f.e.TestGate(f.ctx, f.ann, owner, "boxed", "", "./draft")
	wantStatus(t, err, 503)
	f.exec(`UPDATE bots SET host = 'box-2' WHERE id = $1`, b.ID)
	if res, err := f.e.TestGate(f.ctx, f.ann, owner, "boxed", "", "./draft"); err != nil || res.Host != "box-2" {
		t.Fatalf("on its own host = %+v (%v)", res, err)
	}
	if w, ew := f.e.gateTestWait(RuntimePaseo), f.e.gateTestWait(RuntimeContainer); w != ew {
		t.Fatalf("a set wait is any runtime's: %s, %s", w, ew)
	}
	f.e.GateTestWait = 0
	if w := f.e.gateTestWait(RuntimeContainer); w <= f.e.gateTestWait(RuntimePaseo) {
		t.Fatalf("a container's gate test waits %s", w)
	}
}

// startOf and collectOf are the ids of turn's start and collect commands ("" for none).
func (f *engineFixture) startOf(turn string) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(start_command_id::text, '') FROM bot_turns WHERE id = $1`, turn).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *engineFixture) collectOf(turn string) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(collect_command_id::text, '') FROM bot_turns WHERE id = $1`, turn).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// A canceled container turn that reached a host has its container removed: once its start
// command has finished (so the removal never overtakes the container's creation), the engine
// queues bot_workspace_collect with container and discard, and what comes back is not synced. A
// turn canceled before any host took it queues nothing; archiving the bot does as canceling does.
func TestCanceledContainerTurnsRemoveTheirContainers(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.Container = ContainerLauncher{}
	f.containerHost(f.ann, "box-1")
	f.publishImage()
	sp := spec("boxed")
	sp.Runtime = RuntimeContainer
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		t.Fatal(err)
	}
	collects := func() []cmd { return f.commands(hostclient.BotWorkspaceCollectKind) }

	// Canceled while running.
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Hi")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-c", WorkspaceID: "wks-c"}, "")
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "boxed", m.TurnID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	cs := collects()
	if len(cs) != 1 || cs[0].Host != "box-1" || !strings.Contains(string(cs[0].Args), `"container": true`) || !strings.Contains(string(cs[0].Args), `"discard": true`) {
		t.Fatalf("collects after a cancel = %+v", cs)
	}
	f.finish(cs[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{
		Changed: []hostclient.BotFileChange{{Path: "MEMORY.md", Content: "Half-written."}}}}, "")
	if n := f.count(`SELECT count(*) FROM bot_files WHERE content = 'Half-written.'`); n != 0 {
		t.Fatal("a canceled turn's files were synced back")
	}
	if turn, extra := f.turn(m.TurnID); turn.Status != TurnCanceled || extra["settled_at"] == nil || extra["collected_at"] == nil {
		t.Fatalf("canceled turn = %+v %v", turn, extra)
	}
	f.pass()
	if n := len(collects()); n != 1 {
		t.Fatalf("collects = %d, want the one", n)
	}

	// Canceled while starting: nothing until the start command finishes, then the removal.
	m, err = f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Again")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 2 {
		t.Fatalf("starts = %d", len(starts))
	}
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "boxed", m.TurnID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if n := len(collects()); n != 1 {
		t.Fatalf("a removal was queued before the container's start finished: %d", n)
	}
	f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-d", WorkspaceID: "wks-d"}, "")
	f.pass()
	if cs := collects(); len(cs) != 2 || f.collectOf(m.TurnID) == "" ||
		f.count(`SELECT count(*) FROM commands WHERE id = $1 AND args @> '{"discard": true, "container": true}'`, f.collectOf(m.TurnID)) != 1 {
		t.Fatalf("collects after a canceled start finished = %+v", cs)
	}

	// Canceled before a host took it (no container host): nothing to remove.
	f.exec(`UPDATE hosts SET runtime = 'paseo' WHERE name = 'box-1'`)
	m, err = f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Queued")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "boxed", m.TurnID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if n := len(collects()); n != 2 {
		t.Fatalf("collects for a turn no host took = %d", n)
	}

	// Archiving the bot cancels its running turn, whose container goes the same way.
	f.exec(`UPDATE hosts SET runtime = 'container' WHERE name = 'box-1'`)
	m, err = f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Last")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-e", WorkspaceID: "wks-e"}, "")
	if err := f.s.Delete(f.ctx, f.ann, owner, "boxed"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if cs := collects(); len(cs) != 3 || f.collectOf(m.TurnID) == "" {
		t.Fatalf("collects after archiving = %+v", cs)
	}
}

// A container bot's turn offers the permanent hosts' Claude models, as a V2 run does, on a host
// that runs the server's version.
func TestContainerLauncherPassesTheClaudeModels(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]int{"v2": 5, "v1": 0} {
		f := newEngineFixture(t)
		f.e.Container = ContainerLauncher{Version: "v2"}
		sp := spec("boxed")
		sp.Runtime = RuntimeContainer
		if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
			t.Fatal(err)
		}
		f.containerHost(f.ann, "box-1")
		f.exec(`UPDATE hosts SET client_version = $1 WHERE name = 'box-1'`, version)
		f.publishImage()
		if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Hi"); err != nil {
			t.Fatal(err)
		}
		f.pass()
		starts := f.commands(hostclient.BotTurnStartKind)
		if len(starts) != 1 {
			t.Fatalf("host at %s: %d starts", version, len(starts))
		}
		if a := startArgs(t, starts[0]); a.Container == nil || len(a.Container.ClaudeModels) != want {
			t.Errorf("host at %s: container = %+v, want %d models", version, a.Container, want)
		}
	}
}
