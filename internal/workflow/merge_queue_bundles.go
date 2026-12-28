package workflow

// Change bundles (README, Merge queue): the commits of a V1 run's change, handed over as it asks for its
// sign-off, so that another machine can put them in a train. They go to the private object storage V2
// runs' checkpoints use, never to the repository's own host.
//
// When one is deleted: as its run ends, once the run has handed over a newer one, an hour after an
// upload that never finished, and 14 days after it was made whatever happens. Each is looked at every
// minute, and only once its upload URL no longer works, so nothing can be written after it.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

const (
	changeBundleKeep   = 14 * 24 * time.Hour
	changeBundleURLTTL = 5 * time.Minute
	changeBundleUnsent = time.Hour
)

// BundleStore is the object storage bundles are kept in (devbox.ObjectStore).
type BundleStore interface {
	PresignPutSized(key string, size int64, ttl time.Duration) (string, error)
	PresignGet(key string, ttl time.Duration) (string, error)
	Head(ctx context.Context, key string) (int64, bool, error)
	Delete(ctx context.Context, key string) error
}

// ChangeBundleRequest names the one bundle a host asks to upload for a run of its own.
type ChangeBundleRequest struct {
	Head   string `json:"head"`
	Base   string `json:"base"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// ChangeBundleUpload is where to put it: one PUT of one object of the size
// that was asked for, until ExpiresAt.
type ChangeBundleUpload struct {
	ID        string    `json:"id"`
	URL       string    `json:"url,omitempty"` // empty: it is there already
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

// ErrNoBundleStore: the server has no object storage for bundles.
var ErrNoBundleStore = errors.New("handing over commits is not configured on this server (RUN_CHECKPOINTS_S3_*)")

// bundleRun is run runID, live and V1, if host runs it: only its own machine hands over its commits.
func bundleRun(ctx context.Context, tx pgx.Tx, account int64, host, runID string, lock bool) (run, error) {
	if !uuidRe.MatchString(runID) {
		return run{}, ErrNotFound
	}
	q := runSelect + "WHERE r.id = $1 AND r.account_id = $2"
	if lock {
		q += " FOR UPDATE OF r"
	}
	r, err := scanRun(tx.QueryRow(ctx, q, runID, account))
	switch {
	case err != nil:
		return r, err
	case r.Host != host:
		return r, forbidden("this run is on another machine: only that one hands over its commits")
	case r.Runtime == RuntimeContainer:
		return r, bad("a V2 run's commits are in its checkpoints")
	case r.Status == Succeeded || r.Status == Failed || r.Status == Canceled:
		return r, conflict("this run is over")
	}
	return r, nil
}

// StartChangeBundle records the bundle of run runID's change that host will upload, and gives the URL
// for that one object. Only the commit the run last asked a sign-off for is taken.
func (e *Engine) StartChangeBundle(ctx context.Context, account int64, host, runID string, q ChangeBundleRequest) (ChangeBundleUpload, error) {
	var out ChangeBundleUpload
	switch {
	case e.Bundles == nil:
		return out, ErrNoBundleStore
	case !commitRe.MatchString(q.Head) || !commitRe.MatchString(q.Base) || !sha256Re.MatchString(q.SHA256):
		return out, bad("want the change's head and base commits, and the bundle's bytes and sha256")
	case q.Bytes <= 0 || q.Bytes > runner.MaxChangeBundle:
		return out, bad("a bundle has 1 byte to %d MiB", runner.MaxChangeBundle>>20)
	}
	var created string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		// Discover the queue before locking the run, as for land handover.
		initial, err := bundleRun(ctx, tx, account, host, runID, false)
		if err != nil {
			return err
		}
		address := func(r run) (string, error) {
			var origin string
			if err := tx.QueryRow(ctx, `SELECT coalesce(max(origin_url), '') FROM host_repositories WHERE host = $1 AND directory = $2`, r.Host, r.Repo).Scan(&origin); err != nil {
				return "", err
			}
			repo, ok := RemoteKey(origin)
			if !ok {
				return "", conflict("this run's repository has no address the merge queue knows it by")
			}
			return repo, nil
		}
		repo, err := address(initial)
		if err != nil {
			return err
		}
		if tag, err := tx.Exec(ctx, `INSERT INTO repo_queue_settings (account_id, repo) VALUES ($1, $2) ON CONFLICT DO NOTHING`, account, repo); err != nil {
			return err
		} else if tag.RowsAffected() > 0 {
			created = repo
		}
		if _, err := readQueueSettings(ctx, tx, queueRepo{account, repo}); err != nil {
			return err
		}
		r, err := bundleRun(ctx, tx, account, host, runID, true)
		if err != nil {
			return err
		}
		if current, err := address(r); err != nil {
			return err
		} else if current != repo {
			return conflict("the run changed repositories")
		}
		var signed bool
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT sha = $2 FROM signoff_changes WHERE run_id = $1 ORDER BY id DESC LIMIT 1), false)`, r.ID, q.Head).Scan(&signed); err != nil {
			return err
		}
		if !signed {
			return conflict("%s is not the commit this run asked its sign-off for", shortSha(q.Head))
		}
		err = tx.QueryRow(ctx, `SELECT id::text FROM repo_change_bundles WHERE run_id = $1 AND head = $2 AND sha256 = $3 AND uploaded_at IS NOT NULL AND deleted_at IS NULL AND expires_at > $4`,
			r.ID, q.Head, q.SHA256, e.Now()).Scan(&out.ID)
		if err == nil || !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		now := e.Now()
		out.ExpiresAt = now.Add(changeBundleURLTTL)
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&out.ID); err != nil {
			return err
		}
		key := fmt.Sprintf("change-bundles/%d/%s/%s", account, r.ID, out.ID)
		if _, err := tx.Exec(ctx, `INSERT INTO repo_change_bundles (id, account_id, run_id, repo, host, head, base, object_key, size_bytes, sha256, created_at, upload_expires_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`, out.ID, account, r.ID, repo, host, q.Head, q.Base, key, q.Bytes, q.SHA256, now, out.ExpiresAt, now.Add(changeBundleKeep)); err != nil {
			return err
		}
		out.URL, err = e.Bundles.PresignPutSized(key, q.Bytes, changeBundleURLTTL)
		return err
	})
	if err != nil {
		return ChangeBundleUpload{}, err
	}
	if created != "" {
		e.refreshQueueStatus(ctx, queueRepo{account, created})
	}
	return out, nil
}

// FinishChangeBundle takes host's word that bundle id of its run is uploaded, once it is there at its
// recorded size. Its checksum is checked where it is read.
func (e *Engine) FinishChangeBundle(ctx context.Context, account int64, host, runID, id string) error {
	if e.Bundles == nil {
		return ErrNoBundleStore
	}
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	var key, repo string
	var size int64
	find := func(tx pgx.Tx) error {
		if _, err := bundleRun(ctx, tx, account, host, runID, true); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT object_key, size_bytes, repo FROM repo_change_bundles WHERE id = $1 AND run_id = $2 AND host = $3 AND deleted_at IS NULL`, id, runID, host).Scan(&key, &size, &repo)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := pgx.BeginFunc(ctx, e.p, find); err != nil {
		return err
	}
	n, ok, err := e.Bundles.Head(ctx, key) // with no row held
	if err != nil {
		return fmt.Errorf("object storage: %w", err)
	}
	if !ok || n != size {
		return conflict("the bundle is not there at its recorded size")
	}
	if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := find(tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE repo_change_bundles SET uploaded_at = $2 WHERE id = $1 AND uploaded_at IS NULL`, id, e.Now())
		return err
	}); err != nil {
		return err
	}
	e.reconcileQueueBestEffort(ctx, queueRepo{account, repo})
	return nil
}

// PlanBundleURL is a short-lived URL to read bundle id with: only for the host a live plan was asked
// of, and only for a bundle that plan names.
func (e *Engine) PlanBundleURL(ctx context.Context, account int64, host, commandID, id string) (string, error) {
	if e.Bundles == nil {
		return "", ErrNoBundleStore
	}
	if !uuidRe.MatchString(commandID) || !uuidRe.MatchString(id) {
		return "", ErrNotFound
	}
	var key string
	err := e.p.QueryRow(ctx, `SELECT coalesce(b.object_key, p.object_key)
		FROM repo_merge_trains t JOIN commands c ON c.id = t.command_id
		LEFT JOIN repo_change_bundles b ON b.id = $4 AND b.account_id = $1 AND b.deleted_at IS NULL
		LEFT JOIN run_artifacts p ON p.id = $4 AND p.account_id = $1 AND p.kind = 'bundle'
		WHERE t.account_id = $1 AND t.state = 'assembling' AND c.id = $3 AND c.host = $2 AND c.kind = $5 AND c.expires_at > $6
		  AND EXISTS (SELECT 1 FROM jsonb_array_elements(c.args->'items') i WHERE i->>'bundle' = $4::text) AND coalesce(b.object_key, p.object_key) IS NOT NULL`,
		account, host, commandID, id, hostclient.MergeQueuePlanKind, e.Now()).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return e.Bundles.PresignGet(key, changeBundleURLTTL)
}

// SweepChangeBundles deletes the bundles that are over (above). One that object storage does not delete
// is tried again at the next pass.
func (e *Engine) SweepChangeBundles(ctx context.Context) error {
	if e.Bundles == nil {
		return nil
	}
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT id, object_key, why FROM (
			SELECT b.id::text, b.object_key, b.created_at, CASE
				WHEN b.expires_at <= $1 THEN 'expired'
				WHEN r.finished_at IS NOT NULL THEN 'run_ended'
				WHEN b.uploaded_at IS NULL AND b.created_at <= $2 THEN 'not_uploaded'
				WHEN EXISTS (SELECT 1 FROM repo_change_bundles n WHERE n.run_id = b.run_id AND n.uploaded_at IS NOT NULL AND n.created_at > b.created_at) THEN 'superseded'
			END AS why
			FROM repo_change_bundles b JOIN workflow_runs r ON r.id = b.run_id
			WHERE b.deleted_at IS NULL AND b.upload_expires_at < $1
		) x WHERE why IS NOT NULL ORDER BY created_at LIMIT 50`, now, now.Add(-changeBundleUnsent))
	if err != nil {
		return err
	}
	type gone struct{ id, key, why string }
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (gone, error) {
		var g gone
		return g, row.Scan(&g.id, &g.key, &g.why)
	})
	if err != nil {
		return err
	}
	for _, g := range list {
		if err := e.Bundles.Delete(ctx, g.key); err != nil {
			return fmt.Errorf("deleting a change bundle: %w", err) // the others would fail as well
		}
		if _, err := e.p.Exec(ctx, `UPDATE repo_change_bundles SET deleted_at = $2, deleted_why = $3 WHERE id = $1`, g.id, now, g.why); err != nil {
			return err
		}
	}
	return nil
}

// HandsOver says whether a's move just made on run runID was its ask for a sign-off, whose commit its
// host then hands over to the merge queue (POST …/change-bundle). No other ask's change is anyone's to land.
func (e *Engine) HandsOver(ctx context.Context, account int64, runID string, m Move) bool {
	if e.Bundles == nil || m.Move != "ask" || m.ForStep != "" || m.Change == nil || !commitRe.MatchString(m.Change.Head) {
		return false
	}
	r, err := scanRun(e.p.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2", runID, account))
	if err != nil || r.Runtime == RuntimeContainer || !onSignoffStep(r) {
		return false
	}
	var shown bool
	err = e.p.QueryRow(ctx, `SELECT coalesce((SELECT sha = $2 FROM signoff_changes WHERE run_id = $1 ORDER BY id DESC LIMIT 1), false)`, r.ID, m.Change.Head).Scan(&shown)
	return err == nil && shown
}
