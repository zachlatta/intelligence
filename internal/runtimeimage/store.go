package runtimeimage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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
// is ErrExists.
func (s *Store) Publish(ctx context.Context, raw []byte, host string) (Manifest, bool, error) {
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
	tag, err := s.DB.Exec(ctx, `INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform,
			versions, gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT DO NOTHING`,
		m.Digest, m.Image, m.Ref(), m.Version, m.SourceCommit, m.Platform, versions, m.GatewayCA, catalog,
		m.CatalogCapturedAt, canon, host, s.now())
	if err != nil {
		return m, false, err
	}
	if tag.RowsAffected() == 1 {
		return m, true, nil
	}
	var same bool
	if err := s.DB.QueryRow(ctx, `SELECT manifest = $2::jsonb FROM runtime_images WHERE digest = $1`, m.Digest, canon).Scan(&same); err != nil {
		return m, false, fmt.Errorf("%w: %s or its reference %s (%v)", ErrExists, m.Digest, m.Ref(), err)
	}
	if !same {
		return m, false, fmt.Errorf("%w: %s", ErrExists, m.Digest)
	}
	return m, false, nil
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
