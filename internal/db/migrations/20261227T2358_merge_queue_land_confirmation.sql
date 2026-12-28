-- The owner's confirmation that the merge queue may land, and whose runs' changes a release host may test.
-- Each column is empty at first, and nothing that is
-- there changes, so the version before this one runs on it as before: what it writes to mode moves
-- updated_at, and so ends a confirmation.
ALTER TABLE repo_queue_settings
    ADD COLUMN land_confirmed_at timestamptz,
    ADD COLUMN land_confirmed_write timestamptz,
    ADD COLUMN land_binding text,
    ADD COLUMN land_policy text,
    ADD COLUMN land_seal bytea,
    ADD COLUMN land_check jsonb,
    ADD COLUMN land_checked_at timestamptz,
    ADD COLUMN unwalled_host_allowlist jsonb NOT NULL DEFAULT '{}'::jsonb;

COMMENT ON COLUMN repo_queue_settings.mode IS 'The account''s choice. land has an effect only with file_mode land and the owner''s confirmation (land_seal); without either, the queue plans as in shadow';
COMMENT ON COLUMN repo_queue_settings.land_confirmed_at IS 'When the owner turned landing on, with their password; NULL: it is not on. Only what was signed off after it can be in a release';
COMMENT ON COLUMN repo_queue_settings.land_confirmed_write IS 'The updated_at the confirmation is for. When they differ, something else wrote these settings since, and the confirmation is over';
COMMENT ON COLUMN repo_queue_settings.land_binding IS 'A checksum of what they confirmed: the release App, account, repository, branch and each host''s public key';
COMMENT ON COLUMN repo_queue_settings.land_policy IS 'A checksum of the release rules they confirmed';
COMMENT ON COLUMN repo_queue_settings.land_seal IS 'The confirmation, encrypted with the server''s key, so that no write to this table can make one. It holds no secret';
COMMENT ON COLUMN repo_queue_settings.land_check IS 'What the last check of the release App''s login said: its permissions and the branch''s rules, never a token';
COMMENT ON COLUMN repo_queue_settings.land_checked_at IS 'When that was';
COMMENT ON COLUMN repo_queue_settings.unwalled_host_allowlist IS 'While release checks run without a wall around them: by release host, the other hosts whose runs'' changes it may test, {"<release host>": ["<run host>"]}. Only the owner sets it. A release host may always test its own runs'' changes';
