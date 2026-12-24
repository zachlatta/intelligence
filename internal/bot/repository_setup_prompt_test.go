package bot

import (
	"strings"
	"testing"
)

// A bot told to set up a repository starts the setup workflow there, or proposes it, and answers
// with the run's link. A bot on the legacy prompt is told nothing new.
func TestPromptSaysHowToSetUpARepository(t *testing.T) {
	t.Parallel()
	const want = `- "Set up <repo>" means the "Set up a repository" workflow: launch it with ` + "`--repo github.com/<owner>/<name>`"
	bt := Bot{Slug: "helper", Name: "Helper"}
	if p, _ := BuildPrompt(PromptInput{Bot: bt}); !strings.Contains(p, want) || !strings.Contains(p, "propose that run instead") {
		t.Error("the prompt does not say how to set up a repository")
	}
	bt.LegacyPrompt = true
	if p, _ := BuildPrompt(PromptInput{Bot: bt}); strings.Contains(p, "Set up a repository") {
		t.Error("the legacy prompt changed")
	}
}
