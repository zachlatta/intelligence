-- What people, programs, bots and hosts sign in with is one table, credentials, by the hash of its token. The values a run was given are
-- run_secrets. They take in sessions, mcp_tokens, sql_read_tokens, workflow_api_keys, bot_alert_keys, host_enrollments and host_pdw_tokens, and
-- workflow_run_secrets. Each id, token, end and seal stays as it is: nobody is signed out, and no key stops working.
-- The old tables stay for one release as old_<name>, to look back at. Nothing reads or writes them.
-- deploy: restart (the keys that the running server checks move to another table)
-- schema-growth: tables +2, views -2, columns +40, functions +2, triggers +3 (run and gateway tokens, host keys and permissions come into credentials next, and eight tables go in the next release)

-- The gateway and the secret broker go on meanwhile. A statement of theirs that holds one of these tables and waits for another would deadlock with
-- locks that are taken one by one. So take all of them at once, or none and try again.
DO $$
BEGIN
    FOR try IN 1..500 LOOP
        BEGIN
            LOCK TABLE sessions, mcp_tokens, sql_read_tokens, workflow_api_keys, bot_alert_keys, host_enrollments, host_pdw_tokens, workflow_run_secrets,
                workflow_runs, workflow_run_events, workflows, bots, accounts IN ACCESS EXCLUSIVE MODE NOWAIT;
            RETURN;
        EXCEPTION WHEN lock_not_available THEN PERFORM pg_sleep(0.02);
        END;
    END LOOP;
    RAISE EXCEPTION 'something has held one of these tables for 10 seconds' USING ERRCODE = 'lock_not_available'; -- the server tries again
END $$;

CREATE TABLE credentials (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id    bigint REFERENCES accounts(id) ON DELETE CASCADE,
    kind          text NOT NULL CHECK (kind IN ('session','mcp','sql','workflow','bot_alert','enrollment','host','host_pdw','run','gateway','agent')),
    parent_id     uuid REFERENCES credentials(id) ON DELETE CASCADE,
    owner_kind    text CHECK (owner_kind IN ('workflow','bot','run','turn','merge','command','shell')),
    owner_id      uuid,
    host          text NOT NULL DEFAULT '',
    container_id  text NOT NULL DEFAULT '',
    generation    integer NOT NULL DEFAULT 0 CHECK (generation >= 0),
    name          text NOT NULL DEFAULT '',
    prefix        text NOT NULL DEFAULT '',
    token_hash    bytea UNIQUE CHECK (octet_length(token_hash) = 32),
    sealed        bytea,
    scopes        text[] NOT NULL DEFAULT '{}',
    cap_tokens    bigint CHECK (cap_tokens > 0),
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz,
    idle_timeout  interval CHECK (idle_timeout > '0'),
    last_used_at  timestamptz,
    revoked_at    timestamptz,
    revoke_reason text NOT NULL DEFAULT '',
    state         jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(state) = 'object'),
    CONSTRAINT credentials_account CHECK (account_id IS NOT NULL OR kind = 'enrollment'),
    CONSTRAINT credentials_owner_pair CHECK ((owner_kind IS NULL) = (owner_id IS NULL)),
    CONSTRAINT credentials_reason CHECK (CASE WHEN kind IN ('run','host_pdw') THEN (revoked_at IS NULL) = (revoke_reason = '') ELSE revoke_reason = '' OR revoked_at IS NOT NULL END),
    -- Only these two are good until somebody ends them.
    CONSTRAINT credentials_ends CHECK (expires_at IS NOT NULL OR kind IN ('host','workflow')),
    -- Without a token there is nothing to check: only a PDW token from before its hash was kept has none.
    CONSTRAINT credentials_hashed CHECK (token_hash IS NOT NULL OR kind = 'host_pdw'),
    CONSTRAINT credentials_sealed CHECK ((sealed IS NOT NULL) = (kind = 'host_pdw')),
    CONSTRAINT credentials_host CHECK (host <> '' OR kind NOT IN ('enrollment','host','host_pdw','run','gateway')),
    CONSTRAINT credentials_names_owner CHECK (CASE kind
        WHEN 'workflow'  THEN owner_kind = 'workflow'
        WHEN 'bot_alert' THEN owner_kind = 'bot'
        WHEN 'run'       THEN owner_kind IN ('run','turn','merge','command','shell')
        WHEN 'gateway'   THEN parent_id IS NULL OR owner_id IS NOT NULL
        WHEN 'agent'     THEN true
        ELSE owner_id IS NULL END IS TRUE),
    -- A gate's root says whose gate it is: it ends with that bot, and its requests are that bot's.
    CONSTRAINT credentials_run CHECK (kind <> 'run' OR (container_id <> '' AND idle_timeout IS NOT NULL AND parent_id IS NULL AND (owner_kind = 'command') = (state ? 'bot_id'))),
    CONSTRAINT credentials_parent CHECK (parent_id IS NULL OR kind = 'gateway'),
    CONSTRAINT credentials_end_after_start CHECK (expires_at IS NULL OR expires_at > created_at OR kind NOT IN ('run','sql','bot_alert'))
) WITH (fillfactor = 85);
COMMENT ON TABLE credentials IS 'Everything that lets somebody in, by the hash of its token: browser sessions, MCP and SQL tokens, keys of workflows and bot alerts, and hosts'' enrollment codes and PDW tokens. Whose it is, what it opens (kind: each check of a token names it) and until when. The kinds host, run, gateway and agent have no rows yet';
COMMENT ON COLUMN credentials.owner_id IS 'The workflow or bot (owner_kind) that the key was made for';
COMMENT ON COLUMN credentials.prefix IS 'The start of the token, to tell one from another';
COMMENT ON COLUMN credentials.sealed IS 'A host''s PDW token, sealed with the server''s key and bound to this row''s id; no host is sent it. token_hash is then of the key that the host holds';
COMMENT ON COLUMN credentials.last_used_at IS 'When it last let somebody in, written once a minute at most (a bot alert key: at each alert)';
COMMENT ON COLUMN credentials.state IS 'What only one part of the server reads. session: user_agent, path (where it started) and ip. enrollment: secret (a hash) and claimed_at. host_pdw: token_id (PDW''s), syncs, synced_at, remote_revoked_at and remote_error';

CREATE INDEX credentials_account_kind ON credentials (account_id, kind, created_at DESC);
CREATE INDEX credentials_owner ON credentials (owner_kind, owner_id, created_at DESC) WHERE owner_id IS NOT NULL;
CREATE INDEX credentials_parent_id ON credentials (parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX credentials_live ON credentials (expires_at) WHERE revoked_at IS NULL;
CREATE UNIQUE INDEX credentials_one_root ON credentials (owner_kind, owner_id) WHERE kind = 'run' AND revoked_at IS NULL;
CREATE UNIQUE INDEX credentials_one_per_host ON credentials (kind, host) WHERE kind IN ('host','host_pdw') AND revoked_at IS NULL;
ALTER TABLE credentials ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON credentials FOR SELECT USING (account_id = (SELECT current_account_id()));

-- Ended is for good, and no end moves later: nothing brings a credential back, makes it last longer or moves it to another kind, account, owner or host.
-- (An enrollment has no account until somebody takes it.)
CREATE FUNCTION credential_stays_ended() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% %: one that ended stays ended, none lasts longer than it was made to, and none becomes another''s', TG_TABLE_NAME, OLD.id USING ERRCODE = 'check_violation';
END $$;
CREATE TRIGGER credential_stays_ended BEFORE UPDATE ON credentials FOR EACH ROW
    WHEN (OLD.revoked_at IS NOT NULL AND NEW.revoked_at IS NULL OR OLD.expires_at IS NOT NULL AND coalesce(NEW.expires_at > OLD.expires_at, true) OR coalesce(NEW.idle_timeout > OLD.idle_timeout, OLD.idle_timeout IS NOT NULL)
          OR OLD.kind <> NEW.kind OR OLD.account_id IS NOT NULL AND OLD.account_id IS DISTINCT FROM NEW.account_id OR OLD.host <> NEW.host
          OR (OLD.owner_kind, OLD.owner_id, OLD.parent_id) IS DISTINCT FROM (NEW.owner_kind, NEW.owner_id, NEW.parent_id))
    EXECUTE FUNCTION credential_stays_ended();

-- An owner that is deleted ends its keys. owner_id can have no foreign key: it names a row of one table or another.
CREATE FUNCTION end_access() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE credentials SET revoked_at = now(), revoke_reason = 'owner_deleted' WHERE owner_kind = TG_ARGV[0] AND owner_id = OLD.id AND revoked_at IS NULL;
    RETURN NULL;
END $$;
CREATE TRIGGER end_access AFTER DELETE ON workflows FOR EACH ROW EXECUTE FUNCTION end_access('workflow');
CREATE TRIGGER end_access AFTER DELETE ON bots FOR EACH ROW EXECUTE FUNCTION end_access('bot');

INSERT INTO credentials (id, account_id, kind, token_hash, created_at, expires_at, last_used_at, state)
    SELECT id, account_id, 'session', decode(token_hash, 'hex'), created_at, expires_at, last_seen_at,
           jsonb_build_object('user_agent', user_agent, 'path', created_from_path, 'ip', client_ip)
    FROM sessions WHERE kind = 'browser'; -- the server takes no embed session
INSERT INTO credentials (id, account_id, kind, token_hash, created_at, expires_at)
    SELECT id, account_id, 'mcp', decode(token_hash, 'hex'), created_at, expires_at FROM mcp_tokens;
INSERT INTO credentials (id, account_id, kind, name, prefix, token_hash, created_at, expires_at, last_used_at, revoked_at)
    SELECT id, account_id, 'sql', name, token_prefix, decode(token_hash, 'hex'), created_at, expires_at, last_used_at, revoked_at FROM sql_read_tokens;
INSERT INTO credentials (id, account_id, kind, owner_kind, owner_id, name, prefix, token_hash, created_at, last_used_at, revoked_at)
    SELECT id, account_id, 'workflow', 'workflow', workflow_id, name, key_prefix, decode(key_hash, 'hex'), created_at, last_used_at, revoked_at FROM workflow_api_keys;
INSERT INTO credentials (id, account_id, kind, owner_kind, owner_id, name, prefix, token_hash, created_at, expires_at, last_used_at, revoked_at)
    SELECT id, account_id, 'bot_alert', 'bot', bot_id, device_name, key_prefix, decode(key_hash, 'hex'), created_at, expires_at, last_used_at, revoked_at FROM bot_alert_keys;
INSERT INTO credentials (id, account_id, kind, host, token_hash, created_at, expires_at, state)
    SELECT id, account_id, 'enrollment', host, decode(code_hash, 'hex'), created_at, expires_at,
           jsonb_build_object('secret', secret_hash) || jsonb_strip_nulls(jsonb_build_object('claimed_at', claimed_at)) FROM host_enrollments;
INSERT INTO credentials (id, account_id, kind, host, name, token_hash, sealed, created_at, expires_at, idle_timeout, last_used_at, revoked_at, revoke_reason, state)
    SELECT id, account_id, 'host_pdw', host, client_name, access_hash, sealed, issued_at, expires_at, nullif(make_interval(secs => idle_timeout_s), '0'), last_used_at, revoked_at, revoke_reason,
           jsonb_build_object('token_id', token_id, 'syncs', syncs, 'remote_error', remote_error)
           || jsonb_strip_nulls(jsonb_build_object('synced_at', last_synced_at, 'remote_revoked_at', remote_revoked_at)) FROM host_pdw_tokens;

CREATE TABLE run_secrets (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id    bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id        uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    ask_event_id  bigint REFERENCES workflow_run_events(id) ON DELETE CASCADE,
    position      integer NOT NULL DEFAULT 0,
    name          text NOT NULL,
    note          text NOT NULL DEFAULT '',
    username      text NOT NULL DEFAULT '',
    multiline     boolean NOT NULL DEFAULT false,
    inferred      boolean NOT NULL DEFAULT false,
    status        text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','stored','dismissed','purged')),
    sealed        bytea,
    created_by    text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    stored_at     timestamptz,
    expires_at    timestamptz,
    purged_at     timestamptz,
    purge_reason  text NOT NULL DEFAULT '' CHECK (purge_reason IN ('','expired','deleted','run_ended')),
    CONSTRAINT run_secrets_wiped CHECK ((status = 'stored') = (sealed IS NOT NULL)),
    CONSTRAINT run_secrets_stored CHECK (status <> 'stored' OR (stored_at IS NOT NULL AND expires_at IS NOT NULL))
);
COMMENT ON TABLE run_secrets IS 'Each secret value a run asked for or was started with: sealed while it is stored, wiped when it expires or the run ends';
COMMENT ON COLUMN run_secrets.ask_event_id IS 'The ask that wanted it. NULL: given at launch, or sent as more input';
COMMENT ON COLUMN run_secrets.created_by IS 'Who gave the value';
COMMENT ON COLUMN run_secrets.inferred IS 'An optional Credential field guessed from the words of the ask (not from --secret or --blocked-by credential): it does not by itself send the run to the owner or keep a bot or agent from approving';
CREATE INDEX run_secrets_run ON run_secrets (run_id, ask_event_id, position);
CREATE INDEX run_secrets_account ON run_secrets (account_id, created_at DESC);
CREATE INDEX run_secrets_expiry ON run_secrets (expires_at) WHERE status = 'stored';
ALTER TABLE run_secrets ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_secrets FOR SELECT USING (account_id = (SELECT current_account_id()));
INSERT INTO run_secrets (id, account_id, run_id, ask_event_id, position, name, note, username, multiline, inferred, status, sealed, created_by, created_at, stored_at, expires_at, purged_at, purge_reason)
    SELECT id, account_id, run_id, ask_event_id, position, name, purpose, username, multiline, inferred, status, ciphertext, stored_by, created_at, stored_at, expires_at, purged_at, purge_reason FROM workflow_run_secrets;

CREATE OR REPLACE FUNCTION workflow_run_secrets_purge_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_secrets SET status = 'purged', sealed = NULL, purged_at = now(), purge_reason = 'run_ended' WHERE run_id = NEW.id AND status = 'stored';
    UPDATE run_secrets SET status = 'dismissed' WHERE run_id = NEW.id AND status = 'pending';
    RETURN NEW;
END $$;

-- Each old table worked out from the new ones, field for field. One that is not exactly the table itself stops the deploy, with nothing changed.
CREATE TEMP VIEW was_sessions AS SELECT encode(token_hash, 'hex') AS token_hash, account_id, created_at, expires_at, last_used_at AS last_seen_at, state->>'user_agent' AS user_agent, state->>'path' AS created_from_path, 'browser'::text AS kind, id, state->>'ip' AS client_ip
    FROM credentials WHERE kind = 'session' UNION ALL SELECT token_hash, account_id, created_at, expires_at, last_seen_at, user_agent, created_from_path, kind, id, client_ip FROM sessions WHERE kind <> 'browser';
CREATE TEMP VIEW was_mcp_tokens AS SELECT id, account_id, encode(token_hash, 'hex') AS token_hash, created_at, expires_at FROM credentials WHERE kind = 'mcp';
CREATE TEMP VIEW was_sql_read_tokens AS SELECT id, account_id, name, prefix AS token_prefix, encode(token_hash, 'hex') AS token_hash, created_at, expires_at, last_used_at, revoked_at FROM credentials WHERE kind = 'sql';
CREATE TEMP VIEW was_workflow_api_keys AS SELECT id, account_id, owner_id AS workflow_id, name, prefix AS key_prefix, encode(token_hash, 'hex') AS key_hash, created_at, last_used_at, revoked_at FROM credentials WHERE kind = 'workflow';
CREATE TEMP VIEW was_bot_alert_keys AS SELECT id, account_id, owner_id AS bot_id, name AS device_name, prefix AS key_prefix, encode(token_hash, 'hex') AS key_hash, created_at, expires_at, last_used_at, revoked_at FROM credentials WHERE kind = 'bot_alert';
CREATE TEMP VIEW was_host_enrollments AS SELECT id, host, encode(token_hash, 'hex') AS code_hash, state->>'secret' AS secret_hash, created_at, expires_at, account_id, (state->>'claimed_at')::timestamptz AS claimed_at FROM credentials WHERE kind = 'enrollment';
CREATE TEMP VIEW was_host_pdw_tokens AS SELECT id, account_id, host, state->>'token_id' AS token_id, name AS client_name, sealed, created_at AS issued_at, expires_at, coalesce(extract(epoch FROM idle_timeout), 0)::integer AS idle_timeout_s, (state->>'synced_at')::timestamptz AS last_synced_at, (state->>'syncs')::integer AS syncs, revoked_at, revoke_reason, (state->>'remote_revoked_at')::timestamptz AS remote_revoked_at, state->>'remote_error' AS remote_error, token_hash AS access_hash, last_used_at
    FROM credentials WHERE kind = 'host_pdw';
CREATE TEMP VIEW was_workflow_run_secrets AS SELECT id, run_id, account_id, ask_event_id, position, name, note AS purpose, username, multiline, status, sealed AS ciphertext, created_by AS stored_by, stored_at, expires_at, purged_at, purge_reason, created_at, CASE WHEN ask_event_id IS NULL THEN 'launch' ELSE 'ask' END AS source, inferred FROM run_secrets;
DO $$
DECLARE
    t text;
    kind text;
    cols text;
    wrong bigint;
    fk text;
BEGIN
    FOR t, kind IN SELECT * FROM (VALUES ('sessions', 'session'), ('mcp_tokens', 'mcp'), ('sql_read_tokens', 'sql'), ('workflow_api_keys', 'workflow'), ('bot_alert_keys', 'bot_alert'),
            ('host_enrollments', 'enrollment'), ('host_pdw_tokens', 'host_pdw'), ('workflow_run_secrets', NULL)) moved LOOP
        SELECT string_agg(quote_ident(attname), ', ' ORDER BY attnum) INTO cols FROM pg_attribute WHERE attrelid = t::regclass AND attnum > 0 AND NOT attisdropped;
        EXECUTE format('SELECT count(*) FROM ((SELECT %1$s FROM %2$I EXCEPT ALL SELECT %1$s FROM was_%2$s) UNION ALL (SELECT %1$s FROM was_%2$s EXCEPT ALL SELECT %1$s FROM %2$I)) x', cols, t) INTO wrong;
        IF wrong > 0 THEN
            RAISE EXCEPTION '% was not copied as it is: % rows differ', t, wrong;
        END IF;
        EXECUTE format('DROP VIEW was_%s', t);
        -- Put it aside. Without its foreign keys nothing deletes its rows, and a query by the old name fails: it never answers with what was.
        -- /api/sql then says what the comment says: where the rows are.
        FOR fk IN SELECT conname FROM pg_constraint WHERE conrelid = t::regclass AND contype = 'f' LOOP
            EXECUTE format('ALTER TABLE %I DROP CONSTRAINT %I', t, fk);
        END LOOP;
        EXECUTE format('ALTER TABLE %I RENAME TO %I', t, 'old_' || t);
        EXECUTE format('COMMENT ON TABLE %I IS %L', 'old_' || t, 'Its rows are in ' || coalesce('credentials, with kind = ' || quote_literal(kind), 'run_secrets') || '. They change only there: the old table is a copy from when they moved, and the next release drops it');
    END LOOP;
END $$;
-- The copy put aside keeps no value: one that is wiped when its run ends, or expires, must not live on there.
ALTER TABLE old_workflow_run_secrets DROP CONSTRAINT workflow_run_secrets_check;
UPDATE old_workflow_run_secrets SET ciphertext = NULL WHERE ciphertext IS NOT NULL;

-- What pointed at the old tables points at the new ones: the ids are the same.
ALTER TABLE workflow_runs DROP CONSTRAINT workflow_runs_api_key_id_fkey, ADD CONSTRAINT workflow_runs_api_key_id_fkey FOREIGN KEY (api_key_id) REFERENCES credentials(id) ON DELETE SET NULL;
ALTER TABLE workflow_run_events DROP CONSTRAINT workflow_run_events_api_key_id_fkey, ADD CONSTRAINT workflow_run_events_api_key_id_fkey FOREIGN KEY (api_key_id) REFERENCES credentials(id) ON DELETE SET NULL;
-- A sign-out deletes its session, and the delete looks for its id in both of these: without an index, in every row of them.
CREATE INDEX workflow_runs_api_key ON workflow_runs (api_key_id) WHERE api_key_id IS NOT NULL;
CREATE INDEX workflow_run_events_api_key ON workflow_run_events (api_key_id) WHERE api_key_id IS NOT NULL;

-- The secret broker stops at its start when its role may write a column it does not know. So no table that stays is the role's to write as a whole, only the
-- columns it writes today: one that a later migration adds is not among them.
REVOKE INSERT ON secret_broker_roots, secret_broker_status FROM intelligence_secret_broker;
REVOKE UPDATE ON secret_broker_status FROM intelligence_secret_broker;
GRANT INSERT (account_id, name, sealed, created_at, updated_at) ON secret_broker_roots TO intelligence_secret_broker;
GRANT INSERT (account_id, version, capabilities, started_at, seen_at), UPDATE (account_id, version, capabilities, started_at, seen_at) ON secret_broker_status TO intelligence_secret_broker;

COMMENT ON COLUMN workflow_run_events.mcp_token_id IS 'MCP token (credentials.id) that sent this input with the workflow_input tool; kept after the token is revoked';
COMMENT ON COLUMN audit.client IS 'From where: session_id (credentials.id of a session), device, client_addr. Of an act that came with a caller also its kind, id, mcp_token_id, via (mcp_card or bots_chat) and bot_group (the proposals decided together)';

DROP VIEW sql_read_token_status, bot_alert_key_status;
-- The other views and functions that name one of these two read the new one: what they use of it is called the same there.
DO $$
DECLARE
    aside text[] := ARRAY['sessions','mcp_tokens','sql_read_tokens','workflow_api_keys','bot_alert_keys','host_enrollments','host_pdw_tokens','workflow_run_secrets'];
    v record;
    left_over text;
BEGIN
    FOR v IN SELECT c.oid::regclass AS name, pg_get_viewdef(c.oid) AS def FROM pg_class c
             WHERE c.relkind = 'v' AND c.relnamespace = 'public'::regnamespace AND pg_get_viewdef(c.oid) ~ '\mold_workflow_(api_keys|run_secrets)\M' LOOP
        EXECUTE format('CREATE OR REPLACE VIEW %s WITH (security_invoker = true) AS %s', v.name,
            regexp_replace(regexp_replace(v.def, '\mold_workflow_api_keys\M', 'credentials', 'g'), '\mold_workflow_run_secrets\M', 'run_secrets', 'g'));
    END LOOP;
    FOR v IN SELECT pg_get_functiondef(p.oid) AS def FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace AND p.prokind = 'f' AND p.prosrc ~ '\mworkflow_run_secrets\M' LOOP
        EXECUTE regexp_replace(v.def, '\mworkflow_run_secrets\M', 'run_secrets', 'g');
    END LOOP;

    -- One that still reads what was put aside would answer with rows of the past. It stops the deploy.
    SELECT string_agg(DISTINCT what, ', ') INTO left_over FROM (
        SELECT 'view ' || r.ev_class::regclass AS what FROM pg_depend d JOIN pg_rewrite r ON r.oid = d.objid
            WHERE d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid::regclass::text = ANY (SELECT 'old_' || unnest(aside))
        UNION ALL SELECT 'policy on ' || p.polrelid::regclass FROM pg_depend d JOIN pg_policy p ON p.oid = d.objid
            WHERE d.classid = 'pg_policy'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid::regclass::text = ANY (SELECT 'old_' || unnest(aside)) AND d.refobjid <> p.polrelid
        UNION ALL SELECT 'function ' || proname FROM pg_proc WHERE pronamespace = 'public'::regnamespace
            AND prosrc ~* ('\m(from|join|into|update)\s+(' || array_to_string(aside, '|') || ')\M')) x;
    IF left_over IS NOT NULL THEN
        RAISE EXCEPTION 'these still read a table that was put aside: %', left_over;
    END IF;
END $$;
ANALYZE credentials, run_secrets;
