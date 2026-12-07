package workflow

import (
	"strings"
	"testing"
)

// A run on 2026-12-06: the builder found two minutes in that publishing needed a registry
// login only Zach could give, kept it for its landing plan, and the run asked him two hours later.
// Every step, and so every worker the orchestrator passes its rules to, says to raise such a need at
// once, with an ask ahead that keeps the run going.
func TestEveryStepSaysToAskForZachsPrerequisitesAtOnce(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"only Zach can give (a token, a login, access, a paid account)",
		"report it at once",
		"not in a landing plan",
		"intelligence workflow ask --run r1 --for-step <id of the step that needs it>",
		"--secret",
		"keeps the rest of the work and the gates going",
		"does not wait for the landing step",
		"only Zach answers",
		"Pass this rule to every worker.",
	} {
		for i := range Starting.Steps {
			msg, err := StepMessage(Starting, i, Vars{Run: "r1", Input: "x"})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(msg, want) {
				t.Errorf("step %d (%s) lacks %q", i+1, Starting.Steps[i].ID, want)
			}
		}
	}
	prompt, err := OrchestratorPrompt("Factory Task", Starting, Vars{Run: "r1", Input: "x"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"intelligence workflow ask --run r1 --for-step <later step id> --note note.md",
		"the run keeps running",
		"only Zach can give",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("orchestrator prompt lacks %q", want)
		}
	}
	// The builder's own brief says it too, before it starts.
	if build := Starting.Steps[0].Instructions; !strings.Contains(build, "only Zach can give") || !strings.Contains(build, "at once") {
		t.Errorf("Do the work does not tell builders to report Zach's prerequisites at once:\n%s", build)
	}
}
