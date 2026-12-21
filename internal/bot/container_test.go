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
// the newest runtime image, the bot's providers and the pdw route for its PDW capabilities, the
// capabilities snapshotted on the turn. With no image published the turn fails; with no container
// host it waits; the reconciler leaves a running container turn to its host's watcher; its
// workspace sync collects the container; and a gate is refused (501) until containers run gates.
func TestContainerLauncherStartsCollectsAndRefusesGates(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.Container = ContainerLauncher{}
	sp := spec("boxed")
	sp.Runtime = RuntimeContainer
	sp.PDWCapabilities = []string{"pdw_read", "skills_read"}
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
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnFailed || !strings.Contains(turn.Error, "no runtime image") {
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
	turn, extra := f.turn(m.TurnID)
	if turn.Status != TurnStarting || turn.Host != "box-1" {
		t.Fatalf("container turn = %+v", turn)
	}
	if caps, _ := extra["pdw_capabilities"].([]any); len(caps) != 2 {
		t.Fatalf("the turn's capabilities = %v", extra["pdw_capabilities"])
	}
	starts := f.commands(hostclient.BotTurnStartKind)
	a := startArgs(t, starts[len(starts)-1])
	if a.Container == nil || !strings.HasSuffix(a.Container.Image, "sha256:"+strings.Repeat("b", 64)) ||
		!slices.Equal(a.Container.Routes, []string{"pdw"}) || !slices.Equal(a.Container.Providers, []string{"claude"}) || a.ReuseAgentID != "" {
		t.Fatalf("container start = %+v %+v", a, a.Container)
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
	f.clock.Add(time.Minute)
	f.pass()
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	if len(collects) != 1 || !strings.Contains(string(collects[0].Args), `"container": true`) || collects[0].Host != "box-1" {
		t.Fatalf("collects = %+v", collects)
	}

	if _, err := (ContainerLauncher{}).RunGate(f.ctx, nil, GateSpec{}); Status(err) != 501 {
		t.Fatalf("gate = %v", err)
	}
}
