package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// The row, including the exact work and receipts, survives server restarts.
// The lease UUID is the dispatch epoch. Only the transaction that changes
// reserved to pushing gets to attempt a push. Recovery only observes the ref.
type releaseTrain struct {
	ID, Phase, Lease string
	Attempt          int
	Build            runner.TrainBuild
	Proof            runner.TrainProof
	Watch, Last      *time.Time
	Samples          map[string]trainSample
}

const releaseColumns = `id::text,release_phase,coalesce(release_lease::text,''),release_attempt,coalesce(release_build,'{}'),coalesce(release_proof,'{}'),watch_since,watch_last,coalesce(release_samples,'{}')`

func readRelease(row pgx.CollectableRow) (releaseTrain, error) {
	var t releaseTrain
	err := row.Scan(&t.ID, &t.Phase, &t.Lease, &t.Attempt, &t.Build, &t.Proof, &t.Watch, &t.Last, &t.Samples)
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
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET train_id=NULL,lease_id=NULL,detail=$2 WHERE train_id=$1 AND status='landing'`, t.ID, why); err != nil {
			return err
		}
		return t.step(ctx, tx, "restarted", why, now)
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status='canceled',detail=$2,finished_at=$3 WHERE train_id=$1 AND status='landing'`, t.ID, why, now); err != nil {
		return err
	}
	return t.step(ctx, tx, "blocked", why, now)
}

// Commit observations independently, even if later preparation fails.
func (e *Engine) pollTrains(ctx context.Context, k queueRepo, a trainAuthority) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND state='releasing'
 AND release_phase IN ('reserved','pushing','uncertain','deploying','watching') FOR UPDATE SKIP LOCKED`, k.account, k.repo)
		if err != nil {
			return err
		}
		active, err := pgx.CollectRows(rows, readRelease)
		if err != nil {
			return err
		}
		for _, t := range active {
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
	if err := e.pollTrains(ctx, k, a); err != nil {
		return err
	}
	var send string
	var job trainCheck
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, fmt.Sprintf("prepare:%d:%s", k.account, k.repo)).Scan(&ok); err != nil || !ok {
			return err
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
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_queue_settings WHERE account_id=$1 AND repo=$2 AND NOT stopped AND mode='land' AND file_mode='land')`, k.account, k.repo).Scan(&ok); err != nil {
			return err
		}
		if len(active) != 0 {
			t := active[0]
			if !ok {
				return t.abort(ctx, tx, "release disabled or stopped", false, e.Now())
			}
			return e.prepareTrain(ctx, tx, k, a, t, &send, &job)
		}
		if !ok {
			return nil
		}
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_requests WHERE account_id=$1 AND repo=$2 AND status='landing' AND handover IS NOT NULL AND train_id IS NULL)`, k.account, k.repo).Scan(&waiting); err != nil || !waiting {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO repo_merge_trains(account_id,repo,mode,state,host,release_phase,release_lane,created_at)
 VALUES($1,$2,'land','releasing',$3,'assembling',$4,$5)`, k.account, k.repo, a.host.Name, a.host.Rules.Lane, e.Now())
		return err
	})
	if err != nil {
		return err
	}
	if job.epoch != "" && a.workers != nil {
		a.workers.Go(func() { e.runTrainJob(a, k, job) })
	}
	if send != "" {
		return e.dispatchTrain(ctx, k, a, send)
	}
	return nil
}

func (e *Engine) prepareTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain, send *string, job *trainCheck) error {
	now := e.Now()
	if t.Phase == "checking" {
		var expired bool
		if err := tx.QueryRow(ctx, "SELECT release_until IS NULL OR release_until<=$2 FROM repo_merge_trains WHERE id=$1", t.ID, now).Scan(&expired); err != nil {
			return err
		}
		if expired {
			return t.abort(ctx, tx, "test host lost, repeat checks", true, now)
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
	head, err := a.host.Current(ctx)
	if err != nil {
		return t.step(ctx, tx, t.Phase, "branch protection or host unavailable", now)
	}
	if head != b.Train.Base {
		return t.abort(ctx, tx, "base moved, assemble and test again", true, now)
	}
	switch t.Phase {
	case "testing":
		if !a.passed(ctx, b.Train.Tip, "setup") {
			return t.step(ctx, tx, t.Phase, "waiting for setup", now)
		}
		return e.claimTrainJob(ctx, tx, t, job)
	case "triage":
		return e.claimTrainJob(ctx, tx, t, job)
	case "ready":
		return e.armTrain(ctx, tx, k, a, t, send)
	}
	return errors.New("unknown release phase")
}

func (e *Engine) assembleTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain, job *trainCheck) error {
	rows, err := tx.Query(ctx, `SELECT q.handover FROM repo_land_requests q LEFT JOIN repo_queue_items i ON i.run_id=q.run_id
 WHERE q.account_id=$1 AND q.repo=$2 AND q.handover IS NOT NULL AND q.status='landing'
 AND (q.train_id=$3 OR (q.train_id IS NULL AND $4=1)) ORDER BY i.priority_rank NULLS LAST,q.id LIMIT $5`, k.account, k.repo, t.ID, t.Attempt, maxQueueItems)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[handover])
	if err != nil {
		return err
	}
	var items []runner.PlanItem
	for _, h := range list {
		if !h.Since.Equal(a.since) {
			if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status='canceled',finished_at=$2,detail='authority changed' WHERE run_id=$1 AND status='landing'`, h.Item.RunID, e.Now()); err != nil {
				return err
			}
			continue
		}
		items = append(items, h.Item)
	}
	if len(items) == 0 {
		return t.abort(ctx, tx, "nothing to assemble", false, e.Now())
	}
	if data, err := json.Marshal(items); err != nil || len(data) > hostclient.MaxPlanBytes {
		return t.step(ctx, tx, "assembling", "assembly exceeds the host byte limit", e.Now())
	}
	job.items = items
	return e.claimTrainJob(ctx, tx, t, job)
}

func (e *Engine) saveAssembly(ctx context.Context, tx pgx.Tx, k queueRepo, t releaseTrain, b runner.TrainBuild) error {
	for _, out := range b.Out {
		if out.State == runner.PlanLater {
			continue
		}
		status := "failed"
		if out.State == runner.PlanConflict {
			status = "conflict"
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status=$2,detail=$3,finished_at=$4,train_id=$5 WHERE run_id=$1 AND status='landing' AND handover IS NOT NULL`, out.RunID, status, out.State+" "+out.Why, e.Now(), t.ID); err != nil {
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
		tag, err := tx.Exec(ctx, `UPDATE repo_land_requests SET train_id=$1,detail='assembled for checks' WHERE run_id=$2 AND sha=$3 AND status='landing' AND handover IS NOT NULL`, t.ID, it.RunID, it.Sha)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return t.abort(ctx, tx, "request withdrawn", false, e.Now())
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
	for _, it := range b.Train.Items {
		if !it.SecondReview {
			continue
		}
		sha, status := a.probe(ctx, b.Train.Tip, "review:"+it.RunID)
		if sha == b.Train.Tip && status == "fail" {
			if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status='review_needed',detail=$3,finished_at=$4 WHERE train_id=$1 AND run_id=$2`, t.ID, it.RunID, it.ReviewWhy, now); err != nil {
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
	if err := e.recheckTrain(ctx, tx, k, a, t); err != nil {
		if _, del := tx.Exec(ctx, "DELETE FROM repo_land_leases WHERE id=$1", t.Lease); del != nil {
			return del
		}
		return t.abort(ctx, tx, err.Error(), false, now)
	}
	if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET release_lease=$2,release_until=$3 WHERE id=$1", t.ID, t.Lease, now.Add(time.Minute)); err != nil {
		return err
	}
	*send = t.ID
	return t.step(ctx, tx, "reserved", "dispatch reserved, final recheck pending", now)
}

// Commit the final authorization before sending. A stop can commit while
// Git is in flight. No second caller can cross this boundary for the lease.
func (e *Engine) beginTrainPush(ctx context.Context, k queueRepo, a trainAuthority, id string) (releaseTrain, error) {
	var send releaseTrain
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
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
		if err := e.recheckTrain(ctx, tx, k, a, t); err != nil {
			return t.abort(ctx, tx, err.Error(), false, e.Now())
		}
		if !a.passed(ctx, t.Build.Train.Tip, "setup") {
			return t.abort(ctx, tx, "setup hold", false, e.Now())
		}
		for _, it := range t.Build.Train.Items {
			if it.SecondReview && !a.passed(ctx, t.Build.Train.Tip, "review:"+it.RunID) {
				return t.abort(ctx, tx, "review withdrawn", false, e.Now())
			}
		}
		// Keep the recovery boundary beyond the bounded send, including
		// when the reservation was claimed close to its original expiry.
		if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET release_until=$2 WHERE id=$1", t.ID, e.Now().Add(time.Minute)); err != nil {
			return err
		}
		send = t
		return t.step(ctx, tx, "pushing", "send authorized, recovery must observe the remote", e.Now())
	})
	return send, err
}

func (e *Engine) dispatchTrain(ctx context.Context, k queueRepo, a trainAuthority, id string) error {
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

func (e *Engine) trainOnline(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority) (bool, error) {
	var online bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM host_status h JOIN host_keys i ON i.host=h.name AND i.account_id=$3 WHERE h.name=$1 AND client_version=$2 AND client_version<>'' AND available AND NOT ephemeral AND NOT intermittent AND NOT draining AND NOT archived)`, a.host.Name, e.Version, k.account).Scan(&online); err != nil {
		return false, err
	}

	return online, nil
}

type trainCheck struct {
	train releaseTrain
	epoch string
	items []runner.PlanItem
}

func (e *Engine) claimTrainJob(ctx context.Context, tx pgx.Tx, t releaseTrain, job *trainCheck) error {
	job.train = t
	return tx.QueryRow(ctx, `UPDATE repo_merge_trains SET release_phase='checking',release_epoch=gen_random_uuid(),release_until=$2,
 why=$3 WHERE id=$1 RETURNING release_epoch::text`, t.ID, e.Now().Add(landTTL+time.Minute), t.Phase+" on release worker").Scan(&job.epoch)
}

// Only a persisted claim can start work. No checkout, suite or triage
// command runs in a database transaction or on the watchdog's deadline.
func (e *Engine) runTrainJob(a trainAuthority, k queueRepo, job trainCheck) {
	work, cancel := context.WithTimeout(a.lifetime, landTTL)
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
		id, why, err = a.host.Triage(work, b, t.Proof)
	case "testing":
		p, err = a.host.Test(work, b)
	default:
		return
	}
	ctx, finish := context.WithTimeout(context.WithoutCancel(work), 10*time.Second)
	defer finish()
	if saveErr := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		now := e.Now()
		var valid bool
		if scan := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_merge_trains WHERE id=$1 AND release_phase='checking' AND release_epoch=$2 AND release_until>$3 FOR UPDATE)`, t.ID, job.epoch, now).Scan(&valid); scan != nil || !valid {
			return scan
		}
		if work.Err() != nil {
			return t.abort(ctx, tx, "worker canceled, repeat checks", true, now)
		}
		if t.Phase == "assembling" {
			if err != nil {
				return t.step(ctx, tx, "assembling", "waiting for verified base and host: "+err.Error(), now)
			}
			return e.saveAssembly(ctx, tx, k, t, b)
		}
		if t.Phase == "triage" {
			if err != nil {
				return t.step(ctx, tx, "triage", "inconclusive triage", now)
			}
			if err := t.note(ctx, tx, "triage", false, why, now); err != nil {
				return err
			}
			if id != "" {
				if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status='checks_failed',detail=$3,finished_at=$4 WHERE train_id=$1 AND run_id=$2 AND status='landing'`, t.ID, id, why, now); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET release_attempt=release_attempt+1,release_proof=NULL WHERE id=$1`, t.ID); err != nil {
				return err
			}
			return t.step(ctx, tx, "assembling", why+"; rebuild and repeat every check", now)
		}
		if err != nil {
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
			if t.Attempt > 1 {
				if err := stopRelease(ctx, tx, k, "second full check failed: "+p.Failed, now); err != nil {
					return err
				}
				return t.abort(ctx, tx, "second full check failed: "+p.Failed, false, now)
			}
			return t.step(ctx, tx, "triage", p.Failed, now)
		}
		return t.step(ctx, tx, "ready", "complete check receipt recorded", now)
	}); saveErr != nil {
		log.Printf("recording release work: %v", saveErr)
	}
}
