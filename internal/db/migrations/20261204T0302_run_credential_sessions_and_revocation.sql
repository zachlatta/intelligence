-- Run credentials (irt_) for Grimm V2 sessions as well as workflow runs, and their revocation
-- cascade (V2; nothing in V1 mints one).
--
-- A run credential belongs to exactly one workflow run or one Grimm session: run_id stays as it
-- was, grimm_session_id is new, and one of the two is set. Each run or session has at most one live
-- credential.
--
-- Revoking a run credential (setting revoked_at, by any path) revokes every credential derived
-- from it in the same transaction. A gateway token (igt_) is wholly ours, so its revoke_result is
-- 'ok'; other kinds keep revoke_result '' until the secret broker has revoked them upstream.
-- Every revocation, suspension and deletion sends NOTIFY run_credential_revoked with 'rc:<id>' (a
-- run credential) or 'dc:<id>' (a derived credential), so the gateway drops its cached grants at
-- once. A workflow run that ends, or a Grimm session that is archived, revokes its credentials.

ALTER TABLE run_credentials
    ADD COLUMN grimm_session_id uuid REFERENCES grimm_sessions(id) ON DELETE CASCADE;
ALTER TABLE run_credentials ALTER COLUMN run_id DROP NOT NULL;
ALTER TABLE run_credentials
    ADD CONSTRAINT run_credentials_run_or_session CHECK ((run_id IS NULL) <> (grimm_session_id IS NULL));
ALTER TABLE run_credentials DROP CONSTRAINT run_credentials_revoke_reason_check;
ALTER TABLE run_credentials ADD CONSTRAINT run_credentials_revoke_reason_check CHECK (revoke_reason IN (
    '', 'container_exit', 'run_ended', 'session_ended', 'host_lost', 'idle', 'ttl', 'generation', 'manual', 'anomaly'));

CREATE UNIQUE INDEX run_credentials_one_live_per_session ON run_credentials (grimm_session_id)
    WHERE revoked_at IS NULL AND grimm_session_id IS NOT NULL;
CREATE INDEX run_credentials_session ON run_credentials (grimm_session_id, generation)
    WHERE grimm_session_id IS NOT NULL;

COMMENT ON COLUMN run_credentials.grimm_session_id IS
    'The Grimm session the credential belongs to, when it is not a workflow run''s (exactly one of run_id and grimm_session_id is set)';

-- NOTIFY run_credential_revoked for the row: 'rc:<id>' for run_credentials, 'dc:<id>' for
-- derived_credentials.
CREATE FUNCTION run_credential_revoked_notify() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    rec record;
BEGIN
    IF TG_OP = 'DELETE' THEN
        rec := OLD;
    ELSE
        rec := NEW;
    END IF;
    PERFORM pg_notify('run_credential_revoked',
        CASE WHEN TG_TABLE_NAME = 'run_credentials' THEN 'rc:' ELSE 'dc:' END || rec.id::text);
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

-- A run credential that is revoked revokes everything derived from it (each of which notifies).
CREATE FUNCTION run_credentials_revoke_cascade() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE derived_credentials
       SET revoked_at = NEW.revoked_at,
           revoke_result = CASE WHEN kind = 'gateway' THEN 'ok' ELSE '' END
     WHERE run_credential_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER run_credentials_revoke_cascade
    AFTER UPDATE OF revoked_at ON run_credentials
    FOR EACH ROW
    WHEN (OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL)
    EXECUTE FUNCTION run_credentials_revoke_cascade();

CREATE TRIGGER run_credentials_revoked_notify
    AFTER UPDATE OF revoked_at, suspended_at ON run_credentials
    FOR EACH ROW
    WHEN ((OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL)
       OR (OLD.suspended_at IS NULL AND NEW.suspended_at IS NOT NULL))
    EXECUTE FUNCTION run_credential_revoked_notify();

CREATE TRIGGER run_credentials_deleted_notify
    AFTER DELETE ON run_credentials
    FOR EACH ROW
    EXECUTE FUNCTION run_credential_revoked_notify();

CREATE TRIGGER derived_credentials_revoked_notify
    AFTER UPDATE OF revoked_at ON derived_credentials
    FOR EACH ROW
    WHEN (OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL)
    EXECUTE FUNCTION run_credential_revoked_notify();

CREATE TRIGGER derived_credentials_deleted_notify
    AFTER DELETE ON derived_credentials
    FOR EACH ROW
    EXECUTE FUNCTION run_credential_revoked_notify();

-- A workflow run that ends (whatever path ends it) revokes its run credentials.
CREATE FUNCTION workflow_runs_revoke_credentials_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'run_ended'
     WHERE run_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER workflow_runs_revoke_credentials_on_end
    AFTER UPDATE OF status ON workflow_runs
    FOR EACH ROW
    WHEN (NEW.status IN ('succeeded', 'failed', 'canceled') AND OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION workflow_runs_revoke_credentials_on_end();

-- A Grimm session that is archived revokes its run credentials.
CREATE FUNCTION grimm_sessions_revoke_credentials_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'session_ended'
     WHERE grimm_session_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER grimm_sessions_revoke_credentials_on_end
    AFTER UPDATE OF status ON grimm_sessions
    FOR EACH ROW
    WHEN (NEW.status <> 'active' AND OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION grimm_sessions_revoke_credentials_on_end();
