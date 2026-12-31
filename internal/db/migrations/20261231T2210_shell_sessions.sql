-- `intelligence shell` (docs/runtime-and-security.md, Shell sessions): a person's own shell in an idle
-- V2 container on one of their hosts. A session has a run credential of its own, never a workflow
-- run's: the gateway's model providers, reads of the one repository it names, read-only PDW and the
-- proxy secrets that need no approval.
--
-- Additive only: every credential there is keeps its one owner. The gateway and the secret broker
-- deploy on their own: a broker from before this knows no shell, and refuses it everything.

-- deploy: overlap (the constraint replaced is a CHECK, which no upsert names; the new one takes every row the old version writes, and the new column is nullable)

CREATE TABLE shell_sessions (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    host       text NOT NULL CHECK (host <> ''),
    repo_url   text NOT NULL DEFAULT '' CHECK (repo_url = '' OR repo_url ~ '^github[.]com/[a-z0-9][a-z0-9-]{0,38}/[a-z0-9._-]{1,100}$'),
    image      text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    ended_at   timestamptz,
    end_reason text NOT NULL DEFAULT '' CHECK (end_reason IN ('', 'exit', 'failed', 'lost')),
    exit_code  integer,
    CHECK ((ended_at IS NULL) = (end_reason = ''))
);
CREATE INDEX shell_sessions_account ON shell_sessions (account_id, created_at DESC);

COMMENT ON TABLE shell_sessions IS 'Each `intelligence shell`: a person''s shell in an idle V2 container of its own on one of the account''s hosts';
COMMENT ON COLUMN shell_sessions.repo_url IS 'The repository checked out in it, as github.com/<owner>/<repo>; empty for none';
COMMENT ON COLUMN shell_sessions.image IS 'The runtime image its container runs, by digest';
COMMENT ON COLUMN shell_sessions.ended_at IS 'When its host removed the container; NULL while it is open, or when its host never came back to say';
COMMENT ON COLUMN shell_sessions.end_reason IS 'exit: the shell ended; failed: it never opened; lost: its command died and the host removed what it left';
COMMENT ON COLUMN shell_sessions.exit_code IS 'The shell''s own exit code; NULL when it did not end by itself';

ALTER TABLE shell_sessions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON shell_sessions FOR SELECT USING (account_id = (SELECT current_account_id()));
GRANT SELECT (id, account_id, repo_url, created_at, ended_at) ON shell_sessions TO intelligence_secret_broker;
CREATE POLICY secret_broker_reads ON shell_sessions FOR SELECT TO intelligence_secret_broker USING (true);

ALTER TABLE run_credentials ADD COLUMN shell_id uuid REFERENCES shell_sessions(id) ON DELETE CASCADE;
ALTER TABLE run_credentials
    DROP CONSTRAINT run_credentials_one_owner,
    ADD CONSTRAINT run_credentials_one_owner CHECK (num_nonnulls(run_id, bot_turn_id, train_id, gate_command_id, shell_id) = 1);
CREATE UNIQUE INDEX run_credentials_one_live_per_shell ON run_credentials (shell_id)
    WHERE revoked_at IS NULL AND shell_id IS NOT NULL;
CREATE INDEX run_credentials_shell ON run_credentials (shell_id, generation)
    WHERE shell_id IS NOT NULL;
COMMENT ON COLUMN run_credentials.shell_id IS
    'The shell session (shell_sessions.id) the credential belongs to, when it is one''s. Exactly one of run_id, bot_turn_id, train_id, gate_command_id and shell_id is set';

-- A session that ends revokes its credential, and with it everything derived from it.
CREATE FUNCTION shell_sessions_revoke_credentials_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'run_ended'
     WHERE shell_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER shell_sessions_revoke_credentials_on_end
    AFTER UPDATE OF ended_at ON shell_sessions
    FOR EACH ROW
    WHEN (OLD.ended_at IS NULL AND NEW.ended_at IS NOT NULL)
    EXECUTE FUNCTION shell_sessions_revoke_credentials_on_end();
