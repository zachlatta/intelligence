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
