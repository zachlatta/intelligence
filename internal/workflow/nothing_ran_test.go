package workflow

import (
	"regexp"
	"strings"
	"testing"
)

// The 2026-12-02 failures read "host-1 still had no room (host-1 is near capacity: CPU 97%) 5
// minutes after it was due": nothing had run, but the notice did not say so, and it was never redone.
const noRoomFailure = "Start retry 1 of 3 was due at 2026-12-02T19:23:00Z, but host-1 still had no room " +
	"(host-1 is near capacity: CPU 97%, memory 91%) 5 minutes after it was due. Last start error: " +
	"could not start the project finder: workspace.create.request: paseo connection closed"

var percent = regexp.MustCompile(`\d\s*%`)

func TestANothingRanPushSaysNothingRanAndOffersRetry(t *testing.T) {
	t.Parallel()
	p := nothingRanPush(1, "run-1", "Player coach section", noRoomFailure)
	if !strings.Contains(p.msg.Title, "Nothing ran") || !strings.Contains(p.msg.Title, "Player coach") {
		t.Errorf("title = %q, want it to say nothing ran, and which run", p.msg.Title)
	}
	for _, w := range []string{"before any agent started", "Retry"} {
		if !strings.Contains(p.msg.Body, w) {
			t.Errorf("body = %q lacks %q", p.msg.Body, w)
		}
	}
	if percent.MatchString(p.msg.Body) || strings.Contains(p.msg.Body, "CPU") {
		t.Errorf("body = %q, want no CPU or memory percentages", p.msg.Body)
	}
	if p.msg.URL != "/workflow-runs/run-1" {
		t.Errorf("url = %q", p.msg.URL)
	}
	if len(p.msg.Actions) != 1 || p.msg.Actions[0].Action != "retry" || p.msg.Actions[0].Title != "Retry" ||
		p.msg.Actions[0].URL != "/api/workflow-runs/run-1/retry" {
		t.Errorf("actions = %+v, want one Retry action posting to the run's retry route", p.msg.Actions)
	}
}

func TestNothingRanCauseIsPlainWords(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		noRoomFailure: "Its host was too busy to start it.",
		"Start retry 1 of 3 was due at 2026-12-02T19:23:00Z, but host-1's Paseo daemon was still not connected 60 minutes after it was due.": "Its host was not connected.",
		"could not start the orchestrator: agent.create.request: model gpt-x is not available":                                               "Couldn't start the orchestrator: model gpt-x is not available.",
		"repository acme/app is not reported by host-1 (load 88%)":                                                                           "repository acme/app is not reported by host-1.",
	} {
		if got := nothingRanCause(raw); got != want {
			t.Errorf("nothingRanCause(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestAFailureNoticeForARunWhereNothingRanSaysSo(t *testing.T) {
	t.Parallel()
	n := failureNotice(pendingFailureAlert{runID: "run-1", title: "Runbooks cleanup", errMsg: noRoomFailure, workflow: "Factory Task", nothingRan: true})
	if !strings.Contains(n.Title, "Nothing ran") {
		t.Errorf("title = %q, want it to say nothing ran", n.Title)
	}
	if !strings.Contains(n.Body, "before any agent started") || !strings.Contains(n.Body, "Retry") {
		t.Errorf("body = %q, want nothing ran and Retry", n.Body)
	}
	if percent.MatchString(n.Body) || strings.Contains(n.Body, "CPU") {
		t.Errorf("body = %q, want no CPU or memory percentages", n.Body)
	}
	// A run whose agents ran keeps the old notice.
	if n := failureNotice(pendingFailureAlert{title: "x", errMsg: "tests broke", workflow: "W"}); strings.Contains(n.Title, "Nothing ran") {
		t.Errorf("title = %q for a run whose agents ran", n.Title)
	}
}
