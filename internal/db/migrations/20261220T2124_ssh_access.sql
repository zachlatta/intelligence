-- SSH access for V2 runs (README, SSH access (V2)): a run's agents reach an administration target only
-- through the gateway, one brokered session at a time, under a grant the account's owner made for
-- that run and target, until it expires or is revoked. The container never holds a private key,
-- never reaches the target itself and never forwards an agent.
--
-- ssh_targets is what may be reached: an address and port, the login, the principal the
-- target's sshd admits for that login (its AuthorizedPrincipalsFile, trusting the account's user
-- CA), the pinned host keys and the longest a session may last. Metadata only: no private key.
--
-- ssh_grants gives one run one target until expires_at, optionally pinned to one exact command.
-- It ends at its expiry, when it is revoked, when its run ends and when its target is disabled;
-- each revocation sends NOTIFY ssh_grant_revoked, so the gateway ends the grant's open sessions
-- at once.
--
-- ssh_sessions is each brokered session: whether its command was the grant's pinned one, its
-- length, the certificate's serial, start, end and why it ended (the gateway writes them). Never
-- the command's text, its stdin or its output: an agent's command may hold anything, and this
-- table outlives the grant.

CREATE TABLE ssh_targets (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name        text NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9._-]{0,62}$'),
    address     text NOT NULL CHECK (address ~ '^[A-Za-z0-9][A-Za-z0-9.:-]{0,252}$'),
    port        integer NOT NULL DEFAULT 22 CHECK (port BETWEEN 1 AND 65535),
    login       text NOT NULL CHECK (login ~ '^[a-z_][a-z0-9_.-]{0,31}$'),
    principal   text NOT NULL CHECK (principal ~ '^[A-Za-z0-9_.@-]{1,128}$'),
    host_keys   text[] NOT NULL CHECK (cardinality(host_keys) BETWEEN 1 AND 8),
    max_session interval NOT NULL DEFAULT interval '1 hour'
        CHECK (max_session > interval '0' AND max_session <= interval '8 hours'),
    created_by  text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    disabled_at timestamptz
);

CREATE UNIQUE INDEX ssh_targets_live_name ON ssh_targets (account_id, name) WHERE disabled_at IS NULL;

COMMENT ON TABLE ssh_targets IS 'SSH targets a V2 run may be granted: address, port, login, the principal its sshd admits for that login under the account''s user CA, pinned host keys and the longest session. No private key';
COMMENT ON COLUMN ssh_targets.principal IS 'The certificate principal the target''s AuthorizedPrincipalsFile lists for login (session certificates also carry intelligence-run-<run id>)';
COMMENT ON COLUMN ssh_targets.host_keys IS 'Pinned host keys, OpenSSH public key lines: the gateway refuses any other';
COMMENT ON COLUMN ssh_targets.max_session IS 'The longest one session (one certificate) may last; a grant''s end comes first when sooner';
COMMENT ON COLUMN ssh_targets.disabled_at IS 'Set when the target is removed: its live grants are revoked (target_disabled) and its sessions end';

ALTER TABLE ssh_targets ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON ssh_targets FOR SELECT USING (account_id = (SELECT current_account_id()));

CREATE TABLE ssh_grants (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id    bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id        uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    target_id     uuid NOT NULL REFERENCES ssh_targets(id) ON DELETE CASCADE,
    command       text CHECK (command IS NULL OR length(command) BETWEEN 1 AND 4096),
    reason        text NOT NULL DEFAULT '' CHECK (length(reason) <= 500),
    granted_by    text NOT NULL,
    granted_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    revoked_at    timestamptz,
    revoked_by    text NOT NULL DEFAULT '',
    revoke_reason text NOT NULL DEFAULT '' CHECK (revoke_reason IN ('', 'manual', 'run_ended', 'target_disabled')),
    CHECK (expires_at > granted_at AND expires_at <= granted_at + interval '24 hours'),
    CHECK ((revoked_at IS NULL) = (revoke_reason = ''))
);

CREATE INDEX ssh_grants_run_live ON ssh_grants (run_id) WHERE revoked_at IS NULL;
CREATE INDEX ssh_grants_target_live ON ssh_grants (target_id) WHERE revoked_at IS NULL;
CREATE INDEX ssh_grants_account ON ssh_grants (account_id, granted_at DESC);

COMMENT ON TABLE ssh_grants IS 'One run''s SSH access to one target until expires_at (at most 24 hours), optionally pinned to one exact command; ends at its expiry, revocation, the run''s end or the target''s removal';
COMMENT ON COLUMN ssh_grants.command IS 'The one command the run may run on the target, exactly; NULL: any command, each session''s certificate still pinned to its own';
COMMENT ON COLUMN ssh_grants.revoke_reason IS 'manual (the owner revoked it), run_ended (the run ended) or target_disabled (the target was removed)';

ALTER TABLE ssh_grants ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON ssh_grants FOR SELECT USING (account_id = (SELECT current_account_id()));

CREATE TABLE ssh_sessions (
    id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id            bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    grant_id              uuid NOT NULL REFERENCES ssh_grants(id) ON DELETE CASCADE,
    run_id                uuid NOT NULL,
    target_id             uuid NOT NULL,
    derived_credential_id uuid,
    host                  text NOT NULL DEFAULT '',
    command_match         text NOT NULL CHECK (command_match IN ('pinned', 'unpinned')),
    command_bytes         integer NOT NULL CHECK (command_bytes BETWEEN 1 AND 16384),
    cert_serial           text NOT NULL DEFAULT '',
    started_at            timestamptz NOT NULL DEFAULT now(),
    expires_at            timestamptz NOT NULL,
    ended_at              timestamptz,
    end_reason            text NOT NULL DEFAULT '' CHECK (end_reason IN (
        '', 'exit', 'expired', 'revoked', 'drained', 'error', 'client_gone', 'lost')),
    exit_status           integer,
    detail                text NOT NULL DEFAULT '' CHECK (length(detail) <= 500),
    CHECK ((ended_at IS NULL) = (end_reason = ''))
);

CREATE INDEX ssh_sessions_grant ON ssh_sessions (grant_id, started_at DESC);
CREATE INDEX ssh_sessions_open ON ssh_sessions (started_at) WHERE ended_at IS NULL;
CREATE INDEX ssh_sessions_account ON ssh_sessions (account_id, started_at DESC);

COMMENT ON TABLE ssh_sessions IS 'Each SSH session the gateway brokered for a run: whether its command was the grant''s pinned one and its length (never its text, stdin or output), the certificate''s serial, when it started and ended, and why (exit, expired, revoked, drained, error, client_gone, lost)';
COMMENT ON COLUMN ssh_sessions.command_match IS 'pinned: the command was exactly the grant''s pinned command (ssh_grants.command); unpinned: the grant pins none, and the command is not kept';
COMMENT ON COLUMN ssh_sessions.command_bytes IS 'The agent''s command''s length in bytes: the command itself is never stored';
COMMENT ON COLUMN ssh_sessions.host IS 'The host the run''s request came from (its gateway token''s)';
COMMENT ON COLUMN ssh_sessions.expires_at IS 'The session certificate''s end: the grant''s, the run credential''s or the target''s longest session, whichever is first';

ALTER TABLE ssh_sessions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON ssh_sessions FOR SELECT USING (account_id = (SELECT current_account_id()));

-- Every revocation tells the gateway, which ends the grant's open sessions.
CREATE FUNCTION ssh_grants_revoked_notify() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('ssh_grant_revoked', NEW.id::text);
    RETURN NEW;
END;
$$;

CREATE TRIGGER ssh_grants_revoked_notify
    AFTER UPDATE OF revoked_at ON ssh_grants
    FOR EACH ROW
    WHEN (OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL)
    EXECUTE FUNCTION ssh_grants_revoked_notify();

-- A run that ends (whatever ends it) revokes its SSH grants.
CREATE FUNCTION workflow_runs_revoke_ssh_grants_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE ssh_grants SET revoked_at = now(), revoke_reason = 'run_ended'
     WHERE run_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER workflow_runs_revoke_ssh_grants_on_end
    AFTER UPDATE OF status ON workflow_runs
    FOR EACH ROW
    WHEN (NEW.status IN ('succeeded', 'failed', 'canceled') AND OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION workflow_runs_revoke_ssh_grants_on_end();

-- A target that is removed revokes its grants.
CREATE FUNCTION ssh_targets_revoke_grants_on_disable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE ssh_grants SET revoked_at = now(), revoke_reason = 'target_disabled'
     WHERE target_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER ssh_targets_revoke_grants_on_disable
    AFTER UPDATE OF disabled_at ON ssh_targets
    FOR EACH ROW
    WHEN (OLD.disabled_at IS NULL AND NEW.disabled_at IS NOT NULL)
    EXECUTE FUNCTION ssh_targets_revoke_grants_on_disable();

-- Each grant as it stands now: live, expired or revoked, and its sessions.
CREATE VIEW ssh_grant_status WITH (security_invoker = true) AS
SELECT g.id, g.account_id, g.run_id, g.target_id, t.name AS target, t.login, t.address, t.port,
       g.command, g.reason, g.granted_by, g.granted_at, g.expires_at, g.revoked_at, g.revoked_by, g.revoke_reason,
       CASE WHEN g.revoked_at IS NOT NULL THEN 'revoked'
            WHEN g.expires_at <= now() THEN 'expired'
            ELSE 'live' END AS state,
       (SELECT count(*) FROM ssh_sessions s WHERE s.grant_id = g.id) AS sessions,
       (SELECT count(*) FROM ssh_sessions s WHERE s.grant_id = g.id AND s.ended_at IS NULL) AS open_sessions,
       (SELECT max(s.started_at) FROM ssh_sessions s WHERE s.grant_id = g.id) AS last_session_at
  FROM ssh_grants g
  JOIN ssh_targets t ON t.id = g.target_id;

COMMENT ON VIEW ssh_grant_status IS 'Each SSH grant with its target, its state now (live, expired or revoked) and its sessions (all, open, the last start)';

-- The secret broker reads targets and grants to sign a session's certificate (it writes only its
-- derived_credentials row, kind ssh_cert, and secret_events, as for any lease).
GRANT SELECT ON ssh_targets, ssh_grants TO intelligence_secret_broker;
CREATE POLICY secret_broker_reads ON ssh_targets FOR SELECT TO intelligence_secret_broker USING (true);
CREATE POLICY secret_broker_reads ON ssh_grants FOR SELECT TO intelligence_secret_broker USING (true);
