package workflow

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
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
	if a.since.IsZero() || a.workers == nil || a.lifetime == nil || a.observe == nil || a.head == nil || a.probe == nil {
		return h, conflict("Missing release authority.")
	}
	var ended, paused bool
	if err := tx.QueryRow(ctx, "SELECT finished_at IS NOT NULL, paused_at IS NOT NULL FROM workflow_runs WHERE id=$1", r.ID).Scan(&ended, &paused); err != nil {
		return h, err
	}
	switch {
	case ended:
		return h, conflict("Run ended (%s).", r.Status)
	case paused:
		return h, conflict("Run paused.")
	case r.Status != Running:
		return h, conflict("Run status changed to %s.", r.Status)
	case !onLandStep(r) || r.Def.Steps[r.Step].Kind != KindStep:
		return h, conflict("No active landing step.")
	}
	for _, c := range line {
		if c.run != r.ID {
			continue
		}
		if c.state != queueReady {
			return h, conflict("%s", c.why)
		}
		if c.change != nil {
			h.Item = c.item
			if len(h.Item.Patch) == 0 {
				h.Item.Patch = nil
			}
			h.Change = *c.change
			break
		}
	}
	if h.Change == 0 || h.Item.Sha == "" {
		return h, conflict("No current signed change in this repository.")
	}
	if head := a.head(ctx, r.ID); head == "" {
		return h, &Refusal{Conflict: true, HostNotReady: true, Msg: "Waiting for a clean checkout report."}
	} else if head != h.Item.Sha {
		return h, conflict("Change edited after sign-off.")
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

func (e *Engine) checkTrainRecords(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) error {
	if err := queueEnabled(ctx, tx, k); err != nil {
		return err
	}
	if !t.Proof.Green(t.Build) || len(t.Build.Train.Items) == 0 {
		return conflict("Missing complete check receipt.")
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
		t.ID, k.account, k.repo, b.Train.Base, b.Train.Tip, b.Rules.Lane, b.Host, nullUUID(t.Lease), e.Now(), len(b.Train.Items)).Scan(&matches); err != nil {
		return err
	}
	if !matches {
		return conflict("Stored train does not match the tested release.")
	}
	// Only the first ready check runs before the reservation exists.
	if t.Phase != "ready" || t.Lease != "" {
		var live bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_leases WHERE id=$1 AND account_id=$2 AND repo=$3 AND train_id=$4 AND run_id IS NULL AND released_at IS NULL AND expires_at>$5 FOR UPDATE)`, nullUUID(t.Lease), k.account, k.repo, t.ID, e.Now()).Scan(&live); err != nil {
			return err
		}
		if !live {
			return conflict("Expired or stale train lease.")
		}
	}
	for i, it := range b.Train.Items {
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_merge_train_items WHERE train_id=$1 AND place=$2 AND run_id=$3 AND sha=$4 AND base_sha=$5 AND tip_sha=$6 AND needs_second_review=$7 FOR SHARE)`, t.ID, i+1, it.RunID, it.Sha, it.Base, it.Tip, it.SecondReview).Scan(&matches); err != nil {
			return err
		}
		if !matches {
			return conflict("Train membership changed after testing.")
		}
	}
	if online, err := e.trainOnline(ctx, tx, k, a); err != nil {
		return err
	} else if !online {
		return &Refusal{Conflict: true, HostNotReady: true, Msg: "Release host unavailable."}
	}
	return nil
}

type trainRequest struct {
	ID                int64
	RunID, SHA, Lease string
	Step              int
	Saved             handover
}

// Lock the requests and runs before taking a fresh snapshot of the line.
// Only initial assembly may take unassigned requests. Every later check
// must account for the entire build, even if a request has disappeared.
func (e *Engine) eligibleTrainItems(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) ([]runner.PlanItem, error) {
	assembling := t.Phase == "assembling"
	rows, err := tx.Query(ctx, `SELECT q.id,q.run_id::text,q.sha,coalesce(q.lease_id::text,''),q.step,q.handover
 FROM repo_land_requests q LEFT JOIN repo_queue_items i ON i.run_id=q.run_id
 WHERE q.account_id=$1 AND q.repo=$2 AND q.handover IS NOT NULL AND q.status='landing'
 AND (q.train_id=$3 OR (q.train_id IS NULL AND $4)) ORDER BY i.priority_rank NULLS LAST,q.id LIMIT $5 FOR UPDATE OF q`, k.account, k.repo, t.ID, assembling && t.Attempt == 1, maxQueueItems)
	if err != nil {
		return nil, err
	}
	requests, err := pgx.CollectRows(rows, pgx.RowToStructByPos[trainRequest])
	if err != nil {
		return nil, err
	}
	expected := make(map[string]runner.PlanOutcome)
	if !assembling {
		for _, it := range t.Build.Train.Items {
			expected[it.RunID] = it
		}
		if len(requests) != len(t.Build.Train.Items) || len(expected) != len(requests) {
			return nil, conflict("Stored train requests do not match the build.")
		}
	}
	runs := make([]run, len(requests))
	for i, q := range requests {
		if !assembling && (q.SHA != expected[q.RunID].Sha || q.Lease != t.Lease ||
			q.Saved.Item.RunID != q.RunID || q.Saved.Step != q.Step || q.Saved.Item.Sha != q.SHA) {
			return nil, conflict("Stored request does not match the train.")
		}
		runs[i], err = e.lockRun(ctx, tx, k.account, q.RunID)
		if err != nil {
			return nil, err
		}
	}
	line, err := e.queueLine(ctx, tx, k)
	if err != nil {
		return nil, err
	}
	var items []runner.PlanItem
	var waiting *Refusal
	for i, q := range requests {
		current, err := trainEligibility(ctx, tx, a, k, runs[i], line)
		var refusal *Refusal
		var why string
		switch {
		case err != nil:
			if !errors.As(err, &refusal) || refusal == nil {
				return nil, err
			}
			if refusal.HostNotReady {
				// This checkout belongs to one run. Leave its handover open
				// for a later assembly without tying up the other members.
				if _, err := tx.Exec(ctx, `UPDATE repo_land_requests
 SET train_id=NULL,lease_id=NULL,started_at=NULL,detail=$2 WHERE id=$1 AND status='landing'
 AND (train_id IS NOT NULL OR lease_id IS NOT NULL OR started_at IS NOT NULL OR detail<>$2)`, q.ID, refusal.Msg); err != nil {
					return nil, err
				}
				waiting = refusal
				continue
			}
			why = refusal.Msg
		case q.Step != current.Step || q.SHA != current.Item.Sha || !reflect.DeepEqual(q.Saved, current):
			why = "The handover no longer matches this run, approval or queue settings."
		case t.Phase == "reserved" && expected[q.RunID].SecondReview && !a.passed(ctx, t.Build.Train.Tip, "review:"+q.RunID):
			why = "Second review withdrawn."
		default:
			items = append(items, current.Item)
			continue
		}
		if err := cancelTrainRequests(ctx, tx, e.Now(), why, "id=$3", q.ID); err != nil {
			return nil, err
		}
	}
	if waiting != nil && len(items) == 0 {
		return nil, waiting
	}
	return items, nil
}

// A nil list stops this attempt. Refusals have already been recorded in
// the transaction. Database errors roll it back without blaming a member.
func (e *Engine) recheckTrain(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) ([]runner.PlanItem, error) {
	var items []runner.PlanItem
	var err error
	if t.Phase == "ready" || t.Phase == "reserved" {
		err = e.checkTrainRecords(ctx, tx, k, a, t)
	}
	if err == nil {
		items, err = e.eligibleTrainItems(ctx, tx, k, a, t)
	}
	var refusal *Refusal
	if err != nil && (!errors.As(err, &refusal) || refusal == nil) {
		return nil, err
	}
	if err == nil && len(items) > 0 && (t.Phase == "assembling" || len(items) == len(t.Build.Train.Items)) {
		return items, nil
	}
	if t.Phase == "ready" && t.Lease != "" {
		// No reservation has been published yet.
		if _, err := tx.Exec(ctx, "DELETE FROM repo_land_leases WHERE id=$1 AND train_id=$2", t.Lease, t.ID); err != nil {
			return nil, err
		}
	}
	if refusal != nil {
		if t.Phase == "assembling" && refusal.HostNotReady {
			return nil, t.step(ctx, tx, "assembling", refusal.Msg, e.Now())
		}
		return nil, t.abort(ctx, tx, refusal.Msg, refusal.HostNotReady, e.Now())
	}
	return nil, t.abort(ctx, tx, "train membership changed, rebuild and repeat every check", len(items) > 0, e.Now())
}

func cancelTrainRequests(ctx context.Context, tx pgx.Tx, now time.Time, why, where string, args ...any) error {
	return recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests SET status='canceled',finished_at=$1,detail=$2
 WHERE status='landing' AND `+where, append([]any{now, why}, args...)...)
}

// Only requests transitioned by this statement get an event and wakeup.
// Each caller supplies a fixed update with all values bound as parameters.
func recordTrainRefusals(ctx context.Context, tx pgx.Tx, update string, args ...any) error {
	rows, err := tx.Query(ctx, `WITH refused AS (
 `+update+` RETURNING account_id,run_id,step,finished_at,detail)
 INSERT INTO workflow_run_events(account_id,run_id,step,kind,at,text)
 SELECT account_id,run_id,step,'land_refused',finished_at,detail FROM refused RETURNING run_id::text`, args...)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(id)); err != nil {
			return err
		}
	}
	return nil
}
