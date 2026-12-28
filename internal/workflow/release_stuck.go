package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// A release whose host went away as it pushed. Only that host knows how the push ended, and it may never
// come back; until somebody says, no change lands. The owner settles it here, by what the branch holds.

// stuckAfter is how long after the push's permission ended a release may be settled by hand. The broker
// takes no push after that end, and one it took before is over by then.
const stuckAfter = time.Minute

// MainTip says whether commit is in the history of repo's branch, read from the repository itself and with
// no credential. An error proves nothing.
type MainTip func(ctx context.Context, repo, branch, commit string) (contains bool, err error)

// ResolveStuckTrain settles the release id, whose push has no known result, by what its branch holds now.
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
	contains, err := e.MainTip(ctx, k.repo, b.Rules.Branch, b.Train.Tip)
	if err != nil {
		return conflict("The branch could not be read. Nothing was changed. Try again.")
	}
	text := fmt.Sprintf("resolved by owner: commit %s not on %s after push host went away", shortSha(b.Train.Tip), b.Rules.Branch)
	if contains {
		text = fmt.Sprintf("resolved by owner: commit %s is on %s, and its push host went away", shortSha(b.Train.Tip), b.Rules.Branch)
	}
	if why != "" {
		text += " (" + why + ")"
	}
	watched := false
	if contains {
		if watched, err = e.stuckHostBack(ctx, e.p, k, b.Host); err != nil {
			return err
		}
		if !watched {
			text += ". Nobody watched the deployment: check it yourself"
		}
	}
	return e.changeQueue(ctx, k, a, "merge_queue.resolve_stuck", "settings", "", text, func(tx pgx.Tx, _ queueSettings) error {
		t, err := e.stuckTrain(ctx, tx, k, id, " FOR UPDATE OF t")
		if err != nil {
			return err
		}
		if t.Phase != seen.Phase || t.Lease != seen.Lease || t.Command != seen.Command || t.Epoch != seen.Epoch || t.Build.Train.Tip != b.Train.Tip {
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
		if err := t.delivered(ctx, tx, now); err != nil {
			return err
		}
		if back, err := e.stuckHostBack(ctx, tx, k, b.Host); err != nil {
			return err
		} else if back != watched {
			return conflict("The release's host came or went meanwhile. Reload the page.") // the record would say otherwise
		}
		if watched {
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

// stuckHostBack says whether host can watch a deployment, as after any push.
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

// stuckTrain is the release id of k, if its push has no known result and can no longer be accepted.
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
	if t.Phase != "pushing" && t.Phase != "uncertain" {
		return t, conflict("This release has no push with an unknown result.")
	}
	var end *time.Time
	if t.Until != nil {
		end = t.Until
	}
	if t.Command != "" {
		var expires time.Time
		err := q.QueryRow(ctx, "SELECT expires_at FROM commands WHERE id = $1", t.Command).Scan(&expires)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return t, err
		}
		if err == nil && (end == nil || expires.After(*end)) {
			end = &expires
		}
	}
	if end == nil || e.Now().Before(end.Add(stuckAfter)) {
		return t, conflict("The push may still be accepted. Try again in a few minutes.")
	}
	return t, nil
}
