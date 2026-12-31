package workflow

// The merge queue in shadow mode (README, Merge queue). A repository whose .intelligence/queue.txt turns
// it on has its signed changes put together in trains, V1 and V2 runs' alike, and shown on /queue. It
// pushes nothing, writes no land request and takes no land lease: every run lands as it did before.
//
// The server keeps the line and asks a host to plan it (merge_queue_plan, runner.PlanQueue). Everything
// is in Postgres: a plan under way is a train in state assembling with its command, at most one for a
// repository, so a server that stops at any point leaves a state the next pass goes on from.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

const (
	queuePlanTTL    = 20 * time.Minute // for a host to plan a repository's trains
	queueRecheck    = 10 * time.Minute // how often a line that did not change is planned again if main moved
	queueRetry      = 5 * time.Minute  // before a plan that failed is tried again
	queueTrainsKept = 14 * 24 * time.Hour
	queueLookAgain  = time.Hour // how often a repository with no queue file is looked at again
	maxQueueItems   = 100       // a plan takes: the first of the line; the rest wait in it
)

// queueNoFile is repo_queue_settings.file_mode of a repository with no queue file. The queue looks at it
// because of a V2 run of its own, and shows nothing of it.
const queueNoFile = "none"

// States of a change in the queue (repo_queue_items.state), beside the planner's own (runner.Plan…).
const (
	queueReady    = "ready"
	queueUnsigned = "unsigned"
	queueHeld     = "held"
	queueTakenOut = "taken_out"
	queueLeft     = "left"
)

type queueRepo struct {
	account int64
	repo    string
}

func (k queueRepo) lock(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, fmt.Sprintf("merge-queue:%d:%s", k.account, k.repo))
	return err
}

func (e *Engine) queueEvent(ctx context.Context, tx pgx.Tx, k queueRepo, kind, actor, runID, trainID, text string) error {
	_, err := tx.Exec(ctx, `INSERT INTO repo_queue_events (account_id, repo, at, kind, actor, run_id, train_id, text) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		k.account, k.repo, e.Now(), kind, actor, nullUUID(runID), nullUUID(trainID), text)
	return err
}

// ReconcileMergeQueue follows plans that ended unheard, then brings each repository's line up to date
// and asks for a new plan where one is due.
func (e *Engine) ReconcileMergeQueue(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT t.command_id::text FROM repo_merge_trains t JOIN commands c ON c.id = t.command_id
		WHERE t.state = 'assembling' AND (c.status IN ('failed', 'expired', 'succeeded') OR c.expires_at <= $1) ORDER BY t.created_at LIMIT 100`, e.Now())
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		c, err := e.reg.Command(ctx, id)
		if err == nil {
			err = e.finishPlan(ctx, c)
		}
		errs = append(errs, err)
	}
	errs = append(errs, e.findV2Queues(ctx), e.RefreshReleaseStatuses(ctx))
	rows, err = e.p.Query(ctx, `SELECT account_id, repo FROM repo_queue_settings ORDER BY account_id, repo LIMIT 500`)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	repos, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueRepo, error) {
		var k queueRepo
		return k, row.Scan(&k.account, &k.repo)
	})
	errs = append(errs, err)
	for _, k := range repos {
		errs = append(errs, e.reconcileQueue(ctx, k))
	}
	_, err = e.p.Exec(ctx, `DELETE FROM repo_merge_trains WHERE ended_at < $1`, e.Now().Add(-queueTrainsKept))
	return errors.Join(append(errs, err)...)
}

// findV2Queues starts looking at the repositories of V2 runs with a sign-off that stands. A V1 run's host
// reads the queue file before it hands over a change; a V2 run hands over nothing, so here the first
// plan reads it.
func (e *Engine) findV2Queues(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT DISTINCT r.account_id, r.repo, r.host, coalesce((SELECT max(o.origin_url) FROM host_repositories o WHERE o.host = r.host AND o.directory = r.repo), '')
		FROM workflow_runs r JOIN land_approvals a ON a.run_id = r.id
		WHERE r.runtime = 'container' AND r.merge_target = '' AND r.finished_at IS NULL
		  AND coalesce((SELECT c.sha FROM signoff_changes c WHERE c.run_id = r.id ORDER BY c.id DESC LIMIT 1), '') <> ''`)
	if err != nil {
		return err
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueRepo, error) {
		var k queueRepo
		var repo, host, origin string
		err := row.Scan(&k.account, &repo, &host, &origin)
		k.repo, _ = repoIdentity(repo, host, origin)
		return k, err
	})
	if err != nil {
		return err
	}
	for _, k := range found {
		if !queueRepoRe.MatchString(k.repo) {
			continue
		}
		if _, err := e.p.Exec(ctx, `INSERT INTO repo_queue_settings (account_id, repo, file_mode) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, k.account, k.repo, queueNoFile); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) reconcileQueueBestEffort(ctx context.Context, k queueRepo) {
	if err := e.reconcileQueue(ctx, k); err != nil && ctx.Err() == nil {
		log.Printf("merge queue of %s: %v", k.repo, err)
	}
}

func (e *Engine) reconcileQueue(ctx context.Context, k queueRepo) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := k.lock(ctx, tx); err != nil {
			return err
		}
		return e.queuePass(ctx, tx, k)
	})
}

// queueSettings is a repository's row as a pass needs it.
type queueSettings struct {
	mode, fileMode        string
	stopped               bool
	stoppedReason         string
	inputs, base, failed  string
	plannedAt, planAfter  *time.Time
	stopBots, reorderBots []string
}

func readQueueSettings(ctx context.Context, tx pgx.Tx, k queueRepo) (queueSettings, error) {
	var s queueSettings
	err := tx.QueryRow(ctx, `SELECT mode, file_mode, stopped, stopped_reason, planned_inputs, planned_base, planned_at, plan_after, plan_error, stop_bot_ids, reorder_bot_ids
		FROM repo_queue_settings WHERE account_id = $1 AND repo = $2 FOR UPDATE`, k.account, k.repo).
		Scan(&s.mode, &s.fileMode, &s.stopped, &s.stoppedReason, &s.inputs, &s.base, &s.plannedAt, &s.planAfter, &s.failed, &s.stopBots, &s.reorderBots)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

// queuePass brings k's line up to date and asks for a plan when one is due. k's lock is held.
func (e *Engine) queuePass(ctx context.Context, tx pgx.Tx, k queueRepo) error {
	s, err := readQueueSettings(ctx, tx, k)
	if err != nil {
		return err
	}
	if s.mode == runner.QueueOff {
		return e.dropTrains(ctx, tx, k, "the queue is turned off")
	}
	line, err := e.queueLine(ctx, tx, k)
	if err != nil {
		return err
	}
	ready := selectReady(line)
	inputs := queueInputs(ready)
	unplaced := false // a change the last plan placed lost its place since: taken out and put back, say
	recheck := queueLookAgain
	if s.fileMode != queueNoFile {
		if err := e.saveLine(ctx, tx, k, line); err != nil {
			return err
		}
		recheck = queueRecheck
		if s.fileMode == runner.QueueShadow || s.fileMode == runner.QueueLand {
			runs := make([]string, 0, len(ready))
			for _, c := range ready {
				runs = append(runs, c.run)
			}
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_queue_items WHERE state = 'ready' AND run_id = ANY($1::uuid[]))`, runs).Scan(&unplaced); err != nil {
				return err
			}
		}
	}
	now := e.Now()
	var assembling bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_merge_trains WHERE account_id = $1 AND repo = $2 AND state = 'assembling')`, k.account, k.repo).Scan(&assembling); err != nil {
		return err
	}
	known := inputs == s.inputs && s.plannedAt != nil
	// A plan that some commits did not come for (plan_after, with no error) is made again in full.
	same := known && !unplaced && s.planAfter == nil
	switch {
	case assembling, s.stopped, s.planAfter != nil && now.Before(*s.planAfter) && (known || s.failed != ""), same && now.Before(s.plannedAt.Add(recheck)):
		return nil
	case len(ready) == 0:
		if known {
			return nil
		}
		if err := e.endTrains(ctx, tx, k, "superseded", "no signed change is waiting"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET planned_inputs = $3, planned_base = '', planned_at = $4, plan_error = '', plan_after = NULL WHERE account_id = $1 AND repo = $2`,
			k.account, k.repo, inputs, now)
		return err
	}
	host, remote, err := e.queueHost(ctx, tx, k)
	if err != nil {
		return err
	}
	if host == "" {
		return e.planFailed(ctx, tx, k, "no online permanent machine with the server's version has a checkout of the repository")
	}
	q := runner.PlanRequest{Remote: remote}
	if same {
		q.SinceBase = s.base
	}
	for _, c := range ready {
		q.Items = append(q.Items, c.item)
	}
	args, err := json.Marshal(q)
	if err != nil {
		return err
	}
	if len(args) > hostclient.MaxPlanBytes/2 {
		return e.planFailed(ctx, tx, k, "the plan exceeds the host command byte limit")
	}
	cmd, err := fleet.EnqueueTx(ctx, tx, host, hostclient.MergeQueuePlanKind, args, queuePlanTTL, now)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO repo_merge_trains (account_id, repo, mode, state, host, command_id, inputs, created_at) VALUES ($1, $2, 'shadow', 'assembling', $3, $4, $5, $6)`,
		k.account, k.repo, host, cmd.ID, inputs, now)
	return err
}

func (e *Engine) planFailed(ctx context.Context, tx pgx.Tx, k queueRepo, why string) error {
	_, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET plan_error = $3, plan_after = $4 WHERE account_id = $1 AND repo = $2`, k.account, k.repo, why, e.Now().Add(queueRetry))
	return err
}

// endTrains ends k's planned trains as state, because of why.
func (e *Engine) endTrains(ctx context.Context, tx pgx.Tx, k queueRepo, state, why string) error {
	_, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state = $3, why = $4, ended_at = $5 WHERE account_id = $1 AND repo = $2 AND state = 'planned'`, k.account, k.repo, state, why, e.Now())
	return err
}

// dropTrains drops k's plans, one under way too, because the queue is off: a plan that still comes in
// finds its train gone.
func (e *Engine) dropTrains(ctx context.Context, tx pgx.Tx, k queueRepo, why string) error {
	tag, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state = 'dropped', why = $3, ended_at = $4 WHERE account_id = $1 AND repo = $2 AND state IN ('assembling', 'planned')`,
		k.account, k.repo, why, e.Now())
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET planned_inputs = '', planned_base = '', planned_at = NULL WHERE account_id = $1 AND repo = $2`, k.account, k.repo); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_queue_items SET state = 'ready', why = '', files = '{}', conflicts_with = '{}', alone_why = '', updated_at = $3
		WHERE account_id = $1 AND repo = $2 AND state IN ('train', 'later', 'conflict', 'changed', 'schema', 'on_main')`, k.account, k.repo, e.Now()); err != nil {
		return err
	}
	return e.queueEvent(ctx, tx, k, "dropped", "", "", "", why)
}

// queueHost is the machine that plans k's trains, and the repository's address there: one that stays
// on, is online and has a checkout, with the fewest runs under way; and after a plan that failed, any
// other before the one it failed on.
func (e *Engine) queueHost(ctx context.Context, tx pgx.Tx, k queueRepo) (host, remote string, err error) {
	rows, err := tx.Query(ctx, `SELECT o.host, o.origin_url FROM host_repositories o JOIN host_status h ON h.name = o.host JOIN host_keys i ON i.host = h.name AND i.account_id = $1
		WHERE h.available AND h.client_version=$4 AND h.client_version<>'' AND NOT h.ephemeral AND NOT h.intermittent AND NOT h.draining AND NOT h.archived AND o.origin_url <> ''
		ORDER BY o.host = (SELECT t.host FROM repo_merge_trains t WHERE t.account_id = $1 AND t.repo = $2 AND t.state = 'failed' AND t.ended_at > $3 ORDER BY t.ended_at DESC LIMIT 1) NULLS FIRST,
			(SELECT count(*) FROM workflow_runs r WHERE r.host = o.host AND r.status IN ('running', 'starting')), o.host, o.directory`, k.account, k.repo, e.Now().Add(-time.Hour), e.Version)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	for rows.Next() {
		var h, url string
		if err := rows.Scan(&h, &url); err != nil {
			return "", "", err
		}
		if key, ok := RemoteKey(url); ok && key == k.repo && host == "" {
			host, remote = h, url
		}
	}
	return host, remote, rows.Err()
}

// queueChange is a run's change in a repository's line, as the server sees it before a plan.
type queueChange struct {
	run, state, why string
	change          *int64
	signedAt        *time.Time
	item            runner.PlanItem
}

// selectReady is the changes of line a plan is made of: the first maxQueueItems that are ready. Those
// after them stay ready, and say what they wait for. Whatever asks what a plan is of asks here.
func selectReady(line []queueChange) []queueChange {
	var ready []queueChange
	for i := range line {
		if line[i].state != queueReady {
			continue
		}
		if len(ready) == maxQueueItems {
			line[i].why = fmt.Sprintf("it waits its turn: a plan takes the first %d changes", maxQueueItems)
			continue
		}
		ready = append(ready, line[i])
	}
	return ready
}

// queueInputs is a checksum of the line a plan is made from: the changes, their order and commits.
func queueInputs(ready []queueChange) string {
	h := sha256.New()
	for _, c := range ready {
		_, _ = fmt.Fprintf(h, "%s %s %s %q %s\n", c.run, c.item.Sha, c.item.Bundle, c.item.SoloWhy, c.item.ReviewedOn)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// queueLine is k's line now: every live run of the repository that asked for a sign-off and has not
// landed since, those put first before the others and each kind in the order it was signed. Only the
// latest sign-off counts, and only while it stands (land_approvals), with no denial after it. Where a V2
// run is now, its newest whole checkpoint says (latestCheckpoint, internal/web), whatever files that has.
func (e *Engine) queueLine(ctx context.Context, tx pgx.Tx, k queueRepo) ([]queueChange, error) {
	rows, err := tx.Query(ctx, `SELECT r.id::text, r.repo, r.host, coalesce(r.repo_url, ''), r.runtime,
			coalesce((SELECT max(o.origin_url) FROM host_repositories o WHERE o.host = r.host AND o.directory = r.repo), ''),
			c.id, c.sha, c.base, c.patch, c.approved_at, c.hold_state, coalesce(c.hold_run_id::text, ''), c.hold_kind,
			a.run_id IS NOT NULL, EXISTS (SELECT 1 FROM workflow_run_events d WHERE d.run_id = r.id AND d.kind = 'denied' AND d.step = c.step AND d.id > c.approved_event_id),
			coalesce(i.solo_why, ''), i.removed_at IS NOT NULL, coalesce(i.removed_by, ''), coalesce(i.removed_why, ''),
			coalesce(b.id::text, p.id::text, ''), coalesce(b.head, n.head, ''), coalesce(b.size_bytes, p.bytes, 0), coalesce(b.sha256, p.sha256, ''),
			CASE WHEN r.runtime = 'paseo' THEN coalesce((SELECT k.base FROM land_checks k WHERE k.change_id = c.id AND k.review = 'pass' ORDER BY k.id DESC LIMIT 1), '') ELSE '' END
		FROM workflow_runs r
		JOIN LATERAL (SELECT * FROM signoff_changes c WHERE c.run_id = r.id ORDER BY c.id DESC LIMIT 1) c ON true
		LEFT JOIN land_approvals a ON a.run_id = r.id
		LEFT JOIN repo_queue_items i ON i.run_id = r.id
		LEFT JOIN LATERAL (SELECT * FROM repo_change_bundles b WHERE b.run_id = r.id AND r.runtime = 'paseo' AND b.uploaded_at IS NOT NULL AND b.deleted_at IS NULL AND b.expires_at > $2
			ORDER BY b.created_at DESC LIMIT 1) b ON true
		LEFT JOIN LATERAL (SELECT p.checkpoint_id, p.head FROM run_artifacts p WHERE p.run_id = r.id AND r.runtime = 'container' AND p.expires_at > $2
			GROUP BY p.checkpoint_id, p.head HAVING bool_and(p.uploaded_at IS NOT NULL) ORDER BY max(p.created_at) DESC LIMIT 1) n ON true
		LEFT JOIN LATERAL (SELECT * FROM run_artifacts p WHERE p.run_id = r.id AND p.head = n.head AND p.kind = 'bundle' AND p.uploaded_at IS NOT NULL AND p.expires_at > $2
			ORDER BY p.checkpoint_id = n.checkpoint_id DESC, p.created_at DESC LIMIT 1) p ON true
		WHERE r.account_id = $1 AND r.finished_at IS NULL AND r.merge_target = ''
		  AND NOT EXISTS (SELECT 1 FROM workflow_run_events l WHERE l.run_id = r.id AND l.kind IN ('landed', 'land_landed') AND l.id > coalesce(c.approved_event_id, c.ask_event_id, 0))
		ORDER BY i.priority_rank NULLS LAST, c.approved_at NULLS LAST, r.id`, k.account, e.Now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var line []queueChange
	for rows.Next() {
		var c queueChange
		var repo, host, repoURL, runtime, origin, holdState, holdRun, holdKind, removedBy, removedWhy, head string
		var stands, denied, removed bool
		it := &c.item
		if err := rows.Scan(&c.run, &repo, &host, &repoURL, &runtime, &origin, &c.change, &it.Sha, &it.Base, &it.Patch, &c.signedAt, &holdState, &holdRun, &holdKind,
			&stands, &denied, &it.SoloWhy, &removed, &removedBy, &removedWhy, &it.Bundle, &head, &it.Bytes, &it.SHA256, &it.ReviewedOn); err != nil {
			return nil, err
		}
		// PlanItem omits an empty patch in saved handovers and commands.
		if len(it.Patch) == 0 {
			it.Patch = nil
		}
		if key, _ := repoIdentity(repo, host, origin); key != k.repo {
			continue
		}
		it.RunID = c.run
		switch {
		case removed:
			c.state, c.why = queueTakenOut, strings.TrimSuffix("taken out by "+removedBy+": "+removedWhy, ": ")
		case holdState == holdWaiting:
			c.state, c.why = queueHeld, "approved to land after run "+holdRun[:min(8, len(holdRun))]+map[string]string{holdLands: " lands"}[holdKind]
			if holdKind != holdLands {
				c.why += "'s watch ends"
			}
		case denied:
			c.state, c.why = queueUnsigned, "its sign-off was denied"
		case holdState == "withdrawn":
			c.state, c.why = queueUnsigned, "its approval was withdrawn"
		case !stands:
			c.state, c.why = queueUnsigned, "its latest sign-off is not approved"
		case it.Sha == "":
			c.state, c.why = runner.PlanNoCommits, "its sign-off recorded no commit: ask again from the run's worktree"
		case head == "":
			c.state, c.why = runner.PlanNoCommits, "its commits were not handed over: they are, as a run asks for its sign-off from its worktree"
		case head != it.Sha:
			c.state, c.why = runner.PlanEdited, fmt.Sprintf("the run is at %s now, and %s was signed: a change edited after its sign-off needs a new one", shortSha(head), shortSha(it.Sha))
		case it.Bundle == "":
			c.state, c.why = runner.PlanNoCommits, "its checkpoint at the signed commit has no commits"
		default:
			c.state = queueReady
		}
		line = append(line, c)
	}
	return line, rows.Err()
}

// saveLine records k's line. A change that is ready, at the commit the last plan had it, keeps where that
// plan put it until the next one says otherwise; one that is not ready is out at once.
func (e *Engine) saveLine(ctx context.Context, tx pgx.Tx, k queueRepo, line []queueChange) error {
	now := e.Now()
	runs := []string{} // never nil: NOT run_id = ANY(NULL) is no row
	for _, c := range line {
		runs = append(runs, c.run)
		if _, err := tx.Exec(ctx, `INSERT INTO repo_queue_items AS i (run_id, account_id, repo, change_id, sha, signed_at, state, why, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (run_id) DO UPDATE SET repo = $3, change_id = $4, sha = $5, signed_at = $6, state = $7, why = $8, files = '{}', conflicts_with = '{}', alone_why = '', updated_at = $9
			WHERE CASE WHEN $7 = 'ready' AND $8 = '' AND i.sha = $5 AND i.repo = $3 THEN (i.state = 'ready' AND i.why <> '') OR i.state IN ('unsigned', 'held', 'taken_out', 'edited', 'left')
				ELSE (i.repo, i.change_id, i.sha, i.signed_at, i.state, i.why) IS DISTINCT FROM ($3, $4::bigint, $5, $6::timestamptz, $7, $8) END`,
			c.run, k.account, k.repo, c.change, c.item.Sha, c.signedAt, c.state, c.why, now); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE repo_queue_items SET state = 'left', why = '', updated_at = $4 WHERE account_id = $1 AND repo = $2 AND state <> 'left' AND NOT run_id = ANY($3::uuid[])`,
		k.account, k.repo, runs, now)
	return err
}

// finishPlan takes what a host said of the plan it made with command c. Only a plan of the train that
// still waits for it counts, once, and a change that is no longer ready as it was planned makes the
// whole plan old: a train never shows a commit whose sign-off is gone.
func (e *Engine) finishPlan(ctx context.Context, c fleet.Command) error {
	var k queueRepo
	err := e.p.QueryRow(ctx, `SELECT account_id, repo FROM repo_merge_trains WHERE command_id = $1 AND state = 'assembling'`, c.ID).Scan(&k.account, &k.repo)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var res hostclient.CommandResult
	defer e.refreshQueueStatus(ctx, k)
	if len(c.Result) > 0 {
		_ = json.Unmarshal(c.Result, &res)
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := k.lock(ctx, tx); err != nil {
			return err
		}
		s, err := readQueueSettings(ctx, tx, k)
		if err != nil {
			return err
		}
		var train, inputs string
		err = tx.QueryRow(ctx, `SELECT id::text, inputs FROM repo_merge_trains WHERE command_id = $1 AND state = 'assembling' FOR UPDATE`, c.ID).Scan(&train, &inputs)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // heard before, or dropped
		}
		if err != nil {
			return err
		}
		p := res.QueuePlan
		why := strings.TrimSpace(c.Error)
		ok := c.Status == hostclient.CommandSucceeded && p != nil
		if ok {
			var q runner.PlanRequest
			err := json.Unmarshal(c.Args, &q)
			if err == nil {
				err = p.Answers(q)
			}
			if err != nil {
				ok, why = false, "the machine's answer is not a plan of this line: "+err.Error()
			}
		}
		if !ok {
			if why == "" {
				why = "the machine did not answer in time"
			}
			if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state = 'failed', why = $2, ended_at = $3 WHERE id = $1`, train, why, e.Now()); err != nil {
				return err
			}
			return e.planFailed(ctx, tx, k, why)
		}
		if err := e.takePlan(ctx, tx, k, s, train, inputs, *p); err != nil {
			return err
		}
		return e.queuePass(ctx, tx, k)
	})
}

// takePlan makes p, the plan of the line with checksum inputs that train waited for, the current one.
func (e *Engine) takePlan(ctx context.Context, tx pgx.Tx, k queueRepo, s queueSettings, train, inputs string, p runner.PlanResult) error {
	now := e.Now()
	planned := func() error {
		var again *time.Time // for the commits that did not come this time
		if slices.ContainsFunc(p.Out, func(o runner.PlanOutcome) bool { return o.State == runner.PlanNoCommits }) {
			t := now.Add(queueRetry)
			again = &t
		}
		_, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET planned_inputs = $3, planned_base = $4, planned_at = $5, plan_error = '', plan_after = $6 WHERE account_id = $1 AND repo = $2`,
			k.account, k.repo, inputs, p.Base, now, again)
		return err
	}
	if p.Unchanged {
		if _, err := tx.Exec(ctx, `DELETE FROM repo_merge_trains WHERE id = $1`, train); err != nil {
			return err
		}
		return planned()
	}
	fileMode := p.Mode
	if p.NoFile {
		fileMode = queueNoFile
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET file_mode = $3, file_error = $4 WHERE account_id = $1 AND repo = $2`, k.account, k.repo, fileMode, p.ConfigError); err != nil {
		return err
	}
	if p.ReleaseRules != nil {
		var branchErr string
		if p.ReleaseRules.Branch != "" {
			var landCheck []byte
			if err := tx.QueryRow(ctx, `SELECT land_check FROM repo_queue_settings WHERE account_id = $1 AND repo = $2`, k.account, k.repo).Scan(&landCheck); err == nil {
				if chk, ok := parseContainerRepoCheck(landCheck); ok && chk.BranchName != "" && p.ReleaseRules.Branch != chk.BranchName {
					branchErr = fmt.Sprintf("%s branch %q does not match %q.", runner.ReleaseFile, p.ReleaseRules.Branch, chk.BranchName)
				}
			}
		}
		if branchErr != "" {
			if _, err := tx.Exec(ctx, `UPDATE repo_queue_settings
				SET observed_release_rules = NULL, observed_release_rules_sha = $3, observed_release_rules_error = $4, observed_release_rules_at = $5
				WHERE account_id = $1 AND repo = $2`, k.account, k.repo, p.Base, branchErr, now); err != nil {
				return err
			}
		} else {
			rulesJSON, err := json.Marshal(p.ReleaseRules)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE repo_queue_settings
				SET observed_release_rules = $3::jsonb, observed_release_rules_sha = $4, observed_release_rules_error = '', observed_release_rules_at = $5
				WHERE account_id = $1 AND repo = $2`, k.account, k.repo, string(rulesJSON), p.Base, now); err != nil {
				return err
			}
		}
	} else if p.ReleaseRulesError != "" {
		if _, err := tx.Exec(ctx, `UPDATE repo_queue_settings
			SET observed_release_rules = NULL, observed_release_rules_sha = $3, observed_release_rules_error = $4, observed_release_rules_at = $5
			WHERE account_id = $1 AND repo = $2`, k.account, k.repo, p.Base, p.ReleaseRulesError, now); err != nil {
			return err
		}
	}
	if p.Mode == runner.QueueOff && (s.fileMode == queueNoFile || s.fileMode == runner.QueueOff) { // as it was: nothing to drop, or to tell
		if _, err := tx.Exec(ctx, `DELETE FROM repo_merge_trains WHERE id = $1`, train); err != nil {
			return err
		}
		return planned()
	}
	if runner.LowerQueueMode(s.mode, p.Mode) == runner.QueueOff {
		if err := e.dropTrains(ctx, tx, k, runner.QueueFile+" on the base branch does not turn the queue on"); err != nil {
			return err
		}
		if p.NoFile { // it is a queue no more: every change leaves it
			if err := e.saveLine(ctx, tx, k, nil); err != nil {
				return err
			}
		}
		return planned()
	}
	line, err := e.queueLine(ctx, tx, k)
	if err != nil {
		return err
	}
	if queueInputs(selectReady(line)) != inputs { // each change as it stands now: approved, at that commit, of this repository
		_, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state = 'superseded', why = 'the line changed while it was put together', ended_at = $2 WHERE id = $1`, train, now)
		return err // the pass after this plans the line as it is
	}
	if s.fileMode == queueNoFile { // the first plan of a queue: its line is not kept yet
		if err := e.saveLine(ctx, tx, k, line); err != nil {
			return err
		}
	}
	was, err := trainRuns(ctx, tx, k)
	if err != nil {
		return err
	}
	if err := e.endTrains(ctx, tx, k, "superseded", "a newer plan replaced it"); err != nil {
		return err
	}
	place := func(o runner.PlanOutcome) error {
		_, err := tx.Exec(ctx, `UPDATE repo_queue_items SET state = $3, why = $4, files = $5, conflicts_with = $6::uuid[], alone_why = $7, updated_at = $8 WHERE run_id = $1 AND account_id = $2`,
			o.RunID, k.account, o.State, o.Why, notNil(o.Files), notNil(o.With), o.SoloWhy, now)
		return err
	}
	for _, o := range p.Out {
		if err := place(o); err != nil {
			return err
		}
	}
	if len(p.Trains) == 0 {
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state = 'superseded', why = 'no change could go in it', base_sha = $2, ended_at = $3 WHERE id = $1`, train, p.Base, now); err != nil {
			return err
		}
	}
	id := train
	for i, t := range p.Trains {
		if i > 0 {
			if err := tx.QueryRow(ctx, `INSERT INTO repo_merge_trains (account_id, repo, mode, state, position, parent_train_id, host, inputs, created_at)
				SELECT account_id, repo, mode, 'planned', $2, id, host, inputs, created_at FROM repo_merge_trains WHERE id = $1 RETURNING id::text`, train, i+1).Scan(&id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state = 'planned', base_sha = $2, tip_sha = $3, solo_why = $4, planned_at = $5 WHERE id = $1`, id, t.Base, t.Tip, t.SoloWhy, now); err != nil {
			return err
		}
		for n, o := range t.Items {
			moves := o.Migrations
			if moves == nil {
				moves = []runner.MigrationMove{}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO repo_merge_train_items (train_id, run_id, account_id, place, sha, base_sha, tip_sha, commits, needs_second_review, review_why, migrations)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`, id, o.RunID, k.account, n+1, o.Sha, o.Base, o.Tip, o.Commits, o.SecondReview, o.ReviewWhy, moves); err != nil {
				return err
			}
			if err := place(o); err != nil {
				return err
			}
		}
	}
	for _, st := range p.Steps {
		at := train
		if st.Train > 1 {
			at = id
		}
		if _, err := tx.Exec(ctx, `INSERT INTO repo_merge_train_steps (train_id, account_id, kind, ok, detail, at) VALUES ($1, $2, $3, $4, $5, $6)`, at, k.account, st.Kind, st.OK, st.Detail, now); err != nil {
			return err
		}
	}
	if is, err := trainRuns(ctx, tx, k); err != nil {
		return err
	} else if is != was {
		if err := e.queueEvent(ctx, tx, k, "planned", "", "", train, planText(p)); err != nil {
			return err
		}
	}
	return planned()
}

func notNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// trainRuns names the changes of k's planned trains, to tell whether a new plan is another one.
func trainRuns(ctx context.Context, tx pgx.Tx, k queueRepo) (s string, err error) {
	err = tx.QueryRow(ctx, `SELECT coalesce(string_agg(t.position || ':' || i.run_id || ':' || i.sha, ' ' ORDER BY t.position, i.place), '')
		FROM repo_merge_trains t JOIN repo_merge_train_items i ON i.train_id = t.id WHERE t.account_id = $1 AND t.repo = $2 AND t.state = 'planned'`, k.account, k.repo).Scan(&s)
	return s, err
}

func planText(p runner.PlanResult) string {
	var parts []string
	for i, t := range p.Trains {
		parts = append(parts, fmt.Sprintf("%s: %d %s", []string{"the current train", "the next"}[min(i, 1)], len(t.Items), plural(len(t.Items), "change", "changes")))
	}
	if len(parts) == 0 {
		parts = append(parts, "no train")
	}
	if n := len(p.Out); n > 0 {
		parts = append(parts, fmt.Sprintf("%d %s out", n, plural(n, "change stays", "changes stay")))
	}
	return strings.Join(parts, "; ")
}
