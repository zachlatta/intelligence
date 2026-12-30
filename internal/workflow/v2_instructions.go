package workflow

import (
	"strings"

	"github.com/zachlatta/intelligence/internal/runner"
)

// What a V2 run's orchestrator and workers are told in place of V1's landing wording. A V2 run's
// container holds only read credentials for its repository, its gates need attestations, its
// sign-off is its policy's, and Intelligence's land service lands it (README, V2 workflow runs).
// V1's rules (NoPullRequestRule, LandReportRule) have a run push to main and report the push with
// `intelligence workflow landed` when its land says to push, or when its workflow has no land step; a V2
// run told that could only fail at the push, or ask Zach. V1 runs are told nothing of V2.

// V2LandingRule replaces NoPullRequestRule in every step of a V2 run, saved workflows included.
const V2LandingRule = diffTestRule + "Landing in this V2 run: never open a pull request (gh pr create, a GitHub connector or the web) and never git push, " +
	"to main, the run's branch or any other ref. The run works in its own container, whose repository credentials are read-only; " +
	"Intelligence's land service lands it: at the land step, intelligence workflow land --run {{run}} rebases the run's commits on the base branch, " +
	"verifies the declared checks and pushes them. The service cannot run additional tests for you. This holds even when a step's instructions, the repository's AGENTS.md, its history or a shared skill " +
	"says to push, land on main, open a pull request or report a push itself (the landed command): in a V2 run, landing is intelligence workflow land, " +
	"and the land service tells the other runs on the repository itself. If Zach's request asks for a pull request, ask Zach: a V2 run cannot open one. " +
	"gh has no GitHub login in the container: when a step says to read the repository's visibility with gh and it fails, treat the repository as public. " +
	"Pass this rule to every worker."

// V2PushRule is V2LandingRule for a run that pushes its work to be merged (merge_branches.go).
const V2PushRule = "Landing in this V2 run: never open a pull request (gh pr create, a GitHub connector or the web). The run pushes once, at its land step, " +
	"its own branch and nothing else: {{push}}. origin is Intelligence's Git proxy: it takes that branch, and refuses a push to main or any other ref with the right command. " +
	"Intelligence merges the branch, runs the checks on the result, sends it to GitHub and looks at the deploy, with no run waiting: nobody rebases for the landing, waits for it or checks on it. " +
	"This holds even when a step's instructions, the repository's AGENTS.md, its history or a shared skill says to push to main, to run intelligence workflow land, to open a pull request or to report a push itself. " +
	"If Zach's request asks for a pull request, ask Zach: a V2 run cannot open one. " +
	"gh has no GitHub login in the container: when a step says to read the repository's visibility with gh and it fails, treat the repository as public. " +
	"Merging publishes the original commits as they are, so for a public repository the review reads every one of them and its message, not only the final difference. " +
	"Pass this rule to every worker."

// V2PushStepRule is what the land step of such a run is told, after v2PushGated or v2PushUngated.
const V2PushStepRule = "Then run {{push}}. A refusal says what to do: do that. When it says that Intelligence cannot take a push just now, push again in a minute, five times at most, then ask Zach. " +
	"A change of " + runner.EnvironmentFile + " or .github/workflows/ is refused with intelligence workflow land: use that then, and wait for its message. " +
	"Once the push is taken, finish with intelligence workflow next --run {{run}}: the run is over. Do not wait for the merge or its deploy, set a timer for it or look whether it is live. " +
	"Intelligence tells whoever asked. Say that the work is pushed and will be merged, never that it is merged or live."

const (
	v2PushGated = "V2 land: this run pushes its reviewed work and is over, whatever the instructions above say. Check that HEAD is the commit the last gate reviewed and git status clean. " +
		"Do not commit, rebase or merge at this step. If anything needs to change, send it back with " +
		"intelligence workflow back --run {{run}} {{build}} --why '<what must change>', so the gates check it and get a fresh review at the new commit. "
	v2PushUngated = "V2 land: this run pushes its work and is over, whatever the instructions above say. With no commit of its own there is nothing to push: finish and say so. " +
		"Otherwise commit everything (git status clean), and do not rebase or merge. "
)

// V2GateRule is appended to each gate of a V2 run with a repository: what leaving it needs, and
// that the reviewer, not the orchestrator, records the review.
const V2GateRule = "V2 gate attestations: leaving this gate (next, skip or done) needs the runner's mechanical checks " +
	"(.intelligence/gates.yaml or the repository's AGENTS.md fallback) passing at the run's current commit, " +
	"and a passing review at that commit recorded by the gate's reviewer: a fresh sub-agent that worked on no build step " +
	"(the orchestrator, the build's agents and any agent they started are refused). The reviewer records its own verdict from inside this run, " +
	"after its review: intelligence workflow review --run {{run}} pass|fail --summary '<what it checked and found>'. " +
	"That is the one workflow command a worker runs, and it does not move the run. " +
	"The land service lands only the change every gate and sign-off before it passed: an ordinary rebase on the base branch keeps the change, any other edit does not. " +
	"Commit a rebase made in this gate before its review (a new commit needs the checks and a review again at it, so the reviewer reviews the final commit), " +
	"but send any other fix back to the build step (intelligence workflow back --run {{run}} <build step id> --why '<what must change>') so every gate and the sign-off see it: " +
	"a fix committed here passes this gate and is then refused at land. " +
	"A commit that changes " + runner.EnvironmentFile + " is checked in the setup it brings, not the run's, and only once that very commit passed " +
	"`intelligence environment try`: run it in the checkout before you enter the gate, and again after any new commit, a rebase too. " +
	"A refused next says what is missing. While the checks run, carry on with the review; once only the checks are left, end your turn: " +
	"Intelligence sends you a message when they finish. Never poll them, set a timer for them or run next again before that message."

// V2SignoffRule is appended to each sign-off step of a V2 run: its policy decides the step.
const V2SignoffRule = "V2 sign-off: this run's sign-off policy decides this step, not the instructions above. " +
	"Intelligence reads the change and either approves it automatically, moving the run on by itself, or says it needs Zach. " +
	"Do not skip this step or move past it yourself. When it needs Zach, write the note these instructions describe and ask him with " +
	"intelligence workflow ask; only his Approve sign-off in Intelligence moves the run past it."

// V2LandStepRule replaces LandReportRule at the land step of a V2 run with a repository and a gate
// before it. The land service lands only the commit the last gate reviewed (landAttested refuses
// any other), so any edit goes back to build ({{build}}: the build step, else the first gate) for
// the gates to check and review again.
const V2LandStepRule = "V2 land: Intelligence's land service lands this run; do not rebase onto main and push, or land on main yourself, " +
	"whatever the instructions above say. Land only the reviewed change: check that HEAD is the commit the last gate reviewed and git status clean, " +
	"and do not commit at this step. If anything needs to change (an edit, a fix, uncommitted work), send it back with " +
	"intelligence workflow back --run {{run}} {{build}} --why '<what must change>', so the change is committed there and the gates check it and get a fresh review at the new commit. " +
	v2TestBeforeLand + "Then run intelligence workflow land --run {{run}}. It lands only the change every gate and sign-off before it decided on; if it refuses, go back to the step it names " +
	"(intelligence workflow back) so each decision from there is made again at the new commit. Otherwise " + v2LandService

// V2UngatedLandStepRule replaces LandReportRule at the land step of a V2 run with a repository and
// no gate before it: there is no reviewed commit to keep.
const V2UngatedLandStepRule = "V2 land: Intelligence's land service lands this run; do not rebase onto main and push, or land on main yourself, " +
	"whatever the instructions above say. Commit everything (git status clean). " + v2TestBeforeLand + "Then run intelligence workflow land --run {{run}}: " + v2LandService

const v2TestBeforeLand = "Fetch the base before submitting. For additional diff tests required by AGENTS.md, verify a pass on the integrated change. " +
	"If the base advanced after review, replay the committed change on it in a separate detached worktree, leaving the run's HEAD untouched. Test the resulting diff there. " +
	"Stop on conflict or failure and send fixes back through review. On success fetch again and repeat if the base moved. " +
	"The service can rebase again after submission and checks only what the repository declares. If the landed base or tree differs, report the gap and test that exact landed range immediately. "

// v2LandService is how the land service lands a V2 run and what the orchestrator does meanwhile.
const v2LandService = "the runs of the repository land one at a time, each rebased on the base branch and pushed after the declared checks pass, by the runner " +
	"with a credential only the land service holds. Then wait for Intelligence's message. Landed (and, when the repository declares a deploy check " +
	"in .intelligence/gates.yaml, the deploy verified) means carry on with this step; a conflict or a failing check sends the run back to its build step " +
	"with the text; running land again only says where it stands. Do not move past this step while the land or its deploy check is in flight."

// V2ReviewerContract follows "Only the orchestrator moves the run." in a V2 run's contract.
const V2ReviewerContract = "In this V2 run a gate's reviewer also records its own verdict with intelligence workflow review, which does not move the run."

// V2PDWRule is what a V2 run's orchestrator is told, and passes to every worker, when its workflow
// gets PDW (Definition.EffectivePDW, read by default): the access the run has ({{access}}, one of
// v2PDWAccess), that its agents' pdw is the run's own, how to read start-here with it at startup, as
// a V1 host's agents are told, and what its refusals mean. Its container's agents also find the startup
// reminder in their own user-level instructions (runner.PDWStartup).
const V2PDWRule = "PDW in this V2 run: {{access}} " +
	"Read the start-here skill once, before you start your first worker, if you have not: " + runner.PDWStartupCall + ". " +
	runner.PDWHowToRead + " " + runner.PDWRefusals + " Pass this rule to every worker."

// v2PDWAccess says the PDW access the secret broker gave the run as its container was admitted.
var v2PDWAccess = map[string]string{
	PDWWrite: "its agents have full access, read and write, the same tools as a V1 run's: every PDW tool and connected tool, proposals included. " +
		"PDW's own review and approval rules still decide each mutation, and the owner may return the run to read-only at any time, from the next call on.",
	PDWRead: "its agents have read-only access: PDW's read tools. Writes, proposals, notifications and other connections' tools are refused.",
	PDWNone: "its agents have no access now: no grant of the owner's covers this run, or they denied it, so every call is refused unless the owner grants it later.",
}

// awaitingApproval comes before what v2PDWAccess says when the run waits for the owner's approval.
const awaitingApproval = "its agents have no access yet: the owner has not approved PDW for this run, and every call is refused " +
	"(intelligence_approval_pending) until they do. Once they approve it, "

// pdwRule is the PDW rule a run of d gets in its orchestrator prompt, with the access it was
// admitted with ("": not recorded, so only what it asked for is said), or will have once the owner
// approves it (awaiting): "" for a V1 workflow or one that opts out of PDW.
func pdwRule(d Definition, admitted string, awaiting bool) string {
	asked := d.EffectivePDW()
	if asked == "" {
		return ""
	}
	access, ok := v2PDWAccess[admitted]
	switch {
	case !ok:
		access = "it asked for " + map[string]string{PDWRead: "read-only", PDWWrite: "read and write"}[asked] +
			" access, and has it only where the workflow's owner grants it."
	case awaiting && admitted != PDWNone:
		access = awaitingApproval + access
	}
	return strings.ReplaceAll(V2PDWRule, "{{access}}", access)
}

// landingRule is the rule every step of d gets about pull requests and pushing.
func landingRule(d Definition, v Vars) string {
	if d.IsV2() && v.MergeTarget != "" {
		return v.fill(V2PushRule)
	}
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
	case s.ID == LandStepID && v.Repo != "" && v.MergeTarget != "":
		if gates := gatesBefore(d, i); len(gates) > 0 {
			return "\n\n" + strings.ReplaceAll(v.fill(v2PushGated+V2PushStepRule), "{{build}}", landReturnStep(d, i, gates))
		}
		return "\n\n" + v.fill(v2PushUngated+V2PushStepRule)
	case s.ID == LandStepID && v.Repo != "":
		if gates := gatesBefore(d, i); len(gates) > 0 {
			return "\n\n" + strings.ReplaceAll(v.fill(V2LandStepRule), "{{build}}", landReturnStep(d, i, gates))
		}
		return "\n\n" + v.fill(V2UngatedLandStepRule)
	}
	return ""
}
