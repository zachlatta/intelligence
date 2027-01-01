-- `intelligence shell` (docs/runtime-and-security.md, Shell sessions): a person's own shell in an idle
-- V2 container on one of their hosts. A session has a run credential of its own, never a workflow
-- run's: the gateway's model providers, reads of the one repository it names, and read-only PDW and proxy
-- secrets, each granted with no approval or approved by the owner for that session alone.
--
-- Additive only: every credential there is keeps its one owner. The gateway and the secret broker
-- deploy on their own: a broker from before this knows no shell, and refuses it everything.

-- deploy: overlap (the constraint replaced is a CHECK, which no upsert names; the new checks take every row the old version writes, the new columns are nullable, and the old version reads approvals through their run, so it never sees a shell's)
-- schema-growth: tables +1, views +1, columns +11, functions +1, triggers +1 (a shell session is no run, turn, train or gate, whose rows each need what it has none of; the view is what its page and its host read)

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

-- What a session waits on: an approval as a run's, of the same catalog entry, but the shell's own. It
-- opens nothing once its session has ended, and nothing for another session.
ALTER TABLE secret_approvals
    ADD COLUMN shell_id uuid REFERENCES shell_sessions(id) ON DELETE CASCADE,
    ALTER COLUMN run_id DROP NOT NULL,
    ADD CONSTRAINT secret_approvals_one_owner CHECK (num_nonnulls(run_id, shell_id) = 1);
CREATE UNIQUE INDEX secret_approvals_one_per_shell ON secret_approvals (catalog_id, shell_id)
    WHERE scope = 'per_run' AND shell_id IS NOT NULL;
CREATE UNIQUE INDEX secret_approvals_one_pending_shell_use ON secret_approvals (catalog_id, shell_id)
    WHERE scope = 'per_use' AND status = 'pending' AND shell_id IS NOT NULL;
COMMENT ON COLUMN secret_approvals.run_id IS 'The workflow run that waits on it; NULL for a shell session''s (shell_id)';
COMMENT ON COLUMN secret_approvals.shell_id IS
    'The shell session (shell_sessions.id) that waits on it, when it is one''s: per_run is then for that session. Exactly one of run_id and shell_id is set';
GRANT INSERT (shell_id) ON secret_approvals TO intelligence_secret_broker;

-- The proxy rule's host, path and methods say what an approval opens; the header template and the
-- vault item do not belong on a page that asks.
CREATE VIEW shell_approval_status WITH (security_invoker = true) AS
SELECT sa.id, sa.account_id, sa.shell_id, s.host, s.repo_url, s.created_at AS shell_opened_at, s.ended_at AS shell_ended_at,
       c.name AS catalog_name, c.engine AS catalog_engine, c.sensitivity,
       c.proxy_rule ->> 'host' AS proxy_host, c.proxy_rule ->> 'path_prefix' AS proxy_path, c.proxy_rule -> 'methods' AS proxy_methods,
       sa.scope, sa.why, sa.cost_estimate, sa.status, sa.requested_at, sa.decided_at, sa.decided_by, sa.used_at,
       CASE WHEN sa.status = 'pending' AND s.ended_at IS NOT NULL THEN 'session_ended' ELSE sa.status END AS effective_status,
       (sa.status = 'pending' AND s.ended_at IS NULL) AS actionable
FROM secret_approvals sa
JOIN shell_sessions s ON s.id = sa.shell_id
JOIN secret_catalog c ON c.id = sa.catalog_id;
COMMENT ON VIEW shell_approval_status IS
    'Each approval a shell session asked for, with its session and what it opens: read-only PDW (catalog_engine pdw) or a proxy secret (proxy_host, proxy_path, proxy_methods), for that session alone (scope per_run) or one use (per_use). effective_status is session_ended for one still pending when its shell ended; only an actionable one can be decided, POST /api/secret-approvals/{id}/approve|deny';
