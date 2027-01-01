-- One table for the builds that new machines start from, images, in place of devbox_images and runtime_images.
-- The two stay as old_<name>, a copy to look back at, and nothing reads or writes them. A later release drops them.
-- deploy: restart (the version before this writes the two tables, and would not see what is written here)
-- schema-growth: tables +1, columns +15 (this takes the place of two tables with 26 columns, which a later release drops)

-- This migration and the four after it (to 20270101T1156) are one release, and a deploy makes them one transaction. The
-- gateway and the secret broker go on meanwhile. A statement of theirs that holds one table and waits for another that is
-- locked here would keep a later migration from its own locks. So this first one takes all that the five lock and those two
-- programs use, at once, or none and tries again.
DO $$
BEGIN
    FOR try IN 1..500 LOOP
        BEGIN
            LOCK TABLE hosts, commands, sessions, mcp_tokens, sql_read_tokens, workflow_api_keys, bot_alert_keys, host_enrollments, host_pdw_tokens,
                workflow_run_secrets, workflow_runs, workflow_run_events, workflows, bots, accounts IN ACCESS EXCLUSIVE MODE NOWAIT;
            RETURN;
        EXCEPTION WHEN lock_not_available THEN PERFORM pg_sleep(0.02);
        END;
    END LOOP;
    RAISE EXCEPTION 'something has held one of these tables for 10 seconds' USING ERRCODE = 'lock_not_available'; -- the server tries again
END $$;

CREATE TABLE images (
    id              text PRIMARY KEY,
    kind            text NOT NULL CHECK (kind IN ('runtime', 'devbox')),
    ref             text NOT NULL UNIQUE,
    version         text NOT NULL,
    sha256          text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    bytes           bigint CHECK (bytes > 0),
    manifest        jsonb NOT NULL,
    status          text NOT NULL,
    last_error      text NOT NULL DEFAULT '',
    published_by    text NOT NULL DEFAULT '',
    published_at    timestamptz NOT NULL,
    activated_by    text NOT NULL DEFAULT '',
    activated_at    timestamptz,
    retired_at      timestamptz,
    pruned_at       timestamptz,
    CHECK (status = ANY (CASE kind WHEN 'runtime' THEN ARRAY['published'] ELSE ARRAY['uploading', 'active', 'retired', 'pruned'] END)),
    -- A run's credential is given only to a container of a published runtime image, which its digest names.
    CONSTRAINT images_runtime_digest CHECK ((kind = 'runtime') = (id ~ '^sha256:[0-9a-f]{64}$'))
);
CREATE UNIQUE INDEX images_one_active ON images (kind) WHERE status = 'active';
CREATE INDEX images_newest ON images (kind, published_at DESC, id);

COMMENT ON TABLE images IS 'A build that new machines start from. kind runtime: the image of run containers (intelligence-runtime). kind devbox: the root filesystem that new burst devboxes install';
COMMENT ON COLUMN images.id IS 'runtime: the registry''s manifest digest (sha256:...), by which hosts pull. devbox: the version';
COMMENT ON COLUMN images.ref IS 'Where it is. runtime: repository@digest. devbox: the key of the tarball in object storage, beside its manifest and .sha256';
COMMENT ON COLUMN images.version IS 'The build''s version: of the base, the packages'' date and the commit';
COMMENT ON COLUMN images.bytes IS 'The size of the compressed tarball of a devbox image';
COMMENT ON COLUMN images.manifest IS 'The build''s whole manifest.json. runtime: image, platform, source_commit, versions (every pin), gateway_ca_sha256, catalog (the providers that its Paseo daemon listed, in the shape of hosts.providers) and catalog_captured_at. devbox: tool versions, inputs and sizes';
COMMENT ON COLUMN images.status IS 'runtime: published, and new containers start from the newest. devbox: uploading (registered, not yet checked), active (what new devboxes install; at most one. With none active they install DEVBOXES_IMAGE_KEY), retired (kept for rollback) or pruned (its objects are deleted)';
COMMENT ON COLUMN images.last_error IS 'Why the last activation or prune of this image failed; empty after a success';
COMMENT ON COLUMN images.published_by IS 'The host that published or registered the build';
COMMENT ON COLUMN images.activated_by IS 'The host that last activated the image; empty when none did, or it was not kept';

ALTER TABLE images ENABLE ROW LEVEL SECURITY;
CREATE POLICY every_account ON images FOR SELECT USING (true);

INSERT INTO images (id, kind, ref, version, sha256, bytes, manifest, status, last_error, published_by, published_at, activated_by, activated_at, retired_at, pruned_at)
SELECT version, 'devbox', object_key, version, sha256, compressed_bytes, manifest, state, last_error, published_by, created_at, activated_by, activated_at, retired_at, pruned_at
FROM devbox_images
UNION ALL
SELECT digest, 'runtime', image_ref, version, substr(digest, 8), NULL, manifest, 'published', '', published_by, published_at, '', NULL, NULL, NULL
FROM runtime_images;

-- Every field of every row, read back. A difference stops the deploy, with nothing changed.
DO $$ DECLARE bad text; BEGIN
  SELECT string_agg(x, '; ') INTO bad FROM (
    SELECT 'devbox ' || coalesce(o.version, n.id) AS x FROM devbox_images o FULL JOIN (SELECT * FROM images WHERE kind = 'devbox') n ON n.id = o.version
    WHERE (o.version, o.object_key, o.sha256, o.compressed_bytes, o.manifest, o.state, o.published_by, o.created_at, o.activated_at, o.retired_at, o.pruned_at, o.last_error, o.activated_by)
      IS DISTINCT FROM (n.version, n.ref, n.sha256, n.bytes, n.manifest, n.status, n.published_by, n.published_at, n.activated_at, n.retired_at, n.pruned_at, n.last_error, n.activated_by)
    UNION ALL
    -- What had a column of its own is in the manifest. The program cut the time's nanoseconds for the column, and here they are rounded.
    SELECT 'runtime ' || coalesce(o.digest, n.id) FROM runtime_images o FULL JOIN (SELECT * FROM images WHERE kind = 'runtime') n ON n.id = o.digest
    WHERE (o.digest, o.image, o.image_ref, o.version, o.source_commit, o.platform, o.versions, o.gateway_ca_sha256, o.catalog, o.catalog_captured_at, o.manifest, o.published_by, o.published_at)
      IS DISTINCT FROM (n.id, n.manifest ->> 'image', n.ref, n.version, n.manifest ->> 'source_commit', n.manifest ->> 'platform', n.manifest -> 'versions', n.manifest ->> 'gateway_ca_sha256',
        n.manifest -> 'catalog', CASE WHEN abs(extract(epoch FROM o.catalog_captured_at - (n.manifest ->> 'catalog_captured_at')::timestamptz)) <= 0.000001 THEN o.catalog_captured_at END,
        n.manifest, n.published_by, n.published_at)) d;
  IF bad IS NOT NULL THEN RAISE EXCEPTION 'images differ from what they were copied from: %', left(bad, 1000); END IF;
END $$;

-- Put them aside. A query by an old name fails: it never answers with what was. /api/sql then says what the comment says: where the rows are.
ALTER TABLE devbox_images RENAME TO old_devbox_images;
ALTER TABLE runtime_images RENAME TO old_runtime_images;
COMMENT ON TABLE old_devbox_images IS 'Its rows are in images, with kind = ''devbox''. They change only there: the old table is a copy from when they moved, and a later release drops it';
COMMENT ON TABLE old_runtime_images IS 'Its rows are in images, with kind = ''runtime''. They change only there: the old table is a copy from when they moved, and a later release drops it';

ANALYZE images;
