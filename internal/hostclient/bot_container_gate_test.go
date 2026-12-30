package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// fakeGateContainers runs a gate in a directory of its own on this host, or fails with err.
type fakeGateContainers struct {
	fakeRunContainers
	dir  string
	err  error
	gate runner.BotGate
}

func (f *fakeGateContainers) RunBotGate(ctx context.Context, g runner.BotGate) (runner.BotGateExit, error) {
	f.gate = g
	if err := g.Files(f.dir); err != nil || f.err != nil {
		return runner.BotGateExit{}, errors.Join(err, f.err)
	}
	cctx, cancel := context.WithTimeout(ctx, g.Limit)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sh", "-c", g.Command)
	cmd.Dir, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = f.dir, g.Stdout, g.Stderr, 100*time.Millisecond
	_ = cmd.Run()
	return runner.BotGateExit{Code: cmd.ProcessState.ExitCode(), TimedOut: cctx.Err() != nil}, nil
}

func TestContainerGateFailsClosed(t *testing.T) {
	t.Parallel()
	const image = "ghcr.io/acme/runtime@sha256:x"
	const script = BotSkillsDir + "/watch/check.sh"
	for name, c := range map[string]struct {
		command string
		wake    bool
		ok      bool
		err     string
	}{
		"wakes":          {command: "cat " + script + `; echo '{"wakeAgent":true,"summary":"1 new"}'`, wake: true, ok: true},
		"quiet":          {command: `echo '{"wakeAgent":false}'`, ok: true},
		"nonzero":        {command: `echo '{"wakeAgent":true}'; exit 3`, err: "gate exited 3"},
		"no JSON":        {command: `echo hello`, err: "not a JSON object"},
		"timeout":        {command: `echo '{"wakeAgent":true}'; exec sleep 30`, err: "timed out after 1s"},
		"too much":       {command: `head -c 1100000 /dev/zero | tr '\0' x; echo; echo '{"wakeAgent":true}'`, err: "more than 1 MiB"},
		"a missing tool": {command: `no-such-tool`, err: "gate exited 127"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &fakeGateContainers{dir: t.TempDir()}
			bots := t.TempDir()
			w := &Watcher{RunContainers: f, BotsDir: bots, botGateTimeout: time.Second}
			args, _ := json.Marshal(BotGateRunArgs{BotID: testBotID, Command: c.command, Files: []BotFile{{Path: script, Content: "#!/bin/sh\n"}},
				Container: &BotContainerSpec{Image: image, Routes: []string{"pdw"}, TTLSeconds: 120}})
			res, err := w.Execute(t.Context(), Command{ID: "gate-1", Kind: BotGateRunKind, Args: args})
			if err != nil || res.Gate == nil || res.Gate.WakeAgent != c.wake || res.Gate.OK() != c.ok || !strings.Contains(res.Gate.Error, c.err) {
				t.Fatalf("gate = %+v (%v)", res.Gate, err)
			}
			if g := f.gate; g.ID != "gate-1" || g.BotID != testBotID || g.Image != image || g.TTL != 2*time.Minute || g.Limit != time.Second || len(g.Routes) != 1 {
				t.Fatalf("asked for %+v", g)
			}
			if st, err := os.Stat(filepath.Join(f.dir, script)); err != nil || st.Mode().Perm() != 0o700 {
				t.Fatalf("its script: %v %v", st, err)
			}
			if left, _ := os.ReadDir(bots); len(left) != 0 {
				t.Fatalf("the bot got a folder on the host: %v", left)
			}
		})
	}
}

func TestContainerGateThatDoesNotRunIsAFailedCommand(t *testing.T) {
	t.Parallel()
	args, _ := json.Marshal(BotGateRunArgs{BotID: testBotID, Command: "true", Container: &BotContainerSpec{Image: "x"}})
	cmd := Command{ID: "gate-1", Kind: BotGateRunKind, Args: args}
	res, err := (&Watcher{BotsDir: t.TempDir(), RunContainers: &fakeGateContainers{dir: t.TempDir(), err: errors.New("no room")}}).Execute(t.Context(), cmd)
	if err == nil || !strings.Contains(err.Error(), "no room") || res.Gate != nil {
		t.Fatalf("%+v %v", res, err)
	}
	// Never on the host in its place.
	if res, err = (&Watcher{BotsDir: t.TempDir()}).Execute(t.Context(), cmd); err == nil || !strings.Contains(err.Error(), "HOST_RUNNER") || res.Gate != nil {
		t.Fatalf("with no runner: %+v %v", res, err)
	}
	for _, bad := range []string{`"container":{}`, `"container":{"image":"x"},"laneId":"` + testLane + `"`, `"container":{"image":"x","session":{"laneId":"` + testLane + `"}}`} {
		if _, err := ParseCommand(BotGateRunKind, json.RawMessage(`{"botId":"`+testBotID+`","command":"true",`+bad+`}`)); err == nil {
			t.Errorf("took %s", bad)
		}
	}
}
