package workflow

import (
	"strings"
	"testing"
)

// v2Prompts are the orchestrator's prompt and every step's message of d run as a V2 workflow on a
// repository.
func v2Prompts(t *testing.T, d Definition, v Vars) (orchestrator string, steps []string) {
	t.Helper()
	d.Runtime = RuntimeV2
	orchestrator = mustOrchestratorPrompt(t, "Factory Task", d, v)
	for i := range d.Steps {
		steps = append(steps, mustStepMessage(t, d, i, v))
	}
	return orchestrator, steps
}

// A V2 run's container holds only read credentials, and Intelligence's land service lands it, so
// nothing a V2 orchestrator or its workers are told may say to push, land on main themselves or
// report a push with `landed` (which the server refuses for V2): the starting workflow and a saved
// one with its own wording alike. The V2 text replaces V1's push rules; V1's own text is unchanged
// (TestWorkflowsLandWithoutPullRequests).
// A run that was started with a gateway that takes pushes is told to push its branch and to stop, in every step and
// whatever its workflow says; none of its steps has the land service's rule beside it.
func TestV2RunThatPushesIsToldNothingElse(t *testing.T) {
	t.Parallel()
	saved := clone(Starting)
	saved.Steps[saved.Index("land")].Instructions = "Rebase and git push origin HEAD:main, then wait for the deploy."
	v := Vars{Run: "run-1", Input: "Fix the example page", Repo: "https://github.com/example/app", Branch: "wf-1", MergeTarget: "main"}
	orch, steps := v2Prompts(t, saved, v)
	for i, p := range append([]string{orch}, steps...) {
		if strings.Count(p, v.fill(V2PushRule)) != 1 || strings.Contains(p, V2LandingRule[:200]) || strings.Contains(p, "{{") {
			t.Errorf("prompt %d does not have the push rule alone", i)
		}
	}
	land := steps[saved.Index("land")]
	for _, want := range []string{"git push origin HEAD:merge/main/run-1", "the run is over", "Do not wait for the merge", "intelligence workflow back --run run-1 build"} {
		if !strings.Contains(land, want) {
			t.Errorf("the land step does not say %q", want)
		}
	}
	if strings.Contains(land, "Then wait for Intelligence's message") {
		t.Error("the land step says to wait")
	}
}

func TestV2InstructionsNeverSayToPush(t *testing.T) {
	t.Parallel()
	saved := clone(Starting)
	saved.Orchestrator.Instructions = "Coordinate this task."
	saved.Steps[saved.Index("land")].Instructions = "Land on main the way AGENTS.md says and wait for the deploy."
	v := Vars{Run: "run-1", Input: "Fix the example page", Repo: "https://github.com/example/app", Branch: "wf-factory-task-fix-run-1"}
	for name, d := range map[string]Definition{"starting": Starting, "saved": saved} {
		t.Run(name, func(t *testing.T) {
			orch, steps := v2Prompts(t, d, v)
			all := append([]string{orch}, steps...)
			for i, p := range all {
				for _, bad := range []string{"git push origin HEAD:main", "push the rebased commits straight to main",
					"intelligence workflow landed", NoPullRequestRule, LandReportRule} {
					if strings.Contains(p, bad) {
						t.Errorf("prompt %d tells a V2 run %q", i, bad)
					}
				}
				if n := strings.Count(p, v.fill(V2LandingRule)); n != 1 {
					t.Errorf("prompt %d has the V2 landing rule %d times, want once", i, n)
				}
			}
			for i, s := range d.Steps {
				msg := steps[i]
				switch {
				case s.ID == LandStepID:
					if !strings.Contains(msg, "intelligence workflow land --run run-1") ||
						!strings.Contains(msg, strings.ReplaceAll(v.fill(V2LandStepRule), "{{build}}", "build")) {
						t.Errorf("the land step does not say to land the reviewed HEAD through the land service:\n%s", msg)
					}
					if !strings.Contains(msg, "intelligence workflow back --run run-1 build --why") || strings.Contains(msg, "{{") {
						t.Errorf("the land step does not send edits back to build for a fresh review:\n%s", msg)
					}
				case s.Kind == KindGate:
					if !strings.Contains(msg, "intelligence workflow review --run run-1 pass|fail") || !strings.Contains(msg, v.fill(V2GateRule)) {
						t.Errorf("gate %s does not say how its reviewer records the review:\n%s", s.ID, msg)
					}
				case s.Kind == KindSignoff:
					if !strings.Contains(msg, V2SignoffRule) {
						t.Errorf("the sign-off step does not say the policy decides it:\n%s", msg)
					}
				}
				if s.Kind != KindGate && strings.Contains(msg, V2GateRule[:40]) {
					t.Errorf("step %s (%s) has the gate rule", s.ID, s.Kind)
				}
			}
			// Only the orchestrator moves the run, but a V2 gate's reviewer records its own review.
			if !strings.Contains(orch, V2ReviewerContract) {
				t.Errorf("the V2 contract does not let the gate's reviewer record its review")
			}
		})
	}
	// The rules say what replaces the V1 wording, so a step's own push wording cannot win.
	for _, want := range []string{"never git push", "intelligence workflow land --run {{run}}", "read-only", "landed", "Pass this rule to every worker"} {
		if !strings.Contains(V2LandingRule, want) {
			t.Errorf("V2 landing rule misses %q", want)
		}
	}
	for _, want := range []string{"intelligence workflow land --run {{run}}", "back to its build step", "Do not move past"} {
		if !strings.Contains(V2LandStepRule, want) || !strings.Contains(V2UngatedLandStepRule, want) {
			t.Errorf("V2 land step rules miss %q", want)
		}
	}
	// A gated run lands only the commit its last gate reviewed (the land service refuses any other),
	// so the land step asks for the reviewed HEAD, clean, and sends any edit back to build for the
	// gates to check and review again.
	for _, want := range []string{"HEAD is the commit the last gate reviewed", "git status clean", "do not commit at this step",
		"intelligence workflow back --run {{run}} {{build}}", "fresh review"} {
		if !strings.Contains(V2LandStepRule, want) {
			t.Errorf("gated V2 land step rule misses %q", want)
		}
	}
	if strings.Contains(V2LandStepRule, "Commit everything") {
		t.Errorf("gated V2 land step rule says to commit at land, after the last review")
	}
	if !strings.Contains(V2UngatedLandStepRule, "Commit everything") {
		t.Errorf("ungated V2 land step rule does not say to commit before landing")
	}
}

// A V2 workflow with no gate before its land step has no reviewed commit to keep: its land step
// says to commit everything and land, and not the gated rule.
func TestV2UngatedLandStep(t *testing.T) {
	t.Parallel()
	d := Definition{Runtime: RuntimeV2, Orchestrator: Starting.Orchestrator, Steps: []Step{
		{ID: "build", Kind: KindStep, Title: "Do the work", Instructions: "Do it."},
		{ID: LandStepID, Kind: KindStep, Title: "Land", Instructions: "Land it."},
	}}
	v := Vars{Run: "run-1", Input: "Fix it", Repo: "https://github.com/example/app", Branch: "wf-x"}
	land := mustStepMessage(t, d, 1, v)
	if !strings.Contains(land, v.fill(V2UngatedLandStepRule)) || strings.Contains(land, v.fill(V2LandStepRule)) {
		t.Errorf("an ungated V2 land step does not get the ungated rule:\n%s", land)
	}
	// gh has no login in a run container: a visibility check that fails is not a reason to skip
	// the public repository review.
	if !strings.Contains(V2LandingRule, "treat the repository as public") {
		t.Errorf("V2 landing rule does not say how to read visibility without gh")
	}
}

// A V2 run with no repository has nothing to land: its land step gets neither V1's push report
// nor the land service's instructions, and its gates no review rule (the server checks none).
func TestV2InstructionsWithoutARepository(t *testing.T) {
	t.Parallel()
	_, steps := v2Prompts(t, Starting, Vars{Run: "run-1", Input: "Answer a question"})
	land := steps[Starting.Index(LandStepID)]
	for _, bad := range []string{LandReportRule, V2LandStepRule[:40], "git push origin HEAD:main"} {
		if strings.Contains(land, bad) {
			t.Errorf("a V2 run without a repository is told %q", bad)
		}
	}
	if strings.Contains(steps[Starting.Index("meets")], "intelligence workflow review") {
		t.Errorf("a V2 gate without a repository asks for a review attestation")
	}
}

// V1 runs keep their wording: the push rule and the land report, and none of V2's.
func TestV1InstructionsHaveNoV2Rules(t *testing.T) {
	t.Parallel()
	v := Vars{Run: "run-1", Input: "Fix it", Repo: "/repos/app", Branch: "wf-x"}
	for _, runtime := range []string{"", RuntimeV1, RuntimePaseo} {
		d := clone(Starting)
		d.Runtime = runtime
		orch := mustOrchestratorPrompt(t, "Factory Task", d, v)
		if strings.Contains(orch, V2ReviewerContract) || strings.Contains(orch, "V2") {
			t.Errorf("runtime %q: the V1 orchestrator prompt mentions V2", runtime)
		}
		for i := range d.Steps {
			msg := mustStepMessage(t, d, i, v)
			if strings.Contains(msg, "V2") || !strings.Contains(msg, NoPullRequestRule) {
				t.Errorf("runtime %q step %d: V1 wording changed", runtime, i)
			}
		}
		if !strings.Contains(mustStepMessage(t, d, d.Index(LandStepID), v), v.fill(LandReportRule)) {
			t.Errorf("runtime %q: the V1 land step lost its push report rule", runtime)
		}
	}
}

// A V2 run's agents get PDW as a V1 run's do, with no opt-in: by default the orchestrator is told
// that its pdw CLI is already set up for the run (read-only unless the workflow asks for write),
// to read the start-here skill at startup through it, and what PDW's answers mean while the
// owner's grant is pending, denied or missing, never to reach for a host credential instead; and
// to pass that on to every worker. A workflow that opts out (pdw none) and V1 runs, whose agents
// use the host's own login and its own startup reminder, get none of it.
func TestV2RunsGetPDWStartup(t *testing.T) {
	t.Parallel()
	v := Vars{Run: "run-1", Input: "Fix it", Repo: "https://github.com/example/app", Branch: "wf-x"}
	startup := `pdw call skills__skill_read --output text --data '{"name":"start-here","format":"markdown"}'`
	for _, tc := range []struct{ pdw, access string }{{"", "read-only"}, {PDWRead, "read-only"}, {PDWWrite, "read and write"}} {
		d := clone(Starting)
		d.PDW = tc.pdw
		orch, _ := v2Prompts(t, d, v)
		for _, want := range []string{startup, "intelligence_approval_pending", tc.access, "Pass this rule to every worker",
			"never ask for a PDW token", "host's", "before you start your first worker", "not curl", "whole and unpiped",
			"no separate check of its last line", "do not retry it in a loop", "intelligence_forbidden", "grants and approvals are the owner's"} {
			if !strings.Contains(orch, want) {
				t.Errorf("pdw %q: the V2 orchestrator prompt lacks %q", tc.pdw, want)
			}
		}
		if n := strings.Count(orch, startup); n != 1 {
			t.Errorf("pdw %q: the startup read appears %d times, want once", tc.pdw, n)
		}
	}
	// The access the broker admitted the run with is what it is told, whatever its workflow asked for.
	for admitted, want := range map[string]string{PDWWrite: "full access, read and write, the same tools as a V1 run's", PDWRead: "read-only access: PDW's read tools", PDWNone: "no access now"} {
		for _, asked := range []string{"", PDWRead, PDWWrite} {
			d := clone(Starting)
			d.PDW, v.PDWAccess = asked, admitted
			if orch, _ := v2Prompts(t, d, v); strings.Count(orch, "PDW in this V2 run: its agents have "+want) != 1 || !strings.Contains(orch, startup) {
				t.Errorf("a run that asked for %q and was admitted with %s is not told %q", asked, admitted, want)
			}
			// Waiting for the owner's approval, it is told it has none yet, then what it will have.
			if admitted == PDWNone {
				continue
			}
			v.PDWAwaiting = true
			orch, _ := v2Prompts(t, d, v)
			if strings.Contains(orch, "PDW in this V2 run: its agents have "+want) ||
				strings.Count(orch, "PDW in this V2 run: its agents have no access yet: the owner has not approved PDW for this run") != 1 ||
				strings.Count(orch, "Once they approve it, its agents have "+want) != 1 {
				t.Errorf("a waiting run that asked for %q is not told it has none until approved, then %q", asked, want)
			}
			v.PDWAwaiting = false
		}
	}
	v.PDWAccess = ""
	d := clone(Starting)
	d.PDW = PDWNone
	if orch, _ := v2Prompts(t, d, v); strings.Contains(orch, startup) || strings.Contains(orch, "intelligence_approval_pending") {
		t.Errorf("a V2 workflow that opts out of PDW is told to use it:\n%s", orch)
	}
	for _, runtime := range []string{"", RuntimeV1} {
		d := clone(Starting)
		d.Runtime = runtime
		if orch := mustOrchestratorPrompt(t, "Factory Task", d, v); strings.Contains(orch, startup) || strings.Contains(orch, "intelligence_approval_pending") {
			t.Errorf("runtime %q: a V1 orchestrator is told about the gateway's PDW", runtime)
		}
	}
}

// A V2 workflow whose gates come before any work step still lands only the reviewed commit (the
// land service refuses any other), so its land step gets the gated rule, sending an edit back to its
// first gate for a fresh review.
func TestV2LandStepAfterGateWithoutBuild(t *testing.T) {
	t.Parallel()
	d := Definition{Runtime: RuntimeV2, Orchestrator: Starting.Orchestrator, Steps: []Step{
		{ID: "verify", Kind: KindGate, Title: "Review", Instructions: "Review the change."},
		{ID: LandStepID, Kind: KindStep, Title: "Land", Instructions: "Land it."},
	}}
	msg := mustStepMessage(t, d, 1, Vars{Run: "run-1", Input: "Check it", Repo: "https://github.com/example/app"})
	if strings.Contains(msg, "Commit everything") || !strings.Contains(msg, "intelligence workflow back --run run-1 verify") {
		t.Fatalf("a land after a gate with no build step does not keep the reviewed commit:\n%s", msg)
	}
}

// The land service lands only the change every gate and sign-off before it decided on (an ordinary
// rebase keeps it), so a gate's rule says a fix made there goes back to build, not on to the next
// gate, and a land step's rule says a refused land names the step to go back to.
func TestV2RulesSayAFixGoesBackThroughEveryGate(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"ordinary rebase", "intelligence workflow back --run {{run}}", "every gate", "sign-off"} {
		if !strings.Contains(V2GateRule, want) {
			t.Errorf("V2 gate rule misses %q", want)
		}
	}
	if strings.Contains(V2GateRule, "Commit any fix (or rebase) made in this gate first") {
		t.Error("V2 gate rule still has a gate commit its own fixes and move on")
	}
	if !strings.Contains(V2LandStepRule, "go back to the step it names") {
		t.Error("V2 land step rule does not say a refused land names the step to go back to")
	}
}
