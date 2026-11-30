package grimm

import (
	"strings"
	"testing"
)

func TestGrimmPromptsAllowAntigravityGeminiRouting(t *testing.T) {
	t.Parallel()
	sess := Session{
		ID:         "11111111-1111-4111-8111-111111111111",
		Host:       "host-1",
		Repo:       "/w/desk",
		Branch:     "grimm/11111111",
		MaxWorkers: 10,
		MaxDepth:   2,
	}

	mp := managerPrompt(sess, []string{SeedDirective}, []string{"Investigate the issue"})
	if strings.Contains(mp, "Never select the gemini or muse providers") {
		t.Error("managerPrompt still contains ambiguous 'Never select the gemini or muse providers' wording")
	}
	for _, want := range []string{
		"--provider gemini",
		"--provider muse",
		"standalone subscriptions",
		"antigravity",
		"Gemini models",
		"do not override or replace",
		"Opus 5.5",
	} {
		if !strings.Contains(mp, want) {
			t.Errorf("managerPrompt missing routing guidance %q", want)
		}
	}

	lead := workerTreePrompt(sess, Spot{Name: "athena", Role: "lead", Task: "Split and research", Budget: 3}, nil, []string{SeedDirective})
	if strings.Contains(lead, "Never select the gemini or muse providers") {
		t.Error("lead worker prompt contains ambiguous 'Never select the gemini or muse providers' wording")
	}
	for _, want := range []string{
		"Omit `--provider`",
		"--provider gemini",
		"--provider muse",
		"standalone subscriptions",
		"antigravity",
		"Gemini models",
		"do not override or replace",
		"Opus 5.5",
	} {
		if !strings.Contains(lead, want) {
			t.Errorf("lead worker prompt missing sub-worker routing guidance %q", want)
		}
	}

	flat := workerTreePrompt(sess, Spot{Name: "hermes", Role: "researcher", Task: "Read files"}, nil, []string{SeedDirective})
	if strings.Contains(flat, "Never select the gemini or muse providers") {
		t.Error("flat worker prompt forbids gemini providers")
	}

	note := PromptUpdateSummary(2)
	for _, want := range []string{"--provider gemini", "--provider muse", "antigravity", "Gemini models"} {
		if !strings.Contains(note, want) {
			t.Errorf("PromptUpdateSummary(2) missing %q: %s", want, note)
		}
	}
}
