-- Grimm is gone: drop its tables, views, trigger function and the columns other tables kept for
-- it. MCP clients' prefills stay, in workflow_prefill_entries (formerly grimm_workflow_prefills),
-- read through the workflow_prefills view as before.

-- Views that read Grimm relations or columns, rebuilt below without them.
DROP VIEW run_gateway_budgets;
DROP VIEW gateway_token_budgets;
DROP VIEW workflow_graph_nodes;
DROP VIEW devbox_proposal_status;
DROP VIEW workflow_prefills;

DROP VIEW grimm_agents, grimm_host_resources, grimm_now_running, grimm_opt_in_quota, grimm_quota,
    grimm_session_connection, grimm_session_status, grimm_session_workflow_items, grimm_thread,
    grimm_update_subjects, grimm_worker_status, grimm_workflow_run_status;

-- Rows that belonged to Grimm sessions (a session's credentials, secret requests and approvals,
-- and the scheduler's placements of session containers), then the columns that named them.
DELETE FROM run_credentials WHERE grimm_session_id IS NOT NULL;
DELETE FROM secret_requests WHERE grimm_session_id IS NOT NULL;
DELETE FROM secret_approvals WHERE grimm_session_id IS NOT NULL;
DELETE FROM scheduler_decisions WHERE session_id IS NOT NULL;

ALTER TABLE run_credentials DROP CONSTRAINT run_credentials_run_or_session;
ALTER TABLE run_credentials DROP COLUMN grimm_session_id;
ALTER TABLE run_credentials ALTER COLUMN run_id SET NOT NULL;
UPDATE run_credentials SET revoke_reason = 'manual' WHERE revoke_reason = 'session_ended';
ALTER TABLE run_credentials DROP CONSTRAINT run_credentials_revoke_reason_check;
ALTER TABLE run_credentials ADD CONSTRAINT run_credentials_revoke_reason_check CHECK (revoke_reason IN
    ('', 'container_exit', 'run_ended', 'host_lost', 'idle', 'ttl', 'generation', 'manual', 'anomaly'));

ALTER TABLE secret_requests DROP CONSTRAINT secret_requests_check;
ALTER TABLE secret_requests DROP COLUMN grimm_session_id;
ALTER TABLE secret_requests ALTER COLUMN run_id SET NOT NULL;
ALTER TABLE secret_requests ADD CONSTRAINT secret_requests_run_id_name_key UNIQUE (run_id, name);

ALTER TABLE secret_approvals DROP CONSTRAINT secret_approvals_check;
ALTER TABLE secret_approvals DROP COLUMN grimm_session_id;
ALTER TABLE secret_approvals ALTER COLUMN run_id SET NOT NULL;
CREATE UNIQUE INDEX secret_approvals_one_per_run ON secret_approvals (catalog_id, run_id)
    WHERE scope = 'per_run';
CREATE UNIQUE INDEX secret_approvals_one_pending_use ON secret_approvals (catalog_id, run_id)
    WHERE scope = 'per_use' AND status = 'pending';

ALTER TABLE scheduler_decisions DROP COLUMN session_id;
ALTER TABLE workflow_run_events DROP COLUMN grimm_session_id;
ALTER TABLE devbox_proposals DROP COLUMN session_id;
ALTER TABLE accounts DROP COLUMN grimm_phone_notifications;
-- The Docker sandbox capability hosts reported for sandboxed Grimm sessions.
ALTER TABLE hosts DROP COLUMN container_available, DROP COLUMN container_runtime,
    DROP COLUMN container_default_image, DROP COLUMN container_providers, DROP COLUMN container_error;

-- Prefills: only MCP clients (and the account) make them now.
DELETE FROM grimm_workflow_prefills WHERE session_id IS NOT NULL;
ALTER TABLE grimm_workflow_prefills DROP CONSTRAINT grimm_workflow_prefills_attribution_check;
DROP INDEX grimm_workflow_prefills_session_run, grimm_workflow_prefills_session,
    grimm_workflow_prefills_session_proposal, grimm_workflow_prefills_account_target;
ALTER TABLE grimm_workflow_prefills DROP COLUMN session_id;
ALTER TABLE grimm_workflow_prefills RENAME TO workflow_prefill_entries;
ALTER TABLE workflow_prefill_entries ADD CONSTRAINT workflow_prefill_entries_created_by_check CHECK (created_by <> '');
CREATE INDEX workflow_prefill_entries_account_target
    ON workflow_prefill_entries (account_id, target_kind, status, created_at DESC);
DO $$
DECLARE
    c record;
BEGIN
    FOR c IN SELECT conname FROM pg_constraint
             WHERE conrelid = 'workflow_prefill_entries'::regclass AND conname LIKE 'grimm\_workflow\_prefills\_%' LOOP
        EXECUTE format('ALTER TABLE workflow_prefill_entries RENAME CONSTRAINT %I TO %I',
            c.conname, 'workflow_prefill_entries_' || substr(c.conname, length('grimm_workflow_prefills_') + 1));
    END LOOP;
    FOR c IN SELECT indexrelid::regclass::text AS name FROM pg_index
             WHERE indrelid = 'workflow_prefill_entries'::regclass AND indexrelid::regclass::text LIKE 'grimm\_workflow\_prefills\_%' LOOP
        EXECUTE format('ALTER INDEX %I RENAME TO %I',
            c.name, 'workflow_prefill_entries_' || substr(c.name, length('grimm_workflow_prefills_') + 1));
    END LOOP;
END
$$;

COMMENT ON TABLE workflow_prefill_entries IS
    'Suggested edits to pending workflow proposals and drafted answers or recommendations for workflow asks, from MCP clients (created_by mcp:<token id>); only the human acts on them';
COMMENT ON COLUMN workflow_prefill_entries.created_by IS
    'Who made the prefill: mcp:<token id> for an MCP client';

-- Grimm's own tables, and the trigger function that revoked a session's credentials.
DROP TABLE grimm_bus_reads, grimm_directive_deliveries, grimm_directives, grimm_events,
    grimm_managers, grimm_messages, grimm_push_state, grimm_session_container_events,
    grimm_session_containers, grimm_session_placements, grimm_session_presence, grimm_wakeups,
    grimm_workers, grimm_workflow_attachments, grimm_workflow_runs, grimm_sessions;
DROP FUNCTION grimm_sessions_revoke_credentials_on_end();

-- Grimm's notifications (its replies, proposals, asks and failed runs) no longer stream.
DELETE FROM notification_events WHERE kind LIKE 'grimm\_%';
COMMENT ON COLUMN notification_events.kind IS
    'Notification category: workflow_ask, workflow_failed, gateway_budget (test: retired test events)';
COMMENT ON COLUMN notification_events.conversation_id IS
    'Stable conversation identifier, e.g. workflow-<run-id>; one Android notification per conversation';

-- Comments that still named Grimm or its sessions.
COMMENT ON TABLE secret_requests IS
    'Secrets each workflow run asked for (from its workflow, its repository or the run); a request grants nothing';
COMMENT ON TABLE workflow_run_host_moves IS
    'Host changes of workflow runs: move (by hand), auto (placed by the queue for host "auto"), replace (re-placed after waiting too long on a named host), burst (re-homed onto a ready ephemeral burst host) and reschedule (a V2 container run placed again after its host was lost)';
COMMENT ON COLUMN derived_credentials.cap_tokens IS
    'Gateway: the most tokens (input + cache write + cache read + output) its scope may use through the gateway: the whole run for a run''s token, the token itself for a host-scoped token. NULL: no cap (tokens minted before caps)';
COMMENT ON TABLE gateway_budget_events IS
    'Each time a run (or a host-scoped gateway token) went over its token cap: usage, cap, what the gateway did (waiting_budget or alert) and when the server pushed it';

CREATE VIEW workflow_prefills WITH (security_invoker = true) AS
SELECT pf.id,
       pf.account_id,
       pf.target_kind,
       pf.proposal_id,
       coalesce(pf.run_id, p.started_run_id) AS run_id,
       pf.ask_event_id,
       pf.summary,
       pf.input,
       pf.repo,
       pf.host,
       pf.reply_text,
       pf.recommendation,
       pf.note,
       pf.created_by,
       CASE WHEN pf.created_by LIKE 'mcp:%' THEN 'mcp' ELSE 'account' END AS source,
       pf.status,
       pf.created_at,
       pf.updated_at,
       pf.status = 'pending' AND CASE pf.target_kind
           WHEN 'proposal' THEN coalesce(ps.effective_status = 'pending', false)
           ELSE coalesce(r.status IN ('waiting', 'parked_signoff')
               AND pf.ask_event_id = coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint), false)
       END AS active
FROM workflow_prefill_entries pf
LEFT JOIN workflow_proposals p ON p.id = pf.proposal_id
LEFT JOIN workflow_proposal_status ps ON ps.id = pf.proposal_id
LEFT JOIN workflow_runs r ON r.id = coalesce(pf.run_id, p.started_run_id);

COMMENT ON VIEW workflow_prefills IS 'Suggested edits to pending workflow proposals and drafted replies to waiting asks, from an MCP client (source mcp). active: still pending and its proposal or ask still waits on the human. A prefill never approves, edits or answers anything by itself.';

CREATE VIEW devbox_proposal_status WITH (security_invoker = true) AS
SELECT p.id,
       p.account_id,
       p.status,
       CASE WHEN p.status = 'pending' AND p.expires_at <= now() THEN 'expired' ELSE p.status END AS effective_status,
       p.provider,
       p.spec_json,
       p.hourly_usd,
       p.est_hours,
       p.est_total_usd,
       p.idle_timeout_min,
       p.hard_lifetime_min,
       p.spend_cap_usd,
       p.trigger_reason,
       p.queued_run_ids,
       p.created_at,
       p.expires_at,
       p.decided_at,
       p.decided_by,
       p.devbox_id,
       coalesce(d.host_name, '') AS devbox_host_name,
       coalesce(d.state, '') AS devbox_state,
       coalesce(d.last_error, '') AS devbox_error,
       p.repos
FROM devbox_proposals p
LEFT JOIN devbox_instances d ON d.id = p.devbox_id;

COMMENT ON VIEW devbox_proposal_status IS
    'Burst devbox proposals with live expiry (effective_status) and linked devbox instance state, account-isolated via security_invoker RLS';

CREATE VIEW gateway_token_budgets WITH (security_invoker = true) AS
SELECT d.id AS credential_id,
       d.account_id,
       rc.run_id,
       d.host,
       CASE WHEN rc.run_id IS NOT NULL THEN 'run' ELSE 'credential' END AS scope,
       d.cap_tokens,
       d.cap_source,
       u.tokens AS used_tokens,
       CASE WHEN d.cap_tokens IS NOT NULL THEN greatest(d.cap_tokens - u.tokens, 0) END AS remaining_tokens,
       CASE WHEN d.cap_tokens IS NOT NULL THEN round(u.tokens::numeric / d.cap_tokens, 4) END AS used_fraction,
       coalesce(u.tokens >= d.cap_tokens, false) AS over_cap,
       d.cap_exceeded_at,
       d.minted_at,
       d.expires_at,
       d.revoked_at
FROM derived_credentials d
LEFT JOIN run_credentials rc ON rc.id = d.run_credential_id
CROSS JOIN LATERAL (
    SELECT coalesce(sum(g.input_tokens + g.cache_write_tokens + g.cache_read_tokens + g.output_tokens), 0)::bigint AS tokens
    FROM gateway_requests g
    WHERE CASE WHEN rc.run_id IS NOT NULL THEN g.run_id = rc.run_id ELSE g.credential_id = d.id END
) u
WHERE d.kind = 'gateway';

COMMENT ON VIEW gateway_token_budgets IS
    'Each gateway token''s token use against its cap: scope (run: the whole run counts; credential: the token alone), cap and where it came from, used, remaining, over_cap, when it was first refused (security_invoker: account rows only)';

CREATE VIEW run_gateway_budgets WITH (security_invoker = true) AS
SELECT r.account_id,
       r.id AS run_id,
       r.status,
       latest.credential_id,
       latest.cap_tokens,
       latest.cap_source,
       latest.used_tokens,
       latest.remaining_tokens,
       latest.used_fraction,
       latest.over_cap,
       latest.cap_exceeded_at,
       (SELECT count(*) FROM gateway_token_budgets b WHERE b.run_id = r.id AND b.revoked_at IS NULL)::integer AS live_credentials,
       rev.revoked_at AS gateway_revoked_at,
       rev.hard AS gateway_revoked_hard
FROM workflow_runs r
JOIN LATERAL (
    SELECT b.* FROM gateway_token_budgets b WHERE b.run_id = r.id ORDER BY b.minted_at DESC LIMIT 1
) latest ON true
LEFT JOIN LATERAL (
    SELECT v.revoked_at, v.hard FROM gateway_revocations v WHERE v.run_id = r.id ORDER BY v.revoked_at DESC LIMIT 1
) rev ON true;

COMMENT ON VIEW run_gateway_budgets IS
    'Each V2 run''s gateway token use against the cap of its newest gateway token, its live gateway tokens, and its newest gateway revocation (security_invoker: account rows only)';

-- The workflow map's nodes, as before without the Grimm sessions linked to each.
CREATE VIEW workflow_graph_nodes WITH (security_invoker = true) AS
SELECT kind,
    id,
    account_id,
    status,
        CASE
            WHEN kind = 'proposal'::text THEN 'proposal'::text
            WHEN status = 'waiting'::text THEN
            CASE ask_kind
                WHEN 'signoff'::text THEN 'signoff'::text
                WHEN 'secret'::text THEN 'secret'::text
                ELSE 'ask'::text
            END
            WHEN status = ANY (ARRAY['finding_project'::text, 'starting'::text]) THEN 'starting'::text
            ELSE status
        END AS state,
    title,
    workflow_id,
    workflow_name,
    host,
    repo,
    step,
    step_count,
    step_title,
    ask_kind,
    queue_reason,
    queue_position,
    current_activity,
    note,
    error,
    created_at,
    updated_at,
    summary
   FROM ( SELECT 'run'::text AS kind,
            r.id,
            r.account_id,
            r.status,
            COALESCE(NULLIF(r.task_summary, ''::text), r.title) AS title,
            r.workflow_id,
            COALESCE(w.name, ''::text) AS workflow_name,
            r.host,
            r.repo,
            r.step,
            COALESCE(jsonb_array_length(v.definition -> 'steps'::text), 0) AS step_count,
            COALESCE(((v.definition -> 'steps'::text) -> r.step) ->> 'title'::text, ''::text) AS step_title,
                CASE
                    WHEN r.status <> 'waiting'::text THEN ''::text
                    WHEN COALESCE(((v.definition -> 'steps'::text) -> r.step) ->> 'kind'::text, ''::text) = 'signoff'::text OR COALESCE((((v.definition -> 'steps'::text) -> r.step) ->> 'requireHumanSignoff'::text)::boolean, false) THEN 'signoff'::text
                    WHEN (EXISTS ( SELECT 1
                       FROM workflow_run_secrets sec
                      WHERE sec.run_id = r.id AND sec.status = 'pending'::text AND sec.ask_event_id = (( SELECT COALESCE(max(e.id), 0::bigint) AS "coalesce"
                               FROM workflow_run_events e
                              WHERE e.run_id = r.id AND e.kind = 'ask'::text)))) THEN 'secret'::text
                    ELSE 'clarification'::text
                END AS ask_kind,
            r.queue_reason,
            COALESCE(q."position", 0::bigint) AS queue_position,
            r.current_activity,
            "left"(r.note, 600) AS note,
            "left"(r.error, 600) AS error,
            r.created_at,
            r.updated_at,
            r.task_summary AS summary
           FROM workflow_runs r
             LEFT JOIN workflows w ON w.id = r.workflow_id
             LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
             LEFT JOIN workflow_run_queue q ON q.run_id = r.id
          WHERE r.status = ANY (ARRAY['waiting_dependency'::text, 'dependency_blocked'::text, 'queued'::text, 'finding_project'::text, 'starting'::text, 'running'::text, 'waiting'::text, 'stalled'::text])
        UNION ALL
         SELECT 'proposal'::text AS text,
            p.id,
            p.account_id,
            p.effective_status,
            p.summary,
            p.workflow_id,
            COALESCE(w.name, p.before_state ->> 'name'::text, ''::text) AS "coalesce",
            COALESCE(NULLIF(p.host, ''::text), v.definition ->> 'host'::text, (p.before_state -> 'definition'::text) ->> 'host'::text, ''::text) AS "coalesce",
            COALESCE(p.repo, ''::text) AS "coalesce",
            '-1'::integer,
            COALESCE(jsonb_array_length(v.definition -> 'steps'::text), 0) AS "coalesce",
            ''::text,
            ''::text,
            ''::text,
            0::bigint AS int8,
            ''::text,
            "left"(p.input, 600) AS "left",
            ''::text,
            p.created_at,
            p.created_at,
            p.summary
           FROM workflow_proposal_status p
             LEFT JOIN workflows w ON w.id = p.workflow_id
             LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
          WHERE p.operation = 'run'::text AND p.effective_status = 'pending'::text AND p.started_run_id IS NULL) n;
