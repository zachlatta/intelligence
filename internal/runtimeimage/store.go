package runtimeimage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
)

var (
	// ErrManifest is a manifest that does not parse or cannot be published.
	ErrManifest = errors.New("bad runtime image manifest")
	// ErrExists is a digest already published with another manifest.
	ErrExists = errors.New("runtime image already published with another manifest")
)

// Store records published runtime images (runtime_images).
type Store struct {
	DB  *pgxpool.Pool // the owner
	Now func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Publish records the build raw describes (its manifest.json), published by host. Publishing
// the same manifest again is a no-op (created false); another manifest under a published digest
// is ErrExists. A new image is recorded on account's audit log in the same transaction.
func (s *Store) Publish(ctx context.Context, raw []byte, account int64, host string) (Manifest, bool, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return m, false, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	if err := m.ValidateForPublish(); err != nil {
		return m, false, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	// Store the manifest as parsed, so a republish compares equal whatever its formatting.
	canon, err := json.Marshal(m)
	if err != nil {
		return m, false, err
	}
	versions, _ := json.Marshal(m.Versions)
	catalog, _ := json.Marshal(m.Catalog)
	created := false
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		now := s.now()
		tag, err := tx.Exec(ctx, `INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform,
				versions, gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			ON CONFLICT DO NOTHING`,
			m.Digest, m.Image, m.Ref(), m.Version, m.SourceCommit, m.Platform, versions, m.GatewayCA, catalog,
			m.CatalogCapturedAt, canon, host, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			created = true
			return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: now, AccountID: audit.AccountID(account), Action: "runtime_image.publish",
				ObjectType: "runtime_image", ObjectID: m.Digest, Summary: map[string]any{"name": m.Version, "host": host}})
		}
		var same bool
		if err := tx.QueryRow(ctx, `SELECT manifest = $2::jsonb FROM runtime_images WHERE digest = $1`, m.Digest, canon).Scan(&same); err != nil {
			return fmt.Errorf("%w: %s or its reference %s (%v)", ErrExists, m.Digest, m.Ref(), err)
		}
		if !same {
			return fmt.Errorf("%w: %s", ErrExists, m.Digest)
		}
		return nil
	})
	return m, created && err == nil, err
}

// Published says whether digest (sha256:<64 hex>) is a published runtime image: the allowlist a
// host's container must come from before it gets a run credential. A malformed digest is not.
func (s *Store) Published(ctx context.Context, digest string) (bool, error) {
	if !digestRE.MatchString(digest) {
		return false, nil
	}
	var ok bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runtime_images WHERE digest = $1)`, digest).Scan(&ok)
	return ok, err
}
