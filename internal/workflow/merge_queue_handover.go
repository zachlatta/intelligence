package workflow

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// The authority belongs to one account and canonical repository. Only
// in-process fixtures supply it. In particular there is no environment
// switch, grant API, or client command that can construct it.
type trainAuthority struct {
	workers  *sync.WaitGroup
	lifetime context.Context // service lifetime, independent of a reconciliation pass
	observe  func(context.Context, string, string) trainSample
	host     runner.TrainHost
	since    time.Time
	head     func(context.Context, string) string                   // clean checkout, empty if unknown
	probe    func(context.Context, string, string) (string, string) // observed commit and verdict
}

type handover struct {
	Step                             int
	Change, Approval, Entry, Control int64
	Since                            time.Time
	Host, Runtime, Orchestrator      string
	Item                             runner.PlanItem
}

func (e *Engine) handToTrain(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	if serviceMoveFrom(ctx) || r.Orchestrator == "" || r.Orchestrator != callerAgentIDFrom(ctx) {
		return "", conflict("Only the current orchestrator may hand over a train change.")
	}
	if len(e.trains) == 0 {
		return "", conflict("Train releases are disabled.")
	}
	var origin string
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(origin_url),'') FROM host_repositories WHERE host=$1 AND directory=$2`, r.Host, r.Repo).Scan(&origin); err != nil {
		return "", err
	}
	repo, _ := repoIdentity(r.Repo, r.Host, origin)
	k := queueRepo{r.Account, repo}
	a, ok := e.trains[k]
	if !ok {
		return "", conflict("No release authority for this repository.")
	}
	if err := queueEnabled(ctx, tx, k); err != nil {
		return "", err
	}
	line, err := e.queueLine(ctx, tx, k)
	if err != nil {
		return "", err
	}
	h, err := trainEligibility(ctx, tx, a, k, r, line)
	if err != nil {
		return "", err
	}
	if r.Runtime == RuntimeContainer {
		report := runnerReportFrom(ctx)
		if !report.HasDelivery || report.Head != h.Item.Sha || report.Uncommitted != 0 {
			return "", conflict("No clean container delivery at the signed commit.")
		}
	} else if m.Change == nil || m.Change.Head != h.Item.Sha {
		return "", conflict("Hand over the signed checkout.")
	}
	if msg, status, err := trainStanding(ctx, tx, r); err != nil {
		return "", err
	} else if status != "" {
		return "", conflict("%s", msg)
	}
	if old, err := latestLandRequest(ctx, tx, r.ID); err != nil {
		return "", err
	} else if old != nil && old.open() {
		return "", conflict("A land is already in progress.")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,requested_at,status,handover,detail)
 VALUES($1,$2,$3,$4,$5,$6,'landing',$7,'waiting for train assembly')`, r.Account, r.ID, k.repo, r.Step, h.Item.Sha, e.Now(), h); err != nil {
		return "", err
	}
	return "Queued for the land service. Do not push.", e.event(ctx, tx, r, "land_requested", ptr(r.Step), nil, "Handed the signed change to the land service.")
}

func queueEnabled(ctx context.Context, tx pgx.Tx, k queueRepo) error {
	s, err := readQueueSettings(ctx, tx, k)
	if err != nil {
		return err
	}
	if s.stopped || s.mode != runner.QueueLand || s.fileMode != runner.QueueLand {
		return conflict("Queue stopped or not opted in.")
	}
	return nil
}

// This check runs with the run row held, before MoveRun can wake it and
// again during dispatch. A hold release, wake or approval creates no request.
func trainEligibility(ctx context.Context, tx pgx.Tx, a trainAuthority, k queueRepo, r run, line []queueChange) (handover, error) {
	h := handover{Step: r.Step, Host: r.Host, Runtime: r.Runtime, Orchestrator: r.Orchestrator, Since: a.since.UTC()}
	if a.since.IsZero() || a.workers == nil || a.lifetime == nil || a.observe == nil || a.head == nil || a.probe == nil || !onLandStep(r) || r.Status != Running || r.Def.Steps[r.Step].Kind != KindStep {
		return h, conflict("No active landing step.")
	}
	for _, c := range line {
		if c.run == r.ID && c.state == queueReady && c.change != nil {
			h.Item = c.item
			if len(h.Item.Patch) == 0 {
				h.Item.Patch = nil
			}
			h.Change = *c.change
			break
		}
	}
	if h.Change == 0 || h.Item.Sha == "" || a.head(ctx, r.ID) != h.Item.Sha {
		return h, conflict("Missing approval, held, withdrawn or edited change.")
	}
	var sign int
	err := tx.QueryRow(ctx, `SELECT c.step,c.approved_event_id,
 (SELECT coalesce(max(id),0) FROM workflow_run_events e WHERE e.run_id=r.id AND (e.to_step IS NOT NULL OR e.kind IN ('stalled','status','denied','ask')))
 FROM workflow_runs r JOIN signoff_changes c ON c.run_id=r.id
 JOIN workflow_run_events approved ON approved.run_id=r.id AND approved.id=c.approved_event_id AND approved.step=c.step
 WHERE r.id=$1 AND c.id=$2 AND r.status='running' AND r.finished_at IS NULL AND r.paused_at IS NULL
 AND r.step=$3 AND c.created_at>$4 AND c.approved_at>$4 AND approved.at>$4
 AND approved.kind IN ('signoff_approved','signoff_auto')
 AND EXISTS(SELECT 1 FROM workflow_run_events x WHERE x.run_id=r.id AND x.to_step=r.step AND x.kind='next' AND x.id>approved.id)
 FOR UPDATE OF c`, r.ID, h.Change, r.Step, a.since).Scan(&sign, &h.Approval, &h.Entry)
	if errors.Is(err, pgx.ErrNoRows) {
		return h, conflict("No fresh sign-off and active landing step.")
	}
	if err != nil {
		return h, err
	}
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(id),0) FROM repo_queue_events WHERE account_id=$1 AND repo=$2 AND (kind IN ('stopped','settings') OR (kind='taken_out' AND run_id=$3))`, k.account, k.repo, r.ID).Scan(&h.Control); err != nil {
		return h, err
	}
	if sign < 0 || sign >= r.Step || r.Def.Steps[sign].Kind != KindSignoff {
		return h, conflict("Approval is for another step.")
	}
	if r.Runtime == RuntimeContainer {
		if _, err := landAttested(ctx, tx, r, h.Item.Sha); err != nil {
			return h, err
		}
	}
	for _, i := range gatesBefore(r.Def, r.Step) {
		if !a.passed(ctx, h.Item.Sha, "gate:"+r.ID+":"+r.Def.Steps[i].ID) {
			return h, conflict("A required gate is missing.")
		}
	}
	return h, nil
}

func (a trainAuthority) passed(ctx context.Context, sha, name string) bool {
	if a.probe == nil || sha == "" {
		return false
	}
	got, status := a.probe(ctx, sha, name)
	return status == "pass" && got == sha
}

func (e *Engine) recheckTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) error {
	if err := queueEnabled(ctx, tx, k); err != nil {
		return err
	}
	if !t.Proof.Green(t.Build) || len(t.Build.Train.Items) == 0 {
		return conflict("Missing complete check receipt.")
	}
	if ok, err := e.trainOnline(ctx, tx, k, a); err != nil {
		return err
	} else if !ok {
		return conflict("Release host unavailable.")
	}
	// Check the immutable build against the independently stored train and
	// ordered member rows. A partial restore or mismatched receipt fails shut.
	b := t.Build
	var matches bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM repo_merge_trains m WHERE id=$1 AND account_id=$2 AND repo=$3 AND mode='land' AND state='releasing'
 AND base_sha=$4 AND tip_sha=$5 AND release_lane=$6 AND host=$7
 AND (release_phase='ready' OR (release_phase='reserved' AND release_lease=$8 AND release_until>$9))
 AND (SELECT count(*) FROM repo_merge_train_items WHERE train_id=m.id)=$10
 AND (SELECT count(*) FROM repo_land_requests WHERE train_id=m.id AND status='landing')=$10)`,
		t.ID, k.account, k.repo, b.Train.Base, b.Train.Tip, b.Rules.Lane, b.Host, t.Lease, e.Now(), len(b.Train.Items)).Scan(&matches); err != nil {
		return err
	}
	if !matches {
		return conflict("Stored train does not match the tested release.")
	}
	var live bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_leases WHERE id=$1 AND account_id=$2 AND repo=$3 AND train_id=$4 AND run_id IS NULL AND released_at IS NULL AND expires_at>$5 FOR UPDATE)`, t.Lease, k.account, k.repo, t.ID, e.Now()).Scan(&live); err != nil {
		return err
	}
	if !live {
		return conflict("Expired or stale train lease.")
	}
	runs := make([]run, len(b.Train.Items))
	for i, it := range b.Train.Items {
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_merge_train_items WHERE train_id=$1 AND place=$2 AND run_id=$3 AND sha=$4 AND base_sha=$5 AND tip_sha=$6 AND needs_second_review=$7 FOR SHARE)`, t.ID, i+1, it.RunID, it.Sha, it.Base, it.Tip, it.SecondReview).Scan(&matches); err != nil {
			return err
		}
		if !matches {
			return conflict("Train membership changed after testing.")
		}
		r, err := e.lockRun(ctx, tx, k.account, it.RunID)
		if err != nil {
			return err
		}
		runs[i] = r
	}
	line, err := e.queueLine(ctx, tx, k)
	if err != nil {
		return err
	}
	for i, r := range runs {
		it := b.Train.Items[i]
		var saved handover
		if err := tx.QueryRow(ctx, `SELECT handover FROM repo_land_requests WHERE train_id=$1 AND run_id=$2 AND status='landing' AND sha=$3 AND lease_id=$4 AND step=$5 FOR UPDATE`, t.ID, r.ID, it.Sha, t.Lease, r.Step).Scan(&saved); err != nil {
			return err
		}
		current, err := trainEligibility(ctx, tx, a, k, r, line)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(saved, current) || current.Item.Sha != it.Sha {
			return conflict("Handover no longer current.")
		}
	}
	return nil
}
