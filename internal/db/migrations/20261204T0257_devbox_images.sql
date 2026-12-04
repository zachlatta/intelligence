-- Devbox images: the rootfs builds in the devboxes object storage, which one new boxes install,
-- and which were pruned. The builder registers a build (state uploading), uploads it with
-- presigned URLs, and activates it once the server has checked the objects; the old active image
-- is retired, kept a while for rollback, then its objects are deleted (pruned).
CREATE TABLE devbox_images (
    version          text PRIMARY KEY,
    object_key       text NOT NULL UNIQUE,
    sha256           text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    compressed_bytes bigint NOT NULL CHECK (compressed_bytes > 0),
    manifest         jsonb NOT NULL,
    state            text NOT NULL DEFAULT 'uploading'
                     CHECK (state IN ('uploading', 'active', 'retired', 'pruned')),
    published_by     text NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL,
    activated_at     timestamptz,
    retired_at       timestamptz,
    pruned_at        timestamptz,
    last_error       text NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX devbox_images_one_active ON devbox_images ((true)) WHERE state = 'active';

COMMENT ON TABLE devbox_images IS 'devbox rootfs images in object storage; the one with state active is what new burst devboxes install (DEVBOXES_IMAGE_KEY/DEVBOXES_IMAGE_SHA256 only when none is active)';
COMMENT ON COLUMN devbox_images.version IS 'the build''s version (ubuntu-<release>-<apt snapshot date>-<commit>[-v<versions hash>])';
COMMENT ON COLUMN devbox_images.object_key IS 'the tarball''s object key; its manifest and .sha256 sit beside it';
COMMENT ON COLUMN devbox_images.manifest IS 'the build''s manifest.json: tool versions (paseo, claude, codex, ...), inputs and sizes';
COMMENT ON COLUMN devbox_images.state IS 'uploading (registered, not yet checked), active (installed on new boxes; at most one), retired (kept for rollback), pruned (objects deleted)';
COMMENT ON COLUMN devbox_images.published_by IS 'the host that registered the build';
COMMENT ON COLUMN devbox_images.last_error IS 'why the last activation or prune of this image failed; empty after a success';

ALTER TABLE devbox_images ENABLE ROW LEVEL SECURITY;
CREATE POLICY every_account ON devbox_images FOR SELECT USING (true);
