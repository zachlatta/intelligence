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
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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

// ImageActivation is Activate's answer. Pruned lists what this activation pruned; a prune that
// failed leaves the image retired and says why in PruneError, and the next activation retries it.
type ImageActivation struct {
	Version    string   `json:"version"`
	Key        string   `json:"key"`
	SHA256     string   `json:"sha256"`
	Retired    string   `json:"retired,omitempty"` // the image active before, if any
	Pruned     []string `json:"pruned"`
	PruneError string   `json:"pruneError,omitempty"`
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
// URLs (a retried upload); one that is or was active is ErrImageExists.
func (m *Images) Register(ctx context.Context, rawManifest []byte, publisher string) (ImageUpload, error) {
	man, err := ParseImageManifest(rawManifest)
	if err != nil {
		return ImageUpload{}, err
	}
	tarball, shaKey, manKey := m.keys(man.Artifact)
	tag, err := m.DB.Exec(ctx, `INSERT INTO devbox_images (version, object_key, sha256, compressed_bytes, manifest, published_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (version) DO UPDATE SET object_key = EXCLUDED.object_key, sha256 = EXCLUDED.sha256,
			compressed_bytes = EXCLUDED.compressed_bytes, manifest = EXCLUDED.manifest,
			published_by = EXCLUDED.published_by, created_at = EXCLUDED.created_at, last_error = ''
		WHERE devbox_images.state = 'uploading'`,
		man.Version, tarball, man.SHA256, man.CompressedBytes, rawManifest, publisher, m.now())
	if err != nil {
		return ImageUpload{}, err
	}
	if tag.RowsAffected() == 0 {
		return ImageUpload{}, fmt.Errorf("%w: %s", ErrImageExists, man.Version)
	}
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
	return up, nil
}

// Activate makes version the image new boxes install, once its objects check out: the tarball
// is there with the manifest's size and the .sha256 object names the manifest's sha256. The image
// active before is retired. Activating a retired image is a rollback. Retired images beyond Keep
// are then pruned (a prune failure is reported, not returned).
func (m *Images) Activate(ctx context.Context, version, publisher string) (ImageActivation, error) {
	var key, sha, state string
	var size int64
	err := m.DB.QueryRow(ctx, `SELECT object_key, sha256, compressed_bytes, state FROM devbox_images WHERE version = $1`,
		version).Scan(&key, &sha, &size, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ImageActivation{}, fmt.Errorf("%w: %s", ErrImageNotFound, version)
	}
	if err != nil {
		return ImageActivation{}, err
	}
	switch state {
	case "pruned":
		return ImageActivation{}, fmt.Errorf("%w: %s", ErrImagePruned, version)
	case "active":
		return ImageActivation{Version: version, Key: key, SHA256: sha, Pruned: []string{}}, nil
	}
	if err := m.check(ctx, key, sha, size); err != nil {
		if _, uerr := m.DB.Exec(ctx, `UPDATE devbox_images SET last_error = $2 WHERE version = $1`,
			version, truncate([]byte(err.Error()), 1000)); uerr != nil {
			return ImageActivation{}, errors.Join(err, uerr)
		}
		return ImageActivation{}, err
	}
	now := m.now()
	res := ImageActivation{Version: version, Key: key, SHA256: sha, Pruned: []string{}}
	err = pgx.BeginFunc(ctx, m.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `UPDATE devbox_images SET state = 'retired', retired_at = $1
			WHERE state = 'active' RETURNING version`, now).Scan(&res.Retired); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE devbox_images SET state = 'active', activated_at = $2, retired_at = NULL,
			last_error = '', published_by = CASE WHEN $3 <> '' THEN $3 ELSE published_by END
			WHERE version = $1`, version, now, publisher)
		return err
	})
	if err != nil {
		return ImageActivation{}, err
	}
	log.Printf("devbox: image %s is active (sha256 %s), retired %q", version, sha[:12], res.Retired)
	pruned, err := m.Prune(ctx)
	res.Pruned = append(res.Pruned, pruned...)
	if err != nil {
		res.PruneError = err.Error()
	}
	return res, nil
}

// check verifies an uploaded build: the tarball's size, and the .sha256 object's hash.
func (m *Images) check(ctx context.Context, key, sha string, size int64) error {
	got, ok, err := m.Store.Head(ctx, key)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s is not in the bucket", ErrImageNotUploaded, key)
	}
	if got != size {
		return fmt.Errorf("%w: %s is %d bytes, the manifest says %d", ErrImageNotUploaded, key, got, size)
	}
	line, err := m.Store.GetSmall(ctx, key+".sha256", 4096)
	if err != nil {
		return fmt.Errorf("%w: %s.sha256 (the upload did not finish?): %w", ErrImageNotUploaded, key, err)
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

// Prune deletes the objects of retired images beyond the newest Keep (retired at least
// PruneAfter ago), and of builds registered a day ago and never activated, and marks them pruned.
// It returns the versions it pruned.
func (m *Images) Prune(ctx context.Context) ([]string, error) {
	keep := m.Keep
	if keep <= 0 {
		keep = DefaultImageKeep
	}
	after := m.PruneAfter
	if after <= 0 {
		after = DefaultImagePruneAfter
	}
	now := m.now()
	rows, err := m.DB.Query(ctx, `SELECT version, object_key FROM (
			SELECT version, object_key, retired_at,
			       row_number() OVER (ORDER BY retired_at DESC, version DESC) AS n
			FROM devbox_images WHERE state = 'retired') r
		WHERE n > $1 AND retired_at <= $2
		UNION ALL
		SELECT version, object_key FROM devbox_images WHERE state = 'uploading' AND created_at <= $3
		ORDER BY 1`, keep, now.Add(-after), now.Add(-abandonedUploadAfter))
	if err != nil {
		return nil, err
	}
	type victim struct{ version, key string }
	var victims []victim
	for rows.Next() {
		var v victim
		if err := rows.Scan(&v.version, &v.key); err != nil {
			rows.Close()
			return nil, err
		}
		victims = append(victims, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var pruned []string
	var errs []error
	for _, v := range victims {
		base := strings.TrimSuffix(v.key, ".tar.zst")
		var derr error
		// The .sha256 first: without it an upload reads as unfinished, never as a usable image.
		for _, k := range []string{v.key + ".sha256", v.key, base + ".manifest.json"} {
			if err := m.Store.Delete(ctx, k); err != nil {
				derr = err
				break
			}
		}
		if derr != nil {
			errs = append(errs, fmt.Errorf("prune %s: %w", v.version, derr))
			if _, err := m.DB.Exec(ctx, `UPDATE devbox_images SET last_error = $2 WHERE version = $1`,
				v.version, truncate([]byte(derr.Error()), 1000)); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if _, err := m.DB.Exec(ctx, `UPDATE devbox_images SET state = 'pruned', pruned_at = $2, last_error = ''
			WHERE version = $1 AND state IN ('retired', 'uploading')`, v.version, now); err != nil {
			errs = append(errs, err)
			continue
		}
		pruned = append(pruned, v.version)
	}
	return pruned, errors.Join(errs...)
}
