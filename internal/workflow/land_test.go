package workflow

import (
	"context"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
)

// A service move (the land service sending a run back) may follow another run's land move, whose
// context carries that run's HEAD, agents and calling agent: none of them is this run's.
func TestServiceMoveDropsTheCallersReport(t *testing.T) {
	t.Parallel()
	ctx := WithRunnerReport(context.Background(), RunnerReport{Head: "0123456789012345678901234567890123456789",
		Agents: []runner.RunAgent{{ID: "other-runs-agent"}}, HasAgents: true})
	ctx = withServiceMove(WithCallerAgentID(ctx, "other-runs-orchestrator"))
	if !serviceMoveFrom(ctx) {
		t.Fatal("not a service move")
	}
	if rep := runnerReportFrom(ctx); rep.Head != "" || rep.HasAgents || len(rep.Agents) != 0 {
		t.Errorf("the service move kept the caller's report: %+v", rep)
	}
	if id := callerAgentIDFrom(ctx); id != "" {
		t.Errorf("the service move kept the calling agent %q", id)
	}
}

func TestLandRepoKey(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://github.com/Acme/App":      "github.com/acme/app",
		"https://github.com/acme/app.git":  "github.com/acme/app",
		"https://GitHub.com/acme/my.lib/":  "github.com/acme/my.lib",
		"file:///srv/git/App.git":          "local/",
		"https://github.com/acme/app/tree": "",
		"ssh://github.com/acme/app":        "",
		"https://github.com/a_b/app":       "",
	} {
		got, err := landRepoKey(in)
		switch {
		case want == "" && err == nil:
			t.Errorf("%s: got %q, want a refusal", in, got)
		case want == "local/":
			if err != nil || len(got) != len("local/")+12+len("/app") || got[:6] != "local/" || got[len(got)-4:] != "/app" {
				t.Errorf("%s: got %q (%v)", in, got, err)
			}
		case want != "" && (err != nil || got != want):
			t.Errorf("%s: got %q (%v), want %q", in, got, err, want)
		}
	}
	a, _ := landRepoKey("file:///srv/a/app.git")
	b, _ := landRepoKey("file:///srv/b/app.git")
	if a == b {
		t.Errorf("two file repositories share the key %q", a)
	}
}

// The host's counts of what lies past the base branch are about its HEAD: without a HEAD (or with
// a malformed one, or a negative count) the delivery check is told nothing.
func TestRunnerReportDeliveryNeedsAHead(t *testing.T) {
	t.Parallel()
	head := "0123456789012345678901234567890123456789"
	for _, c := range []struct {
		rep  RunnerReport
		want bool
	}{
		{RunnerReport{Head: head, HasDelivery: true}, true},
		{RunnerReport{Head: head, Ahead: 3, Uncommitted: 1, HasDelivery: true}, true},
		{RunnerReport{HasDelivery: true}, false},
		{RunnerReport{Head: "HEAD", HasDelivery: true}, false},
		{RunnerReport{Head: head, Ahead: -1, HasDelivery: true}, false},
		{RunnerReport{Head: head, Uncommitted: -1, HasDelivery: true}, false},
	} {
		got := runnerReportFrom(WithRunnerReport(context.Background(), c.rep))
		if got.HasDelivery != c.want || (c.want && (got.Ahead != c.rep.Ahead || got.Uncommitted != c.rep.Uncommitted)) {
			t.Errorf("%+v: got %+v", c.rep, got)
		}
	}
}
