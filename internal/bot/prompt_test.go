package bot

import (
	"strings"
	"testing"
)

// The bot prompt tells every bot how to manage workflow runs itself: ask the owner once for an
// agent session, send them the approval link, check it, then act on runs within it.
func TestPromptTellsTheBotAboutItsAgentSession(t *testing.T) {
	t.Parallel()
	system, _ := BuildPrompt(PromptInput{
		Bot:  Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Manager"},
		Turn: Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
	})
	for _, want := range []string{
		"## Workflow runs: your agent session",
		"intelligence bot session request",
		"intelligence bot session status",
		"intelligence bot runs approve|deny|reply|input",
		"intelligence bot runs launch",
		"approval link",
		"never ask for create",
	} {
		if !strings.Contains(system, want) {
			t.Errorf("the bot prompt lacks %q", want)
		}
	}
}
