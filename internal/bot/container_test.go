package bot

import (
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

func (f *engineFixture) publishImage() {
	f.t.Helper()
	f.exec(`INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions,
		gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
		VALUES ($1, 'ghcr.io/acme/intelligence-runtime', 'ghcr.io/acme/intelligence-runtime@' || $1, 'test', 'abc', 'linux/amd64',
			'{}'::jsonb, $2, '[]'::jsonb, now(), '{}'::jsonb, 'builder', now())`, "sha256:"+strings.Repeat("b", 64), strings.Repeat("a", 64))
}

// A container bot's turn goes to a ready container host as a bot_turn_start with its container:
// the newest runtime image, the bot's providers and the pdw route. With no image published the turn is tried again later; with no container
// host it waits; the reconciler leaves a running container turn to its host's watcher; its
// workspace sync collects the container; and a gate is refused (501) until containers run gates.
func TestContainerLauncherStartsCollectsAndRefusesGates(t *testing.T) {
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

	if _, err := (ContainerLauncher{}).RunGate(f.ctx, nil, GateSpec{}); Status(err) != 501 {
		t.Fatalf("gate = %v", err)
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
