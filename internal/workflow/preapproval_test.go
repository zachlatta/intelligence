package workflow

import (
	"strings"
	"testing"
)

// The pre-approvals and standing guidance relayed to runs on 2026-12-03 (a run asked
// three times after both) are pre-approvals; text that only mentions approval or asking is not.
func TestPreApproves(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"Update from Zach (2026-12-03).\n\nZach pre-approves landing and deploying this task as briefed. Ask Zach only if you're absolutely blocked: something irreversible.",
		"- Don't stop to ask unless you truly can't proceed safely: a destructive or irreversible action, a missing credential, or a real security risk.",
		"Record \"pre-approved by Zach 2026-12-03 via MCP\" in the report and proceed to landing.",
		"I pre-approve the deploy.",
		"Zach preapproved this; go ahead.",
		"Do not ask me unless something is destructive.",
		"ASK ZACH ONLY WHEN you are truly blocked.",
		"You have Zach's pre-approval for landing.",
		"Don't ask me for anything you don't strictly need; proceed with routine updates.",
	} {
		if !PreApproves(text) {
			t.Errorf("PreApproves(%q) = false, want true", text)
		}
	}
	for _, text := range []string{
		"",
		"Keep every human sign-off gate the workflow already has.",
		"Use a reusable, ephemeral, pre-approved auth key with a tag.",
		"Do NOT ask for it in plain text: request it with `intelligence workflow ask --secret`.",
		"Zach does not pre-approve the deploy; ask him at sign-off.",
		"Don't move docker smokes out of the default run without Zach's sign-off decision.",
		"Ask Zach before you deploy.",
	} {
		if PreApproves(text) {
			t.Errorf("PreApproves(%q) = true, want false", text)
		}
	}
}

func TestBlockedByLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		by, why, want, err string
	}{
		{by: "money", want: "**Blocked by:** money (spending money)"},
		{by: "Scope-Change", want: "**Blocked by:** scope-change (a material change from the brief)"},
		{by: "other", why: "  The vendor's API is down for everyone.  ", want: "**Blocked by:** other: The vendor's API is down for everyone."},
		{by: "other", err: "--blocked-by other needs --why"},
		{by: "other", why: "one\ntwo", err: "one line"},
		{by: "other", why: strings.Repeat("x", 301), err: "one line"},
		{by: "convenience", err: "destructive, credential, security, money, scope-change or other"},
	} {
		got, err := blockedByLine(tc.by, tc.why)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("blockedByLine(%q, %q) error = %v, want %q", tc.by, tc.why, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("blockedByLine(%q, %q) = %q, %v; want %q", tc.by, tc.why, got, err, tc.want)
		}
	}
}

func TestStepMessageCarriesPreApprovalAskRule(t *testing.T) {
	t.Parallel()
	msg, err := StepMessage(Starting, 4, Vars{Run: "r1", Input: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, PreApprovalAskRule) {
		t.Fatalf("step message lacks the pre-approval ask rule:\n%s", msg)
	}
	for _, want := range []string{"--blocked-by", "decided under Zach's pre-approval"} {
		if !strings.Contains(PreApprovalAskRule, want) {
			t.Errorf("PreApprovalAskRule lacks %q", want)
		}
	}
	prompt, err := OrchestratorPrompt("Factory Task", Starting, Vars{Run: "r1", Input: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[--blocked-by destructive|credential|security|money|scope-change|other [--why '<one line>']]") {
		t.Fatal("orchestrator prompt's ask command lacks --blocked-by")
	}
}
