package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const activatedByMigration = "20261229T0738_devbox_image_activated_by.sql"

// Upgrading adds activated_by to the images there are, empty, and changes nothing else about them.
// The server from before it still registers and activates images beside it: these are its own
// statements. The migration that puts the images in one table with the others comes later.
func TestActivatedByIsAddedBesideThePreviousServer(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	register := func(version, host string) {
		t.Helper()
		exec(`INSERT INTO devbox_images (version, object_key, sha256, compressed_bytes, manifest, published_by, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (version) DO UPDATE SET object_key = EXCLUDED.object_key, sha256 = EXCLUDED.sha256,
				compressed_bytes = EXCLUDED.compressed_bytes, manifest = EXCLUDED.manifest,
				published_by = EXCLUDED.published_by, created_at = EXCLUDED.created_at, last_error = ''
			WHERE devbox_images.state = 'uploading'`, version, "devbox/"+version, strings.Repeat("a", 64), 5, []byte(`{}`), host, "2026-12-20T00:00:00Z")
	}
	activate := func(version, host string) {
		t.Helper()
		exec(`UPDATE devbox_images SET state = 'retired', retired_at = $1 WHERE state = 'active'`, "2026-12-21T00:00:00Z")
		exec(`UPDATE devbox_images SET state = 'active', activated_at = $2, retired_at = NULL,
			last_error = '', published_by = CASE WHEN $3 <> '' THEN $3 ELSE published_by END
			WHERE version = $1`, version, "2026-12-21T00:00:00Z", host)
	}
	images := func(cols string) (out string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, `SELECT string_agg(concat_ws(' ', `+cols+`), ', ' ORDER BY version) FROM devbox_images`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, activatedByMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	register("v1", "host-a")
	activate("v1", "host-a")
	before := images("to_jsonb(devbox_images)::text")
	if strings.Contains(before, "activated_by") {
		t.Fatalf("the previous schema already has activated_by: %s", before)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, imagesMigration)); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if got := images("(to_jsonb(devbox_images) - 'activated_by')::text"); got != before {
		t.Errorf("the upgrade changed the image: %s\nwas %s", got, before)
	}
	register("v2", "host-b")
	activate("v2", "host-b")
	if got, want := images("version, state, published_by, '[' || activated_by || ']'"), "v1 retired host-a [], v2 active host-b []"; got != want {
		t.Errorf("after the previous server's activation: %s, want %s", got, want)
	}
}
