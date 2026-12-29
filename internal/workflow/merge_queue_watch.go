package workflow

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
)

const trainSampleGap = 90 * time.Second

type trainSample struct {
	Head, Result string
	At           time.Time
}

// Read the verification belonging to this delivery, never an earlier
// verification on the same run. An open request also holds V1 at land.
func trainStanding(ctx context.Context, tx pgx.Tx, r run) (message, status string, err error) {
	if !onLandStep(r) {
		return "", "", nil
	}
	var state, verdict, detail string
	err = tx.QueryRow(ctx, `SELECT q.status,coalesce(v.status,''),coalesce(v.detail,q.detail)`+standingDelivery, r.ID, r.Step).Scan(&state, &verdict, &detail)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	switch {
	case state == landLanded && (verdict == runner.VerifyVerified || verdict == ""):
		if verdict == "" {
			return "Train landed.", runner.VerifyVerified, nil
		}
		return "Train landed and its deployment is verified.", runner.VerifyVerified, nil
	case state == landFailed && verdict != verifyVerifying:
		return "Train deployment failed verification: " + detail, verifyFailed, nil
	case verdict == verifyVerifying:
		return "The land service is verifying the train deployment. Do not push or advance.", verifyVerifying, nil
	default:
		return "Train delivery is pending. Do not push or advance.", verifyVerifying, nil
	}
}

func (t releaseTrain) delivered(ctx context.Context, tx pgx.Tx, now time.Time) error {
	b := t.Build
	duration, err := time.ParseDuration(b.Rules.Watch)
	if err != nil || duration <= 0 {
		return errors.New("invalid deployment watch")
	}
	tag, err := tx.Exec(ctx, `UPDATE repo_land_requests SET base_sha=$2,landed_sha=$3,land_range=$2||'..'||$3,branch=$4,checks=$5,receipt=$6,detail='train delivered, verifying deployment'
 WHERE train_id=$1 AND status='landing' AND lease_id=$7`, t.ID, b.Train.Base, b.Train.Tip, b.Rules.Branch, t.Proof.Outcomes, t.Proof, t.Lease)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(b.Train.Items)) {
		return errors.New("incomplete train delivery")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO repo_deploy_verifications(account_id,run_id,land_request_id,repo,step,sha,base_sha,version_url,timeout_seconds,started_at)
 SELECT account_id,run_id,id,repo,step,landed_sha,base_sha,$2,$3,$4 FROM repo_land_requests WHERE train_id=$1 AND status='landing'`,
		t.ID, b.Rules.Health, max(1, int(duration/time.Second)), now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_events(account_id,run_id,kind,step,at,text)
 SELECT q.account_id,q.run_id,event.kind,q.step,$2,event.note||q.landed_sha FROM repo_land_requests q
 CROSS JOIN (VALUES ('land_landed','Train delivered '),('deploy_verifying','Verifying deployment of ')) AS event(kind,note)
 WHERE q.train_id=$1 AND q.status='landing'`, t.ID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_queue_items i SET state='left',updated_at=$2 FROM repo_land_requests q
 WHERE q.train_id=$1 AND q.status='landing' AND i.run_id=q.run_id AND i.change_id=(q.handover->>'Change')::bigint`, t.ID, now); err != nil {
		return err
	}
	if err := t.notifyMembers(ctx, tx); err != nil {
		return err
	}
	return t.step(ctx, tx, "deploying", "waiting for exact deployment evidence", now)
}

func (t releaseTrain) finishDelivery(ctx context.Context, tx pgx.Tx, pass bool, detail string, now time.Time) error {
	status, verdict, event := "failed", verifyFailed, "deploy_failed"
	if pass {
		status, verdict, event = landLanded, runner.VerifyVerified, "deploy_verified"
	}
	tag, err := tx.Exec(ctx, `UPDATE repo_deploy_verifications v SET status=$2,finished_at=$3,detail=$4
 FROM repo_land_requests q WHERE q.train_id=$1 AND q.status='landing' AND v.land_request_id=q.id AND v.status='verifying'
 AND v.run_id=q.run_id AND ($2='failed' OR (v.sha=q.landed_sha AND v.base_sha=q.base_sha))`, t.ID, verdict, now, detail)
	if err != nil {
		return err
	}
	if pass && tag.RowsAffected() != int64(len(t.Build.Train.Items)) {
		return errors.New("missing verification for train member")
	}
	_, err = tx.Exec(ctx, `WITH ended AS (
 UPDATE repo_land_requests SET status=$2,finished_at=$3,detail=$4,pushed=CASE WHEN $2='landed' THEN true END
 WHERE train_id=$1 AND status='landing' AND ($2='failed' OR landed_sha<>'') RETURNING account_id,run_id,step)
 INSERT INTO workflow_run_events(account_id,run_id,step,kind,at,text) SELECT account_id,run_id,step,$5,$3,$4 FROM ended`, t.ID, status, now, detail, event)
	if err != nil {
		return err
	}
	return t.notifyMembers(ctx, tx)
}

func (t releaseTrain) notifyMembers(ctx context.Context, tx pgx.Tx) error {
	for _, item := range t.Build.Train.Items {
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(item.RunID)); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) observeTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) error {
	b, now := t.Build, e.Now()
	v := evidence(ctx)
	head, err := v.current()
	sending := t.Phase == "pushing" || t.Phase == "uncertain"
	online, onlineErr := e.trainOnline(ctx, tx, k, a)
	if onlineErr != nil {
		return onlineErr
	}
	// Another version in deployment ends the time this one was there, whatever else is not known now.
	if s := v.answers["post:health:"+b.Rules.Health]; s.Result != "pass" {
		if err := t.noteHealth(ctx, tx, s, now); err != nil {
			return err
		}
	}
	unknown := func() error {
		_, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET watch_since=NULL WHERE id=$1", t.ID)
		return err
	}
	if !online || err != nil {
		return unknown()
	}
	// The branch moved on past the delivered commit: its history has the tip, whoever pushed since.
	past := head != b.Train.Tip && v.answers["contains"].Result == "pass" && v.answers["contains"].Head == head
	if sending && (head != b.Train.Tip && !past || b.Remote != a.host.Remote) {
		if err == nil && head == b.Train.Base && t.Phase == "pushing" {
			var pending bool
			if err := tx.QueryRow(ctx, "SELECT coalesce(release_until>$2,false) FROM repo_merge_trains WHERE id=$1", t.ID, now).Scan(&pending); err != nil || pending {
				return err
			}
		}
		return t.step(ctx, tx, "uncertain", "no proof that the exact tip landed, lease retained", now)
	}
	stop := func(why string) error {
		if err := stopRelease(ctx, tx, k, why, now); err != nil {
			return err
		}
		if err := t.finishDelivery(ctx, tx, false, why, now); err != nil {
			return err
		}
		if err := cancelTrainRequests(ctx, tx, now, why, "account_id=$3 AND repo=$4 AND handover IS NOT NULL AND train_id IS DISTINCT FROM $5", k.account, k.repo, t.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state='failed',ended_at=$3,release_phase='restarted',why=$4 WHERE account_id=$1 AND repo=$2 AND state='releasing' AND id<>$5`, k.account, k.repo, now, why, t.ID); err != nil {
			return err
		}
		return t.step(ctx, tx, "stopped", why, now)
	}
	if !sending && past {
		return stop("The release was delivered at " + shortSha(b.Train.Tip) + ", and a later commit, " + shortSha(head) +
			", reached the branch before its watch ended: another change, or one that takes the release back. Check the deployment")
	}
	if !sending && head != b.Train.Tip {
		return stop("deployment changed or rollback detected, review required")
	}
	var intact bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_merge_trains m JOIN repo_land_leases l ON l.id=m.release_lease
 WHERE m.id=$1 AND m.base_sha=$2 AND m.tip_sha=$3 AND m.release_lane=$4 AND l.train_id=m.id AND l.released_at IS NULL
 AND l.repo=m.repo AND l.account_id=m.account_id AND l.release_lane=m.release_lane
 AND (SELECT count(*) FROM repo_merge_train_items WHERE train_id=m.id)=$5
 AND (SELECT count(*) FROM repo_land_requests WHERE train_id=m.id AND status='landing' AND lease_id=l.id)=$5)`,
		t.ID, b.Train.Base, b.Train.Tip, b.Rules.Lane, len(b.Train.Items)).Scan(&intact); err != nil {
		return err
	}
	if !intact || !t.Proof.Green(b) || len(b.Train.Items) == 0 {
		return stop("incomplete release or changed deployment checks")
	}
	base := b.Train.Base
	for i, item := range b.Train.Items {
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_merge_train_items i JOIN repo_land_requests q
 ON q.train_id=i.train_id AND q.run_id=i.run_id AND q.sha=i.sha AND q.account_id=i.account_id
 WHERE i.train_id=$1 AND i.place=$2 AND i.run_id=$3 AND i.sha=$4 AND i.base_sha=$5 AND i.tip_sha=$6
 AND q.lease_id=$7 AND q.status='landing' AND q.handover IS NOT NULL AND q.repo=$8 AND q.account_id=$9
 AND ($10 OR (q.base_sha=$11 AND q.landed_sha=$12 AND EXISTS (SELECT 1 FROM repo_deploy_verifications v
 WHERE v.land_request_id=q.id AND v.status='verifying' AND v.run_id=q.run_id AND v.sha=q.landed_sha AND v.base_sha=q.base_sha))))`,
			t.ID, i+1, item.RunID, item.Sha, item.Base, item.Tip, t.Lease, k.repo, k.account, sending, b.Train.Base, b.Train.Tip).Scan(&intact); err != nil {
			return err
		}
		if !intact || item.Base != base {
			return stop("incomplete train member or deployment record")
		}
		base = item.Tip
	}
	if base != b.Train.Tip {
		return stop("train members do not reach the delivered tip")
	}
	if len(b.Post) == 0 || v.answers["range"].Result == "fail" {
		return stop("incomplete release or changed deployment checks")
	}
	if v.answers["range"].Result != "pass" || v.answers["range"].Head != b.Train.Tip {
		return unknown()
	}
	if sending {
		if err := t.delivered(ctx, tx, now); err != nil {
			return err
		}
	}
	if sending {
		return nil
	}
	duration, err := time.ParseDuration(b.Rules.Watch)
	if err != nil || duration <= 0 {
		return stop("invalid watch duration")
	}
	gap := min(trainSampleGap, duration)
	samples := make(map[string]trainSample, len(b.Post))
	for _, check := range b.Post {
		samples[check] = v.answers["post:"+check]
	}
	now = e.Now()
	continuous := t.Watch != nil && t.Last != nil && !now.Before(*t.Last) && now.Sub(*t.Last) <= gap && !t.Watch.After(*t.Last)
	var nonCIFailure, ciFailure, pending string
	for _, check := range b.Post {
		v := samples[check]
		previous := t.Samples[check]
		if v.Head == head && v.Result == "fail" {
			if strings.HasPrefix(check, "ci:") {
				if ciFailure == "" {
					ciFailure = check
				}
			} else if nonCIFailure == "" {
				nonCIFailure = check
			}
		}
		if v.Head != head || v.Result != "pass" || v.At.After(now) || now.Sub(v.At) > gap {
			pending = check
		}
		if t.Last == nil || previous.At.After(t.Last.Add(time.Microsecond)) || t.Last.Sub(previous.At) > gap || previous.Head != head || previous.Result != "pass" || v.At.Before(previous.At) || v.At.Sub(previous.At) > gap {
			continuous = false
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET release_samples=$2,watch_last=$3 WHERE id=$1", t.ID, samples, now); err != nil {
		return err
	}
	if err := t.noteHealth(ctx, tx, samples["health:"+b.Rules.Health], now); err != nil {
		return err
	}
	if nonCIFailure != "" {
		return stop(failedPostCheck + nonCIFailure)
	}
	if ciFailure != "" {
		// CI-only failure: keep the queue running and queued handovers intact while lookAtStopped
		// re-polls CI to auto-clear if it turns green or O(log B) bisect + revert if deterministically red.
		why := failedPostCheck + ciFailure
		if err := t.finishDelivery(ctx, tx, false, why, now); err != nil {
			return err
		}
		return t.step(ctx, tx, "stopped", why, now)
	}
	if pending != "" {
		if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET watch_since=NULL WHERE id=$1", t.ID); err != nil {
			return err
		}
		return t.step(ctx, tx, "deploying", "waiting for "+pending, now)
	}
	if !continuous || t.Watch == nil {
		if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET watch_since=$2 WHERE id=$1", t.ID, now); err != nil {
			return err
		}
		return t.step(ctx, tx, "watching", "all deployment checks passed, watch running", now)
	}
	for _, sample := range samples {
		if sample.At.Before(t.Watch.Add(duration)) {
			return nil
		}
	}
	if err := t.finishDelivery(ctx, tx, true, "watch passed", now); err != nil {
		return err
	}
	if err := t.release(ctx, tx, now); err != nil {
		return err
	}
	return t.step(ctx, tx, "closed", "watch passed", now)
}
