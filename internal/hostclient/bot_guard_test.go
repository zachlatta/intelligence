package hostclient

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/botguard"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// The agent of a bot's own turn finds the hook in its folder, whatever else the files hold. No other agent does, and nothing in the
// environment changes, so that no warm chat ends for it.
func TestABotsTurnStartsWithTheGuardAndARunsAgentDoesNot(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	bots := filepath.Join(t.TempDir(), "bots")
	w := &Watcher{
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: tok, ClientID: "test"})
		},
		RetryEvery: 50 * time.Millisecond, TurnPoll: 20 * time.Millisecond, BotsDir: bots,
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	start := func() {
		t.Helper()
		if _, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"MEMORY.md": "# Memory\n"}, nil)); err != nil {
			t.Fatal(err)
		}
	}
	files := func() (claude, agy string) {
		a, _ := os.ReadFile(filepath.Join(bots, testBotID, botguard.ClaudeFile))
		b, _ := os.ReadFile(filepath.Join(bots, testBotID, botguard.AntigravityFile))
		return string(a), string(b)
	}
	start()
	if a, b := files(); a != "" || b != "" {
		t.Fatalf("a host that names no binary wrote %q, %q", a, b)
	}
	w.BotGuard = "/opt/example/intelligence"
	start()
	claude, agy := files()
	if !strings.Contains(claude, "/opt/example/intelligence' bot-guard hook claude") || !strings.Contains(agy, "/opt/example/intelligence' bot-guard hook antigravity") {
		t.Fatalf("claude: %s\nantigravity: %s", claude, agy)
	}
	made := d.Requests("agent.create.request")
	first, _ := made[0]["env"].(map[string]any)
	second, _ := made[len(made)-1]["env"].(map[string]any)
	if len(first) != len(second) {
		t.Errorf("the environment changed from %v to %v", first, second)
	}
	// What a file of another shape holds stays, and the turn starts all the same.
	file := filepath.Join(bots, testBotID, botguard.ClaudeFile)
	if err := os.WriteFile(file, []byte(`["mine"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	start()
	if a, _ := files(); a != `["mine"]` {
		t.Errorf("the file reads %s", a)
	}
	// A run's agent works in a folder of its own, which gets nothing.
	work := t.TempDir()
	if _, err := execute(t, w, CreateAgentKind, `{"workspaceId":"w1","cwd":"`+work+`","provider":"claude","prompt":"Tidy the shed."}`); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(work); len(es) != 0 {
		t.Errorf("a run's folder got %v", es)
	}
}

// A lane's folder links what the bot's main folder holds: both name the same hook, and neither loses it.
func TestTheGuardInALanesFolder(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: filepath.Join(t.TempDir(), "bots")}
	for range 2 {
		for _, lane := range []string{"", testLane} {
			dir, err := w.prepareBotDir(botLane{testBotID, lane}, BotTurnStartArgs{TurnID: testTurnID})
			if err != nil {
				t.Fatal(err)
			}
			if err := installBotGuard(dir, "/opt/example/intelligence"); err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{botguard.ClaudeFile, botguard.AntigravityFile} {
				if raw, err := os.ReadFile(filepath.Join(dir, f)); err != nil || strings.Count(string(raw), "bot-guard hook") != 1 {
					t.Errorf("lane %q: %s: %v: %s", lane, f, err, raw)
				}
			}
		}
	}
}
