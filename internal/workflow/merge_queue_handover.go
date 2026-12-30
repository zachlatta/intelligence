package workflow

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
)

// The authority belongs to one account and canonical repository. Only
// BindReleases supplies it, and it acts only while the owner's confirmation
// stands (releases). No grant API or client command can construct it.
type trainAuthority struct {
	sampling  *trainSampling
	signer    *fleet.TrainSigner
	members   map[string]*fleet.TrainSigner
	workers   *sync.WaitGroup
	lifetime  context.Context // service lifetime, independent of a reconciliation pass
	observe   func(context.Context, string, string) trainSample
	host      runner.TrainHost
	others    []trainBinding // the other hosts that may take a release over, in order
	since     time.Time
	binding   string // ReleaseSettings.Binding or ContainerReleaseBinding: what the owner confirms
	policy    string // ReleaseSettings.Policy or TrainDigest(land_rules)
	walled    bool   // its checks run where they can reach nothing of their host's user
	container bool   // dynamic DB-sealed V2 container train authority (zero RELEASE_* env vars)
	branch    string // base branch name for container authorities (keeps host.Rules untouched)
	wait      time.Duration
	budget    time.Duration
	head      func(context.Context, string) string                   // clean checkout, empty if unknown
	probe     func(context.Context, string, string) (string, string) // observed commit and verdict
}

func (a trainAuthority) branchName() string {
	if a.branch != "" {
		return a.branch
	}
	if a.host.Rules.Branch != "" {
		return a.host.Rules.Branch
	}
	return "main"
}

func (a trainAuthority) lane(k queueRepo) string {
	if a.host.Rules.Lane != "" {
		return a.host.Rules.Lane
	}
	if a.container {
		return k.repo
	}
	return ""
}

// trainBinding is one more host with its own release identity. It has the same repository, branch and
// policy as the authority's first host, and differs in nothing else.
type trainBinding struct {
	host   runner.TrainHost
	signer *fleet.TrainSigner
}

type handover struct {
	Step                             int
	Change, Approval, Entry, Control int64
	Since                            time.Time
	Host, Runtime, Orchestrator      string
	Item                             runner.PlanItem
}

func (h handover) equal(other handover) bool {
	return h.Step == other.Step && h.Change == other.Change && h.Approval == other.Approval &&
		h.Entry == other.Entry && h.Control == other.Control && h.Since.Equal(other.Since) &&
		h.Host == other.Host && h.Runtime == other.Runtime && h.Orchestrator == other.Orchestrator &&
		equalPlanItem(h.Item, other.Item)
}

func equalPlanItem(a, b runner.PlanItem) bool {
	return a.RunID == b.RunID && a.Sha == b.Sha && a.Base == b.Base && slices.Equal(a.Patch, b.Patch) &&
		a.ReviewDigest == b.ReviewDigest && a.Bundle == b.Bundle && a.Bytes == b.Bytes && a.SHA256 == b.SHA256 && a.SoloWhy == b.SoloWhy && a.ReviewedOn == b.ReviewedOn
}

// Keep the watchdog's continuation budget, but start a fresh idle interval
// on progress. Record a pause separately so a resume cannot erase it.
func (e *Engine) trainProgress(ctx context.Context, tx pgx.Tx, r run, paused bool) error {
	var open bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_requests
		WHERE run_id = $1 AND handover IS NOT NULL AND status = 'landing')`, r.ID).Scan(&open); err != nil || !open {
		return err
	}
	if paused {
		return e.event(ctx, tx, r, "train_paused", ptr(r.Step), nil, "The run paused after handing over its change.")
	}
	_, err := tx.Exec(ctx, "UPDATE workflow_runs SET idle_since = NULL WHERE id = $1", r.ID)
	return err
}

// Lock settings before member runs, runs in ID order before their requests.
// Discover the repository without a lock, then verify it under the run lock.
func (e *Engine) handToTrain(ctx context.Context, tx pgx.Tx, host, runID string, m Move) (string, error) {
	initial, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.host = $2", runID, host))
	if err != nil {
		return "", err
	}
	if !e.releasesBound() {
		return "", conflict("This server is not set up for the merge queue's releases.")
	}
	k, err := e.workerRepo(ctx, tx, initial)
	if err != nil {
		return "", err
	}
	if _, ok, err := e.authority(ctx, tx, k); err != nil {
		return "", err
	} else if !ok {
		return "", conflict("No release authority for this repository.")
	}
	a, err := e.queueEnabled(ctx, tx, k)
	if err != nil {
		return "", err
	}
	r, err := e.lockRun(ctx, tx, k.account, runID)
	if err != nil {
		return "", err
	}
	if r.Host != host {
		return "", ErrNotFound
	}
	if current, err := e.workerRepo(ctx, tx, r); err != nil {
		return "", err
	} else if current != k {
		return "", conflict("The run changed repositories.")
	}
	if serviceMoveFrom(ctx) || r.Orchestrator == "" || r.Orchestrator != callerAgentIDFrom(ctx) {
		return "", conflict("Only the current orchestrator may hand over a train change.")
	}
	if m.Move != "land" || m.Paused {
		return "", conflict("A train needs an active land step.")
	}
	if a.container {
		ready, err := e.hasEligibleContainerTrainHost(ctx, tx, k.account)
		if err != nil {
			return "", err
		}
		if !ready {
			return "", &Refusal{Conflict: true, HostNotReady: true, Msg: "Release host unavailable."}
		}
	} else {
		var found bool
		a, found, err = e.onlineHost(ctx, tx, k, a)
		if err != nil {
			return "", err
		}
		if !found {
			return "", &Refusal{Conflict: true, HostNotReady: true, Msg: "Release host unavailable."}
		}
	}
	if err := a.admits(ctx, tx, k, r); err != nil {
		return "", err
	}
	if err := mustPush(ctx, tx, r, runnerReportFrom(ctx).Head); err != nil {
		return "", err
	}
	if old, err := latestLandRequest(ctx, tx, r.ID); err != nil {
		return "", err
	} else if old != nil && old.open() {
		return "", conflict("A land is already in progress.")
	}
	if !a.container {
		if err := e.freshTrain(ctx, tx, trainSubject{k: k, member: runID}); err != nil {
			return "", &Refusal{Conflict: true, HostNotReady: true, Msg: "Waiting for fresh checkout evidence."}
		}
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
	if _, err := tx.Exec(ctx, `INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,requested_at,status,handover,detail)
 VALUES($1,$2,$3,$4,$5,$6,'landing',$7,'waiting for train assembly')`, r.Account, r.ID, k.repo, r.Step, h.Item.Sha, e.Now(), h); err != nil {
		return "", err
	}
	if runnerReportFrom(ctx).HasAgents {
		// A second review of the release takes an agent that is none of those the run has now.
		if err := recordStepAgents(ctx, tx, r); err != nil {
			return "", err
		}
	}
	return queuedText, e.event(ctx, tx, r, "land_requested", ptr(r.Step), nil, "Handed the signed change to the land service.")
}

// admits refuses r's change while a's checks run without a wall around them: they can read what the release
// host's user can read, so that host tests only the changes of its own runs, and of runs on the hosts that
// the owner named for it. A container run was given a wall of its own, and none of its code gets past it here.
func (a trainAuthority) admits(ctx context.Context, q rowQuerier, k queueRepo, r run) error {
	switch {
	case a.walled:
		return nil
	case r.Runtime != RuntimePaseo:
		return conflict("Container runs land the ordinary way while release checks run without a wall.")
	case r.Host == a.host.Name:
		return nil
	}
	var named bool
	if err := q.QueryRow(ctx, `SELECT coalesce((unwalled_host_allowlist->$3::text) ? $4::text, false) FROM repo_queue_settings WHERE account_id=$1 AND repo=$2`,
		k.account, k.repo, a.host.Name, r.Host).Scan(&named); err != nil {
		return err
	}
	if !named {
		return conflict("Runs from this host land the ordinary way while release checks run without a wall.")
	}
	return nil
}

// queueEnabled is k's setup, while its releases are on. It locks the settings, so that they stay on until
// tx ends.
func (e *Engine) queueEnabled(ctx context.Context, tx pgx.Tx, k queueRepo) (trainAuthority, error) {
	if _, err := readQueueSettings(ctx, tx, k); err != nil {
		return trainAuthority{}, err
	}
	a, gate, err := e.releases(ctx, tx, k)
	if err == nil && gate != ReleasesLand {
		err = conflict("Queue stopped or not opted in.")
	}
	return a, err
}

// runWait is the wait of one run, which the server knows by itself: for its model, for a place on its host,
// or for its way home. It is not missing evidence from a host: the run's change leaves its release, with its handover open, and the
// others go on.
type runWait struct{ refusal *Refusal }

func (w runWait) Error() string { return w.refusal.Msg }
func (w runWait) Unwrap() error { return w.refusal }

func runWaits(msg string) error {
	return runWait{&Refusal{Conflict: true, HostNotReady: true, Msg: msg}}
}

func knownWait(err error) bool {
	var w runWait
	return errors.As(err, &w)
}

// trainRecords is what the server itself knows of r's change: whether it may be in a release, and as what.
// This check runs with the run row held, before MoveRun can wake it and
// again during dispatch. A hold release, wake or approval creates no request.
// What speaks against the change comes before a wait that ends by itself: a run may wait and be withdrawn.
// With a wait, the handover is complete, except for a run on a devbox: that one names no change.
func trainRecords(ctx context.Context, tx pgx.Tx, a trainAuthority, k queueRepo, r run, line []queueChange) (handover, error) {
	h := handover{Step: r.Step, Host: r.Host, Runtime: r.Runtime, Orchestrator: r.Orchestrator, Since: a.since.UTC()}
	if a.since.IsZero() || (!a.container && (a.workers == nil || a.lifetime == nil || a.signer == nil && (a.observe == nil || a.head == nil || a.probe == nil))) {
		return h, conflict("Missing release authority.")
	}
	var ended, paused bool
	if err := tx.QueryRow(ctx, "SELECT finished_at IS NOT NULL, paused_at IS NOT NULL FROM workflow_runs WHERE id=$1", r.ID).Scan(&ended, &paused); err != nil {
		return h, err
	}
	var waits error
	switch {
	case ended:
		return h, conflict("Run ended (%s).", r.Status)
	case paused:
		return h, conflict("Run paused.")
	case r.Status == WaitingQuota:
		waits = runWaits("Waiting for model quota.")
	case r.Status == WaitingGateway:
		// The gateway's outage ends by itself and says nothing about the change, and it stops every V2
		// run at once: canceling would throw all their handovers away. A run at its model budget is
		// not like that: it needs its owner, and its handover ends below.
		waits = runWaits("Waiting for the Agent API gateway.")
	case r.Status == Queued && r.ResumeQueuedAt != nil:
		// A message waits for a place on its host (wakeRun), such as the one that another change left its
		// release. The run goes on by itself, and says nothing against the change.
		waits = runWaits("Waiting for room on the run's host.")
	case r.Status != Running:
		return h, conflict("Run status changed to %s.", r.Status)
	}
	if !onLandStep(r) || r.Def.Steps[r.Step].Kind != KindStep {
		return h, conflict("No active landing step.")
	}
	if r.Runtime == RuntimeContainer && waits == nil {
		// The one switch holds a V2 change also in a release, up to its push. V1's go on without it.
		if stopped, err := mergingStopped(ctx, tx, k.account); err != nil {
			return h, err
		} else if stopped {
			waits = runWaits(switchedOff)
		}
	}
	if wait, err := hasOpenModelWait(ctx, tx, r.ID); err != nil {
		return h, err
	} else if wait && waits == nil {
		waits = runWaits("Waiting for model quota.")
	}
	if !(a.walled && r.Runtime == RuntimeContainer) {
		if moving, err := goingHome(ctx, tx, r); err != nil {
			return h, err
		} else if moving {
			return h, runWaits("Waiting for the run to return from its devbox.")
		}
		if box, err := IsDevbox(ctx, tx, r.Host); err != nil {
			return h, err
		} else if box {
			return h, runWaits("Waiting for a permanent run host.")
		}
	}
	// Again for the host that this release is on now, which need not be the one it was handed to.
	if err := a.admits(ctx, tx, k, r); err != nil {
		return h, err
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
			h.Change = *c.change
			break
		}
	}
	if h.Change == 0 || h.Item.Sha == "" {
		return h, conflict("No current signed change in this repository.")
	}
	// PatchIDs omits built outputs and summarizes oversized changes. The
	// host also checks the actual changed paths before assembly and push.
	// V2 container runs record their signed file list in signoff_reviews.files
	// (with signoff_changes.patch empty), validated below once sign is known.
	v2ReviewFiles := a.container && r.Runtime == RuntimeContainer && len(h.Item.Patch) == 0
	if !v2ReviewFiles {
		if len(h.Item.Patch) == 0 {
			return h, conflict("Missing signed file list. Land the ordinary way.")
		}
		for _, entry := range h.Item.Patch {
			_, path, ok := strings.Cut(entry, " ")
			if !ok || path == "" || strings.HasPrefix(path, "(") && strings.HasSuffix(path, " files)") {
				return h, conflict("Incomplete signed file list. Land the ordinary way.")
			}
			if path == runner.EnvironmentFile {
				return h, conflict("%s", runner.EnvironmentLandReason)
			}
			if runner.IsWorkflowFile(path) {
				return h, conflict("%s", runner.WorkflowLandReason)
			}
		}
	}
	var sign int
	err := tx.QueryRow(ctx, `SELECT c.step, c.approved_event_id,
		(SELECT coalesce(max(id), 0) FROM workflow_run_events e
		 WHERE e.run_id = r.id AND ((e.to_step IS NOT NULL AND e.to_step IS DISTINCT FROM e.step)
		   OR e.kind IN ('train_paused', 'denied', 'ask', 'next', 'back', 'skip', 'done', 'fail', 'cancel',
		                 'signoff_approved', 'signoff_auto')))
		FROM workflow_runs r JOIN signoff_changes c ON c.run_id = r.id
		JOIN workflow_run_events approved ON approved.run_id = r.id AND approved.id = c.approved_event_id AND approved.step = c.step
		WHERE r.id = $1 AND c.id = $2 AND r.status = $5 AND r.finished_at IS NULL AND r.paused_at IS NULL
		  AND r.step = $3 AND c.created_at > $4 AND c.approved_at > $4 AND approved.at > $4
		  AND approved.kind IN ('signoff_approved', 'signoff_auto')
		  AND EXISTS (SELECT 1 FROM workflow_run_events x WHERE x.run_id = r.id AND x.to_step = r.step
		              AND x.kind IN ('next', 'skip') AND x.id > approved.id)
		FOR UPDATE OF c`, r.ID, h.Change, r.Step, a.since, r.Status).Scan(&sign, &h.Approval, &h.Entry)
	if errors.Is(err, pgx.ErrNoRows) {
		return h, conflict("Its sign-off is from before the owner turned landing on, or it is not at its landing step on it.")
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
	if v2ReviewFiles {
		review, err := reviewForLand(ctx, tx, r, h.Change)
		if err != nil {
			return h, err
		}
		if review.environmentChanged {
			return h, conflict("%s", runner.EnvironmentLandReason)
		}
		if len(review.paths) == 0 || review.digest != "" && !commitRe.MatchString(h.Item.Base) {
			return h, conflict("Incomplete signed file list. Land the ordinary way.")
		}
		h.Item.ReviewDigest = review.digest
		for _, path := range review.paths {
			if path == runner.EnvironmentFile {
				return h, conflict("%s", runner.EnvironmentLandReason)
			}
			if runner.IsWorkflowFile(path) {
				return h, conflict("%s", runner.WorkflowLandReason)
			}
		}
	}
	if r.Runtime == RuntimeContainer {
		if _, err := landAttested(ctx, tx, r, h.Item.Sha); err != nil {
			return h, err
		}
	}
	return h, waits
}

// trainEligibility is trainRecords, and what the hosts say of r's checkout and its gates.
// Walled container trains ask no host: the server's own records say it, and the bundles hold the commits.
// The gates and reviews count as they do for the same run's ordinary landing: landAttested has a V2 run's
// (trainRecords), and gateEvidence a V1 run's.
func trainEligibility(ctx context.Context, tx pgx.Tx, a trainAuthority, k queueRepo, r run, line []queueChange) (handover, error) {
	h, err := trainRecords(ctx, tx, a, k, r, line)
	if err != nil {
		return h, err
	}
	if a.container {
		if r.Runtime == RuntimeContainer {
			return h, nil
		}
		for _, i := range gatesBefore(r.Def, r.Step) {
			if verdict, err := gateEvidence(ctx, tx, k, r.ID, r.Def.Steps[i].ID, h.Item.Sha); err != nil {
				return h, err
			} else if verdict != "pass" {
				return h, conflict("The gate %q is not passed.", r.Def.Steps[i].Title)
			}
		}
		return h, nil
	}
	member := evidence(ctx).answers["member:"+r.ID]
	if head := member.Head; head == "" || member.Result != "pass" {
		return h, &Refusal{Conflict: true, HostNotReady: true, Msg: "Waiting for a clean checkout report."}
	} else if head != h.Item.Sha {
		return h, conflict("Change edited after sign-off.")
	}
	for _, i := range gatesBefore(r.Def, r.Step) {
		gate := evidence(ctx).answers[h.Item.Sha+":gate:"+r.ID+":"+r.Def.Steps[i].ID]
		if gate.Head != h.Item.Sha || gate.Result != "pass" && gate.Result != "fail" {
			return h, &Refusal{Conflict: true, HostNotReady: true, Msg: "Waiting for a required gate."}
		}
		if gate.Result != "pass" {
			return h, conflict("A required gate is missing.")
		}
	}
	return h, nil
}

func (a trainAuthority) passed(ctx context.Context, sha, name string) bool {
	v := evidence(ctx).answers[sha+":"+name]
	return sha != "" && v.Result == "pass" && v.Head == sha
}

func (e *Engine) checkTrainRecords(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) error {
	if _, err := e.queueEnabled(ctx, tx, k); err != nil {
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

// membersStand refuses once a change of runs, which are in the release id, may not be in it any more: by its
// approval, its handover, its run and the release's host a. It asks no host, so it can run as a command is
// sent. first: they may be in no release yet. A wait that ends by itself says nothing against a change, and
// leaves everything else about it to be checked; a run that moved to a devbox cannot be, so it is refused.
func (e *Engine) membersStand(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, id string, runs []string, first bool) error {
	held := map[string]run{}
	runs = slices.Sorted(slices.Values(runs)) // in ID order, like every other holder of several
	for _, id := range runs {
		r, err := e.lockRun(ctx, tx, k.account, id)
		if err != nil {
			return err
		}
		held[id] = r
	}
	rows, err := tx.Query(ctx, `SELECT q.id, q.run_id::text, q.sha, coalesce(q.lease_id::text, ''), q.step, q.handover FROM repo_land_requests q
		WHERE q.account_id = $1 AND q.repo = $2 AND q.handover IS NOT NULL AND q.status = 'landing' AND q.run_id = ANY($3::uuid[])
		  AND (q.train_id = $4 OR q.train_id IS NULL AND $5) ORDER BY q.id`, k.account, k.repo, runs, id, first)
	if err != nil {
		return err
	}
	requests, err := pgx.CollectRows(rows, pgx.RowToStructByPos[trainRequest])
	if err != nil {
		return err
	}
	if len(runs) == 0 || len(requests) != len(held) || len(held) != len(runs) {
		return conflict("A change left the release.")
	}
	line, err := e.queueLine(ctx, tx, k)
	if err != nil {
		return err
	}
	for _, q := range requests {
		current, err := trainRecords(ctx, tx, a, k, held[q.RunID], line)
		var refusal *Refusal
		if err != nil && (!errors.As(err, &refusal) || !refusal.HostNotReady) {
			return err
		}
		if q.Step != current.Step || q.SHA != current.Item.Sha || !q.Saved.equal(current) {
			return conflict("The handover no longer matches this run, approval or queue settings.")
		}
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
	const candidates = ` FROM repo_land_requests q LEFT JOIN repo_queue_items i ON i.run_id = q.run_id
		WHERE q.account_id = $1 AND q.repo = $2 AND q.handover IS NOT NULL AND q.status = 'landing'
		  AND (q.train_id = $3 OR (q.train_id IS NULL AND $4))`
	args := []any{k.account, k.repo, t.ID, assembling && t.Attempt == 1}
	rows, err := tx.Query(ctx, "SELECT q.id, q.run_id::text"+candidates+
		" ORDER BY i.priority_rank NULLS LAST, q.id LIMIT $5", append(args, maxQueueItems)...)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		ID    int64
		RunID string
	}
	selected, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
	if err != nil {
		return nil, err
	}
	// A completed assembly covers only the members assigned to that
	// command. Unassigned requests may still be waiting for a checkout.
	if len(t.assembly) != 0 {
		assigned := make(map[string]bool, len(t.assembly))
		for _, it := range t.assembly {
			assigned[it.RunID] = true
		}
		selected = slices.DeleteFunc(selected, func(q candidate) bool { return !assigned[q.RunID] })
		if len(selected) != len(assigned) {
			return nil, errNoObservation
		}
	}
	slices.SortFunc(selected, func(x, y candidate) int { return strings.Compare(x.RunID, y.RunID) })
	ids := make([]int64, 0, len(selected))
	runs := make(map[string]run, len(selected))
	for _, q := range selected {
		r, err := e.lockRun(ctx, tx, k.account, q.RunID)
		if err != nil {
			return nil, err
		}
		runs[q.RunID] = r
		ids = append(ids, q.ID)
	}
	rows, err = tx.Query(ctx, `SELECT q.id, q.run_id::text, q.sha, coalesce(q.lease_id::text, ''), q.step, q.handover`+
		candidates+" AND q.id = ANY($5) ORDER BY i.priority_rank NULLS LAST, q.id FOR UPDATE OF q", append(args, ids)...)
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
	for _, q := range requests {
		if _, ok := runs[q.RunID]; !ok {
			return nil, conflict("The request changed runs.")
		}
		if !assembling && (q.SHA != expected[q.RunID].Sha || q.Lease != t.Lease ||
			q.Saved.Item.RunID != q.RunID || q.Saved.Step != q.Step || q.Saved.Item.Sha != q.SHA) {
			return nil, conflict("Stored request does not match the train.")
		}
	}
	line, err := e.queueLine(ctx, tx, k)
	if err != nil {
		return nil, err
	}
	var items []runner.PlanItem
	var waiting error
	for _, q := range requests {
		current, err := trainEligibility(ctx, tx, a, k, runs[q.RunID], line)
		var refusal *Refusal
		var why string
		switch {
		case err != nil:
			if !errors.As(err, &refusal) || refusal == nil {
				return nil, err
			}
			if refusal.HostNotReady {
				if a.signer != nil && !knownWait(err) && (!assembling || len(t.assembly) != 0) {
					return nil, errNoObservation
				}
				// This wait belongs to one run. Leave its handover open
				// for a later assembly without tying up the other members.
				if _, err := tx.Exec(ctx, `UPDATE repo_land_requests
 SET train_id=NULL,lease_id=NULL,started_at=NULL,detail=$2 WHERE id=$1 AND status='landing'
 AND (train_id IS NOT NULL OR lease_id IS NOT NULL OR started_at IS NOT NULL OR detail<>$2)`, q.ID, refusal.Msg); err != nil {
					return nil, err
				}
				waiting = err
				continue
			}
			why = refusal.Msg
		case q.Step != current.Step || q.SHA != current.Item.Sha || !q.Saved.equal(current):
			why = "The handover no longer matches this run, approval or queue settings."
		case t.Phase == "reserved" && expected[q.RunID].SecondReview && !a.passed(ctx, t.Build.Train.Tip, "review:"+q.RunID):
			review := evidence(ctx).answers[t.Build.Train.Tip+":review:"+q.RunID]
			if review.Head != t.Build.Train.Tip || review.Result == "unknown" || review.Result == "" {
				return nil, errNoObservation
			}
			why = "Second review withdrawn."
		default:
			items = append(items, current.Item)
			continue
		}
		// No release looks here once it was sent, so this change is on no branch.
		if _, err := tx.Exec(ctx, "UPDATE repo_land_requests SET lease_id=NULL WHERE id=$1 AND status='landing'", q.ID); err != nil {
			return nil, err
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
	if refusal != nil && refusal.HostNotReady && !knownWait(err) && (t.Phase != "assembling" || len(t.assembly) != 0) && a.signer != nil {
		return nil, errNoObservation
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
