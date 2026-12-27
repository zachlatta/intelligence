package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// The row, including the exact work and receipts, survives server restarts.
// The lease UUID is the dispatch epoch. Only the transaction that changes
// ready to pushing gets to attempt a push. Recovery only observes the ref.
type releaseTrain struct {
	ID, Phase, Lease string
	Attempt          int
	Build            runner.TrainBuild
	Proof            runner.TrainProof
	Watch            *time.Time
}

const releaseColumns = `id::text,release_phase,coalesce(release_lease::text,''),release_attempt,coalesce(release_build,'{}'),coalesce(release_proof,'{}'),watch_since`

func readRelease(row pgx.CollectableRow) (releaseTrain, error) {
	var t releaseTrain
	err := row.Scan(&t.ID, &t.Phase, &t.Lease, &t.Attempt, &t.Build, &t.Proof, &t.Watch)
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
		rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND state='releasing' ORDER BY created_at,id FOR UPDATE`, k.account, k.repo)
		if err != nil {
			return err
		}
		active, err := pgx.CollectRows(rows, readRelease)
		if err != nil {
			return err
		}
		for _, t := range active {
			switch t.Phase {
			case "pushing", "uncertain", "deploying", "watching":
				if err := e.observeTrain(ctx, tx, k, a, t); err != nil {
					return err
				}
			case "stopped":
				return nil
			}
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_queue_settings WHERE account_id=$1 AND repo=$2 AND NOT stopped AND mode='land' AND file_mode='land')`, k.account, k.repo).Scan(&ok); err != nil {
			return err
		}
		for _, t := range active {
			if !slices.Contains([]string{"assembling", "testing", "checking", "triage", "ready"}, t.Phase) {
				continue
			}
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
	if err == nil && job.epoch != "" {
		return e.checkTrain(ctx, a, k, job)
	}
	if err != nil || send == "" {
		return err
	}
	return e.dispatchTrain(ctx, k, a, send)
}

func (e *Engine) prepareTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain, send *string, job *trainCheck) error {
	now := e.Now()
	online, err := e.trainOnline(ctx, tx, k, a)
	if err != nil {
		return err
	}
	if !online {
		return t.step(ctx, tx, t.Phase, "waiting for a capable permanent host", now)
	}
	if t.Phase == "assembling" {
		return e.assembleTrain(ctx, tx, k, a, t)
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
	case "checking":
		var expired bool
		if err := tx.QueryRow(ctx, "SELECT release_until IS NULL OR release_until<=$2 FROM repo_merge_trains WHERE id=$1", t.ID, now).Scan(&expired); err != nil {
			return err
		}
		if expired {
			return t.abort(ctx, tx, "test host lost, repeat checks", true, now)
		}
		return nil
	case "testing":
		if !a.passed(ctx, b.Train.Tip, "setup") {
			return t.step(ctx, tx, t.Phase, "waiting for setup", now)
		}
		if err := tx.QueryRow(ctx, `UPDATE repo_merge_trains SET release_phase='checking',release_epoch=gen_random_uuid(),release_until=$2,why='running full checks' WHERE id=$1 RETURNING release_epoch::text`, t.ID, now.Add(landTTL)).Scan(&job.epoch); err != nil {
			return err
		}
		job.train = t
		return nil
	case "triage":
		id, why, err := a.host.Triage(ctx, b, t.Proof)
		if err != nil {
			return t.step(ctx, tx, t.Phase, "inconclusive triage", now)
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
	case "ready":
		return e.armTrain(ctx, tx, k, a, t, send)
	}
	return errors.New("unknown release phase")
}

func (e *Engine) assembleTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) error {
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
	b, err := a.host.Assemble(ctx, items)
	if err != nil {
		return t.step(ctx, tx, "assembling", "waiting for verified base, release rules and host: "+err.Error(), e.Now())
	}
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
	// Serialize reservations with ordinary lands and all repositories sharing this lane.
	for _, name := range []string{fmt.Sprintf("land:%d:%s", k.account, k.repo), fmt.Sprintf("lane:%d:%s", k.account, b.Rules.Lane)} {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", name); err != nil {
			return err
		}
	}
	var held bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_leases WHERE account_id=$1 AND repo=$2 AND released_at IS NULL)
 OR EXISTS(SELECT 1 FROM repo_merge_trains WHERE account_id=$1 AND release_lane=$3 AND state='releasing' AND release_phase IN ('pushing','uncertain','deploying','watching','stopped'))`, k.account, k.repo, b.Rules.Lane).Scan(&held); err != nil {
		return err
	}
	if held {
		return t.step(ctx, tx, "ready", "waiting for land lease or deployment watch", now)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO repo_land_leases(account_id,repo,train_id,acquired_at,expires_at) VALUES($1,$2,$3,$4,$5) RETURNING id::text`, k.account, k.repo, t.ID, now, now.Add(landTTL)).Scan(&t.Lease); err != nil {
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
	return t.step(ctx, tx, "pushing", "dispatch reserved; recover by reading the remote only", now)
}

func (e *Engine) dispatchTrain(ctx context.Context, k queueRepo, a trainAuthority, id string) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND id=$3 AND release_phase='pushing' AND state='releasing' FOR UPDATE`, k.account, k.repo, id)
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
		if err := a.host.Push(ctx, t.Build, t.Proof); err != nil {
			return t.step(ctx, tx, "uncertain", "push result unknown; verify the stored tip before releasing the lease", e.Now())
		}
		return t.note(ctx, tx, "push", true, t.Build.Train.Tip, e.Now())
	})
}

func stopRelease(ctx context.Context, tx pgx.Tx, k queueRepo, why string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET stopped=true,stopped_at=$3,stopped_by='land service',stopped_reason=$4 WHERE account_id=$1 AND repo=$2`, k.account, k.repo, now, why)
	return err
}

func (e *Engine) observeTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) error {
	b, now := t.Build, e.Now()
	head, err := a.host.Current(ctx)
	if t.Phase == "pushing" || t.Phase == "uncertain" {
		if err == nil && head == b.Train.Base && t.Phase == "pushing" {
			var pending bool
			if err := tx.QueryRow(ctx, "SELECT coalesce(release_until>$2,false) FROM repo_merge_trains WHERE id=$1", t.ID, now).Scan(&pending); err != nil || pending {
				return err
			}
		}
		if err != nil || head != b.Train.Tip || b.Remote != a.host.Remote {
			return t.step(ctx, tx, "uncertain", "no proof that the exact tip landed; lease retained", now)
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status='landed',base_sha=$2,landed_sha=$3,pushed=true,land_range=$2||'..'||$3,branch=$4,checks=$5,receipt=$6,finished_at=$7,detail='train delivered'
 WHERE train_id=$1 AND status='landing'`, t.ID, b.Train.Base, b.Train.Tip, b.Rules.Branch, t.Proof.Outcomes, t.Proof, now); err != nil {
			return err
		}
		return t.step(ctx, tx, "deploying", "waiting for exact deployment evidence", now)
	}
	stop := func(why string) error {
		if err := stopRelease(ctx, tx, k, why, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status='canceled',detail=$3,finished_at=$4 WHERE account_id=$1 AND repo=$2 AND status='landing' AND handover IS NOT NULL`, k.account, k.repo, why, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET state='failed',ended_at=$3,release_phase='restarted',why=$4 WHERE account_id=$1 AND repo=$2 AND state='releasing' AND id<>$5`, k.account, k.repo, now, why, t.ID); err != nil {
			return err
		}
		return t.step(ctx, tx, "stopped", why, now)
	}
	if err != nil || head != b.Train.Tip {
		return stop("deployment changed or rollback detected; review required")
	}
	for _, check := range b.Post {
		sha, status := a.probe(ctx, head, check)
		if sha == head && status == "fail" {
			return stop("failed deployment check: " + check)
		}
		if sha != head || status != "pass" {
			if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET watch_since=NULL WHERE id=$1", t.ID); err != nil {
				return err
			}
			return t.step(ctx, tx, "deploying", "waiting for "+check, now)
		}
	}
	if t.Watch == nil {
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET watch_since=$2 WHERE id=$1`, t.ID, now); err != nil {
			return err
		}
		return t.step(ctx, tx, "watching", "all deployment checks passed; watch running", now)
	}
	duration, err := time.ParseDuration(b.Rules.Watch)
	if err != nil || duration <= 0 {
		return stop("invalid watch duration")
	}
	if now.Before(t.Watch.Add(duration)) {
		return nil
	}
	if err := t.release(ctx, tx, now); err != nil {
		return err
	}
	return t.step(ctx, tx, "closed", "watch passed", now)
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
}

// A suite runs without database locks. A restarted server can continue
// the previous watch, expire this attempt and ignore a late result.
func (e *Engine) checkTrain(ctx context.Context, a trainAuthority, k queueRepo, job trainCheck) error {
	t := job.train
	b := t.Build
	p, err := a.host.Test(ctx, b)
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		now := e.Now()
		var valid bool
		if scan := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_merge_trains WHERE id=$1 AND release_phase='checking' AND release_epoch=$2 AND release_until>$3 FOR UPDATE)`, t.ID, job.epoch, now).Scan(&valid); scan != nil || !valid {
			return scan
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

	})
}
