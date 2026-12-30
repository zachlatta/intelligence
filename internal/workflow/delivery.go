package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// Delivery (README, V2 workflow runs, Land service). A V2 run with a repository whose definition
// has a land step (id land) ends as succeeded, or leaves its land step with next, skip or done,
// only on the host's evidence that the land service delivered its work, or that it has none:
//
//   - the host read the checkout as the move was made (the agent socket's runner.HeadHeader,
//     runner.AheadHeader and runner.UncommittedHeader; for an automatic sign-off, the checkpoint it
//     decided on), and
//   - the checkout has no uncommitted change (a tracked edit, or a new file Git does not ignore:
//     a land delivers commits only), and
//   - HEAD has no commit origin's base branch lacks (an unchanged run, one that only caught up
//     with main, one whose work main already has), or the land service landed that HEAD for the
//     run (repo_land_requests: landed, the commit asked or the commit it landed as, so a land the
//     service rebased counts), or the run pushed that HEAD as its branch to be merged (merge_branches.go),
//     which is all that is left for it to do, or the run named the run that landed it or said why nothing was to
//     land, at that HEAD (finish.go).
//
// Anything else is refused (409), and the run stays where it is: when the host could not read the
// checkout, to try again; else with what to do (commit, carry on to the land step and land there,
// land at it, or go back to it after an edit). Nothing is pushed, queued or approved by a refusal,
// and what the caller says (a summary, a claimed push) is never evidence. Failing, going back, the
// service's send-backs are unchanged (a steer: finish.go), and so are V1 runs, runs with no repository and
// workflows without a land step.
func requireDelivery(ctx context.Context, tx pgx.Tx, r run, finishing bool) error {
	if r.Runtime != RuntimeContainer || r.Repo == "" {
		return nil
	}
	land := r.Def.Index(LandStepID)
	if land < 0 || (!finishing && r.Step != land) {
		return nil
	}
	rep := runnerReportFrom(ctx)
	if rep.Head == "" {
		rep = checkpointDeliveryFrom(ctx)
	}
	if rep.Head == "" || !rep.HasDelivery {
		return refuseDelivery(fmt.Sprintf("Not moved: Intelligence could not read this run's checkout from its container just now, so it "+
			"cannot tell whether the run's work was delivered. The run stays at step %d. Make the move again in a minute, with "+
			"intelligence workflow inside the run's container; if it keeps failing, ask Zach with intelligence workflow ask --run %s.",
			r.Step+1, r.ID))
	}
	var b strings.Builder
	step := r.Def.Steps[land]
	if rep.Uncommitted > 0 {
		fmt.Fprintf(&b, "Not moved: this run's work is not delivered. Its checkout has %d uncommitted %s (a tracked edit or a "+
			"new file Git does not ignore), and the land service lands only commits, so the run cannot finish or leave its land step "+
			"yet. Nothing was pushed, queued or approved.\n\nCommit what should be delivered and land it", rep.Uncommitted,
			plural(rep.Uncommitted, "change", "changes"))
		if gates := gatesBefore(r.Def, land); len(gates) > 0 && r.Step > gates[0] && r.Step <= land {
			back := buildStepBefore(r.Def, land)
			if back < 0 {
				back = gates[0]
			}
			fmt.Fprintf(&b, " (a commit after the gates' reviews goes back for them: intelligence workflow back --run %s %s --why "+
				"'<what changed>')", r.ID, r.Def.Steps[back].ID)
		}
		b.WriteString("; undo edits nobody wants, and remove scratch, or keep it in a path the repository's .gitignore excludes. ")
		writeLandNext(&b, r, land, step)
		return refuseDelivery(b.String())
	}
	if rep.Ahead == 0 {
		return nil
	}
	if delivered, err := landDelivered(ctx, tx, r.ID, rep.Head); err != nil || delivered {
		return err
	}
	if answer, err := landingAnswerOf(ctx, tx, r.ID); err != nil || answer.covers([]string{rep.Head}) {
		return err
	}
	var earlier string
	err := tx.QueryRow(ctx, `SELECT sha FROM repo_land_requests WHERE run_id = $1 AND kind = 'land' AND status = 'landed' ORDER BY id DESC LIMIT 1`,
		r.ID).Scan(&earlier)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	fmt.Fprintf(&b, "Not moved: this run's work is not delivered. Its HEAD, %s, has %s the base branch lacks, and the land service "+
		"has not landed it, so the run cannot finish or leave its land step yet.", shortSha(rep.Head), aheadText(rep.Ahead))
	if earlier != "" {
		fmt.Fprintf(&b, " It landed %s earlier; HEAD changed after that land, so the new commits need landing too.", shortSha(earlier))
	}
	b.WriteString(" Nothing was pushed, queued or approved.\n\n")
	writeLandNext(&b, r, land, step)
	return refuseDelivery(b.String())
}

// landDelivered says whether the land service landed head for runID, as it was or rebased. The delivery of
// a failed release counts only for the finish that was allowed on it.
func landDelivered(ctx context.Context, tx pgx.Tx, runID, head string) (delivered bool, err error) {
	if d := finishedDelivery(ctx, runID); d != nil && (head == d.Sha || head == d.Landed) {
		return true, nil
	}
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_requests WHERE run_id = $1 AND kind = 'land' AND status = 'landed'
		AND (sha = $2 OR landed_sha = $2))`, runID, head).Scan(&delivered)
	if err != nil || delivered {
		return delivered, err
	}
	return landDeliveredByPush(ctx, tx, runID, head)
}

// aheadText is a count of commits past the base branch; a checkpoint's 1 means at least one.
func aheadText(n int) string {
	return fmt.Sprintf("%d %s", n, plural(n, "commit", "commits"))
}

// writeLandNext says how r gets its work landed, from where it is.
func writeLandNext(b *strings.Builder, r run, land int, step Step) {
	switch {
	case r.MergeTarget != "" && r.Step == land:
		fmt.Fprintf(b, "Push it: %s. That is all: nothing waits for the merge.", mergeCommand(r.MergeTarget, r.ID))
		b.WriteString(otherWays(r))
		return
	case r.MergeTarget != "" && r.Step < land:
		fmt.Fprintf(b, "Carry on to the land step (step %d, %s) with intelligence workflow next --run %s, through every step before it, and push it there: %s.",
			land+1, step.Title, r.ID, mergeCommand(r.MergeTarget, r.ID))
		b.WriteString(otherWays(r))
		return
	case r.Step < land:
		fmt.Fprintf(b, "Carry on to the land step (step %d, %s) with intelligence workflow next --run %s, through every step before it, "+
			"and land there with intelligence workflow land --run %s.", land+1, step.Title, r.ID, r.ID)
	case r.Step == land:
		fmt.Fprintf(b, "Ask the land service to land it: intelligence workflow land --run %s. A message will say when it lands (or why "+
			"not); then carry on with this step.", r.ID)
	default:
		fmt.Fprintf(b, "Go back to the land step and land it there: intelligence workflow back --run %s %s --why '<what changed after "+
			"the land>', then intelligence workflow land --run %s.", r.ID, step.ID, r.ID)
	}
	b.WriteString(" Never push it yourself." + otherWays(r))
}

// deliveryRefusal is requireDelivery's refusal, so an automatic move can tell it from others.
type deliveryRefusal struct{ *Refusal }

func (d *deliveryRefusal) Unwrap() error { return d.Refusal }

func refuseDelivery(msg string) error { return &deliveryRefusal{&Refusal{Conflict: true, Msg: msg}} }

type checkpointDeliveryKey struct{}

// withCheckpointDelivery carries what the checkpoint an automatic sign-off decided on held past the
// base branch (the host's runner.Delivery): the evidence its move has in place of the agent
// socket's report. A checkpoint from a host before it carries none.
func withCheckpointDelivery(ctx context.Context, cp *runner.CheckpointResult) context.Context {
	if cp == nil || cp.Delivery == nil || !commitRe.MatchString(cp.Head) || cp.Delivery.Ahead < 0 || cp.Delivery.Uncommitted < 0 {
		return ctx
	}
	return context.WithValue(ctx, checkpointDeliveryKey{}, RunnerReport{Head: cp.Head, Ahead: cp.Delivery.Ahead,
		Uncommitted: cp.Delivery.Uncommitted, HasDelivery: true, Landed: cp.Delivery.Landed})
}

func checkpointDeliveryFrom(ctx context.Context) RunnerReport {
	rep, _ := ctx.Value(checkpointDeliveryKey{}).(RunnerReport)
	return rep
}
