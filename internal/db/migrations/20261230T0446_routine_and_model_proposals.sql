-- deploy: overlap (the checks only grow, and the server before this applies no proposal of the new operations)
-- Proposals for a bot's routines, for model groups and for provider plans (docs/workflows.md, Proposed workflow
-- mutations), and the record of a change that was approved in advance: a bot's to its own routines, or
-- an agent's with a token that allows it.

ALTER TABLE workflow_proposals DROP CONSTRAINT workflow_proposals_operation_check;
ALTER TABLE workflow_proposals ADD CONSTRAINT workflow_proposals_operation_check
    CHECK (operation IN ('create', 'update', 'delete', 'run', 'workflow_update', 'schedule_update',
        'bot_create', 'bot_update', 'bot_delete', 'bot_unarchive', 'channel_post',
        'bot_routine_create', 'bot_routine_update', 'bot_routine_delete',
        'model_group_create', 'model_group_update', 'model_group_delete', 'plan_update'));
ALTER TABLE workflow_proposals
    ADD COLUMN object_id text NOT NULL DEFAULT '',
    ADD COLUMN pre_approval text NOT NULL DEFAULT '' CHECK (pre_approval IN ('', 'own_routine'));
COMMENT ON COLUMN workflow_proposals.object_id IS 'What a bot_routine_*, model_group_* or plan_update proposal changes: bot_routines.id, model_groups.id or the provider; empty for others and for one that makes something, until it is applied';
COMMENT ON COLUMN workflow_proposals.pre_approval IS 'own_routine: a bot changed its own routine in its turn, which every bot may, so it was applied without asking the owner; empty for others (auto_approved_action says which grant approved one in advance)';
COMMENT ON COLUMN workflow_proposals.bot_id IS 'Bot created, updated, archived or brought back by a bot_* proposal, or whose routine a bot_routine_* proposal changes; NULL for others and for a pending bot_create';

-- A routine as a proposal keeps it: what its owner sets, not when it runs next or how it went. It is what the
-- server stores and compares, so a proposal is out of date only when one of these changed.
CREATE FUNCTION bot_routine_state(r bot_routines)
RETURNS jsonb LANGUAGE sql STABLE AS $$
SELECT jsonb_build_object(
    'id', r.id, 'botId', r.bot_id, 'name', r.name, 'instructions', r.instructions,
    'cron', coalesce(r.cron, ''), 'everySeconds', coalesce(r.every_seconds, 0),
    'at', coalesce(to_char(r.run_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), ''), 'tz', r.tz,
    'gateCommand', r.gate_command, 'isolatedSession', r.isolated_session, 'overlapPolicy', r.overlap_policy,
    'modelClass', r.model_class, 'maxConsecutiveFailures', r.max_consecutive_failures, 'postsToMain', r.posts_to_main,
    'tooLateAfter', coalesce(to_char(r.too_late_after AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), ''),
    'host', coalesce(r.host, ''), 'status', r.status,
    'createdAt', to_char(r.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), 'createdBy', r.created_by,
    'createdByAgentTokenId', coalesce(r.created_by_agent_token_id::text, ''), 'askedMessageId', coalesce(r.asked_message_id, 0))
$$;
COMMENT ON FUNCTION bot_routine_state(bot_routines) IS 'A routine as workflow_proposals.before_state, proposed_state and after_state keep it: its settings and where it came from, without its next slot, failures and firings';

-- The fields of such a state that a reviewer reads, in order, each as text.
CREATE FUNCTION proposal_state_fields(op text, state jsonb)
RETURNS TABLE (ord int, key text, label text, val text) LANGUAGE sql IMMUTABLE AS $$
SELECT f.ord, f.key, f.label, f.val
FROM (
    SELECT * FROM (VALUES
        (1, 'name', 'Name', state->>'name'),
        (2, 'status', 'Status', CASE state->>'status' WHEN 'auto_paused' THEN 'paused after failures' ELSE state->>'status' END),
        (3, 'cadence', 'When it runs', CASE
            WHEN coalesce(state->>'cron', '') <> '' THEN state->>'cron'
            WHEN coalesce((state->>'everySeconds')::int, 0) > 0 THEN 'every ' || CASE
                WHEN (state->>'everySeconds')::int % 86400 = 0 THEN ((state->>'everySeconds')::int / 86400) || ' d'
                WHEN (state->>'everySeconds')::int % 3600 = 0 THEN ((state->>'everySeconds')::int / 3600) || ' h'
                WHEN (state->>'everySeconds')::int % 60 = 0 THEN ((state->>'everySeconds')::int / 60) || ' min'
                ELSE (state->>'everySeconds') || ' s' END
            WHEN coalesce(state->>'at', '') <> '' THEN 'once, at ' || regexp_replace(regexp_replace(state->>'at', '(\.\d*?)0+Z$', '\1Z'), '\.Z$', 'Z') END),
        (4, 'tz', 'Time zone', state->>'tz'),
        (5, 'instructions', 'Instructions', state->>'instructions'),
        (6, 'gateCommand', 'Gate command', state->>'gateCommand'),
        (7, 'host', 'Computer', coalesce(nullif(state->>'host', ''), 'the bot''s own')),
        (8, 'modelClass', 'Model class', state->>'modelClass'),
        (9, 'isolatedSession', 'Session', CASE WHEN (state->>'isolatedSession')::boolean THEN 'its own' ELSE 'the bot''s chat session' END),
        (10, 'overlapPolicy', 'While its last run is unfinished', state->>'overlapPolicy'),
        (11, 'maxConsecutiveFailures', 'Pauses after this many failures in a row', CASE state->>'maxConsecutiveFailures' WHEN '0' THEN 'never' ELSE state->>'maxConsecutiveFailures' END),
        (12, 'postsToMain', 'Posts to the main chat', CASE WHEN (state->>'postsToMain')::boolean THEN 'yes' ELSE 'no' END),
        (13, 'tooLateAfter', 'Too late after', regexp_replace(regexp_replace(state->>'tooLateAfter', '(\.\d*?)0+Z$', '\1Z'), '\.Z$', 'Z'))
    ) routine (ord, key, label, val) WHERE op LIKE 'bot\_routine\_%'
    UNION ALL
    SELECT * FROM (VALUES
        (1, 'name', 'Name', state->>'name'),
        (2, 'members', 'Models', (SELECT string_agg(
            concat_ws(' ', (m->>'provider') || '/' || (m->>'model'), nullif(m->>'thinking', ''), 'on ' || (m->>'login'),
                '(' || nullif(m->>'longWindow', '') || ')', 'until ' || (m->>'eligibleUntil'), CASE WHEN NOT (m->>'enabled')::boolean THEN '[off]' END),
            E'\n' ORDER BY n)
            FROM jsonb_array_elements(CASE WHEN jsonb_typeof(state->'members') = 'array' THEN state->'members' ELSE '[]' END) WITH ORDINALITY x(m, n)))
    ) model_group (ord, key, label, val) WHERE op LIKE 'model\_group\_%'
    UNION ALL
    SELECT 1, 'enabled', 'Plan of ' || (state->>'provider'), CASE WHEN (state->>'enabled')::boolean THEN 'on' ELSE 'off' END WHERE op = 'plan_update'
) f
WHERE jsonb_typeof(state) = 'object' AND coalesce(state->>'deleted', '') <> 'true'
$$;
COMMENT ON FUNCTION proposal_state_fields(text, jsonb) IS 'The settings in a state of a bot_routine_*, model_group_* or plan_update proposal, in the words its review cards use; no rows for a state that is null or deleted';

CREATE FUNCTION proposal_setting_effects(op text, before_state jsonb, proposed_state jsonb)
RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
SELECT CASE
    WHEN op = 'bot_update' THEN bot_setting_effects(bot_update_diff(before_state, proposed_state))
    WHEN op LIKE 'bot\_routine\_%' OR op LIKE 'model\_group\_%' OR op = 'plan_update' THEN (
        SELECT coalesce(jsonb_agg(jsonb_build_object('key', c.key, 'label', c.label, 'old', coalesce(c.old, '(none)'), 'new', coalesce(c.new, '(none)'), 'ownerOnly', false,
            'effect', CASE
                WHEN c.key = 'name' AND op = 'bot_routine_create' THEN 'Adds this routine to the bot.'
                WHEN c.key = 'name' AND op = 'bot_routine_delete' THEN 'Deletes this routine and the record of its runs.'
                WHEN c.key = 'name' AND op = 'model_group_create' THEN 'Makes a new model group.'
                WHEN c.key = 'name' AND op = 'model_group_delete' THEN 'Deletes this model group.'
                WHEN op = 'bot_routine_update' AND c.key = 'status' AND c.new = 'paused' THEN 'The routine stops until someone resumes it.'
                WHEN op = 'bot_routine_update' AND c.key = 'status' AND c.new = 'active' THEN 'The routine runs again.'
                WHEN c.key = 'gateCommand' AND c.new IS NOT NULL THEN 'This command runs on the computer first and decides whether the routine runs.'
                WHEN op = 'plan_update' AND c.new = 'off' THEN 'No agent is started with this provider any more, for every account on this server.'
                WHEN op = 'plan_update' THEN 'Agents can be started with this provider again, for every account on this server.'
                ELSE '' END) ORDER BY c.ord), '[]'::jsonb)
        FROM (
            SELECT coalesce(a.ord, b.ord) AS ord, coalesce(a.key, b.key) AS key, coalesce(a.label, b.label) AS label, nullif(b.val, '') AS old, nullif(a.val, '') AS new
            FROM proposal_state_fields(op, before_state) b FULL JOIN proposal_state_fields(op, proposed_state) a ON a.key = b.key
        ) c
        WHERE c.old IS DISTINCT FROM c.new)
    ELSE '[]'::jsonb
END
$$;
COMMENT ON FUNCTION proposal_setting_effects(text, jsonb, jsonb) IS 'Each setting that a bot_update, bot_routine_*, model_group_* or plan_update proposal changes, before and after, in plain words: [{"key", "label", "effect", "old", "new", "ownerOnly"}]; empty for other operations';

-- workflow_proposal_status, as 20261229T2152_preapproved_proposals has it, with what makes the new ones out of date.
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
    p.pre_approval
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
LEFT JOIN bots b ON b.id = p.bot_id;

-- Agent tokens for one bot's routines, one model group or one provider's plan (docs/workflows.md, Agent approval tokens).
ALTER TABLE agent_approval_tokens
    DROP CONSTRAINT agent_approval_tokens_requested_actions_check,
    DROP CONSTRAINT agent_approval_tokens_actions_check;
ALTER TABLE agent_approval_tokens
    ADD CONSTRAINT agent_approval_tokens_requested_actions_check
        CHECK (cardinality(requested_actions) > 0
            AND requested_actions <@ ARRAY[
                'approve', 'deny', 'input', 'launch', 'create',
                'proposal-approve', 'proposal-reject', 'proposal-edit', 'proposal-withdraw',
                'proposal-approve-privileged', 'proposal-auto-approve', 'proposal-auto-approve-privileged', 'bot_edit', 'bot_delete', 'bot_unarchive', 'bot_routine_edit', 'model_group_edit', 'plan_edit'
            ]::text[]),
    ADD CONSTRAINT agent_approval_tokens_actions_check
        CHECK (actions IS NULL OR (cardinality(actions) > 0
            AND actions <@ ARRAY[
                'approve', 'deny', 'input', 'launch', 'create',
                'proposal-approve', 'proposal-reject', 'proposal-edit', 'proposal-withdraw',
                'proposal-approve-privileged', 'proposal-auto-approve', 'proposal-auto-approve-privileged', 'bot_edit', 'bot_delete', 'bot_unarchive', 'bot_routine_edit', 'model_group_edit', 'plan_edit'
            ]::text[]));
ALTER TABLE agent_approval_tokens
    DROP CONSTRAINT agent_approval_tokens_requested_scope_check,
    DROP CONSTRAINT agent_approval_tokens_scope_check;
ALTER TABLE agent_approval_tokens
    ADD CONSTRAINT agent_approval_tokens_requested_scope_check
        CHECK (requested_scope IN ('all', 'repo', 'workflow', 'workflows', 'run', 'bot', 'model_group', 'provider')),
    ADD CONSTRAINT agent_approval_tokens_scope_check
        CHECK (scope IN ('all', 'repo', 'workflow', 'workflows', 'run', 'bot', 'model_group', 'provider'));

-- needs_you_candidates, as 20261229T2152_preapproved_proposals has it, with those permissions in words. needs_you reads it as before.
CREATE OR REPLACE VIEW public.needs_you_candidates WITH (security_invoker = true) AS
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
          AND m.status = 'waiting' AND m.request_id IS NULL
          -- a topic's urgent question that waits has its topic's row
          AND (m.topic_message_id IS NULL OR m.urgency <> 'urgent'))::int AS more_waiting,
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
               WHEN 'channel_post' THEN 'Post in #' || coalesce((SELECT nullif(q.proposed_state->>'channel', '') FROM workflow_proposals q WHERE q.id = p.id), 'a channel') || ' for you: '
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
                   WHEN 'bot_routine_edit' THEN 'change routines'
                   WHEN 'model_group_edit' THEN 'change model groups'
                   WHEN 'plan_edit' THEN 'turn a plan on or off'
                   WHEN 'proposal-approve' THEN 'approve proposals'
                   WHEN 'proposal-reject' THEN 'reject proposals'
                   WHEN 'proposal-edit' THEN 'edit proposals'
                   WHEN 'proposal-withdraw' THEN 'withdraw proposals'
                   WHEN 'proposal-approve-privileged' THEN 'approve changes to workflows and bots'
                   WHEN 'proposal-auto-approve' THEN 'start the runs I propose'
                   WHEN 'proposal-auto-approve-privileged' THEN 'make the workflow changes I propose'
                   ELSE w.action END, ', ' ORDER BY w.n)
               FROM unnest(t.requested_actions) WITH ORDINALITY AS w(action, n))
           || CASE t.requested_scope
                  WHEN 'all' THEN CASE WHEN t.requested_actions <@ ARRAY['bot_routine_edit', 'model_group_edit', 'plan_edit'] THEN ' anywhere in your account' ELSE ' for every run' END
                  WHEN 'bot' THEN ' of ' || coalesce((SELECT b.name FROM bots b WHERE b.id::text = t.requested_scope_value), 'one bot')
                  WHEN 'model_group' THEN ' (only ' || coalesce((SELECT g.name FROM model_groups g WHERE g.id::text = t.requested_scope_value), 'one') || ')'
                  WHEN 'provider' THEN ' of ' || t.requested_scope_value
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
          AND NOT EXISTS (SELECT 1 FROM bot_requests q WHERE q.asked_message_id=u.id AND q.ended_at IS NOT NULL)
        ORDER BY u.id DESC LIMIT 1
    ) m ON true
    WHERE t.kind = 'message' AND t.status = 'failed' AND t.dismissed_at IS NULL AND b.deleted_at IS NULL AND th.archived_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM bot_messages a WHERE a.role = 'bot' AND NOT a.ack AND a.id > m.id AND a.turn_id IN (t.id, t.retry_of_turn_id))
      AND NOT EXISTS (SELECT 1 FROM bot_messages l LEFT JOIN bot_turns n ON n.id = l.turn_id
                      WHERE l.bot_id = t.bot_id AND l.id > m.id AND (l.thread_id = t.thread_id OR l.created_at > coalesce(t.finished_at, t.created_at)) AND l.role = 'user' AND l.origin_class = 'owner' AND n.status IS DISTINCT FROM 'canceled'
                        -- Only the owner's Never mind withdraws a later message.
                        AND NOT EXISTS (SELECT 1 FROM bot_requests q WHERE q.asked_message_id=l.id AND q.ended_by_kind='owner'))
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
    -- its questions that have a record: that one's row is the owner's (a decision, or the request it is about), or
    -- it waits behind another, or it is closed and so is the question. A released record stands for nothing, and
    -- an urgent question does not wait unseen. OFFSET 0: read once, not at each use
    CROSS JOIN LATERAL (
        SELECT ARRAY(SELECT o.topic_message_id FROM bot_owner_posts o
                     WHERE o.topic_message_id = ANY (t.asking_message_ids) AND o.status <> 'released'
                       AND NOT (o.status = 'waiting' AND o.urgency = 'urgent' AND o.request_id IS NULL)) AS ids
        OFFSET 0
    ) r
    -- the questions it waits for, not what was said since; the row is the first asker's, and with more than one
    -- question each has its bot's name. One that no bot asked is Intelligence's own note that the topic is out of turns
    LEFT JOIN LATERAL (
        SELECT (array_agg(b.id ORDER BY m.id))[1] AS id,
               (array_agg(coalesce(b.name, 'Channels') ORDER BY m.id))[1] AS name,
               CASE WHEN count(*) > 1 THEN string_agg(coalesce(b.name, 'Channels') || ': ' || m.body, E'\n\n' ORDER BY m.id) ELSE min(m.body) END AS body
        FROM comms_messages m LEFT JOIN bots b ON b.id = m.sender_bot_id
        WHERE m.id = ANY (t.asking_message_ids) AND m.topic_id = t.id AND m.id <> ALL (r.ids)
    ) k ON true
    WHERE t.status = 'waiting_owner'
      AND (t.asking_message_ids = '{}' OR NOT t.asking_message_ids <@ r.ids)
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
