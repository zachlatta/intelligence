package devbox

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	// queuedRepoRetryAfter is how long after its last devbox_ensure_repo a ready box is asked for
	// the same repository again.
	queuedRepoRetryAfter = 5 * time.Minute
	// maxQueuedRepoClones bounds the clones asked of one box in one pass.
	maxQueuedRepoClones = 4
)

// cloneQueuedRepos has every ready box clone the repositories of the account's runs still queued on
// other hosts that a box may take (Detector.queuedRuns). Such a run moves only to a box that reports its repository (workflow.replaceQueued), and
// a box's own list was fixed when it was proposed, so without this a box drains only the queue of
// the minute it was proposed in. The clones are extras: they are not added to the box's repos, so
// one that fails never makes the box unready.
func (r *Reconciler) cloneQueuedRepos(ctx context.Context, now time.Time) error {
	rows, err := r.DB.Query(ctx, `SELECT d.account_id, d.host_name FROM devbox_instances d JOIN hosts h ON h.name = d.host_name
		WHERE d.state = 'ready' AND d.runtime <> 'container' AND h.ephemeral AND NOT h.draining AND h.stream_id IS NOT NULL AND h.connected AND h.last_seen > $1
		ORDER BY d.created_at`, now.Add(-time.Minute))
	if err != nil {
		return err
	}
	type box struct {
		account int64
		host    string
	}
	boxes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (box, error) {
		var b box
		return b, row.Scan(&b.account, &b.host)
	})
	if err != nil {
		return err
	}
	det := Detector{DB: r.DB}
	for _, b := range boxes {
		queued, err := det.queuedRuns(ctx, r.DB, b.account)
		if err != nil {
			return err
		}
		if len(queued) == 0 {
			continue
		}
		ids := make([]string, len(queued))
		for i, q := range queued {
			ids[i] = q.ID
		}
		want, err := queuedWorkRepos(ctx, r.DB, b.account, ids, false, now)
		if err != nil {
			return err
		}
		have, err := r.hostReportedRepos(ctx, b.host)
		if err != nil {
			return err
		}
		want = slices.DeleteFunc(want, func(s RepoSpec) bool {
			return slices.ContainsFunc(have, func(dir string) bool { return repoMatchesReported(s, dir) })
		})
		if err := r.askForClones(ctx, b.host, want, now); err != nil {
			return err
		}
	}
	return nil
}

// askForClones queues devbox_ensure_repo on host for each of want it was not asked for lately.
func (r *Reconciler) askForClones(ctx context.Context, host string, want []RepoSpec, now time.Time) error {
	if len(want) == 0 {
		return nil
	}
	rows, err := r.DB.Query(ctx, `SELECT args FROM commands WHERE host = $1 AND kind = $2
		AND (status IN ('queued', 'sent', 'running') OR created_at > $3)`, host, hostclient.DevboxEnsureRepoKind, now.Add(-queuedRepoRetryAfter))
	if err != nil {
		return err
	}
	asked, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (a hostclient.DevboxEnsureRepoArgs, err error) {
		var raw []byte
		if err = row.Scan(&raw); err == nil {
			err = json.Unmarshal(raw, &a)
		}
		return a, err
	})
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		n := 0
		for _, s := range want {
			if n == maxQueuedRepoClones {
				return nil // the rest on a later pass
			}
			if slices.ContainsFunc(asked, func(a hostclient.DevboxEnsureRepoArgs) bool {
				return strings.EqualFold(a.Repo, s.Repo) && a.Directory == s.Directory
			}) {
				continue
			}
			args, err := json.Marshal(hostclient.DevboxEnsureRepoArgs{Repo: s.Repo, Directory: s.Directory})
			if err != nil {
				return err
			}
			if _, err := fleet.EnqueueTx(ctx, tx, host, hostclient.DevboxEnsureRepoKind, args, devboxCommandTTL, now); err != nil {
				return err
			}
			n++
		}
		return nil
	})
}

// drainHost has host take no new work from now on (hosts.draining).
func drainHost(ctx context.Context, tx pgx.Tx, host string) error {
	_, err := tx.Exec(ctx, `UPDATE hosts SET lifecycle = 'draining' WHERE name = $1 AND NOT draining`, host)
	return err
}
