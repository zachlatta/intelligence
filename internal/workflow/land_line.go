package workflow

// The line for a repository's branch (docs/workflows.md, Merge queue, Releases). A release tests on the
// branch's tip and pushes minutes later, so whatever else pushes meanwhile wastes its checks. Ordinary
// landings (V1 and V2) and releases of one repository therefore go one after the other, in the order they
// asked. landLine reads who has the branch and who waits. ordinaryTurn and releaseTurn are the two sides of
// the rule, and every path asks one of them, with the repository's land lock held, as it takes the branch:
// reserveWorker (V1), grantLand (V2), advanceContainerTrain and advanceTrains (the queue), startMerge (pushed branches).
//
// It covers a release from its start to its push. From there on the lane's own rule (ordinaryHeld, landBusy)
// holds it, as before. The lane can be shared by several repositories; this line is one repository's.
//
// Everything is read from rows that were there already, so there is no state to clean up: a release or a
// landing that is over, or that let its time pass, simply is not in what landLine finds.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// releaseHoldLimit is how long after its start a release may keep ordinary landings waiting. A
	// release's checks take about ten minutes, so this is twice the usual time: a slow one still
	// finishes undisturbed, while one that never ran, or hangs, is out of the way soon after. Its
	// command may run for hours (containerTrainTTL). Past the limit it goes on, and if a landing went
	// first it finds that the branch moved and starts again.
	releaseHoldLimit = 20 * time.Minute
	// landTurnLimit is how long the branch stays free for the ordinary landing whose turn it is. A V1
	// worker rebases and repeats the same checks before it can take it, hence the same time.
	landTurnLimit = releaseHoldLimit
	// releaseTurnLimit is the same for a release, which the server starts itself: it tries each minute,
	// and lets changes gather for some seconds first.
	releaseTurnLimit = 3 * time.Minute
)

// releaseChecks says of the release t, or the merge of a pushed branch, that it is under way at $3 and has not come to its push: it started
// less than $4 ago, its host is there, and in a container, its command is not over and its container was not
// torn down.
const releaseChecks = `(t.state IN ('releasing','merging') AND t.release_phase IN ('assembling','testing','checking','triage','ready')
 AND t.created_at>$4 AND EXISTS(SELECT 1 FROM hosts h WHERE h.name=t.host AND host_availability(h,$3) NOT IN ('archived','offline','away'))
 AND (t.runtime<>'container' OR (EXISTS(SELECT 1 FROM commands c WHERE c.id=t.command_id AND c.status IN ('queued','sent','running') AND c.expires_at>$3)
  AND (NOT EXISTS(SELECT 1 FROM run_credentials c WHERE c.train_id=t.id)
   OR EXISTS(SELECT 1 FROM run_credentials c WHERE c.train_id=t.id AND c.revoked_at IS NULL AND c.hard_expires_at>$3)))))`

// Events of a V1 run in the line: it was told to wait for its turn, and later that the branch is free.
const (
	landTurnEvent     = "land_turn"
	landTurnCameEvent = "land_turn_came"
)

// landAskOver are the events after which a V1 run's ask to land is settled, a handover to the queue
// (land_requested) among them: a later one is a new ask.
const landAskOver = `'landed','next','skip','back','land_reserved','land_unshared','land_requested'`

// waitsForLandTurn says that run r was told to wait for its turn and the server has not called it yet.
// It is not idle meanwhile (stallEligible): callLandTurns wakes it.
const waitsForLandTurn = `EXISTS(SELECT 1 FROM workflow_run_events w WHERE w.run_id=r.id AND w.kind='` + landTurnEvent + `'
 AND NOT EXISTS(SELECT 1 FROM workflow_run_events p WHERE p.run_id=r.id AND p.id>w.id AND p.kind IN ('` + landTurnCameEvent + `',` + landAskOver + `)))`

// landClaim is a place in the line: the ordinary landing of a run, or what the server starts itself (run ""): the
// queue's next release, or the merge of the oldest pushed branch.
type landClaim struct {
	run   string
	merge bool
	asked time.Time
}

func (c landClaim) limit() time.Duration {
	if c.run == "" {
		return releaseTurnLimit
	}
	return landTurnLimit
}

// stillWaiting is claims, in order, without the ones at the front that let their turn pass. A turn begins
// when the branch is free and those before it had theirs, so nobody holds the line for longer than its limit.
func stillWaiting(claims []landClaim, free, now time.Time) []landClaim {
	for i, c := range claims {
		if c.asked.After(free) {
			free = c.asked
		}
		if free = free.Add(c.limit()); now.Before(free) {
			return claims[i:]
		}
	}
	return nil
}

// branchLine is who has a repository's branch, or a release's word for it, and who waits.
type branchLine struct {
	checking string      // the release, or the merge of a pushed branch, that is under way and has not come to its push
	merging  bool        // it is a merge
	held     bool        // an ordinary landing has the branch
	holders  []string    // the V1 runs among those
	reverts  []string    // the V2 runs whose failed deploy waits to be taken back
	claims   []landClaim // who waits, first the one whose turn it is
}

// landLine reads k's line. a is k's setup: a release that no host can start now waits for nothing.
func (e *Engine) landLine(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority) (l branchLine, err error) {
	now := e.Now()
	var free, leases time.Time
	var releasing bool
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT t.id::text FROM repo_merge_trains t WHERE t.account_id=$1 AND t.repo=$2 AND `+releaseChecks+` ORDER BY t.created_at LIMIT 1),''),
 EXISTS(SELECT 1 FROM repo_merge_trains t WHERE t.account_id=$1 AND t.repo=$2 AND t.state='releasing'),
 EXISTS(SELECT 1 FROM repo_merge_trains t WHERE t.account_id=$1 AND t.repo=$2 AND t.state='merging' AND t.release_lane IS NOT NULL),
 coalesce(greatest((SELECT max(ended_at) FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND (release_phase IS NOT NULL OR merge_branch_id IS NOT NULL AND release_lane IS NOT NULL)),
  (SELECT max(finished_at) FROM repo_deploy_verifications WHERE account_id=$1 AND repo=$2)),'epoch')`,
		k.account, k.repo, now, now.Add(-releaseHoldLimit)).Scan(&l.checking, &releasing, &l.merging, &free); err != nil {
		return l, err
	}
	// While a lease holds the branch no turn passes, but for a worktree's reservation: nobody may ever report
	// its push, so the turns go on after landTurnLimit. A lease that nobody released and that holds nothing
	// any more freed the branch when its owner ended, however far off its expiry is.
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_leases l WHERE l.account_id=$1 AND l.repo=ANY($2) AND l.train_id IS NULL AND `+leaseHolds+`)
 OR `+verificationHolds+`,
 coalesce((SELECT array_agg(l.worker_run_id::text) FROM repo_land_leases l WHERE l.account_id=$1 AND l.repo=ANY($2) AND l.worker_run_id::text<>'' AND `+leaseHolds+`),'{}'),
 coalesce((SELECT array_agg(q.run_id::text) FROM repo_land_requests q WHERE q.account_id=$1 AND q.repo=ANY($2) AND q.status='waiting' AND q.kind='`+landKindRevert+`'),'{}'),
 coalesce((SELECT max(CASE WHEN l.released_at IS NOT NULL THEN l.released_at
   WHEN NOT `+leaseHolds+` THEN least(l.expires_at,coalesce((SELECT r.finished_at FROM workflow_runs r WHERE r.id IN (l.run_id,l.worker_run_id)),
    (SELECT t.ended_at FROM repo_merge_trains t WHERE t.id=l.train_id),l.acquired_at))
   WHEN l.worker_run_id IS NOT NULL THEN least(l.expires_at,l.acquired_at+make_interval(secs=>$3))
   ELSE l.expires_at END) FROM repo_land_leases l WHERE l.account_id=$1 AND l.repo=ANY($2)),'epoch')`,
		k.account, []string{k.repo}, landTurnLimit.Seconds(), now).Scan(&l.held, &l.holders, &l.reverts, &leases); err != nil {
		return l, err
	}
	if leases.After(free) {
		free = leases
	}
	if l.claims, err = e.landClaims(ctx, tx, k); err != nil {
		return l, err
	}
	if !releasing { // one at a time: the next release cannot start before
		asked, err := e.releaseClaim(ctx, tx, k, a)
		if err != nil {
			return l, err
		}
		if asked != nil {
			l.claims = append(l.claims, landClaim{asked: *asked})
		}
	}
	if !l.merging {
		asked, err := e.mergeClaim(ctx, tx, k)
		if err != nil {
			return l, err
		}
		if asked != nil {
			l.claims = append(l.claims, landClaim{merge: true, asked: *asked})
		}
	}
	slices.SortStableFunc(l.claims, func(a, b landClaim) int { return a.asked.Compare(b.asked) })
	l.claims = stillWaiting(l.claims, free, now)
	return l, nil
}

// landClaims are the ordinary landings that wait: V2 requests without a lease, and live V1 runs that were
// told to wait. A V1 run that stalled, or asks its owner something, is out until it goes on.
func (e *Engine) landClaims(ctx context.Context, tx pgx.Tx, k queueRepo) ([]landClaim, error) {
	rows, err := tx.Query(ctx, `SELECT q.run_id::text, '', '', '', q.requested_at FROM repo_land_requests q
 WHERE q.account_id=$1 AND q.repo=$2 AND q.status='waiting' AND q.handover IS NULL AND NOT EXISTS (SELECT 1 FROM merge_switch s WHERE s.account_id=q.account_id AND s.stopped)
 UNION ALL SELECT r.id::text, r.repo, r.host, coalesce((SELECT max(o.origin_url) FROM host_repositories o WHERE o.host=r.host AND o.directory=r.repo),''), w.asked
 FROM workflow_runs r CROSS JOIN LATERAL (SELECT min(w.at) AS asked FROM workflow_run_events w WHERE w.run_id=r.id AND w.kind IN ('land_waiting','`+landTurnEvent+`')
  AND w.id>coalesce((SELECT max(p.id) FROM workflow_run_events p WHERE p.run_id=r.id AND p.kind IN (`+landAskOver+`)),0)) w
 WHERE r.account_id=$1 AND r.runtime=$3 AND r.status=$4 AND r.finished_at IS NULL AND w.asked IS NOT NULL
 ORDER BY 5,1`, k.account, k.repo, RuntimePaseo, Running)
	if err != nil {
		return nil, err
	}
	var claims []landClaim
	var c landClaim
	var dir, host, origin string
	_, err = pgx.ForEachRow(rows, []any{&c.run, &dir, &host, &origin, &c.asked}, func() error {
		if dir != "" {
			if repo, _ := repoIdentity(dir, host, origin); repo != k.repo {
				return nil
			}
		}
		claims = append(claims, c)
		return nil
	})
	return claims, err
}

// mergeClaim is when the oldest pushed branch that can be merged now took its place: as it was pushed, or as its last
// merge ended, like a release (releaseClaim). nil: there is none, or nothing could merge it.
func (e *Engine) mergeClaim(ctx context.Context, tx pgx.Tx, k queueRepo) (*time.Time, error) {
	var asked *time.Time
	if err := tx.QueryRow(ctx, `SELECT min(b.asked_at) FROM merge_branches b WHERE b.account_id=$1 AND b.repo=$2 AND b.state='waiting' AND (b.next_try IS NULL OR b.next_try<=$3)
 AND NOT EXISTS (SELECT 1 FROM merge_switch w WHERE w.account_id=b.account_id AND w.stopped)`, k.account, k.repo, e.Now()).Scan(&asked); err != nil || asked == nil {
		return nil, err
	}
	if found, err := e.hasEligibleContainerTrainHost(ctx, tx, k.account); err != nil || !found {
		return nil, err
	}
	if image, err := e.latestRuntimeImage(ctx, tx); err != nil || image == "" {
		return nil, err
	}
	return asked, nil
}

// lineHolds says whether k's landings go by the line at gate: while its releases land, and wherever a branch was pushed
// to be merged, with no other setup.
func (e *Engine) lineHolds(ctx context.Context, tx pgx.Tx, k queueRepo, gate ReleaseGate) (holds bool, err error) {
	if gate == ReleasesLand {
		return true, nil
	}
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM merge_branches WHERE account_id=$1 AND repo=$2 AND state IN ('waiting','merging'))
 AND NOT EXISTS (SELECT 1 FROM merge_switch WHERE account_id=$1 AND stopped)`, k.account, k.repo).Scan(&holds)
	return holds, err
}

// mergeTurn says why the merge of k's next pushed branch may not start yet, "" when it may.
func (e *Engine) mergeTurn(ctx context.Context, tx pgx.Tx, k queueRepo) (string, error) {
	a, _, err := e.releases(ctx, tx, k)
	if err != nil {
		return "", err
	}
	l, err := e.landLine(ctx, tx, k, a)
	switch {
	case err != nil:
		return "", err
	case l.held || l.checking != "" || len(l.reverts) > 0:
		return "Another landing of this project is under way. It goes first.", nil
	case len(l.claims) > 0 && !l.claims[0].merge:
		return "Another landing of this project asked first.", nil
	}
	return "", nil
}

// releaseClaim is when the queue's next release asked: with its oldest change. A change whose release
// failed asks anew at that time, so a release that keeps failing does not keep the others out. nil: there
// is none to start.
func (e *Engine) releaseClaim(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority) (*time.Time, error) {
	var asked *time.Time
	if err := tx.QueryRow(ctx, `SELECT min(greatest(q.requested_at,(SELECT max(t.ended_at) FROM repo_merge_train_items i JOIN repo_merge_trains t ON t.id=i.train_id
  WHERE i.run_id=q.run_id AND t.state='failed' AND t.release_phase IS NOT NULL)))
 FROM repo_land_requests q WHERE q.account_id=$1 AND q.repo=$2 AND q.status='landing' AND q.handover IS NOT NULL AND q.train_id IS NULL`,
		k.account, k.repo).Scan(&asked); err != nil || asked == nil {
		return nil, err
	}
	if !a.container {
		_, found, err := e.onlineHost(ctx, tx, k, a)
		if err != nil || !found {
			return nil, err
		}
		return asked, nil
	}
	if found, err := e.hasEligibleContainerTrainHost(ctx, tx, k.account); err != nil || !found {
		return nil, err
	}
	if image, err := e.latestRuntimeImage(ctx, tx); err != nil || image == "" {
		return nil, err
	}
	return asked, nil
}

// ordinaryTurn says why the ordinary landing of runID must wait for a release, "" when it need not. ahead
// says that it goes before a release that is under way, and why: its own bot or the owner took its change
// out of the queue with a reason, or it takes back a deploy that failed. It asks only about releases that have not come to their push; the caller
// asks ordinaryHeld about the rest. Two ordinary landings settle their order as they always did.
func (e *Engine) ordinaryTurn(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, runID string) (wait, ahead string, err error) {
	l, err := e.landLine(ctx, tx, k, a)
	if err != nil {
		return "", "", err
	}
	if slices.Contains(l.holders, runID) {
		return "", "", nil // it renews what it has
	}
	if l.checking != "" {
		if wait = "A release of this repository is under way and pushes first, so this landing waits its turn."; l.merging {
			wait = "A branch that a run pushed is being merged and goes first, so this landing waits its turn."
		}
	} else {
		mine := slices.IndexFunc(l.claims, func(c landClaim) bool { return c.run == runID })
		next := slices.IndexFunc(l.claims, func(c landClaim) bool { return c.run == "" })
		if next < 0 || mine >= 0 && mine < next {
			return "", "", nil
		}
		if wait = "A release of this repository asked to land first, so this landing waits its turn."; l.claims[next].merge {
			wait = "A branch that a run pushed asked to land first, so this landing waits its turn."
		}
	}
	because := "it is the revert of a deploy that failed"
	if !slices.Contains(l.reverts, runID) {
		who, why, err := takenOut(ctx, tx, k, runID)
		if err != nil || why == "" {
			return wait, "", err
		}
		because = fmt.Sprintf("%s took this change out of the queue (%s)", who, why)
	}
	if l.checking != "" {
		ahead = fmt.Sprintf(" It went ahead of release %s, which had not come to its push: %s.", shortSha(l.checking), because)
	}
	return "", ahead, nil
}

// releaseTurn says why k's next release may not start yet, "" when it may.
func (e *Engine) releaseTurn(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority) (string, error) {
	l, err := e.landLine(ctx, tx, k, a)
	switch {
	case err != nil:
		return "", err
	case l.held:
		return "The release starts once the ordinary landing that has the branch is over.", nil
	case len(l.reverts) > 0:
		return "The revert of a deploy that failed waits to land. The release starts after it.", nil
	case l.checking != "" || len(l.claims) > 0 && l.claims[0].merge:
		return "A branch that a run pushed is merged first. The release starts after it.", nil
	case len(l.claims) > 0 && l.claims[0].run != "":
		return "An ordinary landing of this repository asked first. The release starts after it.", nil
	}
	return "", nil
}

// startRelease is releaseTurn with k's lane locked, as the release is about to be recorded. A release that
// waits says so on its changes.
func (e *Engine) startRelease(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority) (bool, error) {
	if err := lockLandLane(ctx, tx, k, a.lane(k)); err != nil {
		return false, err
	}
	wait, err := e.releaseTurn(ctx, tx, k, a)
	if err != nil || wait == "" {
		return err == nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE repo_land_requests SET detail=$3 WHERE account_id=$1 AND repo=$2 AND status='landing' AND handover IS NOT NULL AND train_id IS NULL AND detail<>$3`,
		k.account, k.repo, wait)
	return false, err
}

// takenOut is who took runID's change out of k's queue, and the reason they gave; "" when it is in the
// queue, or they gave none. Only the run's own bot and the owner can (removeFromQueue).
func takenOut(ctx context.Context, tx pgx.Tx, k queueRepo, runID string) (who, why string, err error) {
	err = tx.QueryRow(ctx, `SELECT v.actor, v.text FROM repo_queue_items i CROSS JOIN LATERAL (SELECT kind,actor,text FROM repo_queue_events
  WHERE account_id=$1 AND repo=$2 AND run_id=i.run_id AND kind IN ('taken_out','put_back') ORDER BY id DESC LIMIT 1) v
 WHERE i.run_id=$3 AND i.account_id=$1 AND i.repo=$2 AND i.removed_at IS NOT NULL AND v.kind='taken_out'`, k.account, k.repo, runID).Scan(&who, &why)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return who, why, err
}

// waitTurn refuses a V1 land for now. MoveRun notes it (noteSharedWait), which keeps the run's place, and
// callLandTurns wakes the run when the branch is free.
func waitTurn(why string) error {
	return sharedWait{refusal: Refusal{Conflict: true}.saying("%s Do not push. Run this again in a minute, or end your turn: a message says when the branch is free.", why), turn: true}
}

// noteLandTurn tells the V2 run r once that its land q waits, and why.
func (e *Engine) noteLandTurn(ctx context.Context, tx pgx.Tx, r run, q landRequest, wait string) error {
	if q.Detail == wait {
		return nil
	}
	if _, err := tx.Exec(ctx, "UPDATE repo_land_requests SET detail=$2 WHERE id=$1", q.ID, wait); err != nil {
		return err
	}
	if q.Detail != "" {
		return nil
	}
	return e.event(ctx, tx, r, landTurnEvent, ptr(q.Step), nil, wait)
}

// callLandTurns wakes each V1 run that was told to wait once the branch is free for it, so that it lands
// without its orchestrator having to look.
func (e *Engine) callLandTurns(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT r.account_id, r.id::text, r.host FROM workflow_runs r WHERE r.runtime=$1 AND r.status=$2 AND r.finished_at IS NULL AND `+waitsForLandTurn+` ORDER BY r.id LIMIT 100`,
		RuntimePaseo, Running)
	if err != nil {
		return err
	}
	type waiter struct {
		Account int64
		ID      string
		Host    string
	}
	waiters, err := pgx.CollectRows(rows, pgx.RowToStructByPos[waiter])
	if err != nil {
		return err
	}
	var errs []error
	for _, w := range waiters {
		errs = append(errs, pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			if err := lockQueue(ctx, tx, w.Host); err != nil {
				return err
			}
			return e.callLandTurn(ctx, tx, w.Account, w.ID)
		}))
	}
	return errors.Join(errs...)
}

func (e *Engine) callLandTurn(ctx context.Context, tx pgx.Tx, account int64, id string) error {
	// It reads the line without its lock: the land that follows decides.
	r, err := e.lockRun(ctx, tx, account, id)
	if err != nil {
		return err
	}
	var waits bool
	if err := tx.QueryRow(ctx, "SELECT r.status=$2 AND "+waitsForLandTurn+" FROM workflow_runs r WHERE r.id=$1", id, Running).Scan(&waits); err != nil || !waits {
		return err
	}
	k, err := e.workerRepo(ctx, tx, r)
	if err != nil {
		return err
	}
	a, gate, err := e.ordinaryGate(ctx, tx, k)
	if err != nil {
		return err
	}
	if gate != ReleasesOff {
		if held, err := e.ordinaryHeld(ctx, tx, k, a.lane(k), false); err != nil || held {
			return err
		}
	}
	if inLine, err := e.lineHolds(ctx, tx, k, gate); err != nil {
		return err
	} else if inLine {
		if wait, _, err := e.ordinaryTurn(ctx, tx, k, a, id); err != nil || wait != "" {
			return err
		}
	}
	if err := e.event(ctx, tx, r, landTurnCameEvent, ptr(r.Step), nil, "The branch is free for this landing."); err != nil {
		return err
	}
	// The wait was no idleness: whatever was counted before starts over.
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET idle_since=NULL,idle_observation='' WHERE id=$1", id); err != nil {
		return err
	}
	return e.sendInput(ctx, tx, r, "message", "The branch is free: land now", fmt.Sprintf("The branch is free for this run's landing now. Run intelligence workflow land --run %s "+
		"again (or have the worker that lands do it), and follow what it says. If it landed meanwhile, there is nothing to do.", id), nil)
}

// landNext gives k's branch to whoever is next, right after someone was done with it. The minute's pass
// does the same.
func (e *Engine) landNext(ctx context.Context, k queueRepo, release bool) error {
	if release {
		if err := e.advanceContainerTrain(ctx, k); err != nil && ctx.Err() == nil {
			log.Printf("next container train (%s): %v", k.repo, err)
		}
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.grantLand(ctx, tx, k.account, k.repo) })
}
