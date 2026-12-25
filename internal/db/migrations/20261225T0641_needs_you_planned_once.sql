-- needs_you is quick to plan, and so is the menu's count of it. Postgres plans a view by writing out every view
-- and function in it, and planning took longer than reading: on a busy computer, long enough for a timeout.
--
-- It read bot_update_proposal_groups four times over (the groups, whether their reasons differ, and twice the
-- ids in each), and beside it looked for who asks for every other proposal in the same way again. Now:
--
-- 1. workflow_proposals_pending has each proposal that waits, who asks for it and the group it is in. needs_you
--    and bot_update_proposal_groups both read it, once.
-- 2. needs_you reads each run's wait status once, not twice, and the primary bot's advice from its table: that
--    the request still waits is known by then. Who asks for a permission, and the advice, are lookups that
--    always give one row, which Postgres leaves out for a reader that does not ask for them, as a count.
-- 3. proposal_asker looks the filer's runs up by id, one at a time. It read every run of the account, for each
--    proposal. It also takes the bot that asking_bot found, for a caller that has that already.
--
-- The views have the columns, rows and values they had, as security_invoker, and the function gives the same
-- answers. A server from before this reads them as before.

-- proposal_asker as 20261224T1507_bot_proposal_groups_and_askers has it, given the bot that asking_bot finds.
CREATE FUNCTION proposal_asker(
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
    -- 6. Self-claimed name (proposed_by): never presented as proof.
    (SELECT 6, 'claimed', ctx.claimed_name, false, NULL::uuid, NULL::uuid,
            'claimed:' || proposal_asker.proposer || ':' || ctx.agent_id || ':' || lower(ctx.claimed_name)
     FROM ctx
     WHERE ctx.claimed_name <> '')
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
COMMENT ON FUNCTION proposal_asker(bigint, text, text, text, text, timestamptz, uuid, uuid) IS 'proposal_asker for a caller that has read asking_bot of the same proposal: asking_bot_id is the bot it gave, NULL when none';

-- For any other, asking_bot is asked here, and only for a proposal that a bot's decision is about.
CREATE OR REPLACE FUNCTION proposal_asker(
    account bigint,
    proposer text,
    filed_by_agent text,
    proposed_by text,
    run_ref text,
    asked_at timestamptz,
    request uuid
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
SELECT a.asker_kind, a.asker_name, a.asker_verified, a.asker_bot_id, a.asker_run_id, a.asker_host, a.asker_key
FROM (SELECT 1) one
LEFT JOIN LATERAL (
    SELECT b.bot_id
    FROM workflow_proposals p
    CROSS JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN proposal_asker.proposer LIKE 'host:%' THEN substr(proposal_asker.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) b
    WHERE p.id = proposal_asker.request
      AND EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.request_id = p.id AND o.request_kind = 'proposal')
    LIMIT 1
) k ON true
CROSS JOIN LATERAL proposal_asker(proposal_asker.account, proposal_asker.proposer, proposal_asker.filed_by_agent, proposal_asker.proposed_by, proposal_asker.run_ref, proposal_asker.asked_at, proposal_asker.request, k.bot_id) a
$$;

-- Each proposal that waits, with who asks for it and the group of equal changes to bots it is in. One of
-- any other operation is a group of its own.
CREATE VIEW workflow_proposals_pending WITH (security_invoker = true) AS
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
           coalesce(b.slug, p.proposed_state->>'slug', p.before_state->>'slug', '') AS bot_slug,
           coalesce(b.name, p.proposed_state->>'name', p.before_state->>'name', '') AS bot_name,
           coalesce(b.emoji, p.proposed_state->>'emoji', p.before_state->>'emoji', '') AS bot_emoji,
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
    FROM workflow_proposals p
    JOIN workflow_proposal_status e ON e.id = p.id
    LEFT JOIN bots b ON b.id = p.bot_id
    LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) kb ON true
    CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id, kb.bot_id) pa
    CROSS JOIN LATERAL (SELECT CASE WHEN p.operation = 'bot_update' THEN bot_update_diff(p.before_state, p.proposed_state) END AS val) diff
    WHERE p.status = 'pending' AND e.effective_status = 'pending'
) u
-- by operation too, so that a reader of one operation has only its proposals looked up
WINDOW g AS (PARTITION BY u.account_id, u.operation, u.group_key, CASE WHEN u.operation <> 'bot_update' THEN u.id END);

COMMENT ON VIEW workflow_proposals_pending IS 'Each workflow proposal that waits for a decision (workflow_proposal_status.effective_status pending), with who asks for it (proposal_asker) and the group of equal changes to bots it is in: what needs_you and bot_update_proposal_groups read';
COMMENT ON COLUMN workflow_proposals_pending.asking_bot_id IS 'The bot that asks, also when only its own words name it (asking_bot); NULL when none';
COMMENT ON COLUMN workflow_proposals_pending.bot_changes IS 'What a bot_update changes (bot_update_diff); NULL for any other operation';
COMMENT ON COLUMN workflow_proposals_pending.group_key IS 'The same for pending bot_update proposals of one asker that change the same settings to the same values; NULL for any other operation, which is a group of its own';
COMMENT ON COLUMN workflow_proposals_pending.group_lead_id IS 'The newest proposal of the group, which stands for it in needs_you';
COMMENT ON COLUMN workflow_proposals_pending.group_ids IS 'The proposals of the group, by the name of their bots';
COMMENT ON COLUMN workflow_proposals_pending.group_reasons_differ IS 'Whether the proposals of the group give more than one reason';

-- bot_update_proposal_groups, as 20261224T1507_bot_proposal_groups_and_askers has it, from there.
CREATE OR REPLACE VIEW bot_update_proposal_groups WITH (security_invoker = true) AS
SELECT u.group_key,
       u.group_lead_id,
       u.group_count,
       u.group_asked_at,
       u.id AS proposal_id,
       u.account_id,
       u.revision,
       u.bot_id,
       u.bot_slug,
       u.bot_name,
       u.bot_emoji,
       u.summary,
       u.reason,
       u.created_at,
       u.expires_at,
       u.proposer,
       u.proposed_by,
       u.run_id,
       u.filed_by_agent_id,
       u.asker_kind,
       u.asker_name,
       u.asker_verified,
       u.asker_bot_id,
       u.asker_run_id,
       u.asker_host,
       u.asker_key,
       u.asking_bot_id,
       u.bot_changes,
       fx.val AS bot_effects,
       EXISTS (SELECT 1 FROM jsonb_array_elements(fx.val) e WHERE (e->>'ownerOnly')::boolean) AS owner_only,
       coalesce(adv.bot_name, '') AS advice_bot_name,
       coalesce(adv.recommendation, '') AS advice_verdict,
       coalesce(adv.note, '') AS advice_reason,
       coalesce(adv.revision, 0) AS advice_revision,
       adv.updated_at AS advice_at,
       coalesce(adv.about_self, false) AS advice_about_self,
       coalesce((SELECT o.is_primary FROM bots o WHERE o.id = coalesce(u.asker_bot_id, u.asking_bot_id) AND o.deleted_at IS NULL), false) AS from_primary_bot
FROM workflow_proposals_pending u
CROSS JOIN LATERAL (SELECT bot_setting_effects(u.bot_changes) AS val) fx
LEFT JOIN LATERAL (
    SELECT pf.bot_name, pf.recommendation, pf.note, pf.revision, pf.updated_at, pf.about_self
    FROM workflow_prefills pf
    WHERE pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'proposal'
      AND pf.proposal_id = u.id AND pf.revision = u.revision
    ORDER BY pf.created_at DESC, pf.id DESC
    LIMIT 1
) adv ON true
WHERE u.operation = 'bot_update';

-- needs_you, as 20261224T1602_bot_message_ack has it, but for how it reads the proposals, the runs, who asks for a
-- permission and the advice.
CREATE OR REPLACE VIEW needs_you WITH (security_invoker = true) AS
SELECT x.kind, x.id, x.account_id, x.bot_id, x.thread_id, x.asker, x.title, x.detail, x.action, x.revision, x.asked_at,
       -- one that a bot asks about now is no old one
       greatest(x.asked_at, w.created_at) < now() - interval '7 days' AS older,
       coalesce(a.bot_name, '') AS advice_bot_name,
       coalesce(a.recommendation, '') AS advice_verdict,
       coalesce(a.note, '') AS advice_reason,
       coalesce(a.revision, 0) AS advice_revision,
       a.updated_at AS advice_at,
       coalesce((SELECT b.is_primary FROM bots b WHERE b.id = x.bot_id AND b.deleted_at IS NULL), false) AS from_primary_bot,
       coalesce(a.about_self, false) AS advice_about_self,
       -- a decision about a request has that one's row, and is not one that no row shows
       (SELECT count(*) FROM bot_owner_posts m
        WHERE m.bot_id = CASE WHEN x.kind = 'decision' THEN x.bot_id WHEN w.status = 'posted' THEN w.bot_id END
          AND m.status = 'waiting' AND m.request_id IS NULL)::int AS more_waiting,
       CASE WHEN x.kind = 'topic' THEN coalesce((SELECT '/bots/channels/' || tc.slug || '/' || tt.id FROM comms_topics tt JOIN comms_channels tc ON tc.id = tt.channel_id
                                                 WHERE tt.id = x.id), '') ELSE '' END AS link,
       w.id AS post_id,
       w.bot_id AS post_bot_id,
       coalesce(w.bot_name, '') AS post_bot_name,
       coalesce(w.title, '') AS post_title,
       coalesce(w.body, '') AS post_body,
       x.asker_kind,
       x.asker_verified,
       x.asker_run_id,
       x.asker_host,
       x.asker_claimed,
       x.reason,
       x.operation,
       x.group_key,
       x.group_count,
       x.group_ids,
       w.request_id AS post_request_id
FROM (
    SELECT 'goal'::text AS kind,
           g.id,
           g.account_id,
           g.bot_id,
           g.thread_id,
           b.name AS asker,
           g.title,
           g.blocked_reason AS detail,
           'answer'::text AS action,
           0 AS revision,
           g.updated_at AS asked_at,
           'bot'::text AS asker_kind,
           true AS asker_verified,
           NULL::uuid AS asker_run_id,
           ''::text AS asker_host,
           ''::text AS asker_claimed,
           ''::text AS reason,
           ''::text AS operation,
           ''::text AS group_key,
           1 AS group_count,
           ARRAY[g.id]::uuid[] AS group_ids
    FROM bot_goals g
    JOIN bots b ON b.id = g.bot_id
    WHERE g.status = 'needs_input' AND b.deleted_at IS NULL
      -- with the switch on its question is a decision, below, or waits behind one
      AND NOT (b.owner_main AND EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.goal_id = g.id AND o.reason = 'decision' AND o.status IN ('waiting', 'posted')))
      -- nor is it one while the goal is told that the request it asked about was settled
      AND NOT EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.goal_id = g.id AND o.reason = 'decision' AND o.request_outcome <> '' AND o.closed_at > now() - interval '1 hour'
                      AND NOT EXISTS (SELECT 1 FROM bot_owner_posts l WHERE l.goal_id = g.id AND l.reason = 'decision' AND l.created_at > o.created_at))
    UNION ALL
    -- The decision open in the main chat, a goal's or not; those behind it are its more_waiting. One about
    -- a request that waits by itself is that request's row, below.
    SELECT 'decision',
           o.id,
           o.account_id,
           o.bot_id,
           (SELECT h.id FROM bot_threads h WHERE h.bot_id = b.id AND h.is_default),
           b.name,
           o.title,
           o.body,
           'answer_post',
           0,
           coalesce(o.posted_at, o.created_at),
           'bot',
           true,
           NULL::uuid,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[o.id]::uuid[]
    FROM bot_owner_posts o
    JOIN bots b ON b.id = o.bot_id
    WHERE o.reason = 'decision' AND o.status = 'posted' AND o.request_id IS NULL AND b.owner_main AND b.deleted_at IS NULL
    UNION ALL
    -- Equal changes to several bots are one row. A plain run is settled on the row. One with secret slots or
    -- on a burst devbox, which its page warns of, and a change to a workflow, or a bot made or archived, are not.
    SELECT 'proposal',
           p.id,
           p.account_id,
           CASE WHEN p.operation = 'bot_update' THEN coalesce(p.asker_bot_id, p.asking_bot_id) ELSE p.asking_bot_id END,
           NULL::uuid,
           CASE WHEN p.operation = 'bot_update' THEN coalesce(nullif(p.asker_name, ''), 'Unknown asker')
           ELSE coalesce(
               CASE WHEN p.asker_verified AND p.asker_name <> '' THEN p.asker_name END,
               (SELECT o.name FROM bots o WHERE o.id = p.asking_bot_id),
               -- a name, not an id or a path that the asker identified itself with
               substring(btrim(p.proposed_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
               'An agent') END,
           CASE p.operation
               WHEN 'run' THEN 'Start ' || coalesce((SELECT nullif(btrim(f.name), '') FROM workflows f WHERE f.id = p.workflow_id), 'a run') || ': '
               WHEN 'create' THEN 'Make a workflow: '
               WHEN 'update' THEN 'Change a workflow: '
               WHEN 'delete' THEN 'Delete a workflow: '
               WHEN 'bot_create' THEN 'Make a bot: '
               WHEN 'bot_delete' THEN 'Archive a bot: '
               WHEN 'bot_unarchive' THEN 'Bring back an archived bot: '
               WHEN 'bot_update' THEN 'Change ' || CASE WHEN p.group_count > 1 THEN p.group_count || ' bots' ELSE coalesce(nullif(p.bot_name, ''), nullif(p.bot_slug, ''), 'a bot') END
               ELSE '' END || CASE WHEN p.operation = 'bot_update' THEN '' ELSE p.summary END,
           CASE WHEN p.operation = 'bot_update' THEN coalesce((SELECT string_agg(
                    CASE WHEN coalesce(eff->>'effect', '') <> '' THEN eff->>'effect'
                         ELSE (eff->>'label') || ': ' || (eff->>'old') || ' → ' || (eff->>'new') END,
                    ' ' ORDER BY ord)
                    FROM jsonb_array_elements(bot_setting_effects(p.bot_changes)) WITH ORDINALITY AS t(eff, ord)), p.summary)
                WHEN p.operation = 'run' AND octet_length(p.input) <= 200 AND btrim(p.input) <> btrim(p.summary) THEN p.input ELSE '' END,
           CASE WHEN p.operation = 'bot_update' THEN 'preview'
                WHEN p.operation <> 'run' OR jsonb_array_length(p.secret_slots) > 0
                     OR EXISTS (SELECT 1 FROM hosts h WHERE h.name = p.host AND h.ephemeral)
                THEN 'review'
                WHEN length(p.summary) <= 200 AND (octet_length(p.input) <= 200 OR btrim(p.input) = btrim(p.summary)) AND p.host = '' AND p.repo = ''
                     AND NOT EXISTS (SELECT 1 FROM workflow_proposal_dependencies n WHERE n.proposal_id = p.id)
                THEN 'decide' ELSE 'preview' END,
           p.revision,
           p.group_asked_at,
           p.asker_kind,
           p.asker_verified,
           p.asker_run_id,
           p.asker_host,
           CASE WHEN p.asker_kind = 'claimed' THEN p.asker_name ELSE '' END,
           CASE WHEN p.group_reasons_differ THEN '' ELSE p.reason END,
           p.operation,
           coalesce(p.group_key, ''),
           p.group_count,
           p.group_ids
    FROM workflow_proposals_pending p
    WHERE p.id = p.group_lead_id
    UNION ALL
    -- A permission is settled on the row only when it is to answer one run for at most a day.
    SELECT 'permission',
           t.id,
           t.account_id,
           k.bot_id,
           NULL,
           coalesce(
               (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
               (SELECT nullif(btrim(a.title), '') FROM agents a WHERE a.host = t.requested_host AND a.id = t.requested_agent_id),
               'An agent'),
           'May I ' || (SELECT string_agg(CASE w.action
                   WHEN 'approve' THEN 'approve sign-offs'
                   WHEN 'deny' THEN 'refuse asks'
                   WHEN 'input' THEN 'answer asks'
                   WHEN 'launch' THEN 'start runs'
                   WHEN 'create' THEN 'make workflows and bots'
                   WHEN 'bot_edit' THEN 'change any bot'
                   WHEN 'bot_delete' THEN 'archive bots'
                   WHEN 'bot_unarchive' THEN 'bring archived bots back'
                   WHEN 'proposal-approve' THEN 'approve proposals'
                   WHEN 'proposal-reject' THEN 'reject proposals'
                   WHEN 'proposal-edit' THEN 'edit proposals'
                   WHEN 'proposal-withdraw' THEN 'withdraw proposals'
                   WHEN 'proposal-approve-privileged' THEN 'approve changes to workflows and bots'
                   ELSE w.action END, ', ' ORDER BY w.n)
               FROM unnest(t.requested_actions) WITH ORDINALITY AS w(action, n))
           || CASE t.requested_scope
                  WHEN 'all' THEN ' for every run'
                  WHEN 'repo' THEN ' in ' || t.requested_scope_value
                  WHEN 'workflow' THEN ' for ' || coalesce((SELECT f.name FROM workflows f WHERE f.id::text = lower(t.requested_scope_value)), 'one workflow')
                  WHEN 'workflows' THEN ' for ' || cardinality(t.requested_workflow_ids) || ' workflows'
                  ELSE ' for ' || coalesce((SELECT coalesce(nullif(r.task_summary, ''), r.title) FROM workflow_runs r WHERE r.id::text = lower(t.requested_scope_value)), 'one run')
              END
           || ', for ' || CASE
                  WHEN t.requested_ttl_seconds >= 172800 AND t.requested_ttl_seconds % 86400 = 0 THEN t.requested_ttl_seconds / 86400 || ' days?'
                  WHEN t.requested_ttl_seconds >= 7200 AND t.requested_ttl_seconds % 3600 = 0 THEN t.requested_ttl_seconds / 3600 || ' hours?'
                  ELSE greatest(1, ceil(t.requested_ttl_seconds / 60.0)) || ' minutes?' END,
           t.reason,
           CASE WHEN t.requested_scope <> 'run' OR t.requested_ttl_seconds > 86400 OR NOT t.requested_actions <@ ARRAY['approve', 'deny', 'input']
                THEN 'review'
                WHEN length(t.reason) <= 200 THEN 'decide' ELSE 'preview' END,
           0,
           t.created_at,
           CASE WHEN k.bot_id IS NOT NULL THEN 'bot' WHEN EXISTS (SELECT 1 FROM agents a WHERE a.host = t.requested_host AND a.id = t.requested_agent_id AND btrim(a.title) <> '') THEN 'agent' ELSE 'unknown' END,
           (k.bot_id IS NOT NULL OR EXISTS (SELECT 1 FROM agents a WHERE a.host = t.requested_host AND a.id = t.requested_agent_id AND btrim(a.title) <> '')),
           NULL::uuid,
           t.requested_host,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[t.id]::uuid[]
    FROM agent_approval_tokens t
    LEFT JOIN LATERAL (SELECT (array_agg(b.bot_id))[1] AS bot_id FROM asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at, t.id) b) k ON true
    WHERE t.status = 'pending' AND t.request_expires_at > now()
    UNION ALL
    SELECT 'run',
           r.id,
           r.account_id,
           r.owner_bot_id,
           NULL,
           coalesce(
               (SELECT o.name FROM bots o WHERE w.owner_bot_id IS NULL AND w.owner_bot_slug <> '' AND o.account_id = r.account_id AND o.slug = w.owner_bot_slug
                ORDER BY o.deleted_at DESC NULLS FIRST LIMIT 1),
               nullif(w.bot_name, ''), f.name),
           coalesce(nullif(r.task_summary, ''), r.title),
           r.note,
           CASE WHEN r.status = 'parked_signoff'
                     OR coalesce((v.definition->'steps'->r.step)->>'kind', '') = 'signoff'
                     OR coalesce(((v.definition->'steps'->r.step)->>'requireHumanSignoff')::boolean, false)
                     OR EXISTS (SELECT 1 FROM workflow_run_secrets s WHERE s.run_id = r.id AND s.status = 'pending')
                THEN 'review' ELSE 'answer' END,
           0,
           w.waited_since,
           'run',
           true,
           r.id,
           r.host,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[r.id]::uuid[]
    FROM (
        SELECT s.run_id, s.owner_bot_id, s.owner_bot_slug, s.bot_name, s.waited_since
        FROM workflow_run_wait_status s
        WHERE s.needs_owner
           -- or its bot, or another, brought its sign-off to the owner
           OR s.run_id = ANY (ARRAY(
              SELECT o.request_id FROM bot_owner_posts o JOIN bots b ON b.id = o.bot_id
              WHERE o.request_kind = 'run' AND o.reason = 'decision' AND o.status IN ('waiting', 'posted')
                AND b.owner_main AND b.deleted_at IS NULL AND owner_request_outcome('run', o.request_id, o.request_ask_id) = ''))
    ) w
    JOIN workflow_runs r ON r.id = w.run_id
    JOIN workflows f ON f.id = r.workflow_id
    LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
    WHERE r.status IN ('waiting', 'parked_signoff')
    UNION ALL
    -- A chat turn that failed with a message of the owner's unanswered, until they write to its bot
    -- again in any thread or say Never mind. In its own thread a message from before it failed counts
    -- too: the turn that takes it on is given the unanswered one as well. An answer to a goal that
    -- waits for another has no turn yet.
    SELECT 'failed',
           t.id,
           t.account_id,
           t.bot_id,
           t.thread_id,
           b.name,
           m.body,
           t.error,
           'retry',
           0,
           coalesce(t.finished_at, t.created_at),
           'bot',
           true,
           NULL::uuid,
           t.host,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[t.id]::uuid[]
    FROM bot_turns t
    JOIN bots b ON b.id = t.bot_id
    JOIN bot_threads th ON th.id = t.thread_id
    JOIN LATERAL (
        SELECT u.id, u.body FROM bot_messages u
        WHERE u.turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner'
        ORDER BY u.id DESC LIMIT 1
    ) m ON true
    WHERE t.kind = 'message' AND t.status = 'failed' AND t.dismissed_at IS NULL AND b.deleted_at IS NULL AND th.archived_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM bot_messages a WHERE a.role = 'bot' AND NOT a.ack AND a.id > m.id AND a.turn_id IN (t.id, t.retry_of_turn_id))
      AND NOT EXISTS (SELECT 1 FROM bot_messages l LEFT JOIN bot_turns n ON n.id = l.turn_id
                      WHERE l.bot_id = t.bot_id AND l.id > m.id AND (l.thread_id = t.thread_id OR l.created_at > coalesce(t.finished_at, t.created_at)) AND l.role = 'user' AND l.origin_class = 'owner' AND n.status IS DISTINCT FROM 'canceled')
    UNION ALL
    SELECT 'topic',
           t.id,
           t.account_id,
           k.id,
           NULL,
           coalesce(k.name, 'Channels'),
           t.title,
           coalesce(k.body, ''),
           'review',
           0,
           coalesce(t.waiting_since, t.last_message_at),
           CASE WHEN k.id IS NOT NULL THEN 'bot' ELSE 'unknown' END,
           k.id IS NOT NULL,
           NULL::uuid,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[t.id]::uuid[]
    FROM comms_topics t
    LEFT JOIN LATERAL (
        SELECT b.id, b.name, m.body FROM comms_messages m JOIN bots b ON b.id = m.sender_bot_id
        WHERE m.topic_id = t.id AND m.sender_type = 'bot' ORDER BY m.id DESC LIMIT 1
    ) k ON true
    WHERE t.status = 'waiting_owner'
) x
-- the primary bot's advice on a request, by the rules of workflow_prefills.active for one that waits, at its
-- revision; the outer SELECT makes it one row whatever there is
LEFT JOIN LATERAL (
    SELECT max(l.bot_name) AS bot_name, max(l.recommendation) AS recommendation, max(l.note) AS note, max(l.revision) AS revision,
           max(l.updated_at) AS updated_at, bool_or(l.about_self) AS about_self
    FROM (
        SELECT b.name AS bot_name, pf.recommendation, pf.note, pf.revision, pf.updated_at,
               x.operation IN ('bot_update', 'bot_delete', 'bot_unarchive')
                   AND pf.bot_id = (SELECT p.bot_id FROM workflow_proposals p WHERE p.id = pf.proposal_id) AS about_self
        FROM workflow_prefill_entries pf
        JOIN bots b ON b.id = pf.bot_id AND b.is_primary AND b.deleted_at IS NULL
        WHERE pf.status = 'pending' AND pf.target_kind = x.kind AND pf.revision = x.revision
          AND ((x.kind = 'proposal' AND pf.proposal_id = x.id) OR (x.kind = 'permission' AND pf.token_id = x.id))
        ORDER BY pf.created_at DESC, pf.id DESC
        LIMIT 1
    ) l
) a ON true
-- the newest decision a bot posted about the request: its words are why. One it took back says nothing
-- more, nor does one about an earlier ask of a run. Of a group it can be about any of the requests
-- (post_request_id), and the one that is open goes before those that wait behind it.
LEFT JOIN LATERAL (
    SELECT o.id, o.bot_id, o.status, o.title, o.body, o.created_at, o.request_id, b.name AS bot_name
    FROM bot_owner_posts o
    JOIN bots b ON b.id = o.bot_id AND b.deleted_at IS NULL
    WHERE x.kind IN ('proposal', 'permission', 'run')
      AND o.request_id = ANY (x.group_ids) AND o.request_kind = x.kind AND o.reason = 'decision'
      AND (o.status <> 'withdrawn' OR o.request_outcome <> '')
      AND (x.kind <> 'run' OR NOT EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = x.id AND e.kind = 'ask' AND e.id > o.request_ask_id))
    ORDER BY (x.group_count > 1 AND o.status = 'posted') DESC, o.created_at DESC, o.id
    LIMIT 1
) w ON true;
