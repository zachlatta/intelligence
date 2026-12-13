package workflow

import (
	"strings"
	"testing"
)

func TestNamesWord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text, word string
		want       bool
	}{
		{"run 1a2b3c4d holds it", "1a2b3c4d", true},
		{"run 1a2b3c4d-0000-4000 holds it", "1a2b3c4d", true},
		{"(x-deploy) is held", "x-deploy", true},
		{"x-deployment is held", "x-deploy", false},
		{"ax-deploy is held", "x-deploy", false},
		{"ax-deploy and x-deploy", "x-deploy", true},
		{"anything", "", false},
	} {
		if got := namesWord(tc.text, tc.word); got != tc.want {
			t.Errorf("namesWord(%q, %q) = %v, want %v", tc.text, tc.word, got, tc.want)
		}
	}
}

func TestStepMessageAndOrchestratorSayToWaitOnAClaimHolder(t *testing.T) {
	t.Parallel()
	v := Vars{Run: "r1", Input: "x"}
	msg, err := StepMessage(Starting, 4, v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, v.fill(ClaimHolderAskRule)) || !strings.Contains(msg, "--waiting-on <its run id>") {
		t.Fatalf("step message lacks the claim holder ask rule:\n%s", msg)
	}
	prompt, err := OrchestratorPrompt("Factory Task", Starting, v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "Never ask about a claim held by another live run that is itself waiting on Zach") {
		t.Fatal("orchestrator prompt's ask command does not say to wait on a claim holder")
	}
}
