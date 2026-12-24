package bot

import (
	"strings"
	"testing"
)

// The answer to /goal promises a chat during the goal only of a bot that has one: not of one that
// runs one turn at a time, whose messages wait for the round at work.
func TestTheGoalCommandSaysWhetherTheChatWaits(t *testing.T) {
	t.Parallel()
	const free, waits, raise = "you can keep chatting here", "Messages here wait for the round at work", "intelligence bot update chief --max-turns 3"
	for name, c := range map[string]struct {
		set        string // on the bot
		free, hint bool
	}{
		"by default":                      {set: `max_turns = NULL`, free: true},
		"shared main chat, default limit": {set: `owner_main = false, max_turns = NULL`, hint: true},
		"set to one":                      {set: `owner_main = false, max_turns = 1`, hint: true},
		"three turns":                     {set: `owner_main = false, max_turns = 3`, free: true},
		"one turn, the owner's chat":      {set: `max_turns = 1, owner_main = true`, free: true},
		"three turns, a checkout":         {set: `owner_main = false, max_turns = 3, repo = '/srv/checkout'`},
		"three turns, a repository":       {set: `owner_main = false, max_turns = 3, repo_url = 'github.com/example/app'`},
		"one turn, a checkout":            {set: `owner_main = false, repo = '/srv/checkout'`},
		"three container turns, a repo":   {set: `owner_main = false, max_turns = 3, repo_url = 'github.com/example/app', runtime = 'container'`, free: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.laneHosts()
			f.bot(f.ann, "chief")
			f.exec(`UPDATE bots SET ` + c.set)
			f.post("chief", "/goal Rewrite every guide")
			var reply string
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE author = 'goal-command'`).Scan(&reply); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(reply, "Starting Round 1 in [its own thread](") {
				t.Errorf("reply = %q", reply)
			}
			if strings.Contains(reply, free) != c.free || strings.Contains(reply, waits) == c.free || strings.Contains(reply, raise) != c.hint {
				t.Errorf("reply = %q, want free %v, hint %v", reply, c.free, c.hint)
			}
		})
	}
}
