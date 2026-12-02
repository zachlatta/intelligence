package workflow

import (
	"strings"
	"testing"
)

// Memo and email runs that file a run proposal email Zach about it by the email rules: one plain
// sentence, an Approve button, none of the factory's words. Saved workflows get it from the prompt.
func TestRequestWorkflowsGetTheProposalEmailRule(t *testing.T) {
	t.Parallel()
	for _, trigger := range []string{TriggerEmail, TriggerVoiceMemo} {
		d := Starting
		d.Trigger = trigger
		d.Orchestrator.Instructions = "Saved instructions: if software work is requested, issue a proposal."
		p, err := OrchestratorPrompt("Saved request workflow", d, Vars{Run: "memo-run", Input: "Make taps open the right app"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(p, ProposalEmailRule) {
			t.Errorf("%s workflow prompt lacks ProposalEmailRule", trigger)
		}
	}
	for _, want := range []string{
		"one plain sentence",
		"what will change",
		">Approve</a>",
		"approvalURL",
		"proposal ids",
		"workflow names",
		"repository names or paths",
		"host names",
		`"runId"`,
		"Pass this rule to every worker",
		"a voice memo has no thread",
		"with its --thread-id",
	} {
		if !strings.Contains(ProposalEmailRule, want) {
			t.Errorf("ProposalEmailRule missing %q", want)
		}
	}
	d := Starting
	p, err := OrchestratorPrompt("Factory", d, Vars{Run: "r", Input: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p, ProposalEmailRule) {
		t.Error("a task workflow got the proposal email rule")
	}
}

func TestReplyThreadReachesTheOrchestratorAndOnlyTheLastStep(t *testing.T) {
	t.Parallel()
	d := Starting
	rt := &ReplyThread{OriginRun: "origin-run", OriginWorkflow: "Voice Memo Received", Channel: "email", ThreadID: "T-1", MessageID: "M-1"}
	v := Vars{Run: "new-run", Input: "Make taps open the right app", ReplyThread: rt}
	p, err := OrchestratorPrompt("Factory", d, v)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"origin-run", "T-1", "what is now live", "zrl_bot_email_control__get_thread"} {
		if !strings.Contains(p, want) {
			t.Errorf("orchestrator prompt missing %q", want)
		}
	}
	last := len(d.Steps) - 1
	for i := range d.Steps {
		s, err := StepMessage(d, i, v)
		if err != nil {
			t.Fatal(err)
		}
		has := strings.Contains(s, "--thread-id T-1 --checked")
		if has != (i == last) {
			t.Errorf("step %d has the reply instruction = %v, want %v", i+1, has, i == last)
		}
	}
	s, _ := StepMessage(d, last, v)
	for _, want := range []string{"what is now live", "still has to do", "Nothing needed from you", "no ids, workflow names, repository paths, host names or commit hashes"} {
		if !strings.Contains(s, want) {
			t.Errorf("last step missing %q", want)
		}
	}
	// Without a thread nothing is added.
	s, _ = StepMessage(d, last, Vars{Run: "new-run"})
	if strings.Contains(s, "what is now live") {
		t.Error("last step without a reply thread got the reply instruction")
	}
}
