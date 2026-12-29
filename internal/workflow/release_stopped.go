package workflow

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// A release that stopped after it was sent keeps its lease until cleared (resolveLandLease, or
// automatically when a CI-only stop turns green or is cleanly bisected and reverted). For that we
// read what the branch, CI and health say now through the same evidence every few minutes.

const (
	// StoppedNow begins the names in repo_merge_trains.release_samples of what was read of a release since
	// it stopped: now:current, now:contains and now:ci:<job>. The others are what its watch saw.
	StoppedNow = "now:"
	// StoppedLookStands is how long such a reading says anything of now.
	StoppedLookStands = 10 * time.Minute
	// stoppedLookEvery leaves most of the calls that GitHub answers without a login to others.
	stoppedLookEvery = 3 * time.Minute
)

// isCIOnlyStop reports whether a stopped train failed exclusively on CI checks (health, bot, post
// and smoke checks did not fail). Non-CI failures always stay halted for owner recovery.
func isCIOnlyStop(t releaseTrain, why string) bool {
	failed, onCheck := strings.CutPrefix(why, failedPostCheck)
	if !onCheck || !strings.HasPrefix(failed, "ci:") {
		return false
	}
	if len(t.Build.Train.Items) == 0 || !commitRe.MatchString(t.Build.Train.Tip) {
		return false
	}
	if !slices.Contains(t.Build.Post, failed) {
		return false
	}
	for name, s := range t.Samples {
		if strings.HasPrefix(name, StoppedNow) {
			continue
		}
		if !strings.HasPrefix(name, "ci:") && s.Result == "fail" {
			return false
		}
	}
	return true
}

// askOfStopped asks what the branch and CI say of the release that holds the lease v.resolving, if one does.
func (v *trainEvidence) askOfStopped(ctx context.Context, tx pgx.Tx, ask func(string, hostclient.TrainInspection)) error {
	rows, err := tx.Query(ctx, "SELECT "+releaseColumns+",coalesce(why,'') FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND release_lease=$3 AND state='releasing'",
		v.k.account, v.k.repo, v.resolving)
	if err != nil {
		return err
	}
	type stoppedRow struct {
		t   releaseTrain
		why string
	}
	var held []stoppedRow
	for rows.Next() {
		var r stoppedRow
		if err := rows.Scan(&r.t.ID, &r.t.Phase, &r.t.Lease, &r.t.Attempt, &r.t.Build, &r.t.Proof, &r.t.Watch, &r.t.Last, &r.t.Samples, &r.t.Command, &r.t.Epoch, &r.t.Inputs, &r.t.Until, &r.why); err != nil {
			rows.Close()
			return err
		}
		held = append(held, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range held {
		t := r.t
		tip := t.Build.Train.Tip
		if !commitRe.MatchString(tip) {
			continue
		}
		v.to = tip
		ask("contains", hostclient.TrainInspection{Kind: "contains", Head: tip})
		ciOnly := isCIOnlyStop(t, r.why)
		for _, name := range t.Build.Post {
			if strings.HasPrefix(name, "ci:") || ciOnly {
				ask("post:"+name, hostclient.TrainInspection{Kind: "check", Head: tip, Check: name})
			}
		}
	}
	return nil
}

// onBranch says whether the branch has the release, as it was at tip. An error proves nothing.
func (v trainEvidence) onBranch(tip string) (bool, error) {
	if s := v.answers["contains"]; tip != "" && s.Head == tip {
		switch s.Result {
		case "pass":
			return true, nil
		case "fail":
			return false, nil
		}
	}
	return false, conflict("Nobody can say now whether the branch has this release. Nothing was changed. Try again in a minute.")
}

// saw is what v says of a release whose lease is resolved, for the record; "" when it was not asked of one.
func (v trainEvidence) saw(tip string) string {
	if _, asked := v.answers["contains"]; !asked {
		return ""
	}
	at := "It was not known whether the branch at " + shortSha(tip) + " had the release."
	if on, err := v.onBranch(tip); err == nil && on {
		at = "The branch at " + shortSha(tip) + " had the release."
	} else if err == nil {
		at = "The branch at " + shortSha(tip) + " did not have the release."
	}
	var red, open []string
	jobs := 0
	for key, s := range v.answers {
		job, ok := strings.CutPrefix(key, "post:ci:")
		if !ok {
			continue
		}
		jobs++
		switch {
		case s.Head == v.to && s.Result == "pass":
		case s.Head == v.to && s.Result == "fail":
			red = append(red, job)
		default:
			open = append(open, job)
		}
	}
	slices.Sort(red)
	slices.Sort(open)
	switch {
	case len(red) > 0:
		return at + " CI on its commit was still red: " + strings.Join(red, ", ") + "."
	case len(open) > 0:
		return at + " It was not known that CI on its commit passed: " + strings.Join(open, ", ") + "."
	case jobs == 0:
		return at + " It was not known how CI on its commit ended."
	}
	return at + " CI on its commit was green."
}

// clearStopped checks that the stopped release t may be cleared, and records that by did it. It gives the
// phase that is true of it then, and why it stopped, which stays its reason. t's row is locked.
func (e *Engine) clearStopped(ctx context.Context, tx pgx.Tx, t releaseTrain, by QueueActor, tip, why string, now time.Time) (phase, stopped string, err error) {
	end, err := e.sendEnds(ctx, tx, t)
	if err != nil {
		return "", "", err
	}
	if end == nil {
		return "", "", conflict("Nothing says when the push of this release was over, so it may still be sent. Nothing was changed.")
	}
	if now.Before(end.Add(stuckAfter)) {
		return "", "", conflict("The push of this release may still be under way. Nothing was changed. Try again in a few minutes.")
	}
	v := evidence(ctx)
	on, err := v.onBranch(tip)
	if err != nil {
		return "", "", err
	}
	// Its requests ended as it stopped, with the same reason: that is when.
	if err := tx.QueryRow(ctx, `WITH s AS (SELECT t.id,t.account_id,t.why,(SELECT min(q.finished_at) FROM repo_land_requests q
  WHERE q.train_id=t.id AND q.status='failed' AND q.detail=t.why) AS stopped_at FROM repo_merge_trains t WHERE t.id=$1),
 kept AS (INSERT INTO repo_merge_train_steps(train_id,account_id,kind,ok,detail,at)
  SELECT id,account_id,'stopped',false,why||CASE WHEN stopped_at IS NULL THEN ' (when it stopped is not recorded)' ELSE '' END,coalesce(stopped_at,$2::timestamptz) FROM s)
 SELECT why FROM s`, t.ID, now).Scan(&stopped); err != nil {
		return "", "", err
	}
	if err := t.note(ctx, tx, "cleared", true, fmt.Sprintf("By %s. %s Reason: %s", by.name(), v.saw(tip), why), now); err != nil {
		return "", "", err
	}
	if on {
		return "closed", stopped, nil
	}
	return "blocked", stopped, nil
}

// trainUnsettled says of the lease l that its release is still the owner's to settle, also after an
// ordinary land took the lane over (endLeases).
const trainUnsettled = `EXISTS(SELECT 1 FROM repo_merge_trains t WHERE t.id=l.train_id AND t.release_lease=l.id AND t.state='releasing')`

// leaseOver refuses to resolve a lease that is not held any more, and says what became of it.
func leaseOver(ctx context.Context, q rowQuerier, k queueRepo, lease string) error {
	var at *time.Time
	var cleared bool
	err := q.QueryRow(ctx, `SELECT CASE WHEN NOT `+trainUnsettled+` THEN l.released_at END,EXISTS(SELECT 1 FROM repo_merge_trains t JOIN repo_merge_train_steps s ON s.train_id=t.id AND s.kind='cleared' WHERE t.release_lease=l.id)
 FROM repo_land_leases l WHERE l.account_id=$1 AND l.repo=$2 AND l.id=$3`, k.account, k.repo, lease).Scan(&at, &cleared)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return conflict("That lease is not held here. Nothing was changed.")
	case err != nil:
		return err
	case at == nil:
		return nil
	case cleared:
		return conflict("This release was cleared already. Nothing was changed again. Reload the page.")
	}
	return conflict("That lease ended already. Nothing was changed. Reload the page.")
}

// watchStopped looks at the stopped release id, beside whatever else goes on. It does so in every mode: a
// release that stopped was sent, so with landing switched off the gate is draining until it is cleared.
func (e *Engine) watchStopped(k queueRepo, a trainAuthority, id string) {
	key := trainSubject{k: k, id: "look:" + id}
	if _, busy := a.sampling.active.LoadOrStore(key, true); busy {
		return
	}
	if !a.sampling.spawn(&a.sampling.passes, func() {
		defer a.sampling.active.Delete(key)
		work, cancel := context.WithTimeout(a.lifetime, 30*time.Second)
		defer cancel()
		if err := e.lookAtStopped(work, k, a, id); err != nil && work.Err() == nil {
			log.Printf("reading a stopped release: %v", err)
		}
	}) {
		a.sampling.active.Delete(key)
	}
}

// lookAtStopped saves what the branch and CI say of the release id, unless that was just read. An answer
// that did not come is saved as unknown. For CI-only stops while the queue is running, it also
// auto-clears once retried CI turns green and health is verified, or runs O(log B) bisect +
// single-commit TakeBack revert when CI remains deterministically red.
func (e *Engine) lookAtStopped(ctx context.Context, k queueRepo, a trainAuthority, id string) error {
	var t releaseTrain
	var why, lease string
	var last *time.Time
	var queueStopped bool
	err := e.p.QueryRow(ctx, `SELECT t.id::text,t.release_phase,coalesce(t.release_lease::text,''),t.release_attempt,coalesce(t.release_build,'{}'),coalesce(t.release_proof,'{}'),t.watch_since,t.watch_last,coalesce(t.release_samples,'{}'),coalesce(t.command_id::text,''),coalesce(t.release_epoch::text,''),t.inputs,t.release_until,coalesce(t.why,''),l.id::text,(t.release_samples->$4::text->>'At')::timestamptz,coalesce(s.stopped,true)
 FROM repo_merge_trains t
 JOIN repo_land_leases l ON l.id=t.release_lease
 LEFT JOIN repo_queue_settings s ON s.account_id=t.account_id AND s.repo=t.repo
 WHERE t.id=$1 AND t.account_id=$2 AND t.repo=$3 AND t.state='releasing' AND t.release_phase='stopped'`, id, k.account, k.repo, StoppedNow+"current").
		Scan(&t.ID, &t.Phase, &t.Lease, &t.Attempt, &t.Build, &t.Proof, &t.Watch, &t.Last, &t.Samples, &t.Command, &t.Epoch, &t.Inputs, &t.Until, &why, &lease, &last, &queueStopped)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if now := e.Now(); last != nil && !now.Before(*last) && now.Sub(*last) < stoppedLookEvery {
		return nil
	}
	a, found, err := e.onlineHost(ctx, e.p, k, a)
	if err != nil || !found {
		return err
	}
	ctx, err = e.sampleTrain(ctx, trainSubject{k: k, resolving: lease}, a)
	if err != nil {
		return err
	}
	read := map[string]trainSample{}
	for key, s := range evidence(ctx).answers {
		read[StoppedNow+strings.TrimPrefix(key, "post:")] = s
	}
	if !queueStopped && isCIOnlyStop(t, why) {
		return e.reconcileCIOnlyStopped(ctx, k, a, t, why, lease, read)
	}
	return e.saveStoppedSamples(ctx, k, id, lease, read)
}

func (e *Engine) saveStoppedSamples(ctx context.Context, k queueRepo, id, lease string, read map[string]trainSample) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		// With the queue's lock, as a press has it: that does not wait for the row (NOWAIT).
		if err := k.lock(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_samples=coalesce(release_samples,'{}'::jsonb)||$2::jsonb
 WHERE id=$1 AND state='releasing' AND release_phase='stopped' AND release_lease=$3`, id, read, lease)
		return err
	})
}

func (e *Engine) reconcileCIOnlyStopped(ctx context.Context, k queueRepo, a trainAuthority, t releaseTrain, why, lease string, read map[string]trainSample) error {
	now := e.Now()
	b := t.Build
	tip := b.Train.Tip
	v := evidence(ctx)

	// Any newly failing non-CI check strictly escalates to a full halt for owner recovery.
	for _, check := range b.Post {
		if strings.HasPrefix(check, "ci:") {
			continue
		}
		if s := v.answers["post:"+check]; s.Head == tip && s.Result == "fail" {
			return e.haltStoppedTrain(ctx, k, t, lease, read, failedPostCheck+check, now)
		}
	}

	head, headErr := v.current()
	on, onErr := v.onBranch(head)
	if headErr == nil && onErr == nil && !on {
		return e.haltStoppedTrain(ctx, k, t, lease, read, "deployment changed or rollback detected while re-polling CI, review required", now)
	}

	end, err := e.sendEnds(ctx, e.p, t)
	if err != nil {
		return err
	}
	settled := end != nil && !now.Before(end.Add(stuckAfter))

	// Evaluate CI and live health, using server DeliveryReads when configured or host samples otherwise.
	var ciJobs []string
	for _, check := range b.Post {
		if strings.HasPrefix(check, "ci:") && !slices.Contains(ciJobs, check) {
			ciJobs = append(ciJobs, check)
		}
	}
	var allGreen bool
	var redCIJob, clearSummary string
	if e.hasDeliveryReads() {
		text, refused, ciSamples := e.readDeliveryForTrain(ctx, k.repo, b, now)
		for job, s := range ciSamples {
			read[StoppedNow+job] = s
			if s.Head == tip && s.Result == "fail" && redCIJob == "" {
				redCIJob = job
			}
		}
		if refused == "" {
			allGreen = true
			clearSummary = text
		}
	} else {
		ciGreen := len(ciJobs) > 0
		for _, job := range ciJobs {
			s := v.answers["post:"+job]
			if s.Head == tip && s.Result == "fail" && redCIJob == "" {
				redCIJob = job
			}
			if s.Head != tip || s.Result != "pass" {
				ciGreen = false
			}
		}
		nonCIGreen := true
		for _, check := range b.Post {
			if strings.HasPrefix(check, "ci:") {
				continue
			}
			if s := v.answers["post:"+check]; s.Head != tip || s.Result != "pass" {
				nonCIGreen = false
			}
		}
		if ciGreen && nonCIGreen && headErr == nil && onErr == nil && on {
			allGreen = true
			clearSummary = v.saw(head)
		}
	}

	if allGreen && settled {
		return e.autoClearStopped(ctx, k, t, lease, read, clearSummary, now)
	}

	// Deterministic red CI check: wait for at least one prior now: poll so a flaky CI retry gets a chance.
	if redCIJob != "" && settled {
		prev := t.Samples[StoppedNow+redCIJob]
		if prev.Head == tip && (prev.Result == "fail" || prev.Result == "waiting") {
			if headErr != nil || head != tip {
				return e.haltStoppedTrain(ctx, k, t, lease, read, "CI remained red on "+redCIJob+" after branch moved past "+shortSha(tip)+"; manual recovery required", now)
			}
			return e.bisectAndRevertCIStopped(ctx, k, a, t, lease, read, redCIJob, now)
		}
	}

	return e.saveStoppedSamples(ctx, k, t.ID, lease, read)
}

func (e *Engine) autoClearStopped(ctx context.Context, k queueRepo, t releaseTrain, lease string, read map[string]trainSample, saw string, now time.Time) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := k.lock(ctx, tx); err != nil {
			return err
		}
		s, err := readQueueSettings(ctx, tx, k)
		if err != nil || s.stopped {
			return err
		}
		if err := lockLandLane(ctx, tx, k, t.Build.Rules.Lane); err != nil {
			return err
		}
		var stoppedWhy string
		err = tx.QueryRow(ctx, `SELECT coalesce(why,'') FROM repo_merge_trains
 WHERE id=$1 AND account_id=$2 AND repo=$3 AND release_lease=$4 AND state='releasing' AND release_phase='stopped' FOR UPDATE NOWAIT`,
			t.ID, k.account, k.repo, lease).Scan(&stoppedWhy)
		var pg *pgconn.PgError
		if errors.Is(err, pgx.ErrNoRows) || (errors.As(err, &pg) && pg != nil && pg.Code == "55P03") {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_samples=coalesce(release_samples,'{}'::jsonb)||$2::jsonb WHERE id=$1`, t.ID, read); err != nil {
			return err
		}
		if err := recordPreservedStopStep(ctx, tx, t.ID, now); err != nil {
			return err
		}
		detail := fmt.Sprintf("Auto-cleared by land service after CI turned green. %s", saw)
		if err := t.note(ctx, tx, "cleared", true, detail, now); err != nil {
			return err
		}
		if err := t.step(ctx, tx, "closed", stoppedWhy, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE repo_land_leases SET released_at=coalesce(released_at,$2) WHERE id=$1`, lease, now)
		return err
	})
}

func (e *Engine) bisectAndRevertCIStopped(ctx context.Context, k queueRepo, a trainAuthority, t releaseTrain, lease string, read map[string]trainSample, ciJob string, now time.Time) error {
	b := t.Build
	// Probing base and prefix tips via CI reader (DeliveryReads if set, else host probe).
	probeCI := func(sha string) (bool, error) {
		if e.Delivery.CI != nil {
			o, err := e.Delivery.CI(k.repo)(ctx, sha, ciJob)
			if err != nil || o.Head != sha || (o.Result != "pass" && o.Result != "fail") {
				return false, errors.New("inconclusive CI probe")
			}
			return o.Result == "fail", nil
		}
		if a.signer != nil {
			s := e.inspectTrain(ctx, k, a, trainQuestion{a.host.Name, hostclient.TrainInspection{Kind: "check", Head: sha, Check: ciJob}})
			if s.Head != sha || (s.Result != "pass" && s.Result != "fail") {
				return false, errors.New("inconclusive CI probe")
			}
			return s.Result == "fail", nil
		}
		s := a.localSample(ctx, "post:"+ciJob, hostclient.TrainInspection{Kind: "check", Head: sha, Check: ciJob}, e.Now)
		if s.Head != sha || (s.Result != "pass" && s.Result != "fail") {
			return false, errors.New("inconclusive CI probe")
		}
		return s.Result == "fail", nil
	}
	baseRed, err := probeCI(b.Train.Base)
	if err != nil {
		return e.haltStoppedTrain(ctx, k, t, lease, read, fmt.Sprintf("CI remained red on %s and base could not be checked: %v", ciJob, err), now)
	}
	if baseRed {
		return e.haltStoppedTrain(ctx, k, t, lease, read, fmt.Sprintf("CI remained red on %s and base %s is already red", ciJob, shortSha(b.Train.Base)), now)
	}
	culprit, found, err := runner.BisectTrain(b.Train.Items, b.Train.Tip, probeCI)
	if err != nil || !found {
		return e.haltStoppedTrain(ctx, k, t, lease, read, fmt.Sprintf("CI remained red on %s and bisect could not isolate one change", ciJob), now)
	}
	if a.signer != nil {
		return e.haltStoppedTrain(ctx, k, t, lease, read, fmt.Sprintf("CI remained red on %s (isolated run %s), but automatic revert push requires local revert authority", ciJob, culprit.RunID), now)
	}
	revertSHA, err := a.host.TakeBack(ctx, b, culprit.RunID)
	if err != nil {
		return e.haltStoppedTrain(ctx, k, t, lease, read, fmt.Sprintf("CI remained red on %s (isolated run %s), but revert failed: %v", ciJob, culprit.RunID, err), now)
	}
	if err := a.host.PushRevert(ctx, b, revertSHA); err != nil {
		return e.haltStoppedTrain(ctx, k, t, lease, read, fmt.Sprintf("CI remained red on %s (isolated run %s), but pushing revert %s failed: %v", ciJob, culprit.RunID, shortSha(revertSHA), err), now)
	}
	return e.recordAutoRevert(ctx, k, t, lease, read, culprit, ciJob, revertSHA, now)
}

func (e *Engine) recordAutoRevert(ctx context.Context, k queueRepo, t releaseTrain, lease string, read map[string]trainSample, culprit runner.PlanOutcome, ciJob, revertSHA string, now time.Time) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := k.lock(ctx, tx); err != nil {
			return err
		}
		if err := waitForPass(ctx, tx, k); err != nil {
			return err
		}
		if err := lockLandLane(ctx, tx, k, t.Build.Rules.Lane); err != nil {
			return err
		}
		var stoppedWhy string
		err := tx.QueryRow(ctx, `SELECT coalesce(why,'') FROM repo_merge_trains
 WHERE id=$1 AND account_id=$2 AND repo=$3 AND release_lease=$4 AND state='releasing' AND release_phase='stopped' FOR UPDATE NOWAIT`,
			t.ID, k.account, k.repo, lease).Scan(&stoppedWhy)
		var pg *pgconn.PgError
		if errors.Is(err, pgx.ErrNoRows) || (errors.As(err, &pg) && pg != nil && pg.Code == "55P03") {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_samples=coalesce(release_samples,'{}'::jsonb)||$2::jsonb WHERE id=$1`, t.ID, read); err != nil {
			return err
		}
		if err := recordPreservedStopStep(ctx, tx, t.ID, now); err != nil {
			return err
		}
		if err := t.note(ctx, tx, "bisect", false, fmt.Sprintf("isolated run %s for %s", culprit.RunID, ciJob), now); err != nil {
			return err
		}
		revertDetail := fmt.Sprintf("reverted in %s after %s remained red", shortSha(revertSHA), ciJob)
		if err := t.note(ctx, tx, "reverted", true, fmt.Sprintf("reverted run %s in %s", culprit.RunID, revertSHA), now); err != nil {
			return err
		}
		if err := t.note(ctx, tx, "cleared", true, fmt.Sprintf("Auto-reverted run %s in %s after %s failed; release cleared.", culprit.RunID, shortSha(revertSHA), ciJob), now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_deploy_verifications v SET revert_sha=$3,detail=$4
 FROM repo_land_requests q WHERE q.train_id=$1 AND q.run_id=$2 AND v.land_request_id=q.id`,
			t.ID, culprit.RunID, revertSHA, revertDetail); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET detail=$3,release_told='' WHERE train_id=$1 AND run_id=$2`,
			t.ID, culprit.RunID, revertDetail); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO repo_queue_events(account_id,repo,at,kind,actor,run_id,train_id,text) VALUES($1,$2,$3,'dropped','',$4,$5,$6)`,
			k.account, k.repo, now, culprit.RunID, t.ID, revertDetail); err != nil {
			return err
		}
		if err := t.step(ctx, tx, "closed", stoppedWhy, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE repo_land_leases SET released_at=coalesce(released_at,$2) WHERE id=$1`, lease, now)
		return err
	})
}

// waitForPass takes the queue's settings, as a pass that prepares releases does before it takes their
// rows (advanceTrains). It works beside the look at a stopped release, whose NOWAIT on that row would
// otherwise drop what the look decided: a halt, or the record of a revert that is on the branch already.
func waitForPass(ctx context.Context, tx pgx.Tx, k queueRepo) error {
	if _, err := readQueueSettings(ctx, tx, k); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

func (e *Engine) haltStoppedTrain(ctx context.Context, k queueRepo, t releaseTrain, lease string, read map[string]trainSample, why string, now time.Time) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := k.lock(ctx, tx); err != nil {
			return err
		}
		if err := waitForPass(ctx, tx, k); err != nil {
			return err
		}
		if err := lockLandLane(ctx, tx, k, t.Build.Rules.Lane); err != nil {
			return err
		}
		var stoppedWhy string
		err := tx.QueryRow(ctx, `SELECT coalesce(why,'') FROM repo_merge_trains
 WHERE id=$1 AND account_id=$2 AND repo=$3 AND release_lease=$4 AND state='releasing' AND release_phase='stopped' FOR UPDATE NOWAIT`,
			t.ID, k.account, k.repo, lease).Scan(&stoppedWhy)
		var pg *pgconn.PgError
		if errors.Is(err, pgx.ErrNoRows) || (errors.As(err, &pg) && pg != nil && pg.Code == "55P03") {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_samples=coalesce(release_samples,'{}'::jsonb)||$2::jsonb WHERE id=$1`, t.ID, read); err != nil {
			return err
		}
		if err := stopRelease(ctx, tx, k, why, now); err != nil {
			return err
		}
		if err := cancelTrainRequests(ctx, tx, now, why, "account_id=$3 AND repo=$4 AND handover IS NOT NULL AND train_id IS DISTINCT FROM $5", k.account, k.repo, t.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state='failed',ended_at=$3,release_phase='restarted',why=$4 WHERE account_id=$1 AND repo=$2 AND state='releasing' AND id<>$5`, k.account, k.repo, now, why, t.ID); err != nil {
			return err
		}
		return t.note(ctx, tx, "halt", false, why, now)
	})
}

func recordPreservedStopStep(ctx context.Context, tx pgx.Tx, trainID string, now time.Time) error {
	_, err := tx.Exec(ctx, `WITH s AS (SELECT t.id,t.account_id,t.why,(SELECT min(q.finished_at) FROM repo_land_requests q
  WHERE q.train_id=t.id AND q.status='failed' AND q.detail=t.why) AS stopped_at FROM repo_merge_trains t WHERE t.id=$1)
 INSERT INTO repo_merge_train_steps(train_id,account_id,kind,ok,detail,at)
 SELECT id,account_id,'stopped',false,why||CASE WHEN stopped_at IS NULL THEN ' (when it stopped is not recorded)' ELSE '' END,coalesce(stopped_at,$2::timestamptz) FROM s`, trainID, now)
	return err
}
