package hostclient

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

const (
	mainTTL     = "CLAUDE_CODE_PROMPT_CACHE_TTL"
	subagentTTL = "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"
)

// A run's Claude orchestrator waits on its workers, so it keeps its cache an hour; its project
// finder and any other agent the server starts work in one short burst. Other providers get neither.
func TestCreateAgentSetsThePromptCacheTTLByRole(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, provider, role, want string }{
		{"orchestrator", "claude", "orchestrator", "1h"},
		{"project finder", "claude", "project", "5m"},
		{"no role", "claude", "", "5m"},
		{"codex orchestrator", "codex", "orchestrator", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			d := daemon(t)
			w := &Watcher{Dial: func(ctx context.Context) (*paseo.Client, error) {
				return paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: tok, ClientID: "test"})
			}, RetryEvery: 50 * time.Millisecond}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			go w.Run(ctx)
			eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
			labels := map[string]string{}
			if c.role != "" {
				labels = map[string]string{"intelligence.run": "r1", "intelligence.role": c.role}
			}
			args, err := json.Marshal(CreateAgentArgs{Cwd: t.TempDir(), Provider: c.provider, Prompt: "go", Labels: labels})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := execute(t, w, CreateAgentKind, string(args)); err != nil {
				t.Fatal(err)
			}
			checkTTL(t, d, c.want)
		})
	}
}

// checkTTL checks the last agent created: its main TTL is want ("" none), its subagents' 5m.
func checkTTL(t *testing.T, d *paseotest.Daemon, want string) {
	t.Helper()
	reqs := d.Requests("agent.create.request")
	if len(reqs) == 0 {
		t.Fatal("no agent created")
	}
	env, _ := reqs[len(reqs)-1]["env"].(map[string]any)
	if want == "" {
		if env[mainTTL] != nil || env[subagentTTL] != nil {
			t.Errorf("prompt cache TTL set: %v", env)
		}
		return
	}
	if env[mainTTL] != want || env[subagentTTL] != "5m" {
		t.Errorf("%s = %v, %s = %v; want %s and 5m", mainTTL, env[mainTTL], subagentTTL, env[subagentTTL], want)
	}
}

// A bot's warm session goes quiet between messages, so it keeps its cache an hour; an isolated
// turn's session ends with the turn.
func TestBotTurnStartSetsThePromptCacheTTLByIsolation(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, provider string
		isolated       bool
		want           string
	}{
		{"warm", "claude", false, "1h"},
		{"isolated", "claude", true, "5m"},
		{"codex", "codex", false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			d := daemon(t)
			w := botWatcher(t, d)
			if _, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"MEMORY.md": "# Memory\n"},
				map[string]any{"provider": c.provider, "model": "", "isolatedSession": c.isolated})); err != nil {
				t.Fatal(err)
			}
			checkTTL(t, d, c.want)
		})
	}
}

// A container bot's turn runs in a container of its own, removed after it, so no later turn can use
// its cache, whatever its isolated_session says.
func TestAContainerBotTurnGetsTheShortPromptCache(t *testing.T) {
	t.Parallel()
	for _, isolated := range []bool{false, true} {
		env := botAgentEnv(BotTurnStartArgs{BotID: testBotID, TurnID: testTurnID, Provider: "claude", IsolatedSession: isolated,
			Container: &BotContainerSpec{}}, "/work/bot")
		if env[mainTTL] != "5m" || env[subagentTTL] != "5m" {
			t.Errorf("isolated %v: env %v, want 5m for both", isolated, env)
		}
	}
}

// A warm session keeps the environment it was launched with, so one from before the TTL was set
// must not be continued: the TTL is part of the launch environment's fingerprint.
func TestBotEnvFingerprintCoversThePromptCacheTTL(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: filepath.Join(t.TempDir(), "bots")}
	args := BotTurnStartArgs{BotID: testBotID, TurnID: testTurnID, Provider: "claude"}
	env := w.botTurnEnv(args, botLane{testBotID, ""}, "/bots/x")
	if env[mainTTL] != "1h" {
		t.Fatalf("env = %v", env)
	}
	old := map[string]string{botIDEnv: testBotID, botTurnIDEnv: testTurnID, botDirEnv: "/bots/x"}
	if botEnvFingerprint(env) == botEnvFingerprint(old) {
		t.Error("a session launched without the TTL still counts as current")
	}
}
