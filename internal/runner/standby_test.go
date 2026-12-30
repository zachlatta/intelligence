package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

type standbyCleanup struct {
	Engine
	Network
	container, network string
	fail               bool
}

func (f *standbyCleanup) RemoveRun(_ context.Context, id string) error {
	f.container = id
	if f.fail {
		return errors.New("busy")
	}
	return nil
}
func (f *standbyCleanup) Remove(_ context.Context, id string) error { f.network = id; return nil }

func TestStandbyRecovery(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"receipt", "record", "disagree", "missing", "interrupted", "retry"} {
		t.Run(mode, func(t *testing.T) {
			f := &standbyCleanup{}
			m := &Manager{cfg: HostConfig{StateDir: t.TempDir(), Engine: f, Network: f}}
			dir, err := m.runDir(botTurnRun)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if mode != "record" && mode != "missing" {
				if err := os.WriteFile(filepath.Join(dir, standbyReceipt), []byte(botTurnRun+" "+otherTurn), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "record" || mode == "disagree" {
				id := otherTurn
				if mode == "disagree" {
					id = botOfTurn
				}
				if err := m.save(&run{dir: dir, st: state{RunID: botTurnRun, BotID: botOfTurn, StandbyID: id}}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "interrupted" {
				if err := m.reapUnrecorded(t.Context(), dir); err != nil || f.container != otherTurn || f.network != botTurnRun {
					t.Fatalf("missed interrupted claim: %v", err)
				}
				return
			}
			if mode == "retry" {
				f.fail = true
				if err := m.removeRun(t.Context(), botTurnRun); err == nil {
					t.Fatal("ignored docker error")
				}
				f.fail = false
			}
			err = m.removeRun(t.Context(), botTurnRun)
			if mode == "disagree" {
				if err == nil || f.container != "" {
					t.Fatal("acted on contradictory identity")
				}
				return
			}
			want := otherTurn
			if mode == "missing" {
				want = botTurnRun
			}
			if err != nil || f.container != want {
				t.Fatalf("removed %q: %v", f.container, err)
			}
		})
	}
}

func TestStandbyProviderIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\necho \"$INTELLIGENCE_BOT_ID $INTELLIGENCE_BOT_TURN_ID $INTELLIGENCE_RUN_ID $INTELLIGENCE_RUNNER_BRANCH $1\""), 0700); err != nil {
		t.Fatal(err)
	}
	path, err := standbyProviders(dir, bin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(strings.Split(path, ":")[0], "agy")); !os.IsNotExist(err) {
		t.Fatal("advertised a missing CLI")
	}
	run := func() string {
		cmd := exec.Command(filepath.Join(strings.Split(path, ":")[0], "claude"), "a b")
		cmd.Env = []string{"PATH=" + dir + ":" + path, EnvIO + "=" + dir}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	if run() != "a b" {
		t.Fatal("identity before claim")
	}
	if err := os.WriteFile(filepath.Join(dir, standbyBinding), []byte(botOfTurn+" "+botTurnRun+" bot\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if run() != botOfTurn+" "+botTurnRun+" "+botTurnRun+" bot a b" {
		t.Fatal("missing turn identity")
	}
}

func TestStandbyClaim(t *testing.T) {
	t.Parallel()
	now := time.Now()
	key := standbyKey{image: "image", memory: 1024}
	for _, mode := range []string{"race", "expired", "pressure", "building", "image", "limits", "routes", "models", "cancelled", "run"} {
		t.Run(mode, func(t *testing.T) {
			var pool botStandbys
			slot := pool.reserve(context.Background(), key)
			defer slot.cancel()
			if pool.reserve(context.Background(), key) != nil {
				t.Fatal("a second slot was allowed")
			}
			if mode != "building" {
				pool.publish(slot, now)
			}
			want := key
			switch mode {
			case "expired":
				now := now.Add(standbyLife)
				if pool.take(want, now, true) != nil {
					t.Fatal("expired standby")
				}
				return
			case "image":
				want.image = "other"
			case "limits":
				want.memory++
			case "routes":
				want.pdw = true
			case "models":
				want.models = "other"
			case "cancelled":
				slot.cancel()
			case "run":
				want = standbyKey{}
			}
			var won atomic.Int32
			var wg sync.WaitGroup
			for range 12 {
				wg.Go(func() {
					if got := pool.take(want, now, mode != "pressure"); got != nil {
						won.Add(1)
					}
				})
			}
			wg.Wait()
			if mode == "race" {
				if won.Load() != 1 || !pool.claimed(slot) {
					t.Fatal("standby not claimed exactly once")
				}
				if pool.reserve(t.Context(), key) != nil {
					t.Fatal("replenished before transfer or successful disposal")
				}
			} else if won.Load() != 0 || mode != "building" && slot.ctx.Err() == nil {
				t.Fatal("unusable standby not discarded")
			}
		})
	}
}

func TestStandbyBinding(t *testing.T) {
	t.Parallel()
	for _, data := range []string{"", botOfTurn + " " + botTurnRun + " bot", botOfTurn + " " + botTurnRun + " -", botOfTurn + " invalid bot", "missing"} {
		c := Config{IO: t.TempDir(), RunID: otherTurn}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		if data == "missing" {
			cancel()
		} else if err := os.WriteFile(filepath.Join(c.IO, standbyBinding), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		ok := c.awaitStandby(ctx)
		cancel()
		if ok != (data == botOfTurn+" "+botTurnRun+" bot") || ok && (c.RunID != botTurnRun || c.Branch != "bot") {
			t.Fatalf("binding %q accepted=%v, run %s", data, ok, c.RunID)
		}
	}
}

func TestStandbyBudget(t *testing.T) {
	t.Parallel()
	high := 1.0
	for _, c := range []struct {
		available uint64
		pressure  *float64
		want      bool
	}{
		{0, nil, false}, {(4 << 30) - 1, nil, false}, {4 << 30, nil, true}, {8 << 30, &high, false},
	} {
		if standbyRoom(resources.Sample{MemAvailable: c.available, PSIMemSome: c.pressure}) != c.want {
			t.Errorf("budget %+v", c)
		}
	}
}

func TestStandbyMustBePristine(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "work/bot", "io/" + AgentSockName, "io/" + GatewayName, "io/" + standbyBinding, standbyReceipt, filepath.Join("work", "home", ".claude", "projects"), "io/missing", "stale"} {
		dir := t.TempDir()
		ioDir := filepath.Join(dir, "io")
		if err := os.Mkdir(ioDir, 0700); err != nil {
			t.Fatal(err)
		}
		c := Config{IO: ioDir, RunID: otherTurn}
		switch bad {
		case "stale":
			c.RunID = botTurnRun
		case "", "io/missing":
		default:
			if err := os.MkdirAll(filepath.Join(dir, bad), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if bad != "io/missing" {
			c.report(Status{Phase: phaseStandby})
		}
		err := checkStandby(dir, otherTurn)
		if (err == nil) != (bad == "") {
			t.Fatalf("%s: %v", bad, err)
		}
	}
}

func TestStandbyScopeAndIdentity(t *testing.T) {
	t.Parallel()
	s := CreateSpec{Image: "image", BotID: botOfTurn, RunID: botTurnRun, BotSession: true, Branch: "bot"}
	k := s.standbyKey()
	if k.image == "" || strings.Contains(k.models, s.BotID) {
		t.Fatal(k)
	}
	for _, modify := range []func(*CreateSpec){
		func(s *CreateSpec) { s.Generation = 1 },
		func(s *CreateSpec) { s.BotID = "" }, func(s *CreateSpec) { s.BotSession = false },
		func(s *CreateSpec) { s.Repo = "repo" }, func(s *CreateSpec) { s.NoPaseo = true }, func(s *CreateSpec) { s.Base = "main" },
	} {
		other := s
		modify(&other)
		if other.standbyKey() != (standbyKey{}) {
			t.Fatal("ineligible container warmed")
		}
	}
	m := &Manager{cfg: HostConfig{StateDir: t.TempDir(), Engine: &standbyCleanup{}}}
	dir, err := m.runDir(botTurnRun)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{"", botTurnRun + " ../bad", otherTurn + " " + botOfTurn, botTurnRun + " " + botTurnRun} {
		if err := os.WriteFile(filepath.Join(dir, standbyReceipt), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := m.removeRun(t.Context(), botTurnRun); err == nil {
			t.Fatal("accepted corrupt or stale receipt")
		}
	}
}

type standbyStart struct {
	Engine
	Network
	policy netfw.Policy
	spec   ContainerSpec
	cancel context.CancelFunc
}

func (f *standbyStart) Create(_ context.Context, _ string, p netfw.Policy) (netfw.Network, error) {
	f.policy = p
	return netfw.Network{}, nil
}
func (f *standbyStart) Run(ctx context.Context, s ContainerSpec) error {
	f.spec = s
	f.cancel()
	if ctx.Err() != nil {
		return errors.New("cancel raced detached launch")
	}
	return errors.New("stop at launch")
}

func TestStandbyLaunch(t *testing.T) {
	t.Parallel()
	f := &standbyStart{}
	now := time.Now().UTC().Truncate(time.Second)
	m := &Manager{cfg: HostConfig{Engine: f, Network: f, StateDir: t.TempDir(), Now: func() time.Time { return now }}}
	spec := CreateSpec{BotID: botOfTurn, RunID: botTurnRun, BotSession: true, MemoryMB: 1024, CPUs: 2, PidsLimit: 200, TTL: 10 * time.Minute, Routes: []string{"pdw"}, Image: "image"}
	s := m.bots.reserve(t.Context(), spec.standbyKey())
	f.cancel = s.cancel
	defer s.cancel()
	if err := m.buildStandby(s); err == nil || err.Error() != "stop at launch" {
		t.Fatal(err)
	}
	c := f.spec
	if c.Env[EnvBotID] != "" || c.Env[EnvBotTurnID] != "" || c.Env[EnvRunID] != s.id || c.Env[EnvPDW] != "on" || c.CPUs != spec.CPUs || c.MemoryMB != spec.MemoryMB || c.PidsLimit != spec.PidsLimit || len(f.policy.Gateway) != 0 || len(c.Mounts) != 2 {
		t.Fatal("unexpected standby grants or limits")
	}
	if c.Labels["intelligence.standby"] != s.id || c.Labels[LabelRun] != s.id {
		t.Error("no scoped cleanup label")
	}
	exp, err := time.Parse(time.RFC3339, c.Labels[LabelExpires])
	if err != nil || exp.Sub(now) < spec.TTL || exp.Sub(now) > spec.TTL+3*time.Minute {
		t.Fatal("wrong expiration", exp.Sub(now))
	}
}
