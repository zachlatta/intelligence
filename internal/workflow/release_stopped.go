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

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A release that stopped after it was sent keeps its lease until the owner clears it (resolveLandLease).
// For that they need to know what the branch and CI say now. A release host is asked, through the same
// evidence, every few minutes for /queue and again as the owner clears it.

const (
	// StoppedNow begins the names in repo_merge_trains.release_samples of what was read of a release since
	// it stopped: now:current, now:contains and now:ci:<job>. The others are what its watch saw.
	StoppedNow = "now:"
	// StoppedLookStands is how long such a reading says anything of now.
	StoppedLookStands = 10 * time.Minute
	// stoppedLookEvery leaves most of the calls that GitHub answers without a login to others.
	stoppedLookEvery = 3 * time.Minute
)

// askOfStopped asks what the branch and CI say of the release that holds the lease v.resolving, if one does.
func (v *trainEvidence) askOfStopped(ctx context.Context, tx pgx.Tx, ask func(string, hostclient.TrainInspection)) error {
	rows, err := tx.Query(ctx, "SELECT "+releaseColumns+" FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND release_lease=$3 AND state='releasing'",
		v.k.account, v.k.repo, v.resolving)
	if err != nil {
		return err
	}
	held, err := pgx.CollectRows(rows, readRelease)
	if err != nil {
		return err
	}
	for _, t := range held {
		tip := t.Build.Train.Tip
		if !commitRe.MatchString(tip) {
			continue
		}
		v.to = tip
		ask("contains", hostclient.TrainInspection{Kind: "contains", Head: tip})
		for _, name := range t.Build.Post {
			if strings.HasPrefix(name, "ci:") {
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
// that did not come is saved as unknown. With no host to ask, what is saved gets too old to stand.
func (e *Engine) lookAtStopped(ctx context.Context, k queueRepo, a trainAuthority, id string) error {
	var lease string
	var last *time.Time
	err := e.p.QueryRow(ctx, `SELECT l.id::text,(t.release_samples->$4::text->>'At')::timestamptz FROM repo_merge_trains t
 JOIN repo_land_leases l ON l.id=t.release_lease
 WHERE t.id=$1 AND t.account_id=$2 AND t.repo=$3 AND t.state='releasing' AND t.release_phase='stopped'`, id, k.account, k.repo, StoppedNow+"current").Scan(&lease, &last)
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
