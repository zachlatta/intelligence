-- Last server observation for /queue and SQL readers. Never authorizes a release.
CREATE TABLE public.merge_queue_release_status (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repository text NOT NULL,
    effective_mode text NOT NULL CHECK (effective_mode IN ('off', 'land', 'draining')),
    active boolean GENERATED ALWAYS AS (effective_mode = 'land') STORED,
    draining boolean GENERATED ALWAYS AS (effective_mode = 'draining') STORED,
    confirmed boolean NOT NULL,
    can_confirm boolean NOT NULL,
    confirm_token text NOT NULL,
    requirements_json jsonb NOT NULL CHECK (jsonb_typeof(requirements_json) = 'array'),
    notices_json jsonb NOT NULL CHECK (jsonb_typeof(notices_json) = 'array'),
    signing_host_ready boolean NOT NULL,
    rules_mismatch boolean NOT NULL,
    rules_mismatch_reason text NOT NULL,
    login_check_matches boolean NOT NULL,
    login_check_fresh boolean NOT NULL,
    observed_at timestamptz NOT NULL,
    PRIMARY KEY (account_id, repository)
);

COMMENT ON TABLE merge_queue_release_status IS 'Release gate and setup shown on /queue, as of observed_at. Missing or older than two minutes means unknown. Never used for authorization';
COMMENT ON COLUMN merge_queue_release_status.confirm_token IS 'Public digest of the current binding and policy for the confirmation form. Empty when unconfigured';
COMMENT ON COLUMN merge_queue_release_status.requirements_json IS 'In order, each with code, who (owner or setup) and message';
COMMENT ON COLUMN merge_queue_release_status.login_check_matches IS 'Whether repo_queue_settings.land_check belongs to this setup';
COMMENT ON COLUMN merge_queue_release_status.login_check_fresh IS 'Whether the matching check was within ten minutes at observation time';

ALTER TABLE merge_queue_release_status ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON merge_queue_release_status FOR SELECT USING (account_id = (SELECT current_account_id()));
