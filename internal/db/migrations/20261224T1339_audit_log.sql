-- Append-only audit log for state changes not already covered by domain event tables,
-- non-secret browser session identifiers, and the unified security-invoker audit_log view.

ALTER TABLE sessions
    ADD COLUMN id uuid NOT NULL DEFAULT gen_random_uuid(),
    ADD COLUMN client_ip text NOT NULL DEFAULT '';

CREATE UNIQUE INDEX sessions_id_key ON sessions (id);

COMMENT ON COLUMN sessions.id IS 'Non-secret session identifier used in audit_events and session revocation';
COMMENT ON COLUMN sessions.client_ip IS 'Client IP address recorded when the session was created';

-- Who acted, for the trails that did not say it fully (a browser's session, device and address):
-- {"kind", "id", "session_id", "device", "client_addr"}, NULL when the server acted or the row is
-- older than this column.
ALTER TABLE workflow_run_events ADD COLUMN caller jsonb;
ALTER TABLE workflow_proposal_events ADD COLUMN caller jsonb;
ALTER TABLE secret_events ADD COLUMN caller jsonb;
ALTER TABLE secret_policy_events ADD COLUMN caller jsonb;
ALTER TABLE bot_file_revisions ADD COLUMN caller jsonb;
ALTER TABLE bot_owner_rule_revisions ADD COLUMN caller jsonb;
ALTER TABLE bot_goal_events ADD COLUMN caller jsonb;
ALTER TABLE devbox_spend_limit_changes ADD COLUMN caller jsonb;

-- The one trail the view reads that had no index to read an account's newest events by.
CREATE INDEX workflow_run_events_account ON workflow_run_events (account_id, at DESC);

CREATE TABLE audit_events (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    created_at     timestamptz NOT NULL DEFAULT now(),
    account_id     bigint REFERENCES accounts(id) ON DELETE CASCADE,
    actor_kind     text NOT NULL CHECK (actor_kind IN (
                       'browser', 'agent_token', 'bot_turn', 'host_key',
                       'mcp', 'api_key', 'server', 'anonymous'
                   )),
    actor_id       text NOT NULL DEFAULT '',
    action         text NOT NULL CHECK (action <> ''),
    object_type    text NOT NULL CHECK (object_type <> ''),
    object_id      text NOT NULL DEFAULT '',
    result         text NOT NULL CHECK (result IN ('done', 'refused')),
    summary        jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(summary) = 'object'),
    deleted_counts jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(deleted_counts) = 'object'),
    session_id     uuid,
    device         text NOT NULL DEFAULT '',
    client_addr    text NOT NULL DEFAULT ''
);

CREATE INDEX audit_events_account_created ON audit_events (account_id, created_at DESC, id DESC);
CREATE INDEX audit_events_account_object ON audit_events (account_id, object_type, object_id, created_at DESC);
CREATE INDEX audit_events_account_actor ON audit_events (account_id, actor_kind, actor_id, created_at DESC);

COMMENT ON TABLE audit_events IS 'Append-only audit log of account, host, session, token, device, bot, workflow, schedule, broker, spending-limit, and server-cleanup changes; never stores secrets, tokens, passwords, key hashes, message bodies, or file contents';
COMMENT ON COLUMN audit_events.actor_kind IS 'Caller type: browser, agent_token, bot_turn, host_key, mcp, api_key, server, or anonymous';
COMMENT ON COLUMN audit_events.actor_id IS 'Identifier of the caller (username, token UUID, host name, bot turn UUID, etc.)';
COMMENT ON COLUMN audit_events.action IS 'Dotted action name such as host.remove, session.sign_in, or workflow.update';
COMMENT ON COLUMN audit_events.object_type IS 'Kind of target object such as host, host_key, session, agent_token, bot, workflow, or spending_limit';
COMMENT ON COLUMN audit_events.object_id IS 'Identifier of the target object (host name, UUID, etc.)';
COMMENT ON COLUMN audit_events.result IS 'Outcome: done or refused';
COMMENT ON COLUMN audit_events.summary IS 'Secret-free structured summary of before/after metadata';
COMMENT ON COLUMN audit_events.deleted_counts IS 'Counts of dependent rows removed with this change (e.g. transcripts, agents, workspaces)';
COMMENT ON COLUMN audit_events.session_id IS 'Non-secret browser session UUID (sessions.id) when acted from a browser';
COMMENT ON COLUMN audit_events.device IS 'Plain-English browser/device description (e.g. Chrome on Mac)';
COMMENT ON COLUMN audit_events.client_addr IS 'Client IP address when acted over HTTP';

ALTER TABLE audit_events ENABLE ROW LEVEL SECURITY;
-- A row without an account is no account's to read, whoever it is about: a refused attempt by a
-- caller nobody could name, or a change to a host that has left its account. The one exception is
-- how many requests nobody was signed in for were pruned, which everyone could read themselves
-- (http_requests), named in full so no other row can slip through.
CREATE POLICY own_or_server ON audit_events FOR SELECT
    USING (account_id = (SELECT current_account_id()) OR (account_id IS NULL AND actor_kind = 'server'
        AND action = 'server_cleanup.prune_request_timings' AND object_type = 'server_cleanup' AND object_id = 'prune_request_timings'));

CREATE FUNCTION audit_events_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- Only deleting the account itself takes its rows (ON DELETE CASCADE, once the account is gone).
    IF TG_OP = 'DELETE' AND OLD.account_id IS NOT NULL
       AND NOT EXISTS (SELECT 1 FROM accounts WHERE id = OLD.account_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'audit_events is append-only: % refused', TG_OP;
END
$$;

CREATE TRIGGER audit_events_append_only
    BEFORE UPDATE OR DELETE ON audit_events
    FOR EACH ROW EXECUTE FUNCTION audit_events_append_only();

CREATE TRIGGER audit_events_no_truncate
    BEFORE TRUNCATE ON audit_events
    FOR EACH STATEMENT EXECUTE FUNCTION audit_events_append_only();

CREATE VIEW audit_log WITH (security_invoker = true) AS
SELECT
    'audit_events'::text AS source,
    'audit_events:' || e.id::text AS event_id,
    e.created_at,
    e.account_id,
    e.actor_kind,
    e.actor_id,
    e.action,
    e.object_type,
    e.object_id,
    e.result,
    e.summary,
    e.deleted_counts,
    e.session_id,
    e.device,
    e.client_addr
FROM audit_events e

UNION ALL

SELECT
    'workflow_run_events'::text AS source,
    'workflow_run_events:' || e.id::text AS event_id,
    e.at AS created_at,
    e.account_id,
    CASE
        WHEN e.agent_token_id IS NOT NULL THEN 'agent_token'
        WHEN e.mcp_token_id IS NOT NULL THEN 'mcp'
        WHEN e.api_key_id IS NOT NULL THEN 'api_key'
        WHEN e.caller IS NOT NULL THEN e.caller->>'kind'
        WHEN coalesce(e.actor_host, '') <> '' THEN 'host_key'
        -- a person's or an agent's act, from before its caller was kept
        WHEN e.kind IN ('reply', 'input', 'cancel', 'resume', 'signoff_approved', 'secrets_dismissed') THEN 'unknown'
        ELSE 'server'
    END AS actor_kind,
    CASE
        WHEN e.agent_token_id IS NOT NULL THEN e.agent_token_id::text
        WHEN e.mcp_token_id IS NOT NULL THEN e.mcp_token_id::text
        WHEN e.api_key_id IS NOT NULL THEN e.api_key_id::text
        WHEN e.caller IS NOT NULL THEN coalesce(e.caller->>'id', '')
        WHEN coalesce(e.actor_host, '') <> '' THEN e.actor_host
        ELSE ''
    END AS actor_id,
    'workflow_run.' || e.kind AS action,
    'workflow_run'::text AS object_type,
    e.run_id::text AS object_id,
    'done'::text AS result,
    jsonb_strip_nulls(jsonb_build_object(
        'kind', e.kind,
        'step', e.step,
        'to_step', e.to_step,
        'actor_agent_id', nullif(coalesce(e.actor_agent_id, ''), ''),
        'standing_input_id', e.standing_input_id
    )) AS summary,
    '{}'::jsonb AS deleted_counts,
    (e.caller->>'session_id')::uuid AS session_id,
    coalesce(e.caller->>'device', '') AS device,
    coalesce(e.caller->>'client_addr', '') AS client_addr
FROM workflow_run_events e

UNION ALL

SELECT
    'workflow_proposal_events'::text AS source,
    'workflow_proposal_events:' || e.id::text AS event_id,
    e.at AS created_at,
    e.account_id,
    CASE
        WHEN e.bot_turn_id IS NOT NULL THEN 'bot_turn'
        WHEN e.agent_token_id IS NOT NULL THEN 'agent_token'
        WHEN e.actor LIKE 'mcp:%' THEN 'mcp'
        WHEN e.actor LIKE 'host:%' THEN 'host_key'
        WHEN e.actor <> '' THEN 'browser'
        ELSE 'server'
    END AS actor_kind,
    CASE
        WHEN e.bot_turn_id IS NOT NULL THEN e.bot_turn_id::text
        WHEN e.agent_token_id IS NOT NULL THEN e.agent_token_id::text
        WHEN e.actor LIKE 'mcp:%' THEN substring(e.actor FROM 5)
        WHEN e.actor LIKE 'host:%' THEN substring(e.actor FROM 6)
        WHEN e.actor LIKE 'account:%' THEN substring(e.actor FROM 9)
        ELSE e.actor
    END AS actor_id,
    'workflow_proposal.' || e.kind AS action,
    'workflow_proposal'::text AS object_type,
    e.proposal_id::text AS object_id,
    'done'::text AS result,
    jsonb_strip_nulls(jsonb_build_object(
        'kind', e.kind,
        'revision', e.revision,
        'on_behalf_of', e.on_behalf_of,
        'bot_id', e.bot_id,
        'actor_agent_id', nullif(e.actor_agent_id, '')
    )) AS summary,
    '{}'::jsonb AS deleted_counts,
    (e.caller->>'session_id')::uuid AS session_id,
    coalesce(e.caller->>'device', '') AS device,
    coalesce(e.caller->>'client_addr', '') AS client_addr
FROM workflow_proposal_events e

UNION ALL

SELECT
    'agent_approval_token_uses'::text AS source,
    'agent_approval_token_uses:' || u.id::text AS event_id,
    u.at AS created_at,
    u.account_id,
    CASE
        WHEN u.bot_turn_id IS NOT NULL THEN 'bot_turn'
        ELSE 'agent_token'
    END AS actor_kind,
    CASE
        WHEN u.bot_turn_id IS NOT NULL THEN u.bot_turn_id::text
        ELSE u.token_id::text
    END AS actor_id,
    'agent_token.use.' || u.action AS action,
    CASE
        WHEN u.run_id IS NOT NULL THEN 'workflow_run'
        WHEN u.proposal_id IS NOT NULL THEN 'workflow_proposal'
        WHEN u.bot_id IS NOT NULL THEN 'bot'
        WHEN u.workflow_id IS NOT NULL THEN 'workflow'
        ELSE 'agent_token'
    END AS object_type,
    coalesce(u.run_id::text, u.proposal_id::text, u.bot_id::text, u.workflow_id::text, u.token_id::text) AS object_id,
    CASE WHEN u.allowed THEN 'done' ELSE 'refused' END AS result,
    jsonb_strip_nulls(jsonb_build_object(
        'token_id', u.token_id,
        'action', u.action,
        'agent_id', nullif(u.agent_id, ''),
        'refusal', nullif(u.refusal, '')
    )) AS summary,
    '{}'::jsonb AS deleted_counts,
    NULL::uuid AS session_id,
    ''::text AS device,
    ''::text AS client_addr
FROM agent_approval_token_uses u

UNION ALL

SELECT
    'secret_events'::text AS source,
    'secret_events:' || e.id::text AS event_id,
    e.at AS created_at,
    e.account_id,
    -- host is the credential's, not always the caller's: whoever asked is in caller. A revocation
    -- without one is the server's own sweep, or a gateway token's from before caller was kept.
    CASE
        WHEN e.caller IS NOT NULL THEN e.caller->>'kind'
        WHEN e.kind = 'revoke' AND e.detail LIKE 'gateway token:%' THEN 'unknown'
        WHEN e.kind = 'revoke' OR e.host = '' THEN 'server'
        ELSE 'host_key'
    END AS actor_kind,
    CASE
        WHEN e.caller IS NOT NULL THEN coalesce(e.caller->>'id', '')
        WHEN e.kind = 'revoke' THEN ''
        ELSE e.host
    END AS actor_id,
    'secret.' || e.kind AS action,
    'secret'::text AS object_type,
    coalesce(nullif(e.secret_name, ''), e.derived_credential_id::text, e.run_credential_id::text, '') AS object_id,
    CASE WHEN e.kind = 'deny' THEN 'refused' ELSE 'done' END AS result,
    jsonb_strip_nulls(jsonb_build_object(
        'secret_name', nullif(e.secret_name, ''),
        'host', nullif(e.host, ''),
        'delivery', nullif(e.delivery, ''),
        'destination', nullif(e.destination, ''),
        'use_count', e.use_count,
        'run_id', e.run_id,
        'detail', nullif(e.detail, '')
    )) AS summary,
    '{}'::jsonb AS deleted_counts,
    (e.caller->>'session_id')::uuid AS session_id,
    coalesce(e.caller->>'device', '') AS device,
    coalesce(e.caller->>'client_addr', '') AS client_addr
FROM secret_events e

UNION ALL

SELECT
    'secret_policy_events'::text AS source,
    'secret_policy_events:' || e.id::text AS event_id,
    e.at AS created_at,
    e.account_id,
    'browser'::text AS actor_kind,
    regexp_replace(e.actor, '^account:', '') AS actor_id,
    'secret_policy.' || e.action AS action,
    'secret_policy'::text AS object_type,
    e.grant_id::text AS object_id,
    'done'::text AS result,
    jsonb_build_object('scope', e.scope) || e.detail AS summary,
    '{}'::jsonb AS deleted_counts,
    (e.caller->>'session_id')::uuid AS session_id,
    coalesce(e.caller->>'device', '') AS device,
    coalesce(e.caller->>'client_addr', '') AS client_addr
FROM secret_policy_events e

UNION ALL

SELECT
    'bot_file_revisions'::text AS source,
    'bot_file_revisions:' || r.id::text AS event_id,
    r.at AS created_at,
    r.account_id,
    CASE
        WHEN r.turn_id IS NOT NULL THEN 'bot_turn'
        WHEN r.actor LIKE 'agent-token:%' THEN 'agent_token'
        WHEN r.actor LIKE 'account:%' THEN 'browser'
        ELSE 'server'
    END AS actor_kind,
    CASE
        WHEN r.turn_id IS NOT NULL THEN r.turn_id::text
        ELSE regexp_replace(r.actor, '^(agent-token|account):', '')
    END AS actor_id,
    'bot_file.' || r.op AS action,
    'bot_file'::text AS object_type,
    r.bot_id::text || ':' || r.path AS object_id,
    'done'::text AS result,
    jsonb_strip_nulls(jsonb_build_object(
        'bot_id', r.bot_id,
        'path', r.path,
        'revision', r.revision,
        'size_bytes', r.size_bytes,
        'origin_class', r.origin_class,
        'turn_id', r.turn_id
    )) AS summary,
    '{}'::jsonb AS deleted_counts,
    (r.caller->>'session_id')::uuid AS session_id,
    coalesce(r.caller->>'device', '') AS device,
    coalesce(r.caller->>'client_addr', '') AS client_addr
FROM bot_file_revisions r

UNION ALL

SELECT
    'bot_owner_rule_revisions'::text AS source,
    'bot_owner_rule_revisions:' || r.id::text AS event_id,
    r.at AS created_at,
    r.account_id,
    CASE
        WHEN r.actor LIKE 'agent-token:%' THEN 'agent_token'
        WHEN r.actor LIKE 'account:%' THEN 'browser'
        ELSE 'server'
    END AS actor_kind,
    regexp_replace(r.actor, '^(agent-token|account):', '') AS actor_id,
    'bot_owner_rules.update'::text AS action,
    'bot_owner_rules'::text AS object_type,
    'account:' || r.account_id::text AS object_id,
    'done'::text AS result,
    jsonb_build_object(
        'revision', r.revision,
        'size_bytes', r.size_bytes
    ) AS summary,
    '{}'::jsonb AS deleted_counts,
    (r.caller->>'session_id')::uuid AS session_id,
    coalesce(r.caller->>'device', '') AS device,
    coalesce(r.caller->>'client_addr', '') AS client_addr
FROM bot_owner_rule_revisions r

UNION ALL

SELECT
    'bot_goal_events'::text AS source,
    'bot_goal_events:' || e.id::text AS event_id,
    e.created_at,
    e.account_id,
    CASE
        WHEN e.turn_id IS NOT NULL THEN 'bot_turn'
        WHEN e.caller IS NOT NULL THEN e.caller->>'kind'
        ELSE 'unknown'
    END AS actor_kind,
    coalesce(e.turn_id::text, e.caller->>'id', '') AS actor_id,
    'bot_goal.' || e.kind AS action,
    'bot_goal'::text AS object_type,
    e.goal_id::text AS object_id,
    'done'::text AS result,
    jsonb_strip_nulls(jsonb_build_object(
        'bot_id', e.bot_id,
        'round', e.round,
        'decision', nullif(e.decision, ''),
        'made_progress', e.made_progress
    )) AS summary,
    '{}'::jsonb AS deleted_counts,
    (e.caller->>'session_id')::uuid AS session_id,
    coalesce(e.caller->>'device', '') AS device,
    coalesce(e.caller->>'client_addr', '') AS client_addr
FROM bot_goal_events e

UNION ALL

SELECT
    'devbox_instance_events'::text AS source,
    'devbox_instance_events:' || e.id::text AS event_id,
    e.at AS created_at,
    e.account_id,
    'server'::text AS actor_kind,
    ''::text AS actor_id,
    'devbox.' || e.state AS action,
    'devbox'::text AS object_type,
    e.instance_id::text AS object_id,
    'done'::text AS result,
    jsonb_strip_nulls(jsonb_build_object(
        'state', e.state,
        'step', nullif(e.step, ''),
        'detail', nullif(e.detail, ''),
        'error', nullif(e.error, '')
    )) AS summary,
    '{}'::jsonb AS deleted_counts,
    NULL::uuid AS session_id,
    ''::text AS device,
    ''::text AS client_addr
FROM devbox_instance_events e

UNION ALL

SELECT
    'gateway_budget_events'::text AS source,
    'gateway_budget_events:' || e.id::text AS event_id,
    e.at AS created_at,
    e.account_id,
    'server'::text AS actor_kind,
    e.host AS actor_id,
    'spending_limit.' || e.action AS action,
    'spending_limit'::text AS object_type,
    coalesce(e.run_id::text, e.credential_id::text) AS object_id,
    CASE WHEN e.action = 'waiting_budget' THEN 'refused' ELSE 'done' END AS result,
    jsonb_strip_nulls(jsonb_build_object(
        'credential_id', e.credential_id,
        'run_id', e.run_id,
        'host', nullif(e.host, ''),
        'provider', nullif(e.provider, ''),
        'used_tokens', e.used_tokens,
        'cap_tokens', e.cap_tokens
    )) AS summary,
    '{}'::jsonb AS deleted_counts,
    NULL::uuid AS session_id,
    ''::text AS device,
    ''::text AS client_addr
FROM gateway_budget_events e

UNION ALL

SELECT
    'devbox_spend_limit_changes'::text AS source,
    'devbox_spend_limit_changes:' || c.id::text AS event_id,
    c.changed_at AS created_at,
    c.account_id,
    coalesce(c.caller->>'kind', 'browser') AS actor_kind,
    coalesce(nullif(c.caller->>'id', ''), c.changed_by) AS actor_id,
    CASE WHEN c.new_usd IS NULL THEN 'spending_limit.clear' ELSE 'spending_limit.update' END AS action,
    'spending_limit'::text AS object_type,
    'devbox_' || c.limit_name AS object_id,
    'done'::text AS result,
    jsonb_build_object(
        'limit', c.limit_name,
        'before', jsonb_build_object('usd', c.old_usd, 'in_force_usd', coalesce(c.old_usd, c.server_usd)),
        'after', jsonb_build_object('usd', c.new_usd, 'in_force_usd', coalesce(c.new_usd, c.server_usd)),
        'server_usd', c.server_usd
    ) AS summary,
    '{}'::jsonb AS deleted_counts,
    (c.caller->>'session_id')::uuid AS session_id,
    coalesce(c.caller->>'device', '') AS device,
    coalesce(c.caller->>'client_addr', '') AS client_addr
FROM devbox_spend_limit_changes c;

COMMENT ON VIEW audit_log IS 'Changes and refused attempts in the account (README says which refusals are left out): audit_events and the other event tables (source names each), in one shape; an account reads only its own. actor_kind is that of audit_events, or unknown for an act older than its table''s caller column';
