package subbroker_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/subbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The gateway holds an Antigravity model by its quota group and a suggestion skips it by its quota
// windows: both must put a model in the same group.
func TestWindowCoversAgreesWithTheGatewaysModelGroups(t *testing.T) {
	t.Parallel()
	for model, want := range map[string]string{
		"claude-opus-5-5-medium": "claude-gpt", "models/Claude-Sonnet": "claude-gpt", "gpt-oss-120b-medium": "claude-gpt",
		"gemini-4-neon-high": "gemini", "Gemini-X": "gemini", "mystery-1": "", "": "",
	} {
		if got := subbroker.AntigravityGroup(model); got != want {
			t.Errorf("AntigravityGroup(%q) = %q, want %q", model, got, want)
		}
		for _, group := range []string{"claude-gpt", "gemini"} {
			if got := workflow.WindowCovers(group+"/5h", model); got != (group == want) {
				t.Errorf("WindowCovers(%s/5h, %q) = %t, but the gateway's group is %q", group, model, got, want)
			}
		}
	}
}
