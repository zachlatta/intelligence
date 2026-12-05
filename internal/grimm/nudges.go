package grimm

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Proactive nudges, so the human need not keep asking Grimm "status?": a linked run or a worker that
// stops moving wakes whoever watches it once, and a finished run of a multi-run batch carries one
// line on the whole batch. Routine transitions stay folded (reconcileWorkflowRuns).

// StallAfter is how long a linked workflow run may stay queued, waiting on a dependency or on one
// step without moving (a change of status or step) before the manager is woken once about it.
const StallAfter = 45 * time.Minute

// QuietWorkerAfter is how long a worker's turn may go without a transcript entry or bus post before
// its parent (the manager, for a top-level worker) is woken once about it.
const QuietWorkerAfter = 6 * time.Minute

func terminalRunStatus(status string) bool {
	switch status {
	case "succeeded", "failed", "canceled":
		return true
	default:
		return false
	}
}

// stallEligibleStatus is a run status in which not moving is worth a look: not a human ask
// (waiting: the human's), not stalled (it wakes on its own) and not finished.
func stallEligibleStatus(status string) bool {
	switch status {
	case "queued", "waiting_dependency", "dependency_blocked", "finding_project", "starting", "running":
		return true
	default:
		return false
	}
}

// wakeForStalledRun wakes the manager about a linked run that has not moved for idle, once: the
// link's stall_notified_at holds until the run moves. For a queued run it is also the queue's
// latest notice, so the long-wait re-notifications keep their QueueRenotifyAfter spacing.
func (s *Service) wakeForStalledRun(ctx context.Context, tx pgx.Tx, sess Session, linkID int64, runID, wfName, status string,
	step, stepCount int, stepTitle, queueReason string, idle time.Duration) error {
	short := shortID(runID)
	waited := formatWaitDuration(idle)
	var sum, detail string
	switch status {
	case "queued":
		sum = fmt.Sprintf("workflow %s still queued after %s", wfName, waited)
		detail = fmt.Sprintf("Workflow **%s** (run `%s`) is still **queued** and has not moved for %s (waiting for %s)",
			wfName, short, waited, queueCategoryLabel(queueReasonCategory(queueReason)))
		if queueReason != "" {
			detail += ": " + queueReason
		}
		detail += fmt.Sprintf(".\n\nIf it should not wait, move it (`%[1]s workflow move %[2]s --host auto`, or another host), or, if the human agrees, propose a burst devbox (`%[1]s devbox propose`); otherwise tell the human an updated ETA.", ctlCmd, short)
	case "waiting_dependency", "dependency_blocked":
		sum = fmt.Sprintf("workflow %s waiting on a dependency for %s", wfName, waited)
		detail = fmt.Sprintf("Workflow **%s** (run `%s`) is **waiting on a dependency** and has not moved for %s", wfName, short, waited)
		deps, err := openDependencies(ctx, tx, runID)
		if err != nil {
			return err
		}
		if deps != "" {
			detail += ": " + deps
		}
		detail += fmt.Sprintf(".\n\nCheck what holds it up (`%s workflow status %s`) and tell the human, with an updated ETA.", ctlCmd, short)
	default:
		where := "`" + status + "`"
		if step >= 0 && stepCount > 0 {
			where = fmt.Sprintf("step %d/%d", step+1, stepCount)
			if stepTitle != "" {
				where += " (" + stepTitle + ")"
			}
		}
		sum = fmt.Sprintf("workflow %s has not moved for %s", wfName, waited)
		detail = fmt.Sprintf("Workflow **%s** (run `%s`) has been at **%s** and has not moved for %s.\n\nLook at it (`%s workflow peek %s`, `workflow events`), then tell the human what it is doing and an updated ETA, or steer it if it is stuck.",
			wfName, short, where, waited, ctlCmd, short)
	}
	if err := s.wakeForRun(ctx, tx, sess, runID, sum, detail); err != nil {
		return err
	}
	now := s.now()
	q := `UPDATE grimm_workflow_runs SET stall_notified_at = $2 WHERE id = $1`
	if status == "queued" {
		q = `UPDATE grimm_workflow_runs SET stall_notified_at = $2, last_queue_notified_at = $2 WHERE id = $1`
	}
	if _, err := tx.Exec(ctx, q, linkID, now); err != nil {
		return err
	}
	return event(ctx, tx, sess, "intelligence", "workflow_no_movement", "warn", sum, map[string]any{"runId": runID, "linkId": linkID})
}

// openDependencies lists the unfinished runs runID still waits on, one phrase.
func openDependencies(ctx context.Context, tx pgx.Tx, runID string) (string, error) {
	var deps string
	err := tx.QueryRow(ctx, `SELECT coalesce(string_agg(coalesce(nullif(dr.task_summary, ''), dr.title) || ' (' || dr.status || ')', ', ' ORDER BY dr.created_at), '')
		FROM workflow_run_dependencies d JOIN workflow_runs dr ON dr.id = d.depends_on_run_id
		WHERE d.run_id = $1 AND d.overridden_at IS NULL AND dr.status NOT IN ('succeeded', 'failed', 'canceled')`, runID).Scan(&deps)
	if deps != "" {
		deps = "waiting on " + deps
	}
	return deps, err
}

// batchRun is one linked run, as the batch rollup counts it.
type batchRun struct {
	id              string
	status          string
	created, ended  time.Time // ended is zero while it runs
	eta             *time.Time
	etaEstimated    bool
	activityWaiting string
}

// batchRollup is the one-line state of a session's batch, e.g. "3/5 landed; 2 running (~20m ETA)":
// the runs still going, and the ones that finished since the earliest of them (or of the runs that
// just finished) began. A batch is two runs or more; for fewer it is "".
func batchRollup(runs []batchRun, finishedNow []string, now time.Time) string {
	var start time.Time
	for _, r := range runs {
		if r.ended.IsZero() || slices.Contains(finishedNow, r.id) {
			if start.IsZero() || r.created.Before(start) {
				start = r.created
			}
		}
	}
	if start.IsZero() {
		return ""
	}
	var total, landed, failed, canceled, running, queued, waiting int
	var eta time.Time
	for _, r := range runs {
		if !r.ended.IsZero() && r.ended.Before(start) && !slices.Contains(finishedNow, r.id) {
			continue
		}
		total++
		switch r.status {
		case "succeeded":
			landed++
		case "failed":
			failed++
		case "canceled":
			canceled++
		case "queued", "waiting_dependency", "dependency_blocked":
			queued++
		case "waiting", "parked_signoff":
			waiting++
		default:
			running++
		}
		// workflow_run_activity's display rule: no ETA through a wait; a server estimate expires.
		if !terminalRunStatus(r.status) && r.eta != nil && r.activityWaiting == "" && r.eta.After(now) && r.eta.After(eta) {
			eta = *r.eta
		}
	}
	if total < 2 {
		return ""
	}
	parts := []string{fmt.Sprintf("%d/%d landed", landed, total)}
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", failed))
	}
	if canceled > 0 {
		parts = append(parts, fmt.Sprintf("%d canceled", canceled))
	}
	if running > 0 {
		parts = append(parts, fmt.Sprintf("%d running", running))
	}
	if queued > 0 {
		parts = append(parts, fmt.Sprintf("%d queued", queued))
	}
	if waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting on Zach", waiting))
	}
	line := strings.Join(parts, "; ")
	if !eta.IsZero() && running+queued+waiting > 0 {
		line += fmt.Sprintf(" (~%s ETA)", formatWaitDuration(eta.Sub(now)))
	}
	return line
}

// foldBatchRollup adds the batch's one line to the manager's next update (the finished run's own
// wakeup sends it), and to the session's activity.
func (s *Service) foldBatchRollup(ctx context.Context, tx pgx.Tx, sess Session, finishedNow []string) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (r.id) r.id::text, r.status, r.created_at,
		CASE WHEN r.status IN ('succeeded', 'failed', 'canceled') THEN coalesce(r.finished_at, r.updated_at) END,
		r.activity_eta, r.activity_eta_estimated, r.activity_waiting_on
		FROM grimm_workflow_runs g
		LEFT JOIN workflow_proposals p ON p.id = g.proposal_id
		JOIN workflow_runs r ON r.id = coalesce(g.run_id, p.started_run_id)
		WHERE g.session_id = $1 AND g.link_status <> 'released'
		ORDER BY r.id`, sess.ID)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (batchRun, error) {
		var b batchRun
		var ended *time.Time
		err := row.Scan(&b.id, &b.status, &b.created, &ended, &b.eta, &b.etaEstimated, &b.activityWaiting)
		if ended != nil {
			b.ended = *ended
		}
		return b, err
	})
	if err != nil {
		return err
	}
	line := batchRollup(runs, finishedNow, s.now())
	if line == "" {
		return nil
	}
	if err := s.foldUpdate(ctx, tx, sess, "batch", line, "Batch: "+line); err != nil {
		return err
	}
	return event(ctx, tx, sess, "intelligence", "workflow_batch", "info", "Batch: "+line, map[string]any{"runIds": finishedNow})
}

// reconcileQuietWorkers wakes a working worker's parent once per turn when the turn has gone
// QuietWorkerAfter with no transcript entry or bus post, so it can look, nudge or stop it.
func (s *Service) reconcileQuietWorkers(ctx context.Context, tx pgx.Tx, sess Session) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT w.name, w.turn_at, w.seen_at, last.at, last.received_at
		FROM grimm_workers w
		LEFT JOIN LATERAL (
			SELECT e.at, e.received_at FROM transcript_entries e
			WHERE w.agent_id <> '' AND e.host = w.host AND e.agent_id = w.agent_id
			ORDER BY e.seq_start DESC LIMIT 1
		) last ON true
		WHERE w.session_id = $1 AND w.status = 'running'
		  AND (w.quiet_notified_at IS NULL OR w.quiet_notified_at < w.turn_at)`, sess.ID)
	if err != nil {
		return false, err
	}
	type quiet struct {
		name   string
		turnAt time.Time
		active time.Time
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (quiet, error) {
		var q quiet
		var seen, at, received *time.Time
		err := r.Scan(&q.name, &q.turnAt, &seen, &at, &received)
		q.active = q.turnAt
		for _, t := range []*time.Time{seen, at, received} {
			if t != nil && t.After(q.active) {
				q.active = *t
			}
		}
		return q, err
	})
	if err != nil {
		return false, err
	}
	now := s.now()
	changed := false
	for _, q := range list {
		idle := now.Sub(q.active)
		if idle < QuietWorkerAfter {
			continue
		}
		// a parent blocked on its sub-workers (in `ctl wait`, say) writes nothing while they work:
		// it is quiet only once its whole working subtree is
		below, err := subtreeActiveAt(ctx, tx, sess.ID, q.name)
		if err != nil {
			return false, err
		}
		if below != nil && below.After(q.active) {
			q.active = *below
			if idle = now.Sub(q.active); idle < QuietWorkerAfter {
				continue
			}
		}
		quietFor := formatWaitDuration(idle)
		sum := fmt.Sprintf("%s: no new activity for %s", q.name, quietFor)
		detail := fmt.Sprintf("**%s** has been on its turn for %s with no new activity for %s (no transcript entry or bus post). Look at it (`%[4]s peek %[1]s`), nudge it (`%[4]s say %[1]s`) or stop it if it is stuck, and tell the human if this changes the ETA.",
			q.name, formatWaitDuration(now.Sub(q.turnAt)), quietFor, ctlCmd)
		if err := s.wake(ctx, tx, sess, q.name, sum, detail); err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workers SET quiet_notified_at = $3 WHERE session_id = $1 AND name = $2`, sess.ID, q.name, now); err != nil {
			return false, err
		}
		if err := event(ctx, tx, sess, "intelligence", "worker_quiet", "warn", sum, map[string]string{"worker": q.name}); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// subtreeActiveAt is the latest sign of life (turn start, bus post or transcript entry) among
// name's working descendants, or nil when none is working.
func subtreeActiveAt(ctx context.Context, tx pgx.Tx, session, name string) (*time.Time, error) {
	var at *time.Time
	err := tx.QueryRow(ctx, `WITH RECURSIVE sub(name, lvl) AS (
			SELECT name, 1 FROM grimm_workers WHERE session_id = $1 AND parent = $2
			UNION ALL
			SELECT w.name, sub.lvl + 1 FROM grimm_workers w JOIN sub ON w.parent = sub.name WHERE w.session_id = $1 AND sub.lvl < 16
		)
		SELECT max(greatest(w.turn_at, w.seen_at, last.at, last.received_at))
		FROM sub JOIN grimm_workers w ON w.session_id = $1 AND w.name = sub.name AND w.status IN ('starting', 'running')
		LEFT JOIN LATERAL (
			SELECT e.at, e.received_at FROM transcript_entries e
			WHERE w.agent_id <> '' AND e.host = w.host AND e.agent_id = w.agent_id
			ORDER BY e.seq_start DESC LIMIT 1
		) last ON true`, session, name).Scan(&at)
	return at, err
}
