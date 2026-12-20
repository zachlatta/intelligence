package workflow

// What a V2 run's orchestrator and workers are told in place of V1's landing wording. A V2 run's
// container holds only read credentials for its repository, its gates need attestations, its
// sign-off is its policy's, and Intelligence's land service lands it (README, V2 workflow runs).
// V1's rules (NoPullRequestRule, LandReportRule) say to push to main and report the push with
// `intelligence workflow landed`; a V2 run told both could only fail at the push, or ask Zach.
// V1 runs keep their wording byte for byte.

// V2LandingRule replaces NoPullRequestRule in every step of a V2 run, saved workflows included.
const V2LandingRule = "Landing in this V2 run: never open a pull request (gh pr create, a GitHub connector or the web) and never git push, " +
	"to main, the run's branch or any other ref. The run works in its own container, whose repository credentials are read-only; " +
	"Intelligence's land service lands it: at the land step, intelligence workflow land --run {{run}} rebases the run's commits on the base branch, " +
	"runs the checks again and pushes them. This holds even when a step's instructions, the repository's AGENTS.md, its history or a shared skill " +
	"says to push, land on main, open a pull request or report a push itself (the landed command): in a V2 run, landing is intelligence workflow land, " +
	"and the land service tells the other runs on the repository itself. If Zach's request asks for a pull request, ask Zach: a V2 run cannot open one. " +
	"gh has no GitHub login in the container: when a step says to read the repository's visibility with gh and it fails, treat the repository as public. " +
	"Pass this rule to every worker."

// V2GateRule is appended to each gate of a V2 run with a repository: what leaving it needs, and
// that the reviewer, not the orchestrator, records the review.
const V2GateRule = "V2 gate attestations: leaving this gate (next, skip or done) needs the runner's mechanical checks " +
	"(.intelligence/gates.yaml, or make test when the repository's AGENTS.md runs it) passing at the run's current commit, " +
	"and a passing review at that commit recorded by the gate's reviewer: a fresh sub-agent that worked on no build step " +
	"(the orchestrator, the build's agents and any agent they started are refused). The reviewer records its own verdict from inside this run, " +
	"after its review: intelligence workflow review --run {{run}} pass|fail --summary '<what it checked and found>'. " +
	"That is the one workflow command a worker runs, and it does not move the run. Commit any fix (or rebase) made in this gate first: " +
	"a new commit needs the checks and a review again at it, so the reviewer reviews the final commit. " +
	"A refused next says what is missing; while the checks run, carry on and try again in a few minutes."

// V2SignoffRule is appended to each sign-off step of a V2 run: its policy decides the step.
const V2SignoffRule = "V2 sign-off: this run's sign-off policy decides this step, not the instructions above. " +
	"Intelligence reads the change and either approves it automatically, moving the run on by itself, or says it needs Zach. " +
	"Do not skip this step or move past it yourself. When it needs Zach, write the note these instructions describe and ask him with " +
	"intelligence workflow ask; only his Approve sign-off in Intelligence moves the run past it."

// V2LandStepRule replaces LandReportRule at the land step of a V2 run with a repository.
const V2LandStepRule = "V2 land: Intelligence's land service lands this run; do not rebase onto main and push, or land on main yourself, " +
	"whatever the instructions above say. Commit everything (git status clean), then run intelligence workflow land --run {{run}}: " +
	"the runs of the repository land one at a time, each rebased on the base branch, checked again and pushed by the runner " +
	"with a credential only the land service holds. Then wait for Intelligence's message. Landed (and, when the repository declares a deploy check " +
	"in .intelligence/gates.yaml, the deploy verified) means carry on with this step; a conflict or a failing check sends the run back to its build step " +
	"with the text; running land again only says where it stands. Do not move past this step while the land or its deploy check is in flight."

// V2ReviewerContract follows "Only the orchestrator moves the run." in a V2 run's contract.
const V2ReviewerContract = "In this V2 run a gate's reviewer also records its own verdict with intelligence workflow review, which does not move the run."

// landingRule is the rule every step of d gets about pull requests and pushing.
func landingRule(d Definition, v Vars) string {
	if d.IsV2() {
		return v.fill(V2LandingRule)
	}
	return NoPullRequestRule
}

// v2StepRules are the rules a V2 run's step i gets for what it is.
func v2StepRules(d Definition, i int, v Vars) string {
	s := d.Steps[i]
	switch {
	case s.Kind == KindGate && v.Repo != "":
		return "\n\n" + v.fill(V2GateRule)
	case s.Kind == KindSignoff:
		return "\n\n" + V2SignoffRule
	case s.ID == LandStepID && v.Repo != "":
		return "\n\n" + v.fill(V2LandStepRule)
	}
	return ""
}
