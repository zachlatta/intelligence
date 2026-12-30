package sandbox

import (
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/botguard"
)

// Only the Codex of a bot's own turn gets the reminder from the wrapper: no other program, and no other agent's Codex.
func TestOnlyABotsTurnsCodexIsGuarded(t *testing.T) {
	turn := []string{"HOME=/srv/me", botguard.TurnEnv + "=0a1b2c3d-0000-4000-8000-000000000002"}
	codex := []string{"/usr/local/bin/codex", "app-server"}
	got := guardCodex(turn, codex, "/opt/example/intelligence")
	if got[0] != codex[0] || got[len(got)-1] != "app-server" || !strings.Contains(strings.Join(got, " "), "/opt/example/intelligence' bot-guard hook codex") {
		t.Errorf("a turn's Codex: %q", got)
	}
	for name, c := range map[string]struct{ env, args []string }{
		"a run's Codex": {[]string{"HOME=/srv/me", "PASEO_WORKSPACE_ID=w1"}, codex}, "a turn's Claude": {turn, []string{"claude", "-p"}}, "a turn's agy": {turn, []string{"/srv/me/agy", "acp"}},
	} {
		if got := guardCodex(c.env, c.args, "/opt/example/intelligence"); !slices.Equal(got, c.args) {
			t.Errorf("%s: %q", name, got)
		}
	}
}
