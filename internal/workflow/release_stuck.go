package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// A release whose host went away as it pushed. Only that host knows how the push ended, and it may never
// come back; until somebody says, no change lands. The owner settles it here, by what the branch holds.

// stuckAfter is how long after the push's permission ended a release may be settled by hand. The broker
// takes no push after that end, and one it took before is over by then.
const stuckAfter = time.Minute

// MainTip says whether commit is in the history of repo's branch, read from the repository itself and with
// no credential. An error proves nothing.
type MainTip func(ctx context.Context, repo, branch, commit string) (contains bool, err error)

// ResolveStuckTrain settles an unknown push or a delivery whose host can no longer verify its range.
// Only the owner can, and only once the push can no longer be accepted. It never pushes: a release that is
// on the branch counts as delivered, and any other one is over, its changes free to be handed over again.
func (e *Engine) ResolveStuckTrain(ctx context.Context, a QueueActor, id, why string) error {
	if a.BotID != "" || a.Username == "" || a.SessionID == "" {
		return forbidden("only the owner settles a release, signed in in a browser")
	}
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	why, err := queueWhy(why)
	if err != nil {
		return err
	}
	k := queueRepo{account: a.Account}
	if err := e.p.QueryRow(ctx, "SELECT repo FROM repo_merge_trains WHERE id = $1 AND account_id = $2", id, a.Account).Scan(&k.repo); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	seen, err := e.stuckTrain(ctx, e.p, k, id, "")
	if err != nil {
		return err
	}
	if e.MainTip == nil {
		return conflict("This server cannot read the branch. Nothing was changed.")
	}
	b := seen.Build
	branch := b.Rules.Branch
	if branch == "" {
		if a, ok, _ := e.authority(ctx, e.p, k); ok {
			branch = a.branchName()
		} else {
			branch = "main"
		}
	}
	tip := b.Train.Tip
	if tip == "" {
		_ = e.p.QueryRow(ctx, "SELECT tip_sha FROM repo_merge_trains WHERE id = $1", id).Scan(&tip)
	}
	contains, err := e.MainTip(ctx, k.repo, branch, tip)
	if err != nil {
		return conflict("The branch could not be read. Nothing was changed. Try again.")
	}
	deploying := seen.Phase == "deploying"
	if deploying && !contains {
		return conflict("The branch no longer contains this delivery. Check the deployment.")
	}
	text := fmt.Sprintf("resolved by owner: commit %s not on %s after push host went away", shortSha(tip), branch)
	if contains {
		text = fmt.Sprintf("resolved by owner: commit %s is on %s", shortSha(tip), branch)
	}
	if why != "" {
		text += " (" + why + ")"
	}
	var online, watched bool
	var verifiedAt time.Time
	if contains {
		if online, err = e.stuckHostBack(ctx, e.p, k, b.Host); err != nil {
			return err
		}
		if online {
			// Ask the original host for this exact build outside the transaction.
			// A reconnect alone says nothing about the receipt on its disk.
			bound, _ := e.binding(k)
			on, _ := bound.on(b.Host)
			q := hostclient.TrainInspection{Kind: "range", Build: &b}
			var sample trainSample
			if on.signer != nil {
				sample = e.inspectTrain(ctx, k, on, trainQuestion{b.Host, q})
			} else {
				sample = on.localSample(ctx, "range", q, e.Now)
			}
			watched = sample.Result == "pass" && sample.Head == b.Train.Tip
			verifiedAt = sample.At
		}
		if deploying && watched {
			return conflict("The release host can still verify this delivery.")
		}
		if !watched {
			text += ". Nobody watched the deployment: check it yourself"
		}
	}
	return e.changeQueue(ctx, k, a, "merge_queue.resolve_stuck", "settings", "", text, withoutWhy(text, why), func(tx pgx.Tx, _ queueSettings) error {
		t, err := e.stuckTrain(ctx, tx, k, id, " FOR UPDATE OF t")
		if err != nil {
			return err
		}
		if t.Phase != seen.Phase || t.Lease != seen.Lease || t.Command != seen.Command || t.Epoch != seen.Epoch || runner.TrainDigest(t.Build) != runner.TrainDigest(b) {
			return conflict("The release moved on meanwhile. Reload the page.")
		}
		now := e.Now()
		if !contains {
			// Its changes are not told that they may be on the branch: it was read, and they are not.
			if _, err := tx.Exec(ctx, "UPDATE repo_land_requests SET lease_id = NULL WHERE train_id = $1 AND status = 'landing'", t.ID); err != nil {
				return err
			}
			return t.abort(ctx, tx, text, false, now)
		}
		if back, err := e.stuckHostBack(ctx, tx, k, b.Host); err != nil {
			return err
		} else if back != online {
			return conflict("The release's host came or went meanwhile. Reload the page.") // the record would say otherwise
		}
		if !deploying {
			if b.Rules.Watch != "" {
				if err := t.delivered(ctx, tx, now); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status = 'landed', base_sha = coalesce(nullif(base_sha,''), $2),
					landed_sha = coalesce(nullif(landed_sha,''), $3),
					land_range = coalesce(nullif(base_sha,''), $2) || '..' || coalesce(nullif(landed_sha,''), $3),
					pushed = true, finished_at = $4, detail = $5
					WHERE train_id = $1 AND status = 'landing'`, t.ID, b.Train.Base, tip, now, text); err != nil {
					return err
				}
				if err := t.release(ctx, tx, now); err != nil {
					return err
				}
				return t.step(ctx, tx, "closed", text, now)
			}
		}
		if watched {
			if now.Before(verifiedAt) || now.Sub(verifiedAt) > 15*time.Second {
				return conflict("The release check is stale. Try again.")
			}
			return nil
		}
		if err := stopRelease(ctx, tx, k, text, now); err != nil {
			return err
		}
		if err := t.finishDelivery(ctx, tx, false, text, now); err != nil {
			return err
		}
		if err := t.release(ctx, tx, now); err != nil {
			return err
		}
		return t.step(ctx, tx, "closed", text, now)
	})
}

// stuckHostBack checks the current version and signing stream. The range is checked separately.
func (e *Engine) stuckHostBack(ctx context.Context, q rowQuerier, k queueRepo, host string) (bool, error) {
	bound, ok := e.binding(k)
	if !ok {
		return false, nil
	}
	on, ok := bound.on(host)
	if !ok {
		return false, nil
	}
	return e.trainOnline(ctx, q, k, on)
}

// stuckTrain checks that a push can no longer be accepted, including for an existing delivery.
func (e *Engine) stuckTrain(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	rowQuerier
}, k queueRepo, id, lock string) (releaseTrain, error) {
	rows, err := q.Query(ctx, "SELECT "+releaseColumns+" FROM repo_merge_trains t WHERE t.id = $1 AND t.account_id = $2 AND t.repo = $3 AND t.state = 'releasing'"+lock, id, k.account, k.repo)
	if err != nil {
		return releaseTrain{}, err
	}
	t, err := pgx.CollectExactlyOneRow(rows, readRelease)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, conflict("This release is over.")
	}
	if err != nil {
		return t, err
	}
	if t.Phase != "pushing" && t.Phase != "uncertain" && t.Phase != "deploying" {
		return t, conflict("This release has no push with an unknown result.")
	}
	end, err := e.sendEnds(ctx, q, t)
	if err != nil {
		return t, err
	}
	if end == nil || e.Now().Before(end.Add(stuckAfter)) {
		return t, conflict("The push may still be accepted. Try again in a few minutes.")
	}
	return t, nil
}

// sendEnds is when the permission for t's push and the command that carries it are both over; nil when
// nothing says.
func (e *Engine) sendEnds(ctx context.Context, q rowQuerier, t releaseTrain) (*time.Time, error) {
	end := t.Until
	if t.Command != "" {
		var expires time.Time
		err := q.QueryRow(ctx, "SELECT expires_at FROM commands WHERE id = $1", t.Command).Scan(&expires)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil && (end == nil || expires.After(*end)) {
			end = &expires
		}
	}
	return end, nil
}
