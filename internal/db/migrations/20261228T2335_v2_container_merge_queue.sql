-- Devbox-native V2 container merge queue releases:
-- 1. run_credentials gains train_id so ephemeral container merge trains hold a scoped irt_ root
--    (strictly GitHub-only in the secret broker), revoked automatically when the train leaves
--    releasing or ends.
-- 2. repo_queue_settings gains owner-confirmed land_rules and observed .intelligence/release.json
--    columns, with read-only SELECT on (land_policy, land_rules) for intelligence_secret_broker.
-- 3. repo_merge_trains gains container_id and runtime ('', 'host', 'container'), with read-only
--    SELECT on (runtime, container_id) for intelligence_secret_broker.
--
-- Additive only: existing run and bot-turn credentials and legacy host trains continue unchanged.

ALTER TABLE run_credentials
    ADD COLUMN train_id uuid REFERENCES repo_merge_trains(id) ON DELETE CASCADE;

ALTER TABLE run_credentials
    DROP CONSTRAINT run_credentials_run_or_bot_turn,
    ADD CONSTRAINT run_credentials_one_owner CHECK (num_nonnulls(run_id, bot_turn_id, train_id) = 1);

CREATE UNIQUE INDEX run_credentials_one_live_per_train ON run_credentials (train_id)
    WHERE revoked_at IS NULL AND train_id IS NOT NULL;
CREATE INDEX run_credentials_train ON run_credentials (train_id, generation)
    WHERE train_id IS NOT NULL;

COMMENT ON COLUMN run_credentials.train_id IS
    'The container merge train (repo_merge_trains.id) the credential belongs to, when it is not a workflow run''s or bot turn''s. Exactly one of run_id, bot_turn_id and train_id is set';

-- A container merge train that stops releasing or ends revokes its live run_credentials,
-- cascading to derived_credentials and sending NOTIFY run_credential_revoked via the existing
-- run_credentials triggers.
CREATE FUNCTION repo_merge_trains_revoke_credentials_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'run_ended'
     WHERE train_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER repo_merge_trains_revoke_credentials_on_end
    AFTER UPDATE OF state, ended_at ON repo_merge_trains
    FOR EACH ROW
    WHEN ((NEW.state <> 'releasing' OR NEW.ended_at IS NOT NULL)
      AND (OLD.state IS DISTINCT FROM NEW.state OR OLD.ended_at IS DISTINCT FROM NEW.ended_at))
    EXECUTE FUNCTION repo_merge_trains_revoke_credentials_on_end();

ALTER TABLE repo_queue_settings
    ADD COLUMN land_rules jsonb CHECK (land_rules IS NULL OR jsonb_typeof(land_rules) = 'object'),
    ADD COLUMN observed_release_rules jsonb CHECK (observed_release_rules IS NULL OR jsonb_typeof(observed_release_rules) = 'object'),
    ADD COLUMN observed_release_rules_sha text NOT NULL DEFAULT '',
    ADD COLUMN observed_release_rules_error text NOT NULL DEFAULT '',
    ADD COLUMN observed_release_rules_at timestamptz;

COMMENT ON COLUMN repo_queue_settings.land_rules IS
    'The owner-confirmed .intelligence/release.json rules sealed by land_seal for container merge queue releases';
COMMENT ON COLUMN repo_queue_settings.observed_release_rules IS
    'The latest parsed .intelligence/release.json observed on the repository''s base branch';
COMMENT ON COLUMN repo_queue_settings.observed_release_rules_sha IS
    'The base branch commit SHA at which observed_release_rules was last read';
COMMENT ON COLUMN repo_queue_settings.observed_release_rules_error IS
    'Why .intelligence/release.json could not be read or parsed on the base branch; empty when valid';
COMMENT ON COLUMN repo_queue_settings.observed_release_rules_at IS
    'When observed_release_rules was last observed on the base branch';

GRANT SELECT (land_policy, land_rules) ON repo_queue_settings TO intelligence_secret_broker;

ALTER TABLE repo_merge_trains
    ADD COLUMN container_id text NOT NULL DEFAULT '',
    ADD COLUMN runtime text NOT NULL DEFAULT '' CHECK (runtime IN ('', 'host', 'container'));

COMMENT ON COLUMN repo_merge_trains.container_id IS
    'The ephemeral V2 container id running a container merge train; empty for host trains';
COMMENT ON COLUMN repo_merge_trains.runtime IS
    'Where this train executes: host (legacy host train), container (ephemeral V2 container train), or empty (shadow/legacy)';

GRANT SELECT (runtime, container_id) ON repo_merge_trains TO intelligence_secret_broker;
