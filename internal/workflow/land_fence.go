package workflow

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/runner"
)

func (e *Engine) workerRepo(ctx context.Context, tx pgx.Tx, r run) (queueRepo, error) {
	if len(e.trains) == 0 {
		return queueRepo{}, nil
	}
	var origin string
	if err := tx.QueryRow(ctx, "SELECT coalesce(max(origin_url),'') FROM host_repositories WHERE host=$1 AND directory=$2", r.Host, r.Repo).Scan(&origin); err != nil {
		return queueRepo{}, err
	}
	repo, _ := repoIdentity(r.Repo, r.Host, origin)
	return queueRepo{r.Account, repo}, nil
}

// All owners lock repository then lane. Include older single-run leases
// from before the lane was recorded, and any watch still using the lane.
func lockLandLane(ctx context.Context, tx pgx.Tx, k queueRepo, lane string) error {
	for _, name := range []string{fmt.Sprintf("land:%d:%s", k.account, k.repo), fmt.Sprintf("lane:%d:%s", k.account, lane)} {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", name); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) landBusy(ctx context.Context, tx pgx.Tx, k queueRepo, lane string) (bool, error) {
	if lane == "" {
		return true, nil
	}
	if err := lockLandLane(ctx, tx, k, lane); err != nil {
		return true, err
	}
	repos := []string{k.repo}
	for other, a := range e.trains {
		if other.account == k.account && a.host.Rules.Lane == lane {
			repos = append(repos, other.repo)
		}
	}
	var busy bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_leases WHERE account_id=$1 AND (repo=ANY($2) OR release_lane=$3) AND released_at IS NULL)
 OR EXISTS(SELECT 1 FROM repo_merge_trains WHERE account_id=$1 AND (repo=ANY($2) OR release_lane=$3) AND state='releasing'
 AND release_phase IN ('reserved','pushing','uncertain','deploying','watching','stopped'))
 OR EXISTS(SELECT 1 FROM repo_deploy_verifications WHERE account_id=$1 AND repo=ANY($2) AND status='verifying')`, k.account, repos, lane).Scan(&busy)
	return busy, err
}

func (e *Engine) reserveWorker(ctx context.Context, tx pgx.Tx, k queueRepo, r run, c runner.LandCheck) error {
	a, bound := e.trains[k]
	if !bound {
		return nil
	}
	if err := lockLandLane(ctx, tx, k, a.host.Rules.Lane); err != nil {
		return err
	}
	if err := e.freshTrain(ctx, tx, trainSubject{k: k, member: r.ID}); err != nil {
		return conflict("Waiting for a fresh protected branch observation.")
	}
	v := evidence(ctx)
	busy, err := e.landBusy(ctx, tx, k, a.host.Rules.Lane)
	if err != nil {
		return err
	}
	if busy {
		// Keep the existing reservation until this transaction commits.
		// On an unchanged base only repeat the same instruction.
		var id, base, head string
		err := tx.QueryRow(ctx, `SELECT id::text,worker_base,worker_head FROM repo_land_leases
 WHERE account_id=$1 AND repo=$2 AND worker_run_id=$3 AND release_lane=$4 AND released_at IS NULL FOR UPDATE`,
			k.account, k.repo, r.ID, a.host.Rules.Lane).Scan(&id, &base, &head)
		if errors.Is(err, pgx.ErrNoRows) {
			return conflict("The land lease or deployment lane is occupied. Do not push.")
		}
		if err != nil {
			return err
		}
		history := v.answers["history"]
		if base == c.Base && head != c.Head || v.lease != id || v.from != base || v.to != head ||
			history.Head != c.Base || history.Result != "pass" {
			return conflict("Cannot rule out the earlier push. Check the protected branch before retrying.")
		}
		if _, err := tx.Exec(ctx, "UPDATE repo_land_leases SET released_at=$2 WHERE id=$1", id, e.Now()); err != nil {
			return err
		}
		if held, err := e.landBusy(ctx, tx, k, a.host.Rules.Lane); err != nil {
			return err
		} else if held {
			return conflict("The deployment lane is occupied. Do not push.")
		}
	}
	base, err := v.current()
	if err != nil || !c.Tested || !commitRe.MatchString(c.Head) || c.Head == c.Base || base != c.Base || c.Branch != a.host.Rules.Branch {
		return conflict("The protected branch or base changed. Do not push.")
	}
	now := e.Now()
	_, err = tx.Exec(ctx, `INSERT INTO repo_land_leases(account_id,repo,worker_run_id,worker_base,worker_head,release_lane,acquired_at,expires_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, k.account, k.repo, r.ID, c.Base, c.Head, a.host.Rules.Lane, now, now.Add(landTTL))
	return err
}

func (e *Engine) finishWorker(ctx context.Context, tx pgx.Tx, r run, l LandReport) error {
	k, err := e.workerRepo(ctx, tx, r)
	if err != nil {
		return err
	}
	a, bound := e.trains[k]
	if !bound {
		return nil
	}
	// Owner recovery holds the lane while recording member events.
	// Never wait on that lane while holding a member's run lock.
	var open bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_requests
 WHERE run_id=$1 AND handover IS NOT NULL AND status IN ('waiting','landing'))`, r.ID).Scan(&open); err != nil {
		return err
	}
	if open {
		return conflict("A run with an open train request cannot report a worker landing.")
	}
	if err := lockLandLane(ctx, tx, k, a.host.Rules.Lane); err != nil {
		return err
	}
	if err := e.freshTrain(ctx, tx, trainSubject{k: k, member: r.ID}); err != nil {
		return conflict("Waiting for fresh delivery evidence.")
	}
	head, err := evidence(ctx).current()
	if err != nil || head != l.Landed {
		return conflict("Cannot confirm the reported branch tip. The reservation stays held.")
	}
	tag, err := tx.Exec(ctx, `UPDATE repo_land_leases SET released_at=$6 WHERE account_id=$1 AND repo=$2 AND worker_run_id=$3
 AND worker_base=$4 AND worker_head=$5 AND released_at IS NULL`, k.account, k.repo, r.ID, l.Base, l.Landed, e.Now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return conflict("No matching worktree push reservation.")
	}
	return nil
}

// resolveLandLease is an explicit recovery through the existing owner
// settings action. The owner must first stop the queue and drain senders.
// A resolution releases only the named lease, never declares a push green,
// grants a permission, restarts the queue or authorizes a new dispatch.
func (e *Engine) resolveLandLease(ctx context.Context, actor QueueActor, c QueueSettingsChange) error {
	if actor.BotID != "" || actor.Username == "" {
		return forbidden("Only the queue owner may resolve a land lease.")
	}
	k := queueRepo{actor.Account, c.Repo}
	a, ok := e.trains[k]
	if !ok || a.host.Rules.Lane == "" {
		return ErrNotFound
	}
	why, err := queueWhy(c.Resolution)
	if err != nil {
		return err
	}
	if !c.SendersDrained || !uuidRe.MatchString(c.ResolveLease) || !commitRe.MatchString(c.ObservedTip) || why == "" ||
		c.Mode != nil || c.StopBotSlugs != nil || c.ReorderBotSlugs != nil || c.BotIDs != nil {
		return bad("Resolve a single lease with its observed tip, confirmation that all senders stopped and a reason.")
	}
	sub := trainSubject{k: k, resolving: c.ResolveLease}
	a, err = e.onlineHost(ctx, e.p, k, a)
	if err != nil {
		return err
	}
	ctx, err = e.sampleTrain(ctx, sub, a)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("Owner confirmed senders stopped for lease %s at %s. %s", c.ResolveLease, c.ObservedTip, why)
	return e.changeQueue(ctx, k, actor, "merge_queue.resolve_lease", "settings", "", text, func(tx pgx.Tx, s queueSettings) error {
		if !s.stopped {
			return conflict("Stop the queue before resolving a land lease.")
		}
		if err := lockLandLane(ctx, tx, k, a.host.Rules.Lane); err != nil {
			return err
		}
		now := e.Now()
		var train, worker, runID string
		var expired bool
		// A container lease acquired before binding has no lane. Only
		// consider it after expiry, with the same terminal evidence below.
		err := tx.QueryRow(ctx, `SELECT coalesce(train_id::text,''),coalesce(worker_run_id::text,''),coalesce(run_id::text,''),expires_at<=$5
 FROM repo_land_leases WHERE account_id=$1 AND repo=$2 AND id=$3 AND released_at IS NULL
 AND (release_lane=$4 OR (run_id IS NOT NULL AND coalesce(release_lane,'')='' AND expires_at<=$5)) FOR UPDATE`,
			k.account, k.repo, c.ResolveLease, a.host.Rules.Lane, now).Scan(&train, &worker, &runID, &expired)
		if errors.Is(err, pgx.ErrNoRows) {
			return conflict("That lease is no longer held here.")
		}
		if err != nil {
			return err
		}
		switch {
		case train != "":
			rows, err := tx.Query(ctx, "SELECT "+releaseColumns+` FROM repo_merge_trains
 WHERE id=$1 AND account_id=$2 AND repo=$3 AND release_lease=$4 AND state='releasing'
 AND (release_phase='stopped' OR (release_phase='uncertain' AND release_until<=$5 AND tip_sha<>$6))
 FOR UPDATE NOWAIT`, train, k.account, k.repo, c.ResolveLease, now, c.ObservedTip)
			var t releaseTrain
			if err == nil {
				t, err = pgx.CollectExactlyOneRow(rows, readRelease)
			}
			// NOWAIT can fail either on Query or while consuming rows.
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg != nil && pg.Code == "55P03" {
				return conflict("The train is in flight. Retry after observation.")
			}
			if errors.Is(err, pgx.ErrNoRows) {
				return conflict("This train still requires observation or is in flight.")
			}
			if err != nil {
				return err
			}
			if err := t.finishDelivery(ctx, tx, false, text, now); err != nil {
				return err
			}
			if err := t.step(ctx, tx, "blocked", text, now); err != nil {
				return err
			}
		case worker != "":
			if !expired {
				return conflict("The worktree reservation is still active.")
			}
		case runID != "":
			var terminal bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repo_land_requests q JOIN commands c ON c.id=q.command_id
 WHERE q.lease_id=$1 AND q.run_id=$2 AND q.status='uncertain' AND c.status IN ('failed','expired','succeeded')
 AND c.finished_at IS NOT NULL FOR UPDATE OF q,c)`, c.ResolveLease, runID).Scan(&terminal); err != nil {
				return err
			}
			if !terminal {
				return conflict("The single-run land is still active or has no terminal evidence.")
			}
		default:
			return conflict("Missing land owner.")
		}
		if err := e.freshTrain(ctx, tx, sub); err != nil {
			return conflict("Waiting for fresh lease evidence.")
		}
		if head, err := evidence(ctx).current(); err != nil || head != c.ObservedTip {
			return conflict("Cannot confirm the reviewed protected branch tip.")
		}
		_, err = tx.Exec(ctx, "UPDATE repo_land_leases SET released_at=$2 WHERE id=$1", c.ResolveLease, now)
		return err
	})
}
