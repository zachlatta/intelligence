package workflow

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/runner"
)

func (e *Engine) workerRepo(ctx context.Context, tx pgx.Tx, r run) (queueRepo, error) {
	if !e.releasesBound() {
		return queueRepo{}, nil
	}
	var origin string
	if err := tx.QueryRow(ctx, "SELECT coalesce(max(origin_url),'') FROM host_repositories WHERE host=$1 AND directory=$2", r.Host, r.Repo).Scan(&origin); err != nil {
		return queueRepo{}, err
	}
	repo, _ := repoIdentity(r.Repo, r.Host, origin)
	return queueRepo{r.Account, repo}, nil
}

// All owners lock repository then lane. Include older single-run leases
// from before the lane was recorded, and any watch still using the lane.
func lockLandLane(ctx context.Context, tx pgx.Tx, k queueRepo, lane string) error {
	if err := lockLandRepo(ctx, tx, k); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", fmt.Sprintf("lane:%d:%s", k.account, lane))
	return err
}

func lockLandRepo(ctx context.Context, tx pgx.Tx, k queueRepo) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", fmt.Sprintf("land:%d:%s", k.account, k.repo))
	return err
}

// leaseHolds says of the lease l that it holds the lane at $4: not past its expiry, not of a release that
// stopped or finished. A container land command can outlive its run, and
// an uncertain result still needs the owner's decision.
const leaseHolds = `(l.released_at IS NULL AND l.expires_at>$4 AND (l.train_id IS NULL OR EXISTS(SELECT 1 FROM repo_merge_trains t
 WHERE t.id=l.train_id AND t.state IN ('releasing','merging') AND t.release_phase IN ('reserved','pushing','uncertain','deploying','watching')))
 AND NOT EXISTS(SELECT 1 FROM workflow_runs r WHERE r.id=l.worker_run_id AND r.finished_at IS NOT NULL)
 AND (NOT EXISTS(SELECT 1 FROM workflow_runs r WHERE r.id=l.run_id AND r.finished_at IS NOT NULL)
 OR EXISTS(SELECT 1 FROM repo_land_requests q WHERE q.lease_id=l.id AND q.run_id=l.run_id
 AND (q.status='uncertain' OR (q.status='landing' AND q.command_id IS NOT NULL)))))`

// verificationHolds says that the deploy of an ordinary land in the repositories $2 is still followed at $4.
const verificationHolds = `EXISTS(SELECT 1 FROM repo_deploy_verifications v JOIN repo_land_requests q ON q.id=v.land_request_id
 WHERE v.account_id=$1 AND v.repo=ANY($2) AND v.status='verifying' AND q.train_id IS NULL
 AND NOT EXISTS(SELECT 1 FROM commands c WHERE c.id=v.command_id AND c.expires_at<=$4))`

// ordinaryHeld says whether something has the lane now, as an ordinary land sees it: a push or a deploy
// that goes on, or the watch of one. The verification of a release is its lease's. reserved says that a
// worktree's reservation counts too: it says that a push may come, and nobody follows it.
func (e *Engine) ordinaryHeld(ctx context.Context, tx pgx.Tx, k queueRepo, lane string, reserved bool) (held bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_leases l WHERE l.account_id=$1 AND (l.repo=ANY($2) OR l.release_lane=$3)
 AND ($5 OR l.worker_run_id IS NULL) AND `+leaseHolds+`)
 OR `+verificationHolds, k.account, e.laneRepos(k, lane), lane, e.Now(), reserved).Scan(&held)
	return held, err
}

// ordinaryGate is releases as an ordinary land takes it. While they drain, only what goes on counts: a
// release that stopped leaves the branch free, as with releases off.
func (e *Engine) ordinaryGate(ctx context.Context, tx pgx.Tx, k queueRepo) (trainAuthority, ReleaseGate, error) {
	a, gate, err := e.releases(ctx, tx, k)
	if err != nil || gate != ReleasesDraining {
		return a, gate, err
	}
	if held, err := e.ordinaryHeld(ctx, tx, k, a.lane(k), true); err != nil || held {
		return a, gate, err
	}
	return a, ReleasesOff, nil
}

// endLeases ends the leases beside k's that hold nothing any more, before a land looks. A
// stopped release is still the owner's to clear. lane is "" where no releases are set up.
func (e *Engine) endLeases(ctx context.Context, tx pgx.Tx, k queueRepo, lane string) error {
	rows, err := tx.Query(ctx, `UPDATE repo_land_leases l SET released_at=$4 WHERE l.account_id=$1 AND (l.repo=ANY($2) OR l.release_lane=nullif($3,''))
 AND l.released_at IS NULL AND NOT `+leaseHolds+` RETURNING l.id::text`, k.account, e.laneRepos(k, lane), lane, e.Now())
	if err != nil {
		return err
	}
	ended, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE repo_land_requests SET status='failed',finished_at=$2,
 detail='the land lease expired before the host said how the land went: run land again'
 WHERE lease_id=ANY($1::uuid[]) AND status='landing' AND handover IS NULL`, ended, e.Now())
	return err
}

// ordinaryBusy is ordinaryHeld with the lane locked, and the leases that hold nothing ended.
func (e *Engine) ordinaryBusy(ctx context.Context, tx pgx.Tx, k queueRepo, lane string) (bool, error) {
	if lane == "" {
		return true, nil
	}
	if err := lockLandLane(ctx, tx, k, lane); err != nil {
		return true, err
	}
	if err := e.endLeases(ctx, tx, k, lane); err != nil {
		return true, err
	}
	return e.ordinaryHeld(ctx, tx, k, lane, true)
}

// landBusy says whether a release must wait for the lane. One that stopped holds it until the owner
// clears it.
func (e *Engine) landBusy(ctx context.Context, tx pgx.Tx, k queueRepo, lane string) (bool, error) {
	if lane == "" {
		return true, nil
	}
	if err := lockLandLane(ctx, tx, k, lane); err != nil {
		return true, err
	}
	if err := e.endLeases(ctx, tx, k, lane); err != nil {
		return true, err
	}
	var busy bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_leases WHERE account_id=$1 AND (repo=ANY($2) OR release_lane=$3) AND released_at IS NULL)
 OR EXISTS(SELECT 1 FROM repo_merge_trains WHERE account_id=$1 AND (repo=ANY($2) OR release_lane=$3) AND state='releasing'
 AND release_phase IN ('reserved','pushing','uncertain','deploying','watching','stopped'))
 OR EXISTS(SELECT 1 FROM repo_merge_trains WHERE account_id=$1 AND (repo=ANY($2) OR release_lane=$3) AND state='merging' AND release_phase IN ('pushing','uncertain'))
 OR EXISTS(SELECT 1 FROM repo_deploy_verifications WHERE account_id=$1 AND repo=ANY($2) AND status='verifying')`, k.account, e.laneRepos(k, lane), lane).Scan(&busy)
	return busy, err
}

// sharedWait refuses a land for now, because of the queue's releases. MoveRun notes the first one of a
// run (noteSharedWait), and after sharedLeaseWait the run lands without the shared lease. One that waits for
// its turn (land_line.go) keeps its place in the line instead, and has no such way out.
type sharedWait struct {
	refusal *Refusal
	turn    bool
}

func (w sharedWait) Error() string { return w.refusal.Msg }
func (w sharedWait) Unwrap() error { return w.refusal }

func waitShared(format string, a ...any) error {
	return sharedWait{refusal: Refusal{Conflict: true}.saying(format, a...)}
}

// sharedWaitEvents are r's waits since it last pushed, moved on or reserved the branch: a report of the push
// that a reservation is for waits its own time.
const sharedWaitEvents = `FROM workflow_run_events w WHERE w.run_id = $1 AND w.kind = 'land_waiting' AND w.id > coalesce((SELECT max(p.id) FROM workflow_run_events p
	WHERE p.run_id = $1 AND p.kind IN ('landed', 'next', 'back', 'land_reserved')), 0)`

// noteSharedWait notes when runID began to wait for the queue's releases, if err says that it does. The
// move that was refused left nothing behind, so this is a write of its own.
func (e *Engine) noteSharedWait(ctx context.Context, runID string, err error) {
	var wait sharedWait
	if !errors.As(err, &wait) {
		return
	}
	if wait.turn {
		if _, err := e.p.Exec(ctx, `INSERT INTO workflow_run_events (account_id, run_id, kind, step, at, text)
			SELECT r.account_id, r.id, $4, r.step, $2, $3 FROM workflow_runs r WHERE r.id = $1 AND NOT `+waitsForLandTurn, runID, e.Now(), wait.refusal.Msg, landTurnEvent); err != nil {
			log.Printf("run %s waits for its turn to land: %v", runID, err)
		}
		return
	}
	if _, err := e.p.Exec(ctx, `INSERT INTO workflow_run_events (account_id, run_id, kind, step, at, text)
		SELECT account_id, id, 'land_waiting', step, $2, $3 FROM workflow_runs WHERE id = $1 AND NOT EXISTS (SELECT 1 `+sharedWaitEvents+`)`, runID, e.Now(), wait.refusal.Msg); err != nil {
		log.Printf("run %s waits to land: %v", runID, err)
	}
}

// sharedWaitOver says whether r waited long enough for the queue's releases.
func (e *Engine) sharedWaitOver(ctx context.Context, tx pgx.Tx, a trainAuthority, r run) (bool, error) {
	limit := sharedLeaseWait
	if a.wait > 0 {
		limit = a.wait
	}
	var over bool
	err := tx.QueryRow(ctx, `SELECT coalesce(min(w.at) <= $2, false) `+sharedWaitEvents, r.ID, e.Now().Add(-limit)).Scan(&over)
	return over, err
}

// Neither a timeout nor a push report settles a different reservation.
func otherWorkerRange(ctx context.Context, tx pgx.Tx, r run, base, head string) (bool, error) {
	var other bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM repo_land_leases WHERE worker_run_id=$1 AND released_at IS NULL
 AND (worker_base,worker_head) IS DISTINCT FROM ($2::text,$3::text))`, r.ID, base, head).Scan(&other)
	return other, err
}

// landUnshared lets r push base..head without a reservation, and says why. The branch itself still refuses
// a push that is not a fast-forward, whichever of the two comes second. The event names the range, and
// finishWorker takes a report without a reservation for that range alone, until a later land check.
func (e *Engine) landUnshared(ctx context.Context, tx pgx.Tx, r run, base, head, why string) (string, error) {
	if other, err := otherWorkerRange(ctx, tx, r, base, head); err != nil {
		return "", err
	} else if other {
		return "", conflict("Cannot rule out the earlier push. Check the protected branch before retrying.")
	}
	if _, err := tx.Exec(ctx, "UPDATE repo_land_leases SET released_at = $2 WHERE worker_run_id = $1 AND released_at IS NULL", r.ID, e.Now()); err != nil {
		return "", err
	}
	note := why + " It waited long enough, and lands without the merge queue's reservation."
	return note + "\n\n", e.event(ctx, tx, r, "land_unshared", ptr(r.Step), nil, note+" Range "+base+".."+head+".")
}

// Retire only the reservation whose history diverged from the branch.
func (e *Engine) retireWorker(ctx context.Context, tx pgx.Tx, k queueRepo, r run, branch, tip string, renewing bool) error {
	v := evidence(ctx)
	if v.k != k || v.member != r.ID || v.lease == "" || v.branch != branch || !v.diverged(tip) {
		return nil
	}
	a, _, err := e.releases(ctx, tx, k)
	if err != nil || a.branchName() != branch {
		return err
	}
	if !a.container && renewing {
		return nil // reserveWorker renews it against the original sample
	}
	if err := lockLandLane(ctx, tx, k, a.lane(k)); err != nil {
		return err
	}
	if !v.fresh(e.Now()) {
		return nil
	}
	_, err = tx.Exec(ctx, `UPDATE repo_land_leases SET released_at=$1 WHERE id=$2 AND account_id=$3 AND repo=$4
 AND worker_run_id=$5 AND worker_base=$6 AND worker_head=$7 AND release_lane=$8 AND released_at IS NULL`,
		e.Now(), v.lease, k.account, k.repo, r.ID, v.from, v.to, a.lane(k))
	return err
}

// reserveWorker reserves the branch for the push that r is about to be told to make. With releases off it
// does nothing. note is for r's orchestrator.
func (e *Engine) reserveWorker(ctx context.Context, tx pgx.Tx, k queueRepo, r run, c runner.LandCheck) (note string, err error) {
	a, gate, err := e.ordinaryGate(ctx, tx, k)
	if err != nil {
		return "", err
	}
	if gate == ReleasesOff {
		// No reservation without releases. A branch that was pushed to be merged has its place in the line all the same.
		if inLine, err := e.lineHolds(ctx, tx, k, gate); err != nil || !inLine {
			return "", err
		}
		if err := lockLandRepo(ctx, tx, k); err != nil {
			return "", err
		}
		wait, _, err := e.ordinaryTurn(ctx, tx, k, a, r.ID)
		if err == nil && wait != "" {
			err = waitTurn(wait)
		}
		return "", err
	}
	lane := a.lane(k)
	if err := lockLandLane(ctx, tx, k, lane); err != nil {
		return "", err
	}
	// Off frees every reservation with this lock held. One made after that would hold the branch for good.
	if a, gate, err = e.ordinaryGate(ctx, tx, k); err != nil || gate == ReleasesOff {
		return "", err
	}
	lane = a.lane(k)
	if a.container {
		if held, err := e.ownReservation(ctx, tx, k, r, c); err != nil || held != "" {
			return held, err
		}
	}
	over, err := e.sharedWaitOver(ctx, tx, a, r)
	if err != nil {
		return "", err
	}
	if !c.Tested || !commitRe.MatchString(c.Head) || c.Head == c.Base || c.Branch != a.branchName() {
		return "", conflict("The protected branch or base changed. Do not push.")
	}
	// Before every way on without a reservation, whether or not the release host answers.
	if held, err := e.ordinaryHeld(ctx, tx, k, lane, false); err != nil {
		return "", err
	} else if held {
		return "", waitTurn("The land lease or deployment lane is occupied: a push, a deploy or its watch goes on.")
	}
	var ahead string
	if gate == ReleasesLand {
		wait, before, err := e.ordinaryTurn(ctx, tx, k, a, r.ID)
		if err != nil {
			return "", err
		}
		if wait != "" {
			return "", waitTurn(wait)
		}
		ahead = before
	}
	if a.container {
		busy, err := e.ordinaryBusy(ctx, tx, k, lane)
		if err != nil {
			return "", err
		}
		if busy {
			return e.laneTaken(ctx, tx, r, c, over)
		}
		now := e.Now()
		_, err = tx.Exec(ctx, `INSERT INTO repo_land_leases(account_id,repo,worker_run_id,worker_base,worker_head,release_lane,acquired_at,expires_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, k.account, k.repo, r.ID, c.Base, c.Head, lane, now, now.Add(landTTL))
		if err != nil {
			return "", err
		}
		return "", e.event(ctx, tx, r, "land_reserved", ptr(r.Step), nil, "Reserved the branch for its push. Range "+c.Base+".."+c.Head+"."+ahead)
	}
	if err := e.freshTrain(ctx, tx, trainSubject{k: k, member: r.ID}); err != nil {
		if over {
			return e.landUnshared(ctx, tx, r, c.Base, c.Head, "The merge queue's release host does not answer.")
		}
		return "", waitShared("Waiting for a fresh protected branch observation. Do not push. Run this again in a minute.")
	}
	v := evidence(ctx)
	base, silent := v.current()
	busy, err := e.ordinaryBusy(ctx, tx, k, a.host.Rules.Lane)
	if err != nil {
		return "", err
	}
	if silent != nil {
		if over {
			return e.landUnshared(ctx, tx, r, c.Base, c.Head, "The merge queue's release host does not answer.")
		}
		return "", waitShared("The merge queue's release host does not answer. Do not push. Run this again in a minute.")
	}
	if busy {
		// Keep the existing reservation until this transaction commits.
		// On an unchanged base only repeat the same instruction.
		var id, from, head string
		err := tx.QueryRow(ctx, `SELECT id::text,worker_base,worker_head FROM repo_land_leases
 WHERE account_id=$1 AND repo=$2 AND worker_run_id=$3 AND release_lane=$4 AND released_at IS NULL FOR UPDATE`,
			k.account, k.repo, r.ID, a.host.Rules.Lane).Scan(&id, &from, &head)
		if errors.Is(err, pgx.ErrNoRows) {
			return e.laneTaken(ctx, tx, r, c, over)
		}
		if err != nil {
			return "", err
		}
		history := v.answers["history"]
		repeat := from == c.Base && head == c.Head && history.Head == c.Base && history.Result == "pass"
		if v.lease != id || v.from != from || v.to != head || v.branch != c.Branch || (!repeat && !v.diverged(c.Base)) {
			return "", conflict("Cannot rule out the earlier push. Check the protected branch before retrying.")
		}
		if _, err := tx.Exec(ctx, "UPDATE repo_land_leases SET released_at=$2 WHERE id=$1", id, e.Now()); err != nil {
			return "", err
		}
		if held, err := e.ordinaryBusy(ctx, tx, k, a.host.Rules.Lane); err != nil {
			return "", err
		} else if held {
			return "", conflict("The deployment lane is occupied. Do not push.")
		}
	}
	if base != c.Base {
		return "", conflict("The protected branch or base changed. Do not push.")
	}
	now := e.Now()
	_, err = tx.Exec(ctx, `INSERT INTO repo_land_leases(account_id,repo,worker_run_id,worker_base,worker_head,release_lane,acquired_at,expires_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, k.account, k.repo, r.ID, c.Base, c.Head, a.host.Rules.Lane, now, now.Add(landTTL))
	if err != nil {
		return "", err
	}
	return "", e.event(ctx, tx, r, "land_reserved", ptr(r.Step), nil, "Reserved the branch for its push. Range "+c.Base+".."+c.Head+"."+ahead)
}

// ownReservation answers r when it asks again while it holds the branch itself: "" when it does not. The same push on
// the same base is told again, on the reservation it has, which gets no longer. Any other is refused: a push that r was
// told to make before may be on its way, and r's word does not show that it is not.
func (e *Engine) ownReservation(ctx context.Context, tx pgx.Tx, k queueRepo, r run, c runner.LandCheck) (string, error) {
	var base, head string
	var until time.Time
	err := tx.QueryRow(ctx, `SELECT worker_base, worker_head, expires_at FROM repo_land_leases WHERE account_id=$1 AND repo=$2 AND worker_run_id=$3
 AND released_at IS NULL AND expires_at>$4 FOR UPDATE`, k.account, k.repo, r.ID, e.Now()).Scan(&base, &head, &until)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case c.Base == head:
		return "", conflict("The push of this run's reservation is on the branch: %s is its newest commit. Do not push again. Report it: intelligence workflow landed --run %s --range %s..%s", shortSha(head), r.ID, base, head)
	case c.Tested && c.Base == base && c.Head == head:
		return fmt.Sprintf("This run holds the branch already, until %s, for this very push: %s..%s.\n\n", until.UTC().Format(time.RFC3339), base, head), nil
	}
	return "", conflict("This run holds the branch itself, for the push of %s..%s, and now asks for %s..%s. That earlier push may still be on its way, so the reservation stays. Do not push. "+
		"Check whether the branch has %s: git fetch origin, then git merge-base --is-ancestor %s origin/<branch>. If it has, report it: intelligence workflow landed --run %s --range %s..%s. "+
		"If it does not, run intelligence workflow land --run %s again once the reservation ends at %s.",
		base, head, c.Base, c.Head, shortSha(head), head, r.ID, base, head, r.ID, until.UTC().Format(time.RFC3339))
}

// laneTaken answers r while another worktree's reservation has the lane, the one holder that is left once
// reserveWorker refused r for whatever goes on. That worktree may never come back to report its push, so
// r waits for it only so long.
func (e *Engine) laneTaken(ctx context.Context, tx pgx.Tx, r run, c runner.LandCheck, over bool) (string, error) {
	if !over {
		return "", waitShared("The land lease or deployment lane is occupied. Do not push. Run this again in a minute.")
	}
	return e.landUnshared(ctx, tx, r, c.Base, c.Head, "Another worktree reserved the branch and did not report its push.")
}

func (e *Engine) finishWorker(ctx context.Context, tx pgx.Tx, r run, l LandReport) error {
	k, err := e.workerRepo(ctx, tx, r)
	if err != nil {
		return err
	}
	a, gate, err := e.ordinaryGate(ctx, tx, k)
	if err != nil {
		return err
	}
	if gate == ReleasesOff {
		_, err := tx.Exec(ctx, "UPDATE repo_land_leases SET released_at=$2 WHERE worker_run_id=$1 AND released_at IS NULL", r.ID, e.Now())
		return err
	}
	// Owner recovery holds the lane while recording member events.
	// Never wait on that lane while holding a member's run lock.
	// A reservation that is held is always settled below, whatever the run was told before it.
	// A run whose change the queue found on the branch may still report the push it was told to make before.
	var open, held, unshared, same bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_requests
 WHERE run_id=$1 AND handover IS NOT NULL AND status IN ('waiting','landing')),
 EXISTS(SELECT 1 FROM repo_land_leases WHERE worker_run_id=$1 AND released_at IS NULL),
 d.kind IS NOT DISTINCT FROM 'land_unshared', coalesce(strpos(d.text,$2)>0,false) OR `+foundOnBranch+` AND `+toldRange+`
 FROM (SELECT 1) one LEFT JOIN LATERAL (SELECT u.kind,u.text FROM workflow_run_events u WHERE u.run_id=$1 AND u.kind IN ('land_check','land_reserved','land_unshared')
 AND u.id>coalesce((SELECT max(p.id) FROM workflow_run_events p WHERE p.run_id=$1 AND p.kind='landed'),0) ORDER BY u.id DESC LIMIT 1) d ON true`,
		r.ID, l.Base+".."+l.Landed).Scan(&open, &held, &unshared, &same); err != nil {
		return err
	}
	if open {
		return conflict("A run with an open train request cannot report a worker landing.")
	}
	if !held && same {
		return nil // it was told to push this range, without a reservation or with one that ended since
	}
	if !held && unshared {
		return conflict("This is not the push that the run was told to make. Run intelligence workflow land --run %s again.", r.ID)
	}
	if err := lockLandLane(ctx, tx, k, a.lane(k)); err != nil {
		return err
	}
	if other, err := otherWorkerRange(ctx, tx, r, l.Base, l.Landed); err != nil {
		return err
	} else if other {
		return conflict("No matching worktree push reservation.")
	}
	if !a.container {
		fresh := e.freshTrain(ctx, tx, trainSubject{k: k, member: r.ID})
		head, silent := evidence(ctx).current()
		if fresh != nil || silent != nil {
			over, err := e.sharedWaitOver(ctx, tx, a, r)
			if err != nil {
				return err
			}
			if !over {
				return waitShared("Waiting for fresh delivery evidence. Report it again in a minute.")
			}
			_, err = e.landUnshared(ctx, tx, r, l.Base, l.Landed, "The merge queue's release host does not answer, so nothing confirms this push.")
			return err
		}
		if head != l.Landed {
			return conflict("Cannot confirm the reported branch tip. The reservation stays held.")
		}
	}
	tag, err := tx.Exec(ctx, `UPDATE repo_land_leases SET released_at=$6 WHERE account_id=$1 AND repo=$2 AND worker_run_id=$3
 AND worker_base=$4 AND worker_head=$5 AND released_at IS NULL`, k.account, k.repo, r.ID, l.Base, l.Landed, e.Now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return conflict("No matching worktree push reservation.")
	}
	return nil
}

// resolveLandLease is an explicit recovery through the existing owner
// settings action. The owner must first stop the queue and drain senders.
// A resolution releases only the named lease, never declares a push green,
// grants a permission, restarts the queue or authorizes a new dispatch.
// The owner's word on the senders is needed and never enough: the tip, and for
// a stopped release its push and the branch's history, are read again here.
func (e *Engine) resolveLandLease(ctx context.Context, actor QueueActor, c QueueSettingsChange) error {
	if actor.BotID != "" || actor.Username == "" || actor.SessionID == "" {
		return forbidden("Only the queue owner may resolve a land lease, signed in in a browser.")
	}
	k := queueRepo{actor.Account, c.Repo}
	a, ok, err := e.authority(ctx, e.p, k)
	if err != nil {
		return err
	}
	if !ok || a.lane(k) == "" {
		return ErrNotFound
	}
	why, err := queueWhy(c.Resolution)
	if err != nil {
		return err
	}
	if !c.SendersDrained || !uuidRe.MatchString(c.ResolveLease) || !commitRe.MatchString(c.ObservedTip) || why == "" ||
		c.Mode != nil || c.StopBotSlugs != nil || c.ReorderBotSlugs != nil || c.BotIDs != nil || c.UnwalledHostAllowlist != nil {
		return bad("Resolve a single lease with its observed tip, confirmation that all senders stopped and a reason.")
	}
	if err := leaseOver(ctx, e.p, k, c.ResolveLease); err != nil {
		return err
	}
	if a.container {
		return e.clearHeldLand(ctx, actor, k, a, c, why) // land_settle.go: no release host reads the branch
	}
	sub := trainSubject{k: k, resolving: c.ResolveLease}
	a, found, err := e.onlineHost(ctx, e.p, k, a)
	if err != nil {
		return err
	}
	if !found {
		return conflict("No release host is online to read the branch. Nothing was changed.")
	}
	if err := e.releaseHostCanClear(ctx, e.p, k, c.ResolveLease, a.host.Rules.Branch); err != nil {
		return err
	}
	sampled, err := e.sampleTrain(ctx, sub, a)
	if err != nil {
		return err
	}
	if head, err := evidence(sampled).current(); err == nil && head != c.ObservedTip {
		return conflict("The branch moved to %s since you looked at it. Nothing was changed. Reload the page.", shortSha(head))
	}
	text := fmt.Sprintf("Owner confirmed senders stopped for lease %s at %s. %s", c.ResolveLease, c.ObservedTip, why)
	if saw := evidence(sampled).saw(c.ObservedTip); saw != "" {
		text += " (" + saw + ")"
	}
	return e.clearLease(ctx, k, actor, text, withoutWhy(text, why), func(tx pgx.Tx, s queueSettings) error {
		ctx := sampled
		// The queue's lock is held, so of two presses at once the second sees what the first did.
		if err := leaseOver(ctx, tx, k, c.ResolveLease); err != nil {
			return err
		}
		if !s.stopped {
			return conflict("Stop the queue before resolving a land lease.")
		}
		if err := lockLandLane(ctx, tx, k, a.host.Rules.Lane); err != nil {
			return err
		}
		now := e.Now()
		var train, worker, runID string
		var expired bool
		// A container lease acquired before binding has no lane. Only
		// consider it after expiry, with the same terminal evidence below.
		err := tx.QueryRow(ctx, `SELECT coalesce(train_id::text,''),coalesce(worker_run_id::text,''),coalesce(run_id::text,''),expires_at<=$5
 FROM repo_land_leases l WHERE account_id=$1 AND repo=$2 AND id=$3 AND (released_at IS NULL OR `+trainUnsettled+`)
 AND (release_lane=$4 OR (run_id IS NOT NULL AND coalesce(release_lane,'')='' AND expires_at<=$5)) FOR UPDATE`,
			k.account, k.repo, c.ResolveLease, a.host.Rules.Lane, now).Scan(&train, &worker, &runID, &expired)
		if errors.Is(err, pgx.ErrNoRows) {
			return conflict("That lease is no longer held here.")
		}
		if err != nil {
			return err
		}
		switch {
		case train != "":
			rows, err := tx.Query(ctx, "SELECT "+releaseColumns+` FROM repo_merge_trains
 WHERE id=$1 AND account_id=$2 AND repo=$3 AND release_lease=$4 AND state='releasing'
 AND (release_phase='stopped' OR (release_phase='uncertain' AND release_until<=$5 AND tip_sha<>$6))
 FOR UPDATE NOWAIT`, train, k.account, k.repo, c.ResolveLease, now, c.ObservedTip)
			var t releaseTrain
			if err == nil {
				t, err = pgx.CollectExactlyOneRow(rows, readRelease)
			}
			// NOWAIT can fail either on Query or while consuming rows.
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg != nil && pg.Code == "55P03" {
				return conflict("The train is in flight. Retry after observation.")
			}
			if errors.Is(err, pgx.ErrNoRows) {
				return conflict("This train still requires observation or is in flight.")
			}
			if err != nil {
				return err
			}
			end, reason := "blocked", text
			if t.Phase == "stopped" {
				if end, reason, err = e.clearStopped(ctx, tx, t, actor, c.ObservedTip, why, now); err != nil {
					return err
				}
			}
			if err := t.finishDelivery(ctx, tx, false, text, now); err != nil {
				return err
			}
			if err := t.step(ctx, tx, end, reason, now); err != nil {
				return err
			}
		case worker != "":
			if !expired {
				return conflict("The worktree reservation is still active.")
			}
		case runID != "":
			var terminal bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_requests q JOIN commands c ON c.id=q.command_id
 WHERE q.lease_id=$1 AND q.run_id=$2 AND q.status='uncertain' AND c.status IN ('failed','expired','succeeded')
 AND c.finished_at IS NOT NULL FOR UPDATE OF q,c)`, c.ResolveLease, runID).Scan(&terminal); err != nil {
				return err
			}
			if !terminal {
				return conflict("The single-run land is still active or has no terminal evidence.")
			}
			if err := e.releaseHostCanClear(ctx, tx, k, c.ResolveLease, a.host.Rules.Branch); err != nil {
				return err
			}
		default:
			return conflict("Missing land owner.")
		}
		if err := e.freshTrain(ctx, tx, sub); err != nil {
			return conflict("What was read is not fresh any more. Nothing was changed. Try again.")
		}
		if head, err := evidence(ctx).current(); err != nil || head != c.ObservedTip {
			return conflict("The branch could not be read. Nothing was changed. Try again in a minute.")
		}
		_, err = tx.Exec(ctx, "UPDATE repo_land_leases SET released_at=coalesce(released_at,$2) WHERE id=$1", c.ResolveLease, now)
		return err
	})
}
