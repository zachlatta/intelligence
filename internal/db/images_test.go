package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const imagesMigration = "20270101T1152_images_table.sql"

// Every dev box and runtime image arrives in images with all it had. A runtime image whose manifest does not hold what
// its columns said stops the upgrade, with nothing changed. The old tables keep their rows, as old_<name>.
func TestImagesMigrationCopiesEveryImage(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, imagesMigration)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	one := func(sql string) (out string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, sql).Scan(&out); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return out
	}
	exec(`INSERT INTO devbox_images (version, object_key, sha256, compressed_bytes, manifest, state, published_by, created_at, activated_at, retired_at, pruned_at, last_error, activated_by) VALUES
		('v-uploading', 'k/4', repeat('4', 64), 4, '{"a":[1,null]}', 'uploading', '', '2026-12-04T00:00Z', NULL, NULL, NULL, 'not there', ''),
		('v-active', 'k/3', repeat('3', 64), 3, '{}', 'active', 'host-1', '2026-12-03T00:00Z', '2026-12-03T01:00Z', NULL, NULL, '', 'host-2'),
		('v-retired', 'k/2', repeat('2', 64), 2, '{}', 'retired', 'host-1', '2026-12-02T00:00Z', '2026-12-02T01:00Z', '2026-12-03T01:00Z', NULL, 'not deleted', 'host-1'),
		('v-pruned', 'k/1', repeat('1', 64), 1, '{}', 'pruned', 'host-1', '2026-12-01T00:00Z', '2026-12-01T01:00Z', '2026-12-02T01:00Z', '2026-12-03T02:00Z', '', '')`)
	// The column was cut to a microsecond by the program, and is rounded to one when it is read from the manifest.
	exec(`INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions, gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
		SELECT 'sha256:' || repeat(n::text, 64), 'r/img', 'r/img@sha256:' || repeat(n::text, 64), '2026.' || n, 'c' || n, 'linux/amd64', '{"PASEO_VERSION":"1"}', repeat('a', 64), '[{"name":"claude"}]',
			'2026-12-30T10:00:00.123456Z', jsonb_build_object('image', 'r/img', 'source_commit', 'c' || n, 'platform', 'linux/amd64', 'versions', '{"PASEO_VERSION":"1"}'::jsonb,
			'gateway_ca_sha256', repeat('a', 64), 'catalog', '[{"name":"claude"}]'::jsonb, 'catalog_captured_at', '2026-12-30T10:00:00.1234567Z'), 'host-1', '2026-12-30T12:00Z'::timestamptz + n * interval '1 hour'
		FROM generate_series(1, 2) n`)
	const olds = `SELECT (SELECT jsonb_agg(to_jsonb(o) ORDER BY version)::text FROM devbox_images o) || (SELECT jsonb_agg(to_jsonb(o) ORDER BY digest)::text FROM runtime_images o)`
	aside := strings.NewReplacer("devbox_images", "old_devbox_images", "runtime_images", "old_runtime_images").Replace

	exec(`UPDATE runtime_images SET source_commit = 'another' WHERE version = '2026.2'`)
	before := one(olds)
	if err := db.Migrate(ctx, d.Owner); err == nil || !strings.Contains(err.Error(), "images differ from what they were copied from: runtime sha256:"+strings.Repeat("2", 64)) {
		t.Fatalf("with a manifest that says another commit: %v", err)
	}
	if got := one(olds); got != before || one(`SELECT coalesce(to_regclass('images')::text, 'none')`) != "none" {
		t.Fatalf("the upgrade that stopped left %s\nwas %s", got, before)
	}
	exec(`UPDATE runtime_images SET source_commit = 'c2' WHERE version = '2026.2'`)
	before = one(olds)
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	if got := one(aside(olds)); got != before {
		t.Errorf("the old tables changed: %s\nwere %s", got, before)
	}

	sha := func(c string) string { return strings.Repeat(c, 64) }
	want := strings.Join([]string{
		"devbox|k/1|v-pruned|v-pruned|" + sha("1") + "|1|pruned||host-1|2026-12-01 00:00:00||2026-12-01 01:00:00|2026-12-02 01:00:00|2026-12-03 02:00:00",
		"devbox|k/2|v-retired|v-retired|" + sha("2") + "|2|retired|not deleted|host-1|2026-12-02 00:00:00|host-1|2026-12-02 01:00:00|2026-12-03 01:00:00|-",
		"devbox|k/3|v-active|v-active|" + sha("3") + "|3|active||host-1|2026-12-03 00:00:00|host-2|2026-12-03 01:00:00|-|-",
		"devbox|k/4|v-uploading|v-uploading|" + sha("4") + "|4|uploading|not there||2026-12-04 00:00:00||-|-|-",
		"runtime|r/img@sha256:" + sha("1") + "|sha256:" + sha("1") + "|2026.1|" + sha("1") + "|-|published||host-1|2026-12-30 13:00:00||-|-|-",
		"runtime|r/img@sha256:" + sha("2") + "|sha256:" + sha("2") + "|2026.2|" + sha("2") + "|-|published||host-1|2026-12-30 14:00:00||-|-|-",
	}, "\n")
	if got := one(`SELECT string_agg(concat_ws('|', kind, ref, id, version, sha256, coalesce(bytes::text, '-'), status, last_error, published_by, published_at AT TIME ZONE 'UTC',
		activated_by, coalesce((activated_at AT TIME ZONE 'UTC')::text, '-'), coalesce((retired_at AT TIME ZONE 'UTC')::text, '-'), coalesce((pruned_at AT TIME ZONE 'UTC')::text, '-')), E'\n' ORDER BY kind, ref) FROM images`); got != want {
		t.Errorf("images are\n%s\nwant\n%s", got, want)
	}
	if got := one(`SELECT (SELECT bool_and(i.manifest = o.manifest) FROM old_devbox_images o JOIN images i ON i.id = o.version) || ' ' || (SELECT bool_and(i.manifest = o.manifest) FROM old_runtime_images o JOIN images i ON i.id = o.digest)`); got != "true true" {
		t.Errorf("the manifests are the same: %s", got)
	}

	// A run's credential is given for a published runtime image, so nothing else may look like one.
	const add = `INSERT INTO images (id, kind, ref, version, sha256, manifest, status, published_at) VALUES `
	for what, sql := range map[string]string{
		"a second active dev box image":       `UPDATE images SET status = 'active' WHERE id = 'v-retired'`,
		"a dev box image named like a digest": add + `('sha256:` + sha("9") + `', 'devbox', 'k/9', 'v9', repeat('9', 64), '{}', 'uploading', now())`,
		"a runtime image without a digest":    add + `('v9', 'runtime', 'r/img:v9', 'v9', repeat('9', 64), '{}', 'published', now())`,
		"an active runtime image":             `UPDATE images SET status = 'active' WHERE version = '2026.1'`,
	} {
		if _, err := d.Owner.Exec(ctx, sql); err == nil {
			t.Errorf("%s was stored", what)
		}
	}
}
