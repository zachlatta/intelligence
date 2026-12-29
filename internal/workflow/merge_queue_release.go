package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// maxTrainRetries bounds the release steps that reach no verdict on a handed-over change, over all the
// trains it is in: a triage that cannot tell which change fails, or an assembly or a check that runs out
// of time. At the cap the queue stops, with why, for a person to look.
const maxTrainRetries = 3

// maxTrainCheckAttempts bounds multi-fault ejection rounds on a single train so multiple bad
// commits in a batch can be ejected without halting the lane, while still capping runaway retries.
const maxTrainCheckAttempts = 6

// The row, including the exact work and receipts, survives server restarts.
// The lease UUID is the dispatch epoch. Only the transaction that changes
// reserved to pushing gets to attempt a push. Recovery only observes the ref.
type releaseTrain struct {
	ID, Phase, Lease string
	Command, Epoch   string
	Inputs           string
	Until            *time.Time
	Attempt          int
	Build            runner.TrainBuild
	Proof            runner.TrainProof
	Watch, Last      *time.Time
	Samples          map[string]trainSample
	assembly         []runner.PlanItem // only while consuming a signed assembly result
}

const releaseColumns = `id::text,release_phase,coalesce(release_lease::text,''),release_attempt,coalesce(release_build,'{}'),coalesce(release_proof,'{}'),watch_since,watch_last,coalesce(release_samples,'{}'),coalesce(command_id::text,''),coalesce(release_epoch::text,''),inputs,release_until`

func readRelease(row pgx.CollectableRow) (releaseTrain, error) {
	var t releaseTrain
	err := row.Scan(&t.ID, &t.Phase, &t.Lease, &t.Attempt, &t.Build, &t.Proof, &t.Watch, &t.Last, &t.Samples, &t.Command, &t.Epoch, &t.Inputs, &t.Until)
	return t, err
}

func (t releaseTrain) step(ctx context.Context, tx pgx.Tx, phase, why string, now time.Time) error {
	end := "releasing"
	switch phase {
	case "closed":
		end = "superseded"
	case "blocked", "restarted":
		end = "failed"
	}
	_, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_phase=$2,why=$3,state=$4,ended_at=CASE WHEN $4='releasing' THEN NULL ELSE $5::timestamptz END WHERE id=$1`, t.ID, phase, why, end, now)
	return err
}

func (t releaseTrain) note(ctx context.Context, tx pgx.Tx, kind string, ok bool, detail string, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO repo_merge_train_steps(train_id,account_id,kind,ok,detail,at) SELECT id,account_id,$2,$3,$4,$5 FROM repo_merge_trains WHERE id=$1`, t.ID, kind, ok, detail, now)
	return err
}

func (t releaseTrain) release(ctx context.Context, tx pgx.Tx, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE repo_land_leases SET released_at=$2 WHERE train_id=$1 AND released_at IS NULL`, t.ID, now)
	return err
}

func (t releaseTrain) abort(ctx context.Context, tx pgx.Tx, why string, again bool, now time.Time) error {
	if err := t.release(ctx, tx, now); err != nil {
		return err
	}
	if again {
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET train_id=NULL,lease_id=NULL,started_at=NULL,detail=$2 WHERE train_id=$1 AND status='landing'`, t.ID, why); err != nil {
			return err
		}
		return t.step(ctx, tx, "restarted", why, now)
	}
	if !slices.Contains([]string{"pushing", "uncertain", "deploying", "watching", "stopped"}, t.Phase) {
		// Nothing was sent, so its changes are not told that they may be on the branch.
		if _, err := tx.Exec(ctx, "UPDATE repo_land_requests SET lease_id=NULL WHERE train_id=$1 AND status='landing'", t.ID); err != nil {
			return err
		}
	}
	if err := cancelTrainRequests(ctx, tx, now, why, "train_id=$3", t.ID); err != nil {
		return err
	}
	return t.step(ctx, tx, "blocked", why, now)
}

// Commit observations independently, even if later preparation fails.
func (e *Engine) pollTrains(ctx context.Context, k queueRepo, a trainAuthority) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if _, err := readQueueSettings(ctx, tx, k); errors.Is(err, ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND state='releasing'
 AND id=$3 AND release_phase IN ('reserved','pushing','uncertain','deploying','watching') FOR UPDATE SKIP LOCKED`, k.account, k.repo, evidence(ctx).id)
		if err != nil {
			return err
		}
		active, err := pgx.CollectRows(rows, readRelease)
		if err != nil {
			return err
		}
		for _, t := range active {
			if err := e.freshTrain(ctx, tx, trainSubject{k: k, id: t.ID}); err != nil {
				return err
			}
			if a.signer != nil && (t.Phase == "pushing" || t.Phase == "uncertain") {
				if done, err := e.consumeSend(ctx, tx, a, t); done || err != nil {
					return err
				}
			}
			switch t.Phase {
			case "reserved":
				var expired bool
				if err := tx.QueryRow(ctx, "SELECT coalesce(release_until<=$2,true) FROM repo_merge_trains WHERE id=$1", t.ID, e.Now()).Scan(&expired); err != nil {
					return err
				}
				if expired {
					return t.abort(ctx, tx, "dispatch reservation expired before sending", true, e.Now())
				}
			case "pushing", "uncertain", "deploying", "watching":
				if err := e.observeTrain(ctx, tx, k, a, t); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// ReconcileLand calls this once per authorized repository. The worker lock
// excludes duplicate preparation, but never holds the settings row or the
// land lease across a suite. A predecessor's watch may overlap preparation.
func (e *Engine) advanceTrains(ctx context.Context, k queueRepo, a trainAuthority) error {
	var send string
	var job trainCheck
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, fmt.Sprintf("prepare:%d:%s", k.account, k.repo)).Scan(&ok); err != nil || !ok {
			return err
		}
		settings, err := readQueueSettings(ctx, tx, k)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, gate, err := e.releases(ctx, tx, k); err != nil {
			return err
		} else if gate != ReleasesLand {
			return e.dropReleases(ctx, tx, k, whyQuiet(settings))
		}
		rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND state='releasing' AND release_phase IN ('assembling','testing','checking','triage','ready','stopped') ORDER BY created_at,id FOR UPDATE`, k.account, k.repo)
		if err != nil {
			return err
		}
		active, err := pgx.CollectRows(rows, readRelease)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(active, func(t releaseTrain) bool { return t.Phase == "stopped" }) {
			return nil
		}
		if len(active) != 0 {
			t := active[0]
			if err := e.freshTrain(ctx, tx, trainSubject{k: k, id: t.ID}); err != nil {
				return err
			}
			if err := e.prepareTrain(ctx, tx, k, a, t, &send, &job); err != nil {
				return err
			}
			if a.signer != nil && job.epoch != "" {
				return e.enqueueTrain(ctx, tx, a, job)
			}
			return nil
		}
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_requests WHERE account_id=$1 AND repo=$2 AND status='landing' AND handover IS NOT NULL AND train_id IS NULL)`, k.account, k.repo).Scan(&waiting); err != nil || !waiting {
			return err
		}
		if e.TrainCoalesce != nil {
			if wait, _, err := e.shouldCoalesceWaitingHandovers(ctx, tx, k, *e.TrainCoalesce); err != nil || wait {
				return err
			}
		}
		a, found, err := e.onlineHost(ctx, tx, k, a)
		if err != nil || !found {
			return err
		}
		if ok, err := e.startRelease(ctx, tx, k, a); err != nil || !ok {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO repo_merge_trains(account_id,repo,mode,state,host,release_phase,release_lane,created_at)
 VALUES($1,$2,'land','releasing',$3,'assembling',$4,$5)`, k.account, k.repo, a.host.Name, a.host.Rules.Lane, e.Now())
		return err
	})
	if errors.Is(err, errBranchUnread) {
		// That transaction is rolled back, so none is open while the broker reads the branch.
		return e.advanceTrains(e.lookAtBranch(ctx, k, a), k, a)
	}
	if err != nil {
		return err
	}
	if a.signer == nil && job.epoch != "" && a.workers != nil {
		a.sampling.spawn(a.workers, func() { e.runTrainJob(a, k, job) })
	}
	if send != "" {
		return e.dispatchTrain(ctx, k, a, send)
	}
	return nil
}

// A retired claim retains the failed command until the next dispatch.
// Retries share the first command's deadline, including across restarts.
func (t releaseTrain) retrying() bool {
	return t.Command != "" && t.Epoch == "" && t.Until != nil
}

func (e *Engine) prepareTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain, send *string, job *trainCheck) error {
	now := e.Now()
	if a.signer != nil && t.waitsForLine(now) {
		return nil
	}
	if a.signer != nil && t.retrying() {
		if t.Until == nil || !now.Before(*t.Until) {
			return e.timeUp(ctx, tx, k, a, t)
		}
		var ready bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commands WHERE id=$1
 AND finished_at <= $2)`, t.Command, now.Add(-15*time.Second)).Scan(&ready); err != nil || !ready {
			return err
		}
	}
	if t.Phase == "checking" {
		var expired bool
		if err := tx.QueryRow(ctx, "SELECT release_until IS NULL OR release_until<=$2 FROM repo_merge_trains WHERE id=$1", t.ID, now).Scan(&expired); err != nil {
			return err
		}
		if expired {
			return e.timeUp(ctx, tx, k, a, t)
		}
		if a.signer != nil {
			return e.consumeCheck(ctx, tx, k, a, t)
		}
		return nil
	}
	if a.workers == nil || a.lifetime == nil || a.lifetime.Err() != nil {
		return t.step(ctx, tx, t.Phase, "waiting for a release worker", now)
	}
	online, err := e.trainOnline(ctx, tx, k, a)
	if err != nil {
		return err
	}
	if !online {
		return t.step(ctx, tx, t.Phase, "waiting for a capable permanent host", now)
	}
	if t.Phase == "assembling" {
		return e.assembleTrain(ctx, tx, k, a, t, job)
	}
	b := t.Build
	head, err := evidence(ctx).current()
	if err != nil {
		return t.step(ctx, tx, t.Phase, "branch protection or host unavailable", now)
	}
	if head != b.Train.Base {
		return t.abort(ctx, tx, "base moved, assemble and test again", true, now)
	}
	switch t.Phase {
	case "testing":
		if items, err := e.recheckTrain(ctx, tx, k, a, t); err != nil || len(items) == 0 {
			return err
		}
		if !a.passed(ctx, b.Train.Tip, "setup") {
			return t.step(ctx, tx, t.Phase, "waiting for setup", now)
		}
		return e.claimTrainJob(ctx, tx, t, job)
	case "triage":
		// It runs each change's code again, so each must still be approved, as before the tests.
		if items, err := e.recheckTrain(ctx, tx, k, a, t); err != nil || len(items) == 0 {
			return err
		}
		return e.claimTrainJob(ctx, tx, t, job)
	case "ready":
		return e.armTrain(ctx, tx, k, a, t, send)
	}
	return errors.New("unknown release phase")
}

func (e *Engine) assembleTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain, job *trainCheck) error {
	items, err := e.recheckTrain(ctx, tx, k, a, t)
	if err != nil || len(items) == 0 {
		return err
	}
	fits, err := a.fitting(items)
	if err != nil {
		return err
	}
	if fits == 0 {
		// Refuse it alone: the changes behind it go on at the next pass.
		return cancelTrainRequests(ctx, tx, e.Now(), "Its signed file list is too long for a release. Land the ordinary way.",
			"account_id=$3 AND repo=$4 AND run_id=$5 AND handover IS NOT NULL", k.account, k.repo, items[0].RunID)
	}
	if a.signer != nil {
		if why, err := branchLooked(ctx, t.ID); err != nil {
			return err
		} else if why != "" {
			return t.step(ctx, tx, t.Phase, why, e.Now())
		}
	}
	for _, it := range items[fits:] {
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET train_id=NULL,detail='This release is full. Waiting for the next release.'
 WHERE account_id=$1 AND repo=$2 AND run_id=$3 AND status='landing' AND handover IS NOT NULL`, k.account, k.repo, it.RunID); err != nil {
			return err
		}
	}
	items = items[:fits]
	job.items = items
	requests, _, err := trainInputs(ctx, tx, k, t, items)
	if err != nil {
		return err
	}
	job.requests = requests
	return e.claimTrainJob(ctx, tx, t, job)
}

// fitting is how many of items, from the first, one assembly command to the host has room for.
func (a trainAuthority) fitting(items []runner.PlanItem) (int, error) {
	const id = "00000000-0000-0000-0000-000000000000"
	arg := hostclient.TrainArgs{Protocol: 1, Op: "assemble", Attempt: 1, TrainID: id, Epoch: id, InputDigest: strings.Repeat("0", 64)}
	if a.signer != nil {
		arg.Target = a.signer.Target
	}
	raw, err := json.Marshal(arg)
	if err != nil {
		return 0, err
	}
	size := len(raw) + len(`,"items":[]`)
	for i, it := range items {
		raw, err := json.Marshal(it)
		if err != nil {
			return 0, err
		}
		if i > 0 {
			size++ // the comma
		}
		if size += len(raw); size > hostclient.MaxTrainArgsBytes {
			return i, nil
		}
	}
	return len(items), nil
}

func (e *Engine) saveAssembly(ctx context.Context, tx pgx.Tx, k queueRepo, t releaseTrain, b runner.TrainBuild, requests map[string]int64) error {
	for _, out := range b.Out {
		if out.State == runner.PlanLater {
			continue
		}
		status := "failed"
		if out.State == runner.PlanConflict {
			status = "conflict"
		}
		if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests SET status=$2,detail=$3,finished_at=$4,train_id=$5
 WHERE run_id=$1 AND status='landing' AND handover IS NOT NULL AND id=$6 AND train_id IS NOT DISTINCT FROM $7`,
			out.RunID, status, out.State+" "+out.Why, e.Now(), t.ID, requests[out.RunID], t.prior()); err != nil {
			return err
		}
	}
	if len(b.Train.Items) == 0 {
		return t.abort(ctx, tx, "no eligible changes", false, e.Now())
	}
	if _, err := tx.Exec(ctx, "DELETE FROM repo_merge_train_items WHERE train_id=$1", t.ID); err != nil {
		return err
	}
	for i, it := range b.Train.Items {
		tag, err := tx.Exec(ctx, `UPDATE repo_land_requests SET train_id=$1,detail='assembled for checks' WHERE run_id=$2 AND sha=$3 AND status='landing' AND handover IS NOT NULL AND id=$4 AND train_id IS NOT DISTINCT FROM $5`, t.ID, it.RunID, it.Sha, requests[it.RunID], t.prior())
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errNoObservation
		}
		if _, err := tx.Exec(ctx, `INSERT INTO repo_merge_train_items(train_id,account_id,run_id,place,sha,base_sha,tip_sha,commits,needs_second_review,review_why,migrations)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, t.ID, k.account, it.RunID, i+1, it.Sha, it.Base, it.Tip, it.Commits, it.SecondReview, it.ReviewWhy, append([]runner.MigrationMove{}, it.Migrations...)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET base_sha=$2,tip_sha=$3,release_build=$4,solo_why=$5 WHERE id=$1`, t.ID, b.Train.Base, b.Train.Tip, b, b.Train.SoloWhy); err != nil {
		return err
	}
	return t.step(ctx, tx, "testing", "assembled; full checks required", e.Now())
}

func (e *Engine) armTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain, send *string) error {
	b, now := t.Build, e.Now()
	if !t.Proof.Green(b) {
		return t.abort(ctx, tx, "missing full passing receipt", true, now)
	}
	// A review may never arrive for a change that has left the queue.
	// Check the members before any wait and again with the lease below.
	if items, err := e.recheckTrain(ctx, tx, k, a, t); err != nil || len(items) == 0 {
		return err
	}
	for _, it := range b.Train.Items {
		if !it.SecondReview {
			continue
		}
		v := evidence(ctx).answers[b.Train.Tip+":review:"+it.RunID]
		sha, status := v.Head, v.Result
		if sha == b.Train.Tip && status == "fail" {
			why := "Second review found a problem."
			if it.ReviewWhy != "" {
				why += " " + it.ReviewWhy
			}
			if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests SET status='review_needed',detail=$3,finished_at=$4
 WHERE train_id=$1 AND run_id=$2 AND status='landing'`, t.ID, it.RunID, why, now); err != nil {
				return err
			}
			return t.abort(ctx, tx, "second review found a problem", true, now)
		}
		if sha != b.Train.Tip || status != "pass" {
			return t.step(ctx, tx, t.Phase, "waiting for second review", now)
		}
	}
	if !a.passed(ctx, b.Train.Tip, "setup") {
		return t.step(ctx, tx, t.Phase, "waiting for setup", now)
	}
	held, err := e.landBusy(ctx, tx, k, b.Rules.Lane)
	if err != nil {
		return err
	}
	if held {
		return t.step(ctx, tx, "ready", "waiting for land lease or deployment watch", now)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO repo_land_leases(account_id,repo,train_id,acquired_at,expires_at,release_lane) VALUES($1,$2,$3,$4,$5,$6) RETURNING id::text`, k.account, k.repo, t.ID, now, now.Add(landTTL), b.Rules.Lane).Scan(&t.Lease); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE repo_land_requests SET lease_id=$2,started_at=$3 WHERE train_id=$1 AND status='landing'", t.ID, t.Lease, now); err != nil {
		return err
	}
	if items, err := e.recheckTrain(ctx, tx, k, a, t); err != nil || len(items) == 0 {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET release_lease=$2,release_until=$3 WHERE id=$1", t.ID, t.Lease, now.Add(time.Minute)); err != nil {
		return err
	}
	if err := t.step(ctx, tx, "reserved", "dispatch reserved, final recheck pending", now); err != nil {
		return err
	}
	if !evidence(ctx).fresh(e.Now()) {
		return errNoObservation
	}
	if a.signer != nil {
		t.Phase = "reserved"
		job := trainCheck{train: t}
		if err := tx.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&job.epoch); err != nil {
			return err
		}
		return e.enqueueTrain(ctx, tx, a, job)
	}
	*send = t.ID
	return nil
}

// Commit the final authorization before sending. A stop can commit while
// Git is in flight. No second caller can cross this boundary for the lease.
func (e *Engine) beginTrainPush(ctx context.Context, k queueRepo, a trainAuthority, id string) (releaseTrain, error) {
	return e.authorizeTrain(ctx, k, a, id, "", nil)
}

func (e *Engine) authorizeTrain(ctx context.Context, k queueRepo, a trainAuthority, id, command string, claim *hostclient.TrainClaim) (releaseTrain, error) {
	var send releaseTrain
	sub := trainSubject{k: k, id: id}
	ctx, err := e.sampleTrain(ctx, sub, a)
	if err != nil {
		return send, err
	}
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if _, err := readQueueSettings(ctx, tx, k); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND id=$3 AND release_phase='reserved' AND state='releasing' FOR UPDATE`, k.account, k.repo, id)
		if err != nil {
			return err
		}
		t, err := pgx.CollectExactlyOneRow(rows, readRelease)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := e.freshTrain(ctx, tx, sub); err != nil {
			return err
		}
		if a.signer != nil {
			if claim == nil || command != t.Command || claim.Lease != t.Lease || claim.Digest == "" {
				return ErrNotFound
			}
			c, args, err := e.boundCommand(ctx, tx, a, t)
			if err != nil || args.Op != "push" || args.Digest() != claim.Digest || c.Attempts != 1 ||
				c.Status != hostclient.CommandRunning && c.Status != hostclient.CommandSent || !c.ExpiresAt.After(e.Now()) {
				return ErrNotFound
			}
		}
		head, err := evidence(ctx).current()
		if err != nil {
			return err
		}
		if head != t.Build.Train.Base {
			return t.abort(ctx, tx, "base moved, assemble and test again", true, e.Now())
		}
		if items, err := e.recheckTrain(ctx, tx, k, a, t); err != nil || len(items) == 0 {
			return err
		}
		if stand, err := e.reviewsStand(ctx, tx, a, t); err != nil || !stand {
			return err
		}
		if !a.passed(ctx, t.Build.Train.Tip, "setup") {
			if v := evidence(ctx).answers[t.Build.Train.Tip+":setup"]; v.Result == "unknown" || v.Head != t.Build.Train.Tip {
				return errNoObservation
			}
			return t.abort(ctx, tx, "setup hold", true, e.Now())
		}
		// Keep the recovery boundary beyond the bounded send, including
		// when the reservation was claimed close to its original expiry.
		now := e.Now()
		if !evidence(ctx).fresh(now) || t.Until == nil || !now.Before(*t.Until) {
			return errNoObservation
		}
		tag, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_until=$2 WHERE id=$1 AND release_lease=$3
 AND release_phase='reserved' AND release_until>$4 AND release_epoch IS NOT DISTINCT FROM $5 AND command_id IS NOT DISTINCT FROM $6`,
			t.ID, now.Add(time.Minute), t.Lease, now, nullUUID(t.Epoch), nullUUID(t.Command))
		if err != nil || tag.RowsAffected() != 1 {
			return errNoObservation
		}
		if a.signer != nil {
			if err := e.auditRelease(ctx, tx, k, "merge_queue.push_grant", map[string]any{"host": a.host.Name, "train": t.ID, "command": t.Command,
				"base": t.Build.Train.Base, "tip": t.Build.Train.Tip}); err != nil {
				return err
			}
		}
		send = t
		return t.step(ctx, tx, "pushing", "send authorized, recovery must observe the remote", e.Now())
	})
	if err == nil {
		// A rules lookup must not use up the host's short push grant.
		e.afterCommit(ctx, func(ctx context.Context) { e.refreshQueueStatus(ctx, k) })
	}
	return send, err
}

func (e *Engine) dispatchTrain(ctx context.Context, k queueRepo, a trainAuthority, id string) error {
	if a.signer != nil {
		return ErrNotFound
	}
	send, cancelSend := context.WithTimeout(ctx, 45*time.Second)
	defer cancelSend()
	t, err := e.beginTrainPush(send, k, a, id)
	if err != nil || t.ID == "" {
		return err
	}
	result := a.host.Push(send, t.Build, t.Proof)
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return pgx.BeginFunc(record, e.p, func(tx pgx.Tx) error {
		// Another reconciler may have observed the tip already. Preserve the
		// sender's receipt without moving the phase backwards.
		if result == nil {
			return t.note(record, tx, "push", true, t.Build.Train.Tip, e.Now())
		}
		var owned bool
		if err := tx.QueryRow(record, `SELECT EXISTS(SELECT 1 FROM repo_merge_trains WHERE id=$1 AND release_lease=$2
 AND release_phase IN ('pushing','uncertain') AND state='releasing' FOR UPDATE)`, id, t.Lease).Scan(&owned); err != nil || !owned {
			return err
		}
		if errors.Is(result, runner.ErrTrainUnsent) {
			return t.abort(record, tx, "push not sent, rebuild and repeat all checks", true, e.Now())
		}
		return t.step(record, tx, "uncertain", "push result unknown, lease retained", e.Now())
	})
}

func stopRelease(ctx context.Context, tx pgx.Tx, k queueRepo, why string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET stopped=true,stopped_at=$3,stopped_by='land service',stopped_reason=$4 WHERE account_id=$1 AND repo=$2`, k.account, k.repo, now, why)
	return err
}

func (e *Engine) trainOnline(ctx context.Context, tx rowQuerier, k queueRepo, a trainAuthority) (bool, error) {
	_, eligible, err := e.trainAvailability(ctx, tx, k, a)
	return eligible, err
}

func (e *Engine) trainAvailability(ctx context.Context, tx rowQuerier, k queueRepo, a trainAuthority) (current, eligible bool, err error) {
	if a.signer != nil && !a.bound(k, e.Version) {
		return false, false, nil
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM host_status h JOIN host_keys i ON i.host=h.name AND i.account_id=$3 WHERE h.name=$1 AND client_version=$2 AND client_version<>'' AND available AND NOT ephemeral AND NOT intermittent AND NOT draining AND NOT archived)`, a.host.Name, e.Version, k.account).Scan(&current); err != nil || !current {
		return false, false, err
	}
	if e.ReleaseSetup.Signs == nil {
		return true, a.signer == nil, nil // only an in-process worker needs no stream
	}
	eligible, err = e.ReleaseSetup.Signs(ctx, tx, a.host.Name)
	return true, eligible, err
}

type trainCheck struct {
	train    releaseTrain
	epoch    string
	items    []runner.PlanItem
	requests map[string]int64
}

func (e *Engine) claimTrainJob(ctx context.Context, tx pgx.Tx, t releaseTrain, job *trainCheck) error {
	job.train = t
	return tx.QueryRow(ctx, `UPDATE repo_merge_trains SET release_phase='checking',release_epoch=gen_random_uuid(),release_until=$2,
 why=$3 WHERE id=$1 RETURNING release_epoch::text`, t.ID, e.Now().Add(landTTL+time.Minute), t.Phase+" on release worker").Scan(&job.epoch)
}

// Only a persisted claim can start work. No checkout, suite or triage
// command runs in a database transaction or on the watchdog's deadline.
func (e *Engine) runTrainJob(a trainAuthority, k queueRepo, job trainCheck) {
	budget := landTTL
	if a.budget > 0 {
		budget = a.budget
	}
	work, cancel := context.WithTimeout(a.lifetime, budget)
	defer cancel()
	t := job.train
	b := t.Build
	var p runner.TrainProof
	var id, why string
	var err error
	switch t.Phase {
	case "assembling":
		b, err = a.host.Assemble(work, job.items)
	case "triage":
		host := a.host
		host.Before = func(ctx context.Context) error {
			return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
				if _, err := e.queueEnabled(ctx, tx, k); err != nil {
					return err
				}
				var live bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_merge_trains WHERE id=$1 AND release_phase='checking' AND release_epoch=$2)`, t.ID, job.epoch).Scan(&live); err != nil {
					return err
				}
				if !live {
					return errNoObservation
				}
				return e.membersStand(ctx, tx, k, a, t.ID, outcomeRuns(b.Train.Items), false)
			})
		}
		id, why, err = host.Triage(work, b, t.Proof)
	case "testing":
		p, err = a.host.Test(work, b)
	default:
		return
	}
	ctx, finish := context.WithTimeout(context.WithoutCancel(work), 10*time.Second)
	defer finish()
	if saveErr := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if _, err := readQueueSettings(ctx, tx, k); err != nil {
			return err
		}
		now := e.Now()
		var valid bool
		if scan := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_merge_trains WHERE id=$1 AND release_phase='checking' AND release_epoch=$2 AND release_until>$3 FOR UPDATE)`, t.ID, job.epoch, now).Scan(&valid); scan != nil || !valid {
			return scan
		}
		if errors.Is(work.Err(), context.DeadlineExceeded) {
			return t.unjudged(ctx, tx, k, itemRuns(job.items), true, now)
		}
		if work.Err() != nil {
			return t.abort(ctx, tx, "worker canceled, repeat checks", true, now)
		}
		return e.finishTrainJob(ctx, tx, k, t, b, p, id, why, err, job.requests)
	}); saveErr != nil {
		log.Printf("recording release work: %v", saveErr)
	} else {
		e.refreshQueueStatus(ctx, k)
	}
}

func (e *Engine) finishTrainJob(ctx context.Context, tx pgx.Tx, k queueRepo, t releaseTrain, b runner.TrainBuild, p runner.TrainProof, id, why string, err error, requests map[string]int64) error {
	now := e.Now()
	if t.Phase == "assembling" {
		if err != nil {
			if runner.TrainTimedOut(err) {
				return t.unjudged(ctx, tx, k, slices.Collect(maps.Keys(requests)), false, now)
			}
			return t.step(ctx, tx, "assembling", "waiting for verified base and host: "+err.Error(), now)
		}
		return e.saveAssembly(ctx, tx, k, t, b, requests)
	}
	if t.Phase == "triage" {
		if errors.Is(err, runner.ErrTrainStep) {
			return t.step(ctx, tx, "triage", "a change may have left the release; looking again", now)
		}
		if err != nil {
			return t.unjudged(ctx, tx, k, nil, false, now)
		}
		if err := t.note(ctx, tx, "triage", false, why, now); err != nil {
			return err
		}
		if id != "" {
			if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests SET status='checks_failed',detail=$3,finished_at=$4
 WHERE train_id=$1 AND run_id=$2 AND status='landing'`, t.ID, id, why, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_attempt=release_attempt+1,release_proof=NULL WHERE id=$1`, t.ID); err != nil {
			return err
		}
		return t.step(ctx, tx, "assembling", why+"; rebuild and repeat every check", now)
	}
	if err != nil {
		if runner.TrainTimedOut(err) {
			return t.unjudged(ctx, tx, k, nil, false, now)
		}
		return t.abort(ctx, tx, "test host or checkout lost", true, now)
	}
	for _, o := range p.Outcomes {
		if err := t.note(ctx, tx, o.Name, o.Result == runner.GatePass, o.Run, e.Now()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET release_proof=$2 WHERE id=$1", t.ID, p); err != nil {
		return err
	}
	if !p.Green(b) {
		failed := p.Failed
		if n := len(p.Outcomes); n > 0 && p.Outcomes[n-1].Result == runner.GateTimeout {
			failed += " (it ran out of time)"
		}
		var ejected int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM repo_land_requests WHERE train_id=$1 AND status='checks_failed'`, t.ID).Scan(&ejected); err != nil {
			return err
		}
		maxAttempts := min(len(b.Train.Items)+ejected+1, maxTrainCheckAttempts)
		nonEjected := (t.Attempt - 1) - ejected
		if t.Attempt >= maxAttempts || nonEjected >= 1 {
			why := fmt.Sprintf("full check failed on attempt %d: %s", t.Attempt, failed)
			if t.Attempt == 2 {
				why = "second full check failed: " + failed
			}
			if err := stopRelease(ctx, tx, k, why, now); err != nil {
				return err
			}
			return t.abort(ctx, tx, why, false, now)
		}
		return t.step(ctx, tx, "triage", failed, now)
	}
	return t.step(ctx, tx, "ready", "complete check receipt recorded", now)
}

// unjudged records that t's step ended without a verdict: it ran out of time, or a triage could not tell
// which change fails. members are the runs of a first assembly, whose changes are in no train yet. again
// starts a new train instead of repeating the step.
func (t releaseTrain) unjudged(ctx context.Context, tx pgx.Tx, k queueRepo, members []string, again bool, now time.Time) error {
	kind, what := "time_limit", "the release's checks ran out of time"
	switch t.Phase {
	case "assembling":
		what = "putting the changes together and rebuilding their generated files ran out of time"
	case "triage":
		kind, what = "no_verdict", "triage could not tell which change fails "+t.Proof.Failed
	}
	if err := t.note(ctx, tx, kind, false, what, now); err != nil {
		return err
	}
	// The count stays with the changes: neither a new train nor another change in it starts it again.
	const mine = ` WHERE account_id=$1 AND repo=$2 AND status='landing' AND handover IS NOT NULL
 AND (train_id=$3 OR train_id IS NULL AND run_id=ANY($4::uuid[]))`
	args := []any{k.account, k.repo, t.ID, members}
	var n int
	if err := tx.QueryRow(ctx, `WITH tried AS (UPDATE repo_land_requests SET release_tries=release_tries+1`+mine+` RETURNING release_tries)
 SELECT coalesce(max(release_tries),0) FROM tried`, args...).Scan(&n); err != nil {
		return err
	}
	if n < maxTrainRetries {
		why := fmt.Sprintf("%s (%d of %d tries without a verdict); trying again", what, n, maxTrainRetries)
		if again {
			return t.abort(ctx, tx, why, true, now)
		}
		return t.step(ctx, tx, t.Phase, why, now)
	}
	why := fmt.Sprintf("%s; %d times now a release with these changes reached no verdict. The queue is stopped for a person to look; start it again once the cause is fixed", what, n)
	if err := stopRelease(ctx, tx, k, why, now); err != nil {
		return err
	}
	// A first assembly's changes are refused with the train, for the same reason.
	if _, err := tx.Exec(ctx, "UPDATE repo_land_requests SET train_id=$3"+mine, args...); err != nil {
		return err
	}
	return t.abort(ctx, tx, why, false, now)
}

// timeUp ends a train whose command's time is over. The host that had the command all that time, and is
// still here, used it up: that is a try without a verdict. A host that was away, or never got the
// command, says nothing about the changes: they start again, and nothing is counted.
func (e *Engine) timeUp(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) error {
	const lost = "test host lost, repeat checks"
	if a.signer == nil {
		return t.abort(ctx, tx, lost, true, e.Now()) // the local worker records its own time limit
	}
	online, err := e.trainOnline(ctx, tx, k, a)
	if err != nil {
		return err
	}
	var raw []byte
	if online {
		err = tx.QueryRow(ctx, `SELECT c.args FROM commands c JOIN hosts h ON h.name=c.host
 WHERE c.id=$1 AND c.host=$2 AND c.status<>'succeeded' AND c.sent_at IS NOT NULL AND coalesce(h.online_since<=c.sent_at,true)`,
			nullUUID(t.Command), a.host.Name).Scan(&raw)
	}
	if errors.Is(err, pgx.ErrNoRows) || !online {
		return t.abort(ctx, tx, lost, true, e.Now())
	}
	if err != nil {
		return err
	}
	if t.Phase == "triage" {
		// Each search that failed was counted as it did.
		return t.abort(ctx, tx, "triage ran out of time to try again, repeat checks", true, e.Now())
	}
	arg, err := hostclient.DecodeTrainArgs(raw)
	if err != nil {
		return err
	}
	if t.Phase = trainOpPhase[arg.Op]; t.Phase == "" {
		return ErrNotFound
	}
	return t.unjudged(ctx, tx, k, itemRuns(arg.Items), true, e.Now())
}

var trainOpPhase = map[string]string{"assemble": "assembling", "test": "testing", "triage": "triage"}

func itemRuns(items []runner.PlanItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.RunID)
	}
	return out
}
