package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

func (a trainAuthority) bound(k queueRepo, version string) bool {
	if a.signer == nil || a.signer.Member {
		return false
	}
	t := a.signer.Target
	return t.Valid() && t.Account == k.account && t.Repo == k.repo && t.Version == version && t.Host == a.host.Name &&
		t.Repo == a.host.Remote && t.Branch == a.host.Rules.Branch && t.Lane == a.host.Rules.Lane &&
		t.PolicyDigest == runner.TrainDigest(a.host.Rules)
}

func (a trainAuthority) destination(host string, member bool) *fleet.TrainSigner {
	if a.signer == nil {
		return nil
	}
	if !member {
		if b, ok := a.on(host); ok {
			return b.signer
		}
		return nil
	}
	want := a.signer.Target
	want.Host = host
	if s := a.members[host]; s != nil && s.Member && s.Target == want {
		return s
	}
	return nil
}

// Inspection nonces belong to a single live collector. After a restart
// the new collector obtains new observations instead of trusting old ones.
func (e *Engine) inspectTrain(ctx context.Context, k queueRepo, a trainAuthority, q trainQuestion) trainSample {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	signer := a.destination(q.host, q.arg.Kind == "member")
	if signer == nil || !a.bound(k, e.Version) || a.sampling == nil {
		return trainSample{}
	}
	arg := hostclient.TrainArgs{Protocol: 1, Attempt: 1, Target: signer.Target, Op: "inspect", Inspect: &q.arg, InputDigest: runner.TrainDigest(q.arg)}
	var id string
	defer func() { a.sampling.inspect.Delete(id) }()
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&arg.Epoch); err != nil {
			return err
		}
		raw, err := json.Marshal(arg)
		if err != nil {
			return err
		}
		c, err := signer.EnqueueTrainTx(ctx, tx, raw, e.Now(), nil)
		if err != nil {
			return err
		}
		id = c.ID
		a.sampling.inspect.Store(id, arg.Digest())
		return nil
	})
	if err != nil {
		return trainSample{}
	}
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return trainSample{}
		case <-tick.C:
			c, err := e.reg.Command(ctx, id)
			if err != nil || c.Host != q.host || c.Kind != hostclient.MergeQueueReleaseKind || !c.ExpiresAt.After(e.Now()) {
				return trainSample{}
			}
			if !c.Finished() {
				continue
			}
			r, err := hostclient.DecodeTrainResult(c.Result, id, arg)
			if err != nil || c.Status != hostclient.CommandSucceeded || r.Observation == nil || c.FinishedAt.IsZero() || c.FinishedAt.Before(c.CreatedAt) || !c.FinishedAt.Before(c.ExpiresAt) {
				return trainSample{}
			}
			// Only the server clock bounds the age of received evidence.
			v := r.Observation
			return trainSample{Head: v.Head, Result: v.Result, At: c.FinishedAt}
		}
	}
}

// SignTrain signs a command as it goes to its host, each time it goes. What it starts is allowed now, and
// not only when it was queued: new work needs releases to be on and every change in it to still be approved.
func (e *Engine) SignTrain(ctx context.Context, c fleet.Command, w *hostclient.Command) error {
	if w == nil || c.Host == "" || c.Kind != hostclient.MergeQueueReleaseKind {
		return ErrNotFound
	}
	arg, err := hostclient.DecodeTrainArgs(c.Args)
	if err != nil {
		return ErrNotFound
	}
	k := queueRepo{arg.Target.Account, arg.Target.Repo}
	a, ok := e.binding(k)
	member := arg.Inspect != nil && arg.Inspect.Kind == "member"
	signer := a.destination(c.Host, member)
	if !ok || !a.bound(k, e.Version) || signer == nil || a.sampling == nil || c.ID != w.ID || c.Attempts != w.Attempt {
		return ErrNotFound
	}
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if arg.Inspect == nil {
			return e.trainCommandStands(ctx, tx, k, c, arg)
		}
		// A question of the server's own is only a read, and is asked in every mode as the owner settles
		// a lease.
		if err := e.commandLive(ctx, tx, k, c); err != nil {
			return err
		}
		if digest, ok := a.sampling.inspect.Load(c.ID); !ok || digest != arg.Digest() {
			return ErrNotFound
		}
		if member {
			i := arg.Inspect
			var valid bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_runs r LEFT JOIN containers n ON n.run_id=r.id AND n.current
 WHERE r.account_id=$1 AND r.id=$2 AND r.host=$3 AND r.finished_at IS NULL
 AND ((r.runtime='paseo' AND r.workspace_id=$4 AND $4<>'') OR (r.runtime='container' AND n.generation=$5 AND $5>0)))`,
				k.account, i.RunID, c.Host, i.Workspace, i.Generation).Scan(&valid); err != nil || !valid {
				return ErrNotFound
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return signer.Sign(arg, w)
}

// CheckTrainStep says whether host may start the next check of command, a triage, which runs the changes'
// code several times: by the same rules as the command itself when it was sent.
func (e *Engine) CheckTrainStep(ctx context.Context, account int64, host, command string, claim hostclient.TrainClaim) error {
	if !e.releasesBound() || !uuidRe.MatchString(command) {
		return ErrNotFound
	}
	c, err := e.reg.Command(ctx, command)
	if err != nil || c.Kind != hostclient.MergeQueueReleaseKind || c.Host != host {
		return ErrNotFound
	}
	arg, err := hostclient.DecodeTrainArgs(c.Args)
	k := queueRepo{account, arg.Target.Repo}
	a, _ := e.binding(k)
	if err != nil || arg.Op != "triage" || arg.Target.Account != account || claim.Lease != "" || claim.Digest != arg.Digest() ||
		!a.bound(k, e.Version) || a.destination(host, false) == nil {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.trainCommandStands(ctx, tx, k, c, arg) })
}

// commandLive refuses a command that is over, or whose host may not have it now.
func (e *Engine) commandLive(ctx context.Context, tx pgx.Tx, k queueRepo, c fleet.Command) error {
	var valid bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commands c JOIN host_status h ON h.name=c.host
 JOIN host_keys i ON i.host=c.host AND i.account_id=$1 WHERE c.host=$2 AND c.id=$3 AND c.kind=$4
 AND c.attempts=$5 AND c.args=$6::jsonb AND c.status IN ('sent','running') AND c.expires_at>$7
 AND h.client_version=$8 AND available AND NOT ephemeral AND NOT intermittent AND NOT draining AND NOT archived)`,
		k.account, c.Host, c.ID, c.Kind, c.Attempts, c.Args, e.Now(), e.Version).Scan(&valid); err != nil || !valid {
		return ErrNotFound
	}
	return nil
}

// trainCommandStands refuses c, a release's command, unless it may start now. It holds the settings, so the
// mode, the release's phase and its changes are looked at as one: a stop comes before it or after it. A push
// that was sent already is the exception, since its host is only asked again how it ended.
func (e *Engine) trainCommandStands(ctx context.Context, tx pgx.Tx, k queueRepo, c fleet.Command, arg hostclient.TrainArgs) error {
	if _, err := readQueueSettings(ctx, tx, k); err != nil {
		return err
	}
	a, gate, err := e.releases(ctx, tx, k)
	if err != nil {
		return err
	}
	if gate == ReleasesOff || gate != ReleasesLand && arg.Op != "push" {
		return ErrNotFound
	}
	if err := e.commandLive(ctx, tx, k, c); err != nil {
		return err
	}
	var valid bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_merge_trains WHERE account_id=$1 AND repo=$2
 AND id=$3 AND command_id=$4 AND state='releasing' AND release_epoch=$5 AND release_attempt=$6
 AND inputs=$7 AND host=$8 AND release_until>$9 AND (release_phase='checking' AND $10::uuid IS NULL
 OR (release_phase IN ('pushing','uncertain') OR release_phase='reserved' AND $11) AND release_lease=$10))`,
		k.account, k.repo, arg.TrainID, c.ID, arg.Epoch, arg.Attempt, arg.InputDigest, c.Host, e.Now(), nullUUID(arg.Lease), gate == ReleasesLand).Scan(&valid); err != nil || !valid {
		return ErrNotFound
	}
	if arg.Op == "push" {
		return nil // its claim looks at the changes once more (authorizeTrain)
	}
	on, ok := a.on(c.Host)
	if !ok {
		return ErrNotFound
	}
	return e.membersStand(ctx, tx, k, on, arg.TrainID, commandRuns(arg), arg.Op == "assemble" && arg.Attempt == 1)
}

func outcomeRuns(items []runner.PlanOutcome) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.RunID)
	}
	return out
}

func commandRuns(arg hostclient.TrainArgs) []string {
	if arg.Build != nil {
		return outcomeRuns(arg.Build.Train.Items)
	}
	return itemRuns(arg.Items)
}

func (e *Engine) trainCommandDone(ctx context.Context, c fleet.Command) error {
	arg, err := hostclient.DecodeTrainArgs(c.Args)
	if err != nil || arg.Inspect != nil {
		return nil
	}
	k := queueRepo{arg.Target.Account, arg.Target.Repo}
	if a, _ := e.binding(k); a.bound(k, e.Version) && a.sampling != nil && a.lifetime != nil && a.workers != nil {
		a.sampling.spawn(a.workers, func() {
			_ = e.scheduleTrains(a.lifetime, k, a)
		})
	}
	return nil
}

func (t releaseTrain) prior() any {
	if t.Attempt == 1 {
		return nil
	}
	return t.ID
}

var errTrainInputsChanged = errors.New("release inputs changed")

// The command digest covers its payload. This second digest pins the
// database identities that are deliberately not exposed to a host.
func trainInputs(ctx context.Context, tx pgx.Tx, k queueRepo, t releaseTrain, items []runner.PlanItem) (map[string]int64, string, error) {
	ids := map[string]int64{}
	var members []any
	var runs []string
	for _, it := range items {
		runs = append(runs, it.RunID)
	}
	if len(items) == 0 {
		for _, it := range t.Build.Train.Items {
			runs = append(runs, it.RunID)
		}
	}
	for _, run := range runs {
		var id int64
		var data string
		err := tx.QueryRow(ctx, `SELECT q.id,jsonb_build_array(q.run_id,q.step,q.sha,q.handover,q.train_id,q.lease_id,i.priority_rank,
 (SELECT max(id) FROM repo_queue_events WHERE account_id=$1 AND repo=$2 AND (kind IN ('stopped','started','settings') OR run_id=q.run_id)))::text
 FROM repo_land_requests q LEFT JOIN repo_queue_items i ON i.run_id=q.run_id
 WHERE q.account_id=$1 AND q.repo=$2 AND q.run_id=$3 AND q.status='landing' AND q.handover IS NOT NULL
 AND q.train_id IS NOT DISTINCT FROM $4`, k.account, k.repo, run, t.assignment(len(items) > 0)).Scan(&id, &data)
		if errors.Is(err, pgx.ErrNoRows) || ids[run] != 0 {
			return nil, "", errTrainInputsChanged
		}
		if err != nil {
			return nil, "", err
		}
		ids[run] = id
		members = append(members, []any{id, data})
	}
	return ids, runner.TrainDigest([]any{k.account, k.repo, t.ID, t.Attempt, t.Lease, t.Build, t.Proof, items, members}), nil
}

func (t releaseTrain) assignment(assemble bool) any {
	if assemble {
		return t.prior()
	}
	return t.ID
}

func (e *Engine) enqueueTrain(ctx context.Context, tx pgx.Tx, a trainAuthority, job trainCheck) error {
	if a.signer == nil {
		return ErrNotFound
	}
	t := job.train
	pin := a.signer.Target
	k := queueRepo{pin.Account, pin.Repo}
	if !a.bound(k, e.Version) || evidence(ctx).k != k {
		return ErrNotFound
	}
	_, digest, err := trainInputs(ctx, tx, k, t, job.items)
	if err != nil {
		return err
	}
	arg := hostclient.TrainArgs{Protocol: 1, Target: pin, Attempt: t.Attempt, TrainID: t.ID, Epoch: job.epoch, InputDigest: digest}
	switch t.Phase {
	case "assembling":
		arg.Op, arg.Items = "assemble", job.items
	case "testing":
		arg.Op, arg.Build = "test", &t.Build
	case "triage":
		arg.Op, arg.Build, arg.Proof = "triage", &t.Build, &t.Proof
	case "reserved":
		arg.Op, arg.Build, arg.Proof, arg.Lease = "push", &t.Build, &t.Proof, t.Lease
	default:
		return ErrNotFound
	}
	raw, err := json.Marshal(arg)
	if err != nil {
		return err
	}
	if len(raw) > hostclient.MaxTrainArgsBytes {
		if t.Phase == "reserved" {
			return t.abort(ctx, tx, "dispatch exceeds the host byte limit", true, e.Now())
		}
		return t.step(ctx, tx, t.Phase, "release command exceeds the host byte limit", e.Now())
	}
	var deadline *time.Time
	if t.retrying() {
		deadline = t.Until
	}
	c, err := a.signer.EnqueueTrainTx(ctx, tx, raw, e.Now(), deadline)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET command_id=$2,inputs=$3,release_epoch=$4,
 release_until=CASE WHEN release_phase='reserved' THEN release_until ELSE $5 END
 WHERE id=$1 AND state='releasing' AND account_id=$6 AND repo=$7 AND host=$8
 AND (release_phase='checking' AND release_epoch=$4 OR release_phase='reserved' AND release_lease=$9)`,
		t.ID, c.ID, digest, job.epoch, c.ExpiresAt, k.account, k.repo, pin.Host, nullUUID(t.Lease))
	if err != nil || tag.RowsAffected() != 1 || !evidence(ctx).fresh(e.Now()) {
		return errNoObservation
	}
	return nil
}

func (e *Engine) boundCommand(ctx context.Context, tx pgx.Tx, a trainAuthority, t releaseTrain) (fleet.Command, hostclient.TrainArgs, error) {
	var c fleet.Command
	var arg hostclient.TrainArgs
	if a.signer == nil || t.Command == "" || t.Until == nil {
		return c, arg, ErrNotFound
	}
	pin := a.signer.Target
	k := queueRepo{pin.Account, pin.Repo}
	err := tx.QueryRow(ctx, `SELECT id::text,host,kind,args,status,attempts,result,expires_at FROM commands
 WHERE id=$1 AND host=$2 AND kind=$3 FOR UPDATE`, t.Command, pin.Host, hostclient.MergeQueueReleaseKind).
		Scan(&c.ID, &c.Host, &c.Kind, &c.Args, &c.Status, &c.Attempts, &c.Result, &c.ExpiresAt)
	if err != nil {
		return c, arg, err
	}
	arg, err = hostclient.DecodeTrainArgs(c.Args)
	if err != nil || arg.Target != pin || arg.TrainID != t.ID || arg.Epoch != t.Epoch || arg.Lease != t.Lease ||
		arg.Attempt != t.Attempt || arg.InputDigest != t.Inputs || !a.bound(k, e.Version) ||
		arg.Build != nil && !reflect.DeepEqual(*arg.Build, t.Build) || arg.Proof != nil && !reflect.DeepEqual(*arg.Proof, t.Proof) ||
		arg.Op != "push" && !t.Until.Equal(c.ExpiresAt) {
		return c, arg, ErrNotFound
	}
	_, digest, err := trainInputs(ctx, tx, k, t, arg.Items)
	if err != nil {
		return c, arg, err
	}
	if digest != t.Inputs {
		return c, arg, errTrainInputsChanged
	}
	return c, arg, nil
}

func equalPlanItems(a, b []runner.PlanItem) bool {
	return slices.EqualFunc(a, b, equalPlanItem)
}

func (e *Engine) consumeCheck(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain) error {
	if ok, err := e.trainOnline(ctx, tx, k, a); err != nil || !ok {
		return err
	}
	c, arg, err := e.boundCommand(ctx, tx, a, t)
	if errors.Is(err, errTrainInputsChanged) {
		return t.abort(ctx, tx, "inputs changed, repeat checks", true, e.Now())
	}
	if err != nil {
		return err
	}
	if !c.Finished() {
		return e.leaveWithdrawn(ctx, tx, k, a, t, arg)
	}
	if !c.ExpiresAt.After(e.Now()) {
		return e.timeUp(ctx, tx, k, a, t)
	}
	if t.Phase = trainOpPhase[arg.Op]; t.Phase == "" {
		return ErrNotFound
	}
	result, err := hostclient.DecodeTrainResult(c.Result, c.ID, arg)
	if err != nil || c.Status != hostclient.CommandSucceeded {
		// Retire this claim but keep its command and deadline for backoff.
		if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET release_epoch=NULL WHERE id=$1", t.ID); err != nil {
			return err
		}
		if t.Phase == "triage" {
			// The host may have stopped because a change left. That is no try of the others.
			if items, err := e.recheckTrain(ctx, tx, k, a, t); err != nil || len(items) == 0 {
				return err
			}
			// It says no more than that it failed. The next one waits like any other retry.
			return t.unjudged(ctx, tx, k, nil, false, e.Now())
		}
		return t.step(ctx, tx, t.Phase, "waiting to retry unavailable worker evidence", e.Now())
	}
	if result.Failure != "" {
		// The worker ran and reached no verdict: counted, and capped, like the local worker's.
		if !evidence(ctx).fresh(e.Now()) {
			return errNoObservation
		}
		if result.Failure == "line" {
			return t.waitForLine(ctx, tx, e.Now())
		}
		return t.unjudged(ctx, tx, k, itemRuns(arg.Items), false, e.Now())
	}
	t.assembly = arg.Items
	items, err := e.recheckTrain(ctx, tx, k, a, t)
	if err != nil || len(items) == 0 {
		return err
	}
	b := t.Build
	var ids map[string]int64
	if arg.Op == "assemble" {
		if result.Plan == nil || !equalPlanItems(items, arg.Items) {
			return t.abort(ctx, tx, "assembly inputs changed", true, e.Now())
		}
		ids, _, err = trainInputs(ctx, tx, k, t, items)
		if err != nil {
			return err
		}
		b = runner.TrainBuild{Out: result.Plan.Out}
		if result.Build != nil {
			b = *result.Build
		}
	}
	head, err := evidence(ctx).current()
	if err != nil {
		return err
	}
	if head != b.Train.Base && (result.Plan == nil || result.Plan.Base != head) {
		return t.abort(ctx, tx, "base moved, repeat checks", true, e.Now())
	}
	var p runner.TrainProof
	var id, reason string
	if result.Proof != nil {
		p = *result.Proof
	}
	if result.Triage != nil {
		id, reason = result.Triage.RunID, result.Triage.Code
	}
	if !evidence(ctx).fresh(e.Now()) || !c.ExpiresAt.After(e.Now()) {
		return errNoObservation
	}
	return e.finishTrainJob(ctx, tx, k, t, b, p, id, reason, nil, ids)
}

// leaveWithdrawn ends t's step, which its host still has, once a change in it may not be in a release any
// more: the others start again without it, instead of after a result that counts for nothing. A wait that
// ends by itself, as for a model's quota, ends no step.
func (e *Engine) leaveWithdrawn(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, t releaseTrain, arg hostclient.TrainArgs) error {
	err := e.membersStand(ctx, tx, k, a, t.ID, commandRuns(arg), arg.Op == "assemble" && arg.Attempt == 1)
	var no *Refusal
	if err == nil || !errors.As(err, &no) {
		return err
	}
	if t.Phase = trainOpPhase[arg.Op]; t.Phase == "" {
		return ErrNotFound
	}
	t.assembly = arg.Items
	if items, err := e.recheckTrain(ctx, tx, k, a, t); err != nil || len(items) == 0 {
		return err
	}
	return t.abort(ctx, tx, "a change left the release, repeat checks", true, e.Now())
}

func (e *Engine) consumeSend(ctx context.Context, tx pgx.Tx, a trainAuthority, t releaseTrain) (bool, error) {
	c, arg, err := e.boundCommand(ctx, tx, a, t)
	if err != nil || c.Status != hostclient.CommandSucceeded || arg.Op != "push" {
		return false, nil
	}
	r, err := hostclient.DecodeTrainResult(c.Result, c.ID, arg)
	if err != nil || r.Push == nil {
		return false, nil
	}
	switch r.Push.Result {
	case "unsent":
		return true, t.abort(ctx, tx, "verified unsent, rebuild and repeat checks", true, e.Now())
	case "sent":
		_, err := tx.Exec(ctx, `INSERT INTO repo_merge_train_steps(train_id,account_id,kind,ok,detail,at)
 SELECT id,account_id,'push',true,tip_sha,$2 FROM repo_merge_trains WHERE id=$1 AND NOT EXISTS
 (SELECT 1 FROM repo_merge_train_steps WHERE train_id=$1 AND kind='push')`, t.ID, e.Now())
		return false, err
	}
	return false, nil
}

func (e *Engine) ClaimTrain(ctx context.Context, account int64, host, command string, claim hostclient.TrainClaim) (hostclient.SignedTrainGrant, error) {
	var empty hostclient.SignedTrainGrant
	if !e.releasesBound() || !uuidRe.MatchString(command) || !uuidRe.MatchString(claim.Lease) {
		return empty, ErrNotFound
	}
	c, err := e.reg.Command(ctx, command)
	if err != nil || c.Kind != hostclient.MergeQueueReleaseKind || c.Host != host || c.Attempts != 1 || c.Finished() || !c.ExpiresAt.After(e.Now()) {
		return empty, ErrNotFound
	}
	arg, err := hostclient.DecodeTrainArgs(c.Args)
	k := queueRepo{account, arg.Target.Repo}
	a, on, gateErr := e.landingOn(ctx, k, host)
	if err != nil || gateErr != nil || !on || arg.Op != "push" || a.signer == nil || !a.bound(k, e.Version) || a.signer.Target != arg.Target ||
		claim.Digest != arg.Digest() || claim.Lease != arg.Lease {
		return empty, ErrNotFound
	}
	// The branch's rules and its commit once more, before the transaction that authorizes the send.
	if b, err := e.releaseBranch(ctx, a, arg.TrainID); err != nil || arg.Build == nil || b.Tip != arg.Build.Train.Base {
		why := "The branch moved since the release was tested."
		if err != nil {
			why = err.Error()
		}
		log.Printf("release %s: no push grant: %s", arg.TrainID, why)
		return empty, ErrNotFound
	}
	t, err := e.authorizeTrain(ctx, k, a, arg.TrainID, command, &claim)
	if err != nil || t.ID == "" || t.Command != command || !e.Now().Before(c.ExpiresAt) {
		return empty, ErrNotFound
	}
	g := runner.TrainGrant{Target: arg.Target, CommandID: command, Digest: claim.Digest, TrainID: t.ID, Epoch: t.Epoch,
		Lease: t.Lease, Base: t.Build.Train.Base, Tip: t.Build.Train.Tip, Expires: c.ExpiresAt}
	return a.signer.Grant(g)
}

func (e *Engine) ReleaseBundleURL(ctx context.Context, account int64, host, command, id string) (string, error) {
	if !e.releasesBound() || e.Bundles == nil || !uuidRe.MatchString(command) || !uuidRe.MatchString(id) {
		return "", ErrNotFound
	}
	c, err := e.reg.Command(ctx, command)
	if err != nil || c.Kind != hostclient.MergeQueueReleaseKind || c.Host != host || c.Attempts < 1 {
		return "", ErrNotFound
	}
	arg, err := hostclient.DecodeTrainArgs(c.Args)
	k := queueRepo{account, arg.Target.Repo}
	a, on, gateErr := e.landingOn(ctx, k, host)
	if err != nil || gateErr != nil || !on || arg.Op != "assemble" || !a.bound(k, e.Version) || a.signer == nil || a.signer.Target != arg.Target {
		return "", ErrNotFound
	}
	var key string
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if ok, err := e.trainOnline(ctx, tx, k, a); err != nil || !ok {
			return ErrNotFound
		}
		rows, err := tx.Query(ctx, "SELECT "+releaseColumns+` FROM repo_merge_trains WHERE account_id=$1 AND repo=$2
 AND host=$3 AND command_id=$4 AND id=$5 AND state='releasing' AND release_phase='checking' AND release_until>$6 FOR SHARE`,
			account, k.repo, host, command, arg.TrainID, e.Now())
		if err != nil {
			return err
		}
		t, err := pgx.CollectExactlyOneRow(rows, readRelease)
		if err != nil {
			return err
		}
		cmd, args, err := e.boundCommand(ctx, tx, a, t)
		if err != nil || cmd.Attempts < 1 || args.Digest() != arg.Digest() ||
			cmd.Status != hostclient.CommandSent && cmd.Status != hostclient.CommandRunning {
			return ErrNotFound
		}
		for _, it := range arg.Items {
			if it.Bundle != id {
				continue
			}
			return tx.QueryRow(ctx, `SELECT coalesce(b.object_key,p.object_key) FROM workflow_runs r
 JOIN signoff_changes s ON s.run_id=r.id AND s.sha=$4 AND s.approved_at IS NOT NULL
 LEFT JOIN repo_change_bundles b ON r.runtime='paseo' AND b.account_id=r.account_id AND b.id=$3 AND b.run_id=r.id
 AND b.host=r.host AND b.repo=$5 AND b.head=s.sha AND b.base=$6 AND b.size_bytes=$7 AND b.sha256=$8
 AND b.uploaded_at IS NOT NULL AND b.deleted_at IS NULL AND b.expires_at>$9
 LEFT JOIN run_artifacts p ON r.runtime='container' AND p.account_id=r.account_id AND p.id=$3 AND p.run_id=r.id
 AND p.host=r.host AND p.kind='bundle' AND p.head=s.sha AND p.base_commit=$6 AND p.bytes=$7 AND p.sha256=$8
 AND p.uploaded_at IS NOT NULL AND p.expires_at>$9
 WHERE r.id=$1 AND r.account_id=$2 AND r.finished_at IS NULL AND coalesce(b.object_key,p.object_key) IS NOT NULL
 AND s.id=(SELECT max(id) FROM signoff_changes WHERE run_id=r.id)`, it.RunID, account, id, it.Sha, k.repo, it.Base, it.Bytes, it.SHA256, e.Now()).Scan(&key)
		}
		return ErrNotFound
	})
	if err != nil || key == "" {
		return "", ErrNotFound
	}
	return e.Bundles.PresignGet(key, changeBundleURLTTL)
}
