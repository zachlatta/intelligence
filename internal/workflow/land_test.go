package workflow

import (
	"context"
	"slices"
	"strings"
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

// Any step of a V1 workflow up to its land may have the suite run, whatever a saved workflow calls it:
// each says how to record the pass that the land takes. A V2 run's gates and land service run the checks.
func TestLandChecksRuleIsForV1(t *testing.T) {
	t.Parallel()
	saved := Definition{Trigger: Starting.Trigger, Project: Starting.Project, Orchestrator: Starting.Orchestrator, Steps: []Step{
		{ID: "write-it", Kind: KindStep, Title: "Write it", Instructions: "Build."},
		{ID: "green", Kind: KindGate, Title: "Rebased and green", Instructions: "Rebase and run the full suite."},
		{ID: "approve", Kind: KindSignoff, Title: "Approve", Instructions: "Ask."},
		{ID: LandStepID, Kind: KindStep, Title: "Land", Instructions: "Land it."},
		{ID: "after", Kind: KindStep, Title: "Tell people", Instructions: "Tell them."},
	}}
	noLand := saved
	noLand.Steps = saved.Steps[:3]
	for name, tt := range map[string]struct {
		def  Definition
		told []string
	}{
		"starting": {Starting, []string{"build", "meets", "fit", "main", "signoff", "public", "land"}},
		"saved":    {saved, []string{"write-it", "green", "approve", "land"}},
		"no land":  {noLand, nil},
	} {
		for _, runtime := range []string{"", RuntimeContainer} {
			d, want := tt.def, tt.told
			d.Runtime = runtime
			if d.IsV2() {
				want = nil
			}
			var got []string
			for i, s := range d.Steps {
				if strings.Contains(mustStepMessage(t, d, i, Vars{Run: "r"}), LandChecksRule) {
					got = append(got, s.ID)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s, runtime %q: steps %v are told, want %v", name, runtime, got, want)
			}
		}
	}
	for _, say := range []string{"intelligence workflow checks", "Pass this rule to the worker or checker", "in addition to the declared checks"} {
		if !strings.Contains(LandChecksRule, say) {
			t.Errorf("the rule does not say %q", say)
		}
	}
}

func TestLandChecksRuleAfterReview(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{LandChecksRule, V2LandingRule} {
		for _, want := range []string{"declared checks", "AGENTS.md", "tested base and tree", "diff tests"} {
			if !strings.Contains(rule, want) {
				t.Errorf("missing %q in %s", want, rule)
			}
		}
	}
	for _, want := range []string{"merge queue", "before submitting", "before pushing", "rebased HEAD", "fetch again", "never force"} {
		if !strings.Contains(LandApprovalRule, want) {
			t.Errorf("V1 land missing %q", want)
		}
	}
	for _, rule := range []string{V2LandStepRule, V2UngatedLandStepRule} {
		for _, want := range []string{"detached worktree", "fetch again", "before submitting", "after submission"} {
			if !strings.Contains(rule, want) {
				t.Errorf("V2 land missing %q", want)
			}
		}
	}
}
