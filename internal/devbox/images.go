package devbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
)

var (
	// ErrImageExists: that version is (or was) active; a build is never overwritten.
	ErrImageExists = errors.New("devbox image version already published")
	// ErrImageNotFound: no image of that version was registered.
	ErrImageNotFound = errors.New("devbox image not found")
	// ErrImagePruned: the image's objects were deleted, so it cannot be activated again.
	ErrImagePruned = errors.New("devbox image was pruned")
	// ErrImageManifest: the build's manifest is unreadable or not a devbox image's.
	ErrImageManifest = errors.New("bad devbox image manifest")
	// ErrImageNotUploaded: the objects in the bucket do not match the registered build.
	ErrImageNotUploaded = errors.New("devbox image upload incomplete")
)

const (
	// maxSinglePut is S3's limit on one PUT; deploy/devbox/upload and the presigned URLs use one.
	maxSinglePut = 5 << 30
	// DefaultImageKeep is how many retired images are kept for rollback.
	DefaultImageKeep = 2
	// DefaultImagePruneAfter is how long a retired image stays before it may be pruned: past a
	// presigned image URL's hour and a whole Create, so no box is still fetching it.
	DefaultImagePruneAfter = 3 * time.Hour
	// abandonedUploadAfter: a registered build never activated is pruned after this long.
	abandonedUploadAfter = 24 * time.Hour
)

var imageVersionRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,127}$`)

// Images is the devbox image catalog (devbox_images): the builder registers a build, uploads it
// with presigned PUT URLs, and activates it once the objects check out; new boxes install the
// active image; retired ones are kept for rollback, then pruned from the bucket.
type Images struct {
	DB         *pgxpool.Pool
	Store      ObjectStore
	Prefix     string        // object key prefix; default "devbox/", as deploy/devbox/upload
	Keep       int           // retired images kept for rollback; default DefaultImageKeep
	PruneAfter time.Duration // default DefaultImagePruneAfter
	UploadTTL  time.Duration // presigned PUT lifetime; default 2 h
	Now        func() time.Time
	// Publishers are the hosts allowed to register and activate images (DEVBOXES_IMAGE_PUBLISHERS):
	// permanent build hosts. None: publishing is off.
	Publishers []string
	// PruneRetries are the waits before PruneInBackground tries again; default DefaultImagePruneRetries.
	PruneRetries []time.Duration
	Logf         func(format string, args ...any) // default log.Printf
}

// DefaultImagePruneRetries outlast a short outage of the object storage. They fit in the two minutes
// the server gives work it does after an answer.
var DefaultImagePruneRetries = []time.Duration{5 * time.Second, 30 * time.Second}

func (m *Images) logf(format string, args ...any) {
	if m.Logf != nil {
		m.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// MayPublish reports whether host may register and activate images.
func (m *Images) MayPublish(host string) bool {
	return host != "" && slices.Contains(m.Publishers, host)
}

// ImageManifest is the part of the build's manifest.json the catalog checks.
type ImageManifest struct {
	Version         string `json:"version"`
	Artifact        string `json:"artifact"`
	SHA256          string `json:"sha256"`
	CompressedBytes int64  `json:"compressed_bytes"`
}

// ImageUploadURL is one presigned PUT: Name is artifact, manifest or sha256.
type ImageUploadURL struct {
	Name string `json:"name"`
	Key  string `json:"key"`
	URL  string `json:"url"`
}

// ImageUpload is Register's answer: where to PUT the build's three files, in order.
type ImageUpload struct {
	Version string           `json:"version"`
	Key     string           `json:"key"`
	SHA256  string           `json:"sha256"`
	Uploads []ImageUploadURL `json:"uploads"`
}

// ImageActivation is Activate's answer. Pruning lists the images due to be pruned now, which the
// server does after it has answered (PruneInBackground): devbox_images says what became of each.
type ImageActivation struct {
	Version string   `json:"version"`
	Key     string   `json:"key"`
	SHA256  string   `json:"sha256"`
	Retired string   `json:"retired,omitempty"` // the image active before, if any
	Pruning []string `json:"pruning"`
}

func (m *Images) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Images) prefix() string {
	if m.Prefix == "" {
		return "devbox/"
	}
	return m.Prefix
}

func (m *Images) keys(artifact string) (tarball, sha, manifest string) {
	tarball = m.prefix() + artifact
	base := strings.TrimSuffix(artifact, ".tar.zst")
	return tarball, tarball + ".sha256", m.prefix() + base + ".manifest.json"
}

// ParseImageManifest reads and checks a build's manifest.json.
func ParseImageManifest(raw []byte) (ImageManifest, error) {
	var man ImageManifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return man, fmt.Errorf("%w: %w", ErrImageManifest, err)
	}
	switch {
	case !imageVersionRe.MatchString(man.Version):
		return man, fmt.Errorf("%w: version %q is not a devbox image version", ErrImageManifest, man.Version)
	case man.Artifact != "devbox-"+man.Version+".tar.zst":
		return man, fmt.Errorf("%w: artifact %q, want devbox-%s.tar.zst", ErrImageManifest, man.Artifact, man.Version)
	case !hexSHA.MatchString(man.SHA256):
		return man, fmt.Errorf("%w: sha256 is not 64 lowercase hex characters", ErrImageManifest)
	case man.CompressedBytes <= 0 || man.CompressedBytes >= maxSinglePut:
		return man, fmt.Errorf("%w: compressed_bytes %d is outside (0, 5 GiB)", ErrImageManifest, man.CompressedBytes)
	}
	return man, nil
}

// Register records a build (state uploading) and returns presigned PUT URLs for its tarball,
// manifest and .sha256. Registering a version again that was never activated hands out fresh
// URLs (a retried upload); one that is or was active is ErrImageExists. The registration is recorded
// on account's audit log, with publisher (the host), in the same transaction.
func (m *Images) Register(ctx context.Context, rawManifest []byte, account int64, publisher string) (ImageUpload, error) {
	man, err := ParseImageManifest(rawManifest)
	if err != nil {
		return ImageUpload{}, err
	}
	tarball, shaKey, manKey := m.keys(man.Artifact)
	ttl := m.UploadTTL
	if ttl == 0 {
		ttl = 2 * time.Hour
	}
	up := ImageUpload{Version: man.Version, Key: tarball, SHA256: man.SHA256}
	for _, u := range []struct{ name, key string }{{"artifact", tarball}, {"manifest", manKey}, {"sha256", shaKey}} {
		signed, err := m.Store.PresignPut(u.key, ttl)
		if err != nil {
			return ImageUpload{}, err
		}
		up.Uploads = append(up.Uploads, ImageUploadURL{Name: u.name, Key: u.key, URL: signed})
	}
	err = pgx.BeginFunc(ctx, m.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO devbox_images (version, object_key, sha256, compressed_bytes, manifest, published_by, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (version) DO UPDATE SET object_key = EXCLUDED.object_key, sha256 = EXCLUDED.sha256,
				compressed_bytes = EXCLUDED.compressed_bytes, manifest = EXCLUDED.manifest,
				published_by = EXCLUDED.published_by, created_at = EXCLUDED.created_at, last_error = ''
			WHERE devbox_images.state = 'uploading'`,
			man.Version, tarball, man.SHA256, man.CompressedBytes, rawManifest, publisher, m.now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: %s", ErrImageExists, man.Version)
		}
		return m.record(ctx, tx, account, "devbox_image.register", man.Version, map[string]any{"sha256": man.SHA256, "host": publisher})
	})
	if err != nil {
		return ImageUpload{}, err
	}
	return up, nil
}

// record writes a change of image version to account's audit log, in the change's transaction.
func (m *Images) record(ctx context.Context, tx pgx.Tx, account int64, action, version string, summary map[string]any) error {
	return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: m.now(), AccountID: audit.AccountID(account), Action: action,
		ObjectType: "devbox_image", ObjectID: version, Summary: summary})
}

// Activate makes version the image new boxes install, once its objects check out: the tarball
// is there with the manifest's size and the .sha256 object names the manifest's sha256. The image
// active before is retired. Activating a retired image is a rollback. Retired images beyond Keep
// are then due to be pruned, which is left to the caller (PruneInBackground). The activation is
// recorded on account's audit log, with the image it retired, in the same transaction; activating the
// active image changes and records nothing. activator is the host that asked.
func (m *Images) Activate(ctx context.Context, version string, account int64, activator string) (ImageActivation, error) {
	now := m.now()
	res := ImageActivation{Version: version, Pruning: []string{}}
	var refused error
	activated := false
	err := pgx.BeginFunc(ctx, m.DB, func(tx pgx.Tx) error {
		// Locked before it is checked, so that a prune cannot delete what the check finds: an image
		// being pruned is waited for, and then is pruned.
		var state string
		var size int64
		err := tx.QueryRow(ctx, `SELECT object_key, sha256, compressed_bytes, state FROM devbox_images WHERE version = $1 FOR UPDATE`,
			version).Scan(&res.Key, &res.SHA256, &size, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrImageNotFound, version)
		}
		if err != nil {
			return err
		}
		switch state {
		case "pruned":
			return fmt.Errorf("%w: %s", ErrImagePruned, version)
		case "active":
			return nil
		}
		if refused = m.check(ctx, res.Key, res.SHA256, size); refused != nil {
			_, err := tx.Exec(ctx, `UPDATE devbox_images SET last_error = $2 WHERE version = $1`,
				version, truncate([]byte(refused.Error()), 1000))
			return err
		}
		// One activation at a time from here, so that this one finds what the one before it made active
		// (devbox_images_one_active). The one that holds the lock waits for no row but the active image's,
		// and whoever holds that row does not wait for the lock.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('devbox-image-activation', 0))`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE devbox_images SET state = 'retired', retired_at = $1
			WHERE state = 'active' RETURNING version`, now).Scan(&res.Retired); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE devbox_images SET state = 'active', activated_at = $2, retired_at = NULL,
			last_error = '', activated_by = $3 WHERE version = $1`, version, now, activator); err != nil {
			return err
		}
		summary := map[string]any{"sha256": res.SHA256, "host": activator}
		if res.Retired != "" {
			summary["retired"] = res.Retired
		}
		if err := m.record(ctx, tx, account, "devbox_image.activate", version, summary); err != nil {
			return err
		}
		activated = true
		due, err := m.due(ctx, tx, now)
		for _, d := range due {
			res.Pruning = append(res.Pruning, d.version)
		}
		return err
	})
	if err = errors.Join(refused, err); err != nil {
		return ImageActivation{}, err
	}
	if activated {
		m.logf("devbox: image %s is active (sha256 %s), retired %q, to be pruned: %q", version, res.SHA256[:12], res.Retired, res.Pruning)
	}
	return res, nil
}

// check verifies an uploaded build: the tarball's size, and the .sha256 object's hash. It asks the
// storage, a slow round trip each, for both at the same time.
func (m *Images) check(ctx context.Context, key, sha string, size int64) error {
	var line []byte
	var lineErr error
	var wg sync.WaitGroup
	wg.Go(func() { line, lineErr = m.Store.GetSmall(ctx, key+".sha256", 4096) })
	got, ok, err := m.Store.Head(ctx, key)
	wg.Wait()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s is not in the bucket", ErrImageNotUploaded, key)
	}
	if got != size {
		return fmt.Errorf("%w: %s is %d bytes, the manifest says %d", ErrImageNotUploaded, key, got, size)
	}
	if lineErr != nil {
		return fmt.Errorf("%w: %s.sha256 (the upload did not finish?): %w", ErrImageNotUploaded, key, lineErr)
	}
	if f := strings.Fields(string(line)); len(f) == 0 || f[0] != sha {
		return fmt.Errorf("%w: %s.sha256 does not name %s", ErrImageNotUploaded, key, sha)
	}
	return nil
}

// Active is the object key and sha256 of the active image, and false when none is active.
func (m *Images) Active(ctx context.Context) (key, sha string, ok bool, err error) {
	err = m.DB.QueryRow(ctx, `SELECT object_key, sha256 FROM devbox_images WHERE state = 'active'`).Scan(&key, &sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return key, sha, true, nil
}

// dueImage is an image to prune, as it was when it was found due.
type dueImage struct {
	version, key string
	createdAt    time.Time
	retiredAt    *time.Time
}

// due are the retired images beyond the newest Keep (retired at least PruneAfter ago), and the
// builds registered a day ago and never activated.
func (m *Images) due(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, now time.Time) ([]dueImage, error) {
	keep := m.Keep
	if keep <= 0 {
		keep = DefaultImageKeep
	}
	after := m.PruneAfter
	if after <= 0 {
		after = DefaultImagePruneAfter
	}
	rows, err := q.Query(ctx, `SELECT version, object_key, created_at, retired_at FROM (
			SELECT version, object_key, created_at, retired_at,
			       row_number() OVER (ORDER BY retired_at DESC, version DESC) AS n
			FROM devbox_images WHERE state = 'retired') r
		WHERE n > $1 AND retired_at <= $2
		UNION ALL
		SELECT version, object_key, created_at, retired_at FROM devbox_images WHERE state = 'uploading' AND created_at <= $3
		ORDER BY 1`, keep, now.Add(-after), now.Add(-abandonedUploadAfter))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (dueImage, error) {
		var d dueImage
		return d, row.Scan(&d.version, &d.key, &d.createdAt, &d.retiredAt)
	})
}

// Prune deletes the objects of the images that are due, and marks them pruned. It returns the
// versions it pruned. One that fails stays due, with the reason in its last_error.
func (m *Images) Prune(ctx context.Context) ([]string, error) {
	due, err := m.due(ctx, m.DB, m.now())
	if err != nil {
		return nil, err
	}
	var pruned []string
	var errs []error
	for _, d := range due {
		ok, err := m.prune(ctx, d)
		if err != nil {
			err = fmt.Errorf("prune %s: %w", d.version, err)
			// also when it was ctx's end that stopped it
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if _, uerr := m.DB.Exec(rctx, `UPDATE devbox_images SET last_error = $2 WHERE version = $1 AND state IN ('retired', 'uploading')`,
				d.version, truncate([]byte(err.Error()), 1000)); uerr != nil {
				err = errors.Join(err, uerr)
			}
			cancel()
			errs = append(errs, err)
			continue
		}
		if ok {
			pruned = append(pruned, d.version)
		}
	}
	return pruned, errors.Join(errs...)
}

// prune deletes one image, and reports whether it did. It holds the image's row meanwhile, so that
// no rollback activates it half deleted; one that changed since it was found due, or that another
// prune or an activation holds, is left alone.
func (m *Images) prune(ctx context.Context, d dueImage) (done bool, err error) {
	err = pgx.BeginFunc(ctx, m.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `SELECT 1 FROM devbox_images WHERE version = $1 AND state IN ('retired', 'uploading')
			AND created_at = $2 AND retired_at IS NOT DISTINCT FROM $3 FOR UPDATE SKIP LOCKED`, d.version, d.createdAt, d.retiredAt)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		// The .sha256 first: without it an upload reads as unfinished, never as a usable image.
		for _, k := range []string{d.key + ".sha256", d.key, strings.TrimSuffix(d.key, ".tar.zst") + ".manifest.json"} {
			if err := m.Store.Delete(ctx, k); err != nil {
				return err
			}
		}
		done = true
		_, err = tx.Exec(ctx, `UPDATE devbox_images SET state = 'pruned', pruned_at = $2, last_error = '' WHERE version = $1`, d.version, m.now())
		return err
	})
	return done && err == nil, err
}

// PruneInBackground prunes, for a caller that does not wait: what it did and each failure go to the
// log, and it tries again after each of PruneRetries. What still fails then stays due, with the
// reason in last_error, and the next activation's prune takes it up again.
func (m *Images) PruneInBackground(ctx context.Context) {
	retries := m.PruneRetries
	if retries == nil {
		retries = DefaultImagePruneRetries
	}
	for try := 0; ; try++ {
		pruned, err := m.Prune(ctx)
		if len(pruned) > 0 {
			m.logf("devbox: pruned images %s", strings.Join(pruned, ", "))
		}
		if err == nil {
			return
		}
		if try >= len(retries) || ctx.Err() != nil {
			m.logf("devbox: %v (left for the next activation)", err)
			return
		}
		m.logf("devbox: %v (trying again in %s)", err, retries[try])
		select {
		case <-ctx.Done():
			m.logf("devbox: stopped before pruning again (left for the next activation): %v", ctx.Err())
			return
		case <-time.After(retries[try]):
		}
	}
}
