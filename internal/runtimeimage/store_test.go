package runtimeimage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

// TestPublishStoresTheCatalogUnderTheDigest: a published image is a row of images keyed by its
// digest, and every account's read-only role reads the models in its catalog.
func TestPublishStoresTheCatalogUnderTheDigest(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()
	s := &Store{DB: d.Owner, Now: func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1000, 'ann', 'x', 'ann_reader')`); err != nil {
		t.Fatal(err)
	}
	m := manifest(t)
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	got, created, err := s.Publish(ctx, raw, 1000, "builder-1")
	if err != nil || !created || got.Digest != m.Digest {
		t.Fatalf("Publish = %+v, %v, %v", got.Digest, created, err)
	}
	// publishing the same build again is a no-op
	if _, created, err := s.Publish(ctx, raw, 1000, "builder-1"); err != nil || created {
		t.Fatalf("republish = %v, %v, want not created and no error", created, err)
	}
	// another manifest under the same digest is refused
	other := m
	other.Version = "something-else"
	raw2, _ := json.Marshal(other)
	if _, _, err := s.Publish(ctx, raw2, 1000, "builder-1"); !errors.Is(err, ErrExists) {
		t.Fatalf("a different manifest for the same digest: %v, want ErrExists", err)
	}
	// an unpublishable manifest is refused before the database
	bad := m
	bad.Pushed = false
	raw3, _ := json.Marshal(bad)
	if _, _, err := s.Publish(ctx, raw3, 1000, "builder-1"); !errors.Is(err, ErrManifest) {
		t.Fatalf("an unpushed image: %v, want ErrManifest", err)
	}
	if _, _, err := s.Publish(ctx, []byte("{"), 1000, "builder-1"); !errors.Is(err, ErrManifest) {
		t.Fatalf("bad JSON: %v, want ErrManifest", err)
	}

	r := dbtest.Reader(t, d, "some-host")
	var ref, version, by, ca, claude string
	var at time.Time
	if err := r.QueryRow(ctx, `SELECT ref, version, published_by, manifest->>'gateway_ca_sha256', published_at, manifest->'versions'->>'CLAUDE_VERSION'
		FROM images WHERE kind = 'runtime' AND id = $1 AND 'sha256:' || sha256 = id`, m.Digest).Scan(&ref, &version, &by, &ca, &at, &claude); err != nil {
		t.Fatal(err)
	}
	if ref != m.Ref() || version != m.Version || by != "builder-1" || ca != m.GatewayCA || !at.Equal(s.Now()) || claude != "2.1.332" {
		t.Errorf("row = %s %s %s %s %s %s", ref, version, by, ca, at, claude)
	}
	rows, err := r.Query(ctx, `SELECT p ->> 'name', m ->> 'id', ARRAY(SELECT jsonb_array_elements_text(m -> 'thinking')), coalesce(m ->> 'defaultThinking', '')
		FROM images i, jsonb_array_elements(i.manifest -> 'catalog') p, jsonb_array_elements(p -> 'models') m
		WHERE i.id = $1 ORDER BY 1`, m.Digest)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		var p, id, def string
		var thinking []string
		if err := rows.Scan(&p, &id, &thinking, &def); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, p+"/"+id+"/"+strings.Join(thinking, ",")+"/"+def)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := "antigravity/gemini-4-neon/high/ claude/claude-opus-5-5/low,high/high codex/gpt-5.5//"
	if strings.Join(lines, " ") != want {
		t.Errorf("the catalog's models = %v, want %s", lines, want)
	}
	if _, err := r.Exec(ctx, `DELETE FROM images`); err == nil {
		t.Error("the read-only role deleted an image")
	}
}
