-- An image keeps the host that registered it (published_by); the host that last activated it is its
-- own column. Images activated before this have none. The previous server neither reads nor writes it.
ALTER TABLE devbox_images ADD COLUMN activated_by text NOT NULL DEFAULT '';

COMMENT ON COLUMN devbox_images.activated_by IS 'the host that last activated the image; empty when it never was, or was before this column';
