package workflow

// Landing on an approved change (README, Workflows, Approved changes and holds). A sign-off approves
// the change, so when the base branch moved under it the run does not go back only to rebase:
//
//   - a V1 run's land step runs `intelligence workflow land` in the run's worktree. The CLI rebases,
//     runs the repository's checks and compares the result with the approved commit
//     (runner.CheckLand); the move carries what it read, and the server decides and records it
//     (land_checks): land, run the review gate again and keep the sign-off, or go back to the
//     sign-off step with the reason. What may land goes in the merge queue while that lands, and
//     else the run pushes it (land_route.go).
//   - a V2 run's land service compares them under its lease, just before the push (land.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/signoff"
)

// LandApprovalRule is appended to a V1 land step at runtime, so saved workflows get it too.
const LandApprovalRule = "Main moved since the sign-off? The sign-off approves the change, not the commit of main it sat on, so this rule replaces what this step says about going back when main moved. " +
	"Before any push, the worker runs intelligence workflow land --run {{run}} in the run's worktree, with everything committed. It fetches and rebases, makes sure the repository's checks passed on the result (when the repository declares none, add --test '<command>', its normal test command as its AGENTS.md or README names it), " +
	"compares it with the approved commit, and says which of these to do: nothing, because the merge queue has the change (do not push, report it and end the turn: a message says when it landed, or why not); finish the repository's tests before pushing when the change lands the ordinary way; have a fresh checker run the review gate again, with the sign-off kept; or, when the rebase conflicts, the change is not the approved one or the checks fail, " +
	"nothing more, because Intelligence has sent the run back to its sign-off step with the reason. Do not send the run back only to rebase, and do not rebase or edit by hand before running it. " +
	"Public checks always run. For other declared checks a recorded pass on the same files stands, and after a rebase it runs them itself, where a check's time limit includes its wait for the host's test slot. " +
	"For the approved commit on a main that has not moved, with no recorded pass of the declared tests, it refuses, starts no checks and decides nothing: record a pass with intelligence workflow checks in this worktree, then run it again. " +
	"Because land can hand the change to the merge queue, verify the diff tests required by AGENTS.md before submitting. If the base moved, test the integrated change in a separate detached worktree first. " +
	"On permission to push, verify the diff tests on the rebased HEAD against the fetched base before pushing. Run any missing tests there and stop on failure. " +
	"Then fetch again. If main advanced or the push is rejected as stale, repeat land and the diff tests on the new result, never force. Pass this rule to the worker that pushes."

const diffTestRule = "Before a push, test the diff on the newest main as the repository's AGENTS.md directs. This overrides generic full-suite instructions. Where GitHub runs the only full suite after the push, keep testing the diff even when main moved. " +
	"Land verifies the declared checks (.intelligence/gates.yaml or the repository fallback). Separately record the tested base and tree for any additional diff tests required by AGENTS.md. Reuse only matching passes. "

// LandChecksRule is appended at runtime to each step of a V1 workflow up to and including its land
// (landChecksStep), so saved workflows get it too.
const LandChecksRule = "Tests and the land: " + diffTestRule + "Run the repository's checks with intelligence workflow checks, in the run's worktree, after any rebase and with everything committed, in place of running them by hand. " +
	"It records a pass of the tests for that commit's files, and neither a later step that runs it nor the land runs them again while the files stay the same. " +
	"For a test command required by AGENTS.md, use intelligence workflow checks --test '<that command>'. It runs that command in addition to the declared checks. An identical required command runs once. Where the repository declares only public checks, land needs no recorded pass. " +
	"A sign-off is no test run: where the repository declares tests, for the approved commit on a main that has not moved, land needs that recorded pass and does not start the checks itself. " +
	"If land says no pass is recorded, it decided nothing: run that command there, then land again. " +
	"After a rebase, land runs the declared checks itself. With required non-public checks, land ignores supplementary --test commands. Run those with checks on the integrated commit before pushing. " +
	"So where a machine must not run the repository's suite, run neither checks nor land there: say so, and do not push. " +
	"A check's time limit (its timeout in .intelligence/gates.yaml; 45 minutes for a make test that AGENTS.md asks for, or for --test) includes its wait for the host's test slot: one that runs out in the line records no pass, and in a land sends the run back to its sign-off. " +
	"Pass this rule to the worker or checker that runs the tests."

// landChecksStep says step i of d is told LandChecksRule. A saved workflow names its steps as it likes,
// so none before the land is taken for one that runs no tests.
func landChecksStep(d Definition, i int) bool { return !d.IsV2() && i <= d.Index(LandStepID) }

// SignoffHoldRule is appended to each sign-off step at runtime, so saved workflows get it too.
const SignoffHoldRule = "Sign-off and main: a sign-off approves the change, and it stays good when main moves. Whoever signs off: do not send this run back only to rebase, and do not hold back an approval because another run lands first. " +
	"Approve; if this run must land after another one, approve with a hold on that run, \"land after run <id> lands\" or \"land after run <id>'s watch ends\" " +
	"(intelligence bot runs approve or intelligence agent-token approve, with --hold '<that sentence>'; or the field beside Approve sign-off). A hold is never a time. " +
	"Orchestrator: make the ask from the run's worktree with everything committed, so the approval records the commit; if a reply asks only for a rebase, that is no reason to go back: the land step rebases."

// landApproval is the sign-off approval a run lands on (the land_approvals view).
type landApproval struct {
	change         int64
	step           int
	sha, base      string
	patch          []string
	reviewed       string // the commit whose repeated review at the land step passed last, "" none
	pending        int64  // the land check whose repeated review is still to come, 0 none
	pendingHead    string
	pendingAgent   string
	pendingVerdict string // why that review is needed
}

// approvalToLand is the approval r lands on, nil when none stands or it recorded no commit.
func approvalToLand(ctx context.Context, tx pgx.Tx, runID string) (*landApproval, error) {
	var a landApproval
	err := tx.QueryRow(ctx, `SELECT a.change_id, a.step, a.sha, a.base, a.patch, a.reviewed_sha,
			coalesce(k.id, 0), coalesce(k.head, ''), coalesce(k.agent_id, ''), coalesce(k.why, '')
		FROM land_approvals a LEFT JOIN LATERAL (
			SELECT * FROM land_checks WHERE change_id = a.change_id ORDER BY id DESC LIMIT 1
		) k ON k.review = 'pending'
		WHERE a.run_id = $1 AND a.sha <> ''`, runID).Scan(&a.change, &a.step, &a.sha, &a.base, &a.patch, &a.reviewed,
		&a.pending, &a.pendingHead, &a.pendingAgent, &a.pendingVerdict)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

// checkSignoffStands refuses a land of a run that asked for a sign-off unless its latest one stands: a
// land_approvals row, with no denial of that step recorded since. A run that never asked has none to
// check, and an approval that recorded no commit stands like any other.
func checkSignoffStands(ctx context.Context, tx pgx.Tx, runID string) error {
	var refused bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM signoff_changes WHERE run_id = $1)
		AND NOT EXISTS (SELECT 1 FROM land_approvals a JOIN signoff_changes c ON c.id = a.change_id
			WHERE a.run_id = $1 AND NOT EXISTS (SELECT 1 FROM workflow_run_events e
				WHERE e.run_id = a.run_id AND e.kind = 'denied' AND e.step = a.step AND e.id > c.approved_event_id))`, runID).Scan(&refused); err != nil {
		return err
	}
	if refused {
		return conflict("The latest sign-off is not approved. Do not push. Go back to the sign-off step and ask.")
	}
	return nil
}

// recordLandCheck keeps c, decided outcome because of why, against r's approval a.
func (e *Engine) recordLandCheck(ctx context.Context, tx pgx.Tx, r run, a landApproval, c runner.LandCheck, outcome, why string) error {
	detail, err := json.Marshal(c)
	if err != nil {
		return err
	}
	var review *string
	if outcome == runner.LandRuleReview {
		p := "pending"
		review = &p
	}
	if _, err := tx.Exec(ctx, `INSERT INTO land_checks (account_id, run_id, change_id, step, head, base, outcome, why, detail, agent_id, created_at, review)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`, r.Account, r.ID, a.change, r.Step, c.Head, c.Base, outcome, why, detail,
		callerAgentIDFrom(ctx), e.Now(), review); err != nil {
		return err
	}
	return e.event(ctx, tx, r, "land_check", ptr(r.Step), nil, map[string]string{
		runner.LandRuleLand:    "Lands on the sign-off it has: ",
		runner.LandRuleReview:  "The review runs again, and the sign-off stays: ",
		runner.LandRuleSignoff: "Back to the sign-off: ",
	}[outcome]+why+".")
}

// landV1 is the land move of a V1 run: what its rebased commit may do on the sign-off it has.
func (e *Engine) landV1(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	if !onLandStep(r) {
		return "", conflict("land runs at a step with id %q; this run is at step %d.", LandStepID, r.Step+1)
	}
	if err := checkSignoffStands(ctx, tx, r.ID); err != nil {
		return "", err
	}
	if err := refuseBranchOnTag(ctx, tx, r); err != nil {
		return "", err
	}
	k, err := e.workerRepo(ctx, tx, r)
	if err != nil {
		return "", err
	}
	a, err := approvalToLand(ctx, tx, r.ID)
	if err != nil {
		return "", err
	}
	if a == nil {
		if _, gate, err := e.ordinaryGate(ctx, tx, k); err != nil {
			return "", err
		} else if gate != ReleasesOff {
			return "", conflict("No current signed change. Do not push.")
		}
		return "No sign-off of this run recorded an approved commit, so there is nothing to compare: land it the way its land step says.",
			e.event(ctx, tx, r, landDirectEvent, ptr(r.Step), nil, "No sign-off of it recorded an approved commit.")
	}
	c := m.Check
	switch {
	case c == nil:
		return "", bad("land reads the run's commit itself: run intelligence workflow land --run %s in the run's worktree, a git checkout with an origin.", r.ID)
	case (c.Head != "" && !commitRe.MatchString(c.Head)) || !commitRe.MatchString(c.Base) || !commitRe.MatchString(c.Approved) ||
		(c.Head == "" && c.Conflict == ""):
		return "", bad("the land check is not one the CLI makes: run intelligence workflow land in the run's worktree.")
	case c.Approved != a.sha:
		return "", conflict("The approval changed while this was checked: run intelligence workflow land --run %s again.", r.ID)
	}
	branch := c.Branch
	if !runner.ValidBranch(branch) {
		branch = "main"
	}
	outcome, why := c.Verdict()
	if outcome != runner.LandRuleSignoff && !c.Tested {
		return "", bad("No pass of the repository's tests is recorded for %s, and the approval does not count as one. In the run's worktree, run intelligence workflow checks "+
			"(with --test '<its normal test command>' where the repository declares none), then intelligence workflow land --run %s again; after a rebase, land runs them itself. "+
			"Where this machine must not run them, run neither. Do not push before.", shortSha(c.Head), r.ID)
	}
	if err := e.recordLandCheck(ctx, tx, r, *a, *c, outcome, why); err != nil {
		return "", err
	}
	if err := e.retireWorker(ctx, tx, k, r, c.Branch, c.Base, outcome == runner.LandRuleLand); err != nil {
		return "", err
	}
	switch outcome {
	case runner.LandRuleLand:
		direct := "It was told to push before, and had not said how that went."
		if told, err := toldToPush(ctx, tx, r, *c, e.Now()); err != nil {
			return "", err
		} else if !told {
			var msg string
			if msg, direct, err = e.routeLand(ctx, tx, k, r, "", c.Head); err != nil || msg != "" {
				return msg, err
			}
		}
		note, err := e.reserveWorker(ctx, tx, k, r, *c)
		if err != nil {
			return "", err
		}
		if err := e.event(ctx, tx, r, landDirectEvent, ptr(r.Step), nil, direct); err != nil {
			return "", err
		}
		if err := e.recordTold(ctx, tx, r, c.Base, c.Head, direct); err != nil {
			return "", err
		}
		return note + fmt.Sprintf("Land it on the sign-off it has: %s. Checks: %s. No new sign-off and no new review.\n\n"+
			"Push now, from this worktree and without a force: git push origin HEAD:%s. Then report it: intelligence workflow landed --run %s --range %s..%s. "+
			"If the push is rejected because the base branch moved, run intelligence workflow land --run %s again. "+
			"After the push, carry on with the rest of the land step.", why, c.Checks, branch, r.ID, c.Base, c.Head, r.ID), nil
	case runner.LandRuleReview:
		return e.reviewAgainText(r, *a, why, c.Head, c.Base), nil
	}
	return e.backToSignoff(ctx, tx, r, *a, why, "Back to the sign-off")
}

// reviewAgainText tells whoever lands r to have its review gate run again at head, on base.
func (e *Engine) reviewAgainText(r run, a landApproval, why, head, base string) string {
	gate, how := "review", ""
	if gates := gatesBefore(r.Def, a.step); len(gates) > 0 {
		s := r.Def.Steps[gates[0]]
		gate = fmt.Sprintf("review gate (%s)", s.Title)
		if t := strings.TrimSpace(s.Instructions); t != "" {
			how = "\n\nThe gate's own instructions, for the checker:\n\n" + t
		}
	}
	return fmt.Sprintf("Do not push yet: %s. The sign-off stays, and the %s runs once more at %s, on %s.\n\n"+
		"Have a fresh checker, one that neither built nor lands this run, review the run's change (git diff %s %s) together with what the base branch changed under it, "+
		"and record its verdict from this worktree: intelligence workflow review --run %s pass|fail --summary '<what it found>'. "+
		"A pass: run intelligence workflow land --run %s again, and it lands on the sign-off it has. "+
		"A fail: Intelligence sends the run back to its sign-off step with the finding, to fix it and ask again.%s",
		why, gate, shortSha(head), shortSha(base), shortSha(base), shortSha(head), r.ID, r.ID, how)
}

// backToSignoff sends r from its land step back to the sign-off step whose approval does not hold
// any more, and tells its orchestrator when someone else (a worker, a checker) made the move.
func (e *Engine) backToSignoff(ctx context.Context, tx pgx.Tx, r run, a landApproval, why, what string) (string, error) {
	if a.step >= len(r.Def.Steps) || a.step >= r.Step {
		return "", conflict("%s, and the run's sign-off step is not before this one: ask Zach.", why)
	}
	msg, err := e.move(withServiceMove(ctx), tx, r, Move{Move: "back", Step: r.Def.Steps[a.step].ID, Why: why +
		". Fix what this names (on top of the base branch, committed, with the tests passing), then ask for the sign-off again and say in the note what changed since the last approval."})
	if err != nil {
		return "", err
	}
	if err := e.checkpointContainer(ctx, tx, r, "back"); err != nil {
		return "", err
	}
	if caller := callerAgentIDFrom(ctx); caller == "" || caller != r.Orchestrator {
		back := r
		back.Step = a.step
		if err := e.sendInput(ctx, tx, back, "message", what, "This run went back to its sign-off step: "+why+".\n\n"+msg, nil); err != nil {
			return "", err
		}
		return "Not landed: " + why + ". Intelligence sent the run back to its sign-off step and told its orchestrator. Do not push; report this and end your turn.", nil
	}
	return "Not landed: " + why + ".\n\n" + msg, nil
}

// landReview records the verdict of the review a land asked for again at r's land step (V1).
func (e *Engine) landReview(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	a, err := approvalToLand(ctx, tx, r.ID)
	if err != nil {
		return "", err
	}
	if a == nil || a.pending == 0 {
		return "", conflict("No review is due at this land step: intelligence workflow land --run %s says when one is.", r.ID)
	}
	reviewer := callerAgentIDFrom(ctx)
	switch {
	case reviewer == "":
		return "", bad("review needs the reviewing agent's id (PASEO_AGENT_ID): run it as the reviewing agent.")
	case reviewer == r.Orchestrator || reviewer == a.pendingAgent:
		return "", forbidden("Whoever runs or lands the change does not review it: start a fresh sub-agent, and have it record its verdict.")
	case m.Change == nil || m.Change.Head != a.pendingHead:
		return "", conflict("The review is due at %s, and this checkout is not at it: review that commit, from the run's worktree. "+
			"If the change moved on, run intelligence workflow land --run %s again first.", shortSha(a.pendingHead), r.ID)
	}
	return e.finishLandReview(ctx, tx, r, *a, reviewer, a.pendingHead, m)
}

// finishLandReview records reviewer's verdict (m) on the pending review of approval a at sha: a pass
// keeps the sign-off, a fail sends r back to it with the finding.
func (e *Engine) finishLandReview(ctx context.Context, tx pgx.Tx, r run, a landApproval, reviewer, sha string, m Move) (string, error) {
	verdict, summary := strings.TrimSpace(m.Verdict), strings.TrimSpace(m.Summary)
	if !slices.Contains([]string{runner.GatePass, runner.GateFail}, verdict) {
		return "", bad("review needs a verdict: pass or fail.")
	}
	if verdict == runner.GateFail && summary == "" {
		return "", bad("a failed review needs --summary: the sign-off sees what it found.")
	}
	if _, err := tx.Exec(ctx, `UPDATE land_checks SET review = $2, reviewed_sha = $3, review_summary = $4, reviewer_id = $5, reviewed_at = $6 WHERE id = $1`,
		a.pending, verdict, sha, summary, reviewer, e.Now()); err != nil {
		return "", err
	}
	if r.Runtime != RuntimeContainer { // a V2 run's review records the event itself
		if err := e.event(ctx, tx, r, "review", ptr(r.Step), nil, strings.TrimSpace(fmt.Sprintf("Review again at %s by %s: %s. %s", shortSha(sha), reviewer, verdict, summary))); err != nil {
			return "", err
		}
	}
	if verdict == runner.GatePass {
		return fmt.Sprintf("Review recorded at %s: pass. The sign-off stays: report your verdict, and whoever lands the run runs intelligence workflow land --run %s again.",
			shortSha(sha), r.ID), nil
	}
	return e.backToSignoff(ctx, tx, r, a, "the review that ran again at the land step found: "+summary, "Back to the sign-off")
}

// A risk approval names the committed files separately from any edits on top.
// Both landing paths compare their sorted names, including both ends of renames,
// with Git's complete list for the approved range.
type landReview struct {
	paths              []string
	digest             string
	environmentChanged bool
}

func reviewForLand(ctx context.Context, tx pgx.Tx, r run, change int64) (landReview, error) {
	var review landReview
	var auto, complete bool
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT e.kind='signoff_auto', coalesce(s.sha=c.sha AND NOT s.truncated AND
		s.decision=CASE WHEN e.kind='signoff_auto' THEN 'auto' ELSE 'human' END, false),
		s.files, coalesce(s.environment_state='changed',false)
		FROM signoff_changes c JOIN workflow_run_events e ON e.id=c.approved_event_id AND e.run_id=c.run_id
		LEFT JOIN LATERAL (SELECT * FROM signoff_reviews WHERE run_id=c.run_id AND step=c.step ORDER BY id DESC LIMIT 1) s ON true
		WHERE c.run_id=$1 AND c.id=$2`, r.ID, change).Scan(&auto, &complete, &raw, &review.environmentChanged)
	if err != nil {
		return review, err
	}
	var files []signoff.File
	if complete && json.Unmarshal(raw, &files) == nil {
		for _, f := range files {
			if f.Uncommitted {
				continue
			}
			if f.Path == "" || (f.Status == "R" && f.OldPath == "") {
				review.paths = nil
				break
			}
			review.paths = append(review.paths, f.Path)
			if f.OldPath != "" && f.Status != "C" {
				review.paths = append(review.paths, f.OldPath)
			}
		}
	}
	if auto && r.Def.SignoffPolicy() == signoff.PolicyRisk {
		slices.Sort(review.paths)
		review.digest = runner.TrainDigest(review.paths)
	}
	return review, nil
}

// landServiceApproval is what the land service compares V2 run r's land q with, nil when nothing.
func landServiceApproval(ctx context.Context, tx pgx.Tx, r run, q landRequest) (*runner.LandApproval, error) {
	if q.Kind == landKindRevert {
		return nil, nil
	}
	a, err := approvalToLand(ctx, tx, r.ID)
	if err != nil || a == nil {
		return nil, err
	}
	review, err := reviewForLand(ctx, tx, r, a.change)
	if err != nil {
		return nil, err
	}
	return &runner.LandApproval{Sha: a.sha, Base: a.base, Patch: a.patch, Reviewed: a.reviewed, ReviewDigest: review.digest, Repo: q.Repo[strings.LastIndex(q.Repo, "/")+1:]}, nil
}

// landCompared records what a land of V2 run r found when it compared its commit with the approved
// one, and has the run do what that takes: told says its orchestrator was told.
func (e *Engine) landCompared(ctx context.Context, tx pgx.Tx, r run, c runner.LandCheck) (told bool, err error) {
	a, err := approvalToLand(ctx, tx, r.ID)
	if err != nil || a == nil || a.sha != c.Approved {
		return false, err
	}
	outcome, why := c.Verdict()
	if err := e.recordLandCheck(ctx, tx, r, *a, c, outcome, why); err != nil {
		return false, err
	}
	switch outcome {
	case runner.LandRuleReview:
		return true, e.sendInput(ctx, tx, r, "message", "The review runs again before the land", fmt.Sprintf("The land service rebased this run's commit and stopped for review before pushing. The required checks must pass before it can land.\n\n"+
			"First rebase the checkout, changing nothing else: git fetch origin, then git rebase origin/%s.\n\n%s", c.Branch, e.reviewAgainText(r, *a, why, "HEAD", c.Base)), nil)
	case runner.LandRuleSignoff:
		_, err := e.backToSignoff(withServiceMove(ctx), tx, r, *a, why, "Back to the sign-off")
		return true, err
	}
	return false, nil
}

// landReviewedAgain says the review that a land of r asked for again passed at head.
func landReviewedAgain(ctx context.Context, tx pgx.Tx, r run, head string) (bool, error) {
	a, err := approvalToLand(ctx, tx, r.ID)
	return a != nil && a.reviewed == head, err
}
