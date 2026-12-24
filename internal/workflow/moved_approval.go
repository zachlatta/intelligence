package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A sign-off approval across a move off a burst devbox (docs/workflows.md, Approved changes and holds). The
// move requeues the run at the same step (evacuate.go), and its approval goes with it as long as the
// worktree it gets is at the approved commit:
//
//   - on its way (queued or starting) its hold only waits: it is neither withdrawn nor released
//     (holdMoving), whatever the run it is held for does meanwhile;
//   - back, a held run waits again and nobody is asked. Its new orchestrator is told of the approval
//     (movedApproval.tell). ReconcileHolds then ends the hold as it ends any other;
//   - at another commit the approval ends (endMovedApproval), and the new orchestrator asks again.
//
// A V2 run's container is placed again by the pool scheduler, from a checkpoint: none of this
// applies to it.

// holdMoving says that run r, which has the waiting hold c, is on its way to another host since the
// approval, at the step it was approved at.
const holdMoving = `(r.runtime <> 'container' AND r.status IN ('queued', 'starting') AND r.step = c.step
	AND EXISTS (SELECT 1 FROM workflow_run_host_moves m WHERE m.run_id = r.id AND m.kind = 'reschedule' AND m.at >= c.approved_at))`

// approvalEnded is the event of an approval that a move ended.
const approvalEnded = "approval_ended"

// movedApproval is the approval that a run moved to another host has at the sign-off step it is on.
type movedApproval struct {
	change, event int64
	sha           string // the approved commit, "" when the ask recorded none
	said          string // the approval, as its orchestrator is told of it
	waits         bool   // it has a hold that still waits
	held          string // what the hold is for
	ended         string // why it no longer stands on the new host, "" when it does
}

// approvalAfterMove is moved run r's approval, nil when it has none on this visit to a sign-off
// step. It stands when the commit that r's worktree starts from, the head of its saved work, is the
// one that was approved. (The new host confirms that commit before the run goes on: collectHandover.)
func approvalAfterMove(ctx context.Context, tx pgx.Tx, r run) (*movedApproval, error) {
	if r.Runtime == RuntimeContainer || !onSignoffStep(r) {
		return nil, nil
	}
	var a movedApproval
	err := tx.QueryRow(ctx, `SELECT c.id, e.id, c.sha, coalesce(nullif(c.hold_prompt, ''), e.text), c.hold_state = 'waiting'
		FROM (SELECT * FROM signoff_changes WHERE run_id = $1 ORDER BY id DESC LIMIT 1) c
		JOIN workflow_run_events e ON e.id = c.approved_event_id
		WHERE c.step = $2 AND c.hold_state IN ('', 'waiting', 'released')
		  AND e.id > (SELECT coalesce(max(v.id), 0) FROM workflow_run_events v WHERE v.run_id = $1 AND v.to_step = $2)`,
		r.ID, r.Step).Scan(&a.change, &a.event, &a.sha, &a.said, &a.waits)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if a.waits {
		if a.held, err = waitingHold(ctx, tx, r.ID); err != nil {
			return nil, err
		}
		if a.held == "" {
			a.held = "land after a run that no longer exists"
		}
	}
	if r.Branch == "" {
		return &a, nil // no repository: there is no commit to differ
	}
	var head, saved string
	err = tx.QueryRow(ctx, `SELECT head, saved_commit FROM run_handovers WHERE run_id = $1 AND stored_at IS NOT NULL
		`+savedWorkFirst, r.ID).Scan(&head, &saved)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	switch {
	case a.sha == "":
		a.ended = "it recorded no commit, so nothing shows that this worktree has what was approved"
	case head == "":
		a.ended = fmt.Sprintf("it approved commit %.12s, and which commit the run's branch came here at is not known", a.sha)
	case head != a.sha && saved != "":
		a.ended = fmt.Sprintf("it approved commit %.12s, and the run's branch came here at commit %.12s, with work that was not committed before the move", a.sha, head)
	case head != a.sha:
		a.ended = fmt.Sprintf("it approved commit %.12s, and the run's branch came here at commit %.12s", a.sha, head)
	}
	return &a, nil
}

// tell is what the new orchestrator of run runID reads of the approval. It goes before the step's own
// text, which says to ask.
func (a movedApproval) tell(runID string) string {
	var b strings.Builder
	at := "."
	if a.sha != "" {
		at = fmt.Sprintf(", at commit %.12s.", a.sha)
	}
	switch {
	case a.ended != "":
		fmt.Fprintf(&b, "This step's sign-off was approved before the move, and that approval no longer stands: %s. "+
			"See what the branch has beyond the approved commit, commit what belongs to the change, then ask for the sign-off again, saying what differs.", a.ended)
		if a.held != "" {
			fmt.Fprintf(&b, " The approval had a hold (%s): say so in the note, so that whoever approves can give it again.", a.held)
		}
	case a.waits:
		fmt.Fprintf(&b, "This step's sign-off is already approved%s The approval came with the run, and so did its hold: %s. "+
			"The run waits for that, and on no person. This replaces what the step below says about asking: do not ask again, change nothing and do not move the run. End your turn now. "+
			"A message comes when the hold is over; if it cannot end, Intelligence asks again itself.", at, a.held)
	default:
		fmt.Fprintf(&b, "This step's sign-off is already approved%s The approval came with the run, and nothing holds it. "+
			"This replaces what the step below says about asking: do not ask again, and go on with intelligence workflow next --run %s.", at, runID)
	}
	fmt.Fprintf(&b, "\n\nThe approval:\n\n%s", strings.TrimSpace(a.said))
	return b.String()
}

// endMovedApproval ends a, which does not stand on r's new host: r needs a new ask and approval.
func (e *Engine) endMovedApproval(ctx context.Context, tx pgx.Tx, r run, a movedApproval) error {
	if err := e.event(ctx, tx, r, approvalEnded, ptr(r.Step), nil,
		"The sign-off's approval no longer stands on "+r.Host+": "+a.ended+". The run asks again."); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE signoff_changes SET hold_state = 'withdrawn', hold_ended_at = $2, hold_ended_why = $3
		WHERE id = $1 AND hold_kind <> ''`, a.change, e.Now(), "the run moved to another host, and "+a.ended)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE signoff_changes SET approved_at = NULL, approved_event_id = NULL WHERE id = $1`, a.change)
	return err
}
