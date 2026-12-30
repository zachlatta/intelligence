-- deploy: overlap (the operation check only widens and existing proposals keep their meaning)
ALTER TABLE workflow_proposals DROP CONSTRAINT workflow_proposals_operation_check;
ALTER TABLE workflow_proposals ADD CONSTRAINT workflow_proposals_operation_check
    CHECK (operation IN ('create', 'update', 'delete', 'run', 'workflow_update', 'schedule_update',
        'schedule_pause', 'schedule_resume', 'schedule_run', 'schedule_delete',
        'bot_create', 'bot_update', 'bot_delete', 'bot_unarchive', 'channel_post',
        'bot_routine_create', 'bot_routine_update', 'bot_routine_delete',
        'model_group_create', 'model_group_update', 'model_group_delete', 'plan_update'));

COMMENT ON COLUMN workflow_proposals.object_id IS 'Schedule, routine, model group or provider of a single-target action. Retained after deletion.';

-- The same pending action can answer several callers, each with their own replay key.
-- Caller fields scope retries only. They confer no identity or permissions.
CREATE TABLE workflow_schedule_action_keys (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    proposer text NOT NULL,
    caller_agent text NOT NULL,
    caller_bot text NOT NULL,
    idempotency_key text NOT NULL,
    request_hash text NOT NULL,
    proposal_id uuid NOT NULL REFERENCES workflow_proposals(id) ON DELETE CASCADE,
    PRIMARY KEY (account_id, proposer, caller_agent, caller_bot, idempotency_key)
);
CREATE INDEX workflow_schedule_action_keys_proposal ON workflow_schedule_action_keys (proposal_id);
ALTER TABLE workflow_schedule_action_keys ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_schedule_action_keys FOR SELECT USING (account_id = (SELECT current_account_id()));

-- Pending edits can change independently of the settings revision.
CREATE FUNCTION schedule_action_approval(s workflow_schedules) RETURNS jsonb
LANGUAGE sql STABLE AS $$
    SELECT jsonb_build_object('approved', s.approved_at IS NOT NULL, 'host', s.pending_host, 'model', s.pending_model)
$$;

-- The revision trigger counts edits, including approvals and pauses. A final slot can end
-- a schedule without a new revision. Ordinary slot movement leaves the proposal current.
CREATE OR REPLACE VIEW workflow_proposal_status WITH (security_invoker = true) AS
SELECT p.id, p.account_id, p.proposer, p.operation, p.workflow_id, p.summary, p.proposed_by, p.run_id,
    p.withdraw_reason, p.replaces_id, p.before_state, p.proposed_state, p.after_state, p.status,
    p.created_at, p.expires_at, p.decided_at, p.undone_at, p.undo_state, p.input, p.started_run_id,
    CASE
    WHEN p.status <> 'pending' THEN p.status
    WHEN p.expires_at <= now() THEN 'expired'
    WHEN p.operation IN ('update', 'delete', 'run') AND p.before_state IS DISTINCT FROM
        jsonb_build_object('name', w.name, 'description', w.description,
          'version', w.version, 'isDefault', w.is_default,
          'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition) THEN 'stale'
    WHEN p.operation IN ('bot_update', 'bot_delete') AND (
        b.id IS NULL
        OR b.deleted_at IS NOT NULL
        OR (p.before_state ? 'updatedAt' AND (p.before_state->>'updatedAt')::timestamptz IS DISTINCT FROM b.updated_at)
    ) THEN 'stale'
    WHEN p.operation = 'bot_unarchive' AND (
        b.id IS NULL
        OR b.deleted_at IS NULL
        OR (p.before_state ? 'updatedAt' AND (p.before_state->>'updatedAt')::timestamptz IS DISTINCT FROM b.updated_at)
    ) THEN 'stale'
    WHEN p.operation = 'channel_post' AND NOT channel_post_fresh(p.account_id, p.proposed_state) THEN 'stale'
    WHEN p.operation IN ('schedule_pause','schedule_resume','schedule_run','schedule_delete') AND NOT EXISTS (
        SELECT 1 FROM workflow_schedules s WHERE s.account_id = p.account_id AND s.id = p.object_id::uuid
          AND s.status = p.before_state->>'status' AND s.status <> 'ended'
          AND s.revision = (p.before_state->>'revision')::integer
          AND schedule_action_approval(s) = p.before_state->'approval'
          AND (p.operation IN ('schedule_pause','schedule_delete')
               OR (s.approved_at IS NOT NULL AND s.pending_host IS NULL AND s.pending_model IS NULL))
    ) THEN 'stale'
    WHEN p.operation IN ('workflow_update', 'schedule_update')
        AND public.workflow_proposal_group_changed(p.account_id, p.operation, p.before_state) THEN 'stale'
    WHEN p.operation IN ('bot_routine_create', 'bot_routine_update', 'bot_routine_delete') AND (b.id IS NULL OR b.deleted_at IS NOT NULL) THEN 'stale'
    WHEN p.operation IN ('bot_routine_update', 'bot_routine_delete') AND p.before_state IS DISTINCT FROM
        (SELECT bot_routine_state(r) FROM bot_routines r WHERE r.id = p.object_id::uuid) THEN 'stale'
    WHEN p.operation IN ('model_group_update', 'model_group_delete') AND NOT EXISTS (
        SELECT 1 FROM model_groups g WHERE g.id = p.object_id::uuid AND g.deleted_at IS NULL AND g.revision = (p.before_state->>'revision')::int) THEN 'stale'
    WHEN p.operation = 'plan_update' AND (p.before_state->>'enabled')::boolean IS DISTINCT FROM
        coalesce((SELECT s.enabled FROM provider_plan_settings s WHERE s.provider = p.object_id), true) THEN 'stale'
    ELSE 'pending'
END AS effective_status,
    p.host,
    p.reject_reason,
    p.repo,
    p.secret_slots,
    p.revision,
    p.approved_at,
    p.approved_by,
    p.decided_by,
    p.decided_agent_token_id,
    p.decided_agent_id,
    p.filed_by_agent_id,
    p.bot_id,
    coalesce(b.slug, p.proposed_state->>'slug', p.before_state->>'slug', '') AS bot_slug,
    coalesce(b.name, p.proposed_state->>'name', p.before_state->>'name', '') AS bot_name,
    p.reason,
    p.auto_approved_action,
    p.filed_by_bot_id,
    p.object_id,
    p.pre_approval,
    p.owner_bot_id,
    coalesce(b.emoji, p.proposed_state->>'emoji', p.before_state->>'emoji', '') AS bot_emoji
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
LEFT JOIN bots b ON b.id = p.bot_id;

-- Needs You already reads the proposal. Give both lookups its action and proven
-- bot directly so the planner need not join workflow_proposals again per row.
-- Existing callers with just a request id get the same rule through the wrappers.
CREATE FUNCTION asking_bot(account bigint, owner_bot uuid, at_host text, agent text, named text, asked_at timestamptz, request uuid,
    schedule_action boolean, action_bot uuid)
RETURNS TABLE (bot_id uuid, turn_id uuid) LANGUAGE sql STABLE AS $$
WITH known AS MATERIALIZED (
    SELECT k.bot_id, k.turn_id
    FROM asking_bot(asking_bot.account,
        CASE WHEN schedule_action THEN action_bot ELSE asking_bot.owner_bot END,
        CASE WHEN NOT schedule_action THEN asking_bot.at_host END,
        CASE WHEN NOT schedule_action THEN asking_bot.agent END,
        CASE WHEN NOT schedule_action THEN asking_bot.named END, asking_bot.asked_at) k
)
SELECT k.bot_id, k.turn_id FROM known k
UNION ALL
(SELECT o.bot_id, o.turn_id
 FROM bot_owner_posts o
 JOIN bots b ON b.id = o.bot_id AND b.deleted_at IS NULL
 WHERE NOT schedule_action AND o.request_id = asking_bot.request AND o.account_id = asking_bot.account
   AND NOT EXISTS (SELECT 1 FROM known)
   AND NOT EXISTS (SELECT 1 FROM agents a
                   WHERE asking_bot.agent <> '' AND a.host = asking_bot.at_host AND a.id = asking_bot.agent
                     AND NOT EXISTS (SELECT 1 FROM bot_turns s WHERE s.bot_id = o.bot_id AND s.host = a.host AND s.agent_id <> '' AND s.agent_id = a.parent_id))
   AND NOT EXISTS (SELECT 1 FROM workflow_prefill_entries f
                   WHERE f.bot_id = o.bot_id AND (f.proposal_id = asking_bot.request OR f.token_id = asking_bot.request))
   AND (asking_bot.named = asking_bot.agent
        OR lower(btrim(asking_bot.named)) IN (lower(btrim(b.name)), b.slug)
        OR btrim(asking_bot.named) !~ '^[[:alpha:]][[:alpha:] .''-]{0,39}$'
        OR EXISTS (SELECT 1 FROM bot_turns s WHERE s.bot_id = o.bot_id AND s.started_at <= asking_bot.asked_at
                     AND coalesce(s.finished_at, 'infinity') >= asking_bot.asked_at))
 ORDER BY o.created_at, o.id
 LIMIT 1)
$$;

CREATE OR REPLACE FUNCTION asking_bot(account bigint, owner_bot uuid, at_host text, agent text, named text, asked_at timestamptz, request uuid)
RETURNS TABLE (bot_id uuid, turn_id uuid) LANGUAGE sql STABLE AS $$
SELECT k.bot_id, k.turn_id
FROM (SELECT 1) one
LEFT JOIN workflow_proposals p ON p.id = asking_bot.request AND p.account_id = asking_bot.account
CROSS JOIN LATERAL asking_bot(asking_bot.account, asking_bot.owner_bot, asking_bot.at_host, asking_bot.agent,
    asking_bot.named, asking_bot.asked_at, asking_bot.request, coalesce(p.operation IN ('schedule_pause','schedule_resume','schedule_run','schedule_delete'), false), p.filed_by_bot_id) k
$$;

CREATE FUNCTION proposal_asker(
    account bigint,
    proposer text,
    filed_by_agent text,
    proposed_by text,
    run_ref text,
    asked_at timestamptz,
    request uuid,
    asking_bot_id uuid,
    schedule_action boolean
)
RETURNS TABLE (
    asker_kind text,
    asker_name text,
    asker_verified boolean,
    asker_bot_id uuid,
    asker_run_id uuid,
    asker_host text,
    asker_key text
) LANGUAGE sql STABLE AS $$
WITH ctx AS MATERIALIZED (
    SELECT CASE WHEN proposal_asker.proposer LIKE 'host:%' THEN substr(proposal_asker.proposer, 6) ELSE '' END AS host_name,
           btrim(coalesce(proposal_asker.filed_by_agent, '')) AS agent_id,
           btrim(coalesce(proposal_asker.proposed_by, '')) AS claimed_name,
           CASE WHEN btrim(coalesce(proposal_asker.run_ref, '')) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                THEN lower(btrim(proposal_asker.run_ref))::uuid END AS parsed_run_id
), filer AS MATERIALIZED (
    SELECT a.title, a.parent_id, a.workspace_id
    FROM ctx JOIN agents a ON a.host = ctx.host_name AND a.id = ctx.agent_id
    WHERE ctx.host_name <> '' AND ctx.agent_id <> ''
), filer_runs AS (
    -- The runs the filing agent works for. Each arm is one index lookup: a page of proposals asks
    -- this for each, and one condition with ORs reads every run of the host each time.
    SELECT r.id FROM ctx JOIN workflow_runs r ON r.host = ctx.host_name AND r.orchestrator_id = ctx.agent_id
    WHERE ctx.host_name <> '' AND r.orchestrator_id <> ''
    UNION ALL
    SELECT r.id FROM ctx JOIN workflow_runs r ON r.host = ctx.host_name AND r.project_agent_id = ctx.agent_id
    WHERE ctx.host_name <> '' AND r.project_agent_id <> ''
    UNION ALL
    SELECT sa.run_id FROM ctx JOIN workflow_run_step_agents sa ON sa.agent_id = ctx.agent_id
    WHERE ctx.host_name <> ''
    UNION ALL
    SELECT r.id FROM ctx CROSS JOIN filer a JOIN workflow_runs r ON r.host = ctx.host_name AND r.orchestrator_id = a.parent_id
    WHERE r.orchestrator_id <> ''
    UNION ALL
    SELECT r.id FROM ctx CROSS JOIN filer a JOIN workflow_runs r ON r.host = ctx.host_name AND r.workspace_id = a.workspace_id
    WHERE r.workspace_id <> ''
), candidates AS (
    -- 1. Verified bot turn via server-observed X-Paseo-Agent-Id on the filing host.
    (SELECT 1 AS prio, 'bot'::text AS kind, b.name AS name, true AS verified, b.id AS bot_id, NULL::uuid AS run_id,
            'bot:' || b.id::text AS akey
     FROM ctx
     JOIN bot_turns bt ON bt.account_id = proposal_asker.account
         AND ctx.host_name <> '' AND bt.host = ctx.host_name
         AND bt.agent_id <> '' AND bt.agent_id = ctx.agent_id
         AND bt.created_at <= proposal_asker.asked_at
     JOIN bots b ON b.id = bt.bot_id AND b.account_id = proposal_asker.account
     ORDER BY bt.created_at DESC
     LIMIT 1)
    UNION ALL
    -- 2. The bot whose own decision post asks for this request (bot_owner_posts), when asking_bot says it is
    --    that bot: not one that a known bot or agent filed, nor one it only advised on.
    (SELECT 2, 'bot', b.name, true, b.id, NULL::uuid, 'bot:' || b.id::text
     FROM bot_owner_posts o
     JOIN bots b ON b.id = o.bot_id AND b.account_id = proposal_asker.account
     WHERE o.request_id = proposal_asker.request AND o.request_kind = 'proposal' AND o.account_id = proposal_asker.account
       AND o.bot_id = proposal_asker.asking_bot_id
     LIMIT 1)
    UNION ALL
    -- 3. Verified workflow run via server-observed X-Paseo-Agent-Id on the filing host.
    (SELECT 3, 'run', coalesce(nullif(btrim(r.task_summary), ''), r.title), true, NULL::uuid, r.id,
            'run:' || r.id::text
     FROM ctx
     CROSS JOIN filer_runs f
     -- one id at a time: joined, Postgres can read every run of the account instead
     CROSS JOIN LATERAL (SELECT o.* FROM workflow_runs o WHERE o.id = f.id LIMIT 1) r
     WHERE r.host = ctx.host_name AND r.account_id = proposal_asker.account
     ORDER BY r.created_at DESC
     LIMIT 1)
    UNION ALL
    -- 4. Host-reported Paseo agent session title for X-Paseo-Agent-Id on the filing host.
    (SELECT 4, 'agent', btrim(a.title), true, NULL::uuid, NULL::uuid,
            'agent:' || proposal_asker.proposer || ':' || ctx.agent_id
     FROM ctx
     CROSS JOIN filer a
     WHERE btrim(a.title) <> ''
     LIMIT 1)
    UNION ALL
    -- 5. Workflow run in this account that the filer only names by run_id: anyone can write any
    --    run's id, so it is a claim, on the run's own host too.
    (SELECT 5, 'claimed', 'Run: ' || coalesce(nullif(btrim(r.task_summary), ''), r.title), false, NULL::uuid, r.id,
            'claimed-run:' || proposal_asker.proposer || ':' || ctx.agent_id || ':' || r.id::text
     FROM ctx
     JOIN workflow_runs r ON r.id = ctx.parsed_run_id AND r.account_id = proposal_asker.account
     LIMIT 1)
    UNION ALL
    -- Schedule actions use only the proof or labelled claim recorded at filing.
    -- Other requests keep a claimed name below any verified asker.
    (SELECT CASE WHEN schedule_action THEN 0 ELSE 6 END,
            CASE WHEN schedule_action AND asking_bot_id IS NOT NULL THEN 'bot'
                 WHEN schedule_action AND ctx.claimed_name = 'Unidentified agent' THEN 'unknown'
                 ELSE 'claimed' END, ctx.claimed_name, schedule_action AND asking_bot_id IS NOT NULL,
            CASE WHEN schedule_action THEN asking_bot_id END, NULL::uuid,
            CASE WHEN schedule_action AND asking_bot_id IS NOT NULL THEN 'bot:' || asking_bot_id::text
                 ELSE 'claimed:' || proposal_asker.proposer || ':' || ctx.agent_id || ':' || lower(ctx.claimed_name) END
     FROM ctx
     WHERE schedule_action OR ctx.claimed_name <> '')
    UNION ALL
    -- 7. Unknown asker: host (or proposer) and time only.
    (SELECT 7, 'unknown', '', false, NULL::uuid, NULL::uuid,
            'unknown:' || proposal_asker.proposer || ':' || ctx.agent_id
     FROM ctx)
)
SELECT c.kind, c.name, c.verified, c.bot_id, c.run_id, ctx.host_name, c.akey
FROM candidates c, ctx
ORDER BY c.prio
LIMIT 1
$$;

CREATE OR REPLACE FUNCTION proposal_asker(
    account bigint,
    proposer text,
    filed_by_agent text,
    proposed_by text,
    run_ref text,
    asked_at timestamptz,
    request uuid,
    asking_bot_id uuid
)
RETURNS TABLE (
    asker_kind text,
    asker_name text,
    asker_verified boolean,
    asker_bot_id uuid,
    asker_run_id uuid,
    asker_host text,
    asker_key text
) LANGUAGE sql STABLE AS $$
SELECT a.*
FROM (SELECT 1) one
LEFT JOIN workflow_proposals p ON p.id = proposal_asker.request AND p.account_id = proposal_asker.account
CROSS JOIN LATERAL proposal_asker(proposal_asker.account, proposal_asker.proposer, proposal_asker.filed_by_agent,
    proposal_asker.proposed_by, proposal_asker.run_ref, proposal_asker.asked_at, proposal_asker.request,
    CASE WHEN p.operation IN ('schedule_pause','schedule_resume','schedule_run','schedule_delete') THEN p.filed_by_bot_id ELSE proposal_asker.asking_bot_id END,
    coalesce(p.operation IN ('schedule_pause','schedule_resume','schedule_run','schedule_delete'), false)) a
$$;

CREATE OR REPLACE VIEW workflow_proposals_pending WITH (security_invoker = true) AS
SELECT u.*,
       first_value(u.id) OVER (g ORDER BY u.created_at DESC, u.id DESC) AS group_lead_id,
       (count(*) OVER g)::int AS group_count,
       max(u.created_at) OVER g AS group_asked_at,
       array_agg(u.id) OVER (g ORDER BY lower(u.bot_name), u.created_at DESC, u.id ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) AS group_ids,
       min(u.reason) OVER g <> max(u.reason) OVER g AS group_reasons_differ
FROM (
    SELECT p.id,
           p.account_id,
           p.operation,
           p.workflow_id,
           p.revision,
           p.bot_id,
           p.bot_slug,
           p.bot_name,
           p.bot_emoji,
           p.summary,
           p.reason,
           p.input,
           p.host,
           p.repo,
           p.secret_slots,
           p.created_at,
           p.expires_at,
           p.proposer,
           p.proposed_by,
           p.run_id,
           p.filed_by_agent_id,
           pa.asker_kind,
           pa.asker_name,
           pa.asker_verified,
           pa.asker_bot_id,
           pa.asker_run_id,
           pa.asker_host,
           pa.asker_key,
           kb.bot_id AS asking_bot_id,
           diff.val AS bot_changes,
           pa.asker_key || '|' || md5(diff.val::text) AS group_key
    FROM workflow_proposal_status p
    LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id,
        p.operation IN ('schedule_pause','schedule_resume','schedule_run','schedule_delete'), p.filed_by_bot_id) kb ON true
    CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id, kb.bot_id,
        p.operation IN ('schedule_pause','schedule_resume','schedule_run','schedule_delete')) pa
    CROSS JOIN LATERAL (SELECT CASE WHEN p.operation = 'bot_update' THEN bot_update_diff(p.before_state, p.proposed_state) END AS val) diff
    WHERE p.status = 'pending' AND p.effective_status = 'pending'
) u
-- by operation too, so that a reader of one operation has only its proposals looked up
WINDOW g AS (PARTITION BY u.account_id, u.operation, u.group_key, CASE WHEN u.operation <> 'bot_update' THEN u.id END);
