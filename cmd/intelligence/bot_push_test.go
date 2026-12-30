package main

import (
	"os"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// An intelligence command that a bot's turn runs does its own work: it drops the refusal to push that the turn's agent has
// (hostclient.AllowPush) before anything else, and leaves what else is set.
func TestACommandDropsTheBotsPushRefusal(t *testing.T) {
	const name = "GIT_CONFIG_PARAMETERS"
	args := os.Args
	defer func() { os.Args = args }()
	os.Args = []string{"intelligence", "version"}
	t.Setenv(name, "'user.name=a' "+hostclient.NoPushToGitHub)
	main()
	if got := os.Getenv(name); got != "'user.name=a'" {
		t.Errorf("then %s = %q", name, got)
	}
}

// The wrapper that Paseo starts Codex and Antigravity through is no command of the turn's: the agent that it becomes keeps the refusal.
func TestTheProviderWrapperKeepsTheBotsPushRefusal(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"intelligence", "sandbox", "exec", "--", "codex", "app-server"}, true}, {[]string{"intelligence", "client", "exec", "codex"}, true},
		{[]string{"intelligence", "sandbox", "cleanup"}, false}, {[]string{"intelligence", "workflow", "land"}, false}, {[]string{"intelligence"}, false},
	} {
		if got := startsAgent(c.args); got != c.want {
			t.Errorf("%q = %v", c.args, got)
		}
	}
}
