-- Bots: an archived bot can be brought back as it was (README, Bots: Archive and Unarchive).
-- Archiving overwrites the bot's status and primary flag and ends its routines, so what they were is
-- kept here, one row for each time a bot is archived. A bot archived before this table (or by a
-- server from before it) has no row: it comes back active, not primary, with its routines paused.
CREATE TABLE bot_archives (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id      uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    archived_at timestamptz NOT NULL,
    archived_by text NOT NULL DEFAULT '',
    status      text CHECK (status IN ('active', 'paused')),
    is_primary  boolean NOT NULL DEFAULT false,
    routines    jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(routines) = 'object'),
    restored_at timestamptz,
    restored_by text NOT NULL DEFAULT ''
);
CREATE INDEX bot_archives_bot ON bot_archives (bot_id, id DESC);
CREATE INDEX bot_archives_account ON bot_archives (account_id);

COMMENT ON TABLE bot_archives IS 'Each time a bot was archived: what it was then, so Unarchive (or an Undo) brings it back as it was, and when that happened. It counts for an archived bot only while archived_at = bots.deleted_at and restored_at is NULL';
COMMENT ON COLUMN bot_archives.archived_at IS 'bots.deleted_at of that time';
COMMENT ON COLUMN bot_archives.archived_by IS 'Who archived it: account:<username> or agent-token:<token id>';
COMMENT ON COLUMN bot_archives.status IS 'The bot''s status before: active or paused; NULL when it was not kept (archived before this table)';
COMMENT ON COLUMN bot_archives.is_primary IS 'It was the primary bot. It is primary again only while no other bot is';
COMMENT ON COLUMN bot_archives.routines IS 'The routines that ended because of it: {"<bot_routines.id>": {"status": "active|paused|auto_paused", "reason": "<status_reason>"}}';
COMMENT ON COLUMN bot_archives.restored_at IS 'When the bot was brought back; NULL while it is archived. What ended until then wakes it no more';
COMMENT ON COLUMN bot_archives.restored_by IS 'Who brought it back: account:<username> or agent-token:<token id>';

ALTER TABLE bot_archives ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_archives FOR SELECT USING (account_id = (SELECT current_account_id()));

-- A proposal may ask to bring a bot back (bot_unarchive).
ALTER TABLE workflow_proposals DROP CONSTRAINT workflow_proposals_operation_check;
ALTER TABLE workflow_proposals ADD CONSTRAINT workflow_proposals_operation_check
    CHECK (operation IN ('create', 'update', 'delete', 'run', 'bot_create', 'bot_update', 'bot_delete', 'bot_unarchive'));
COMMENT ON COLUMN workflow_proposals.bot_id IS 'Bot created, updated, archived or brought back by a bot_create, bot_update, bot_delete or bot_unarchive proposal; NULL for workflow proposals and pending bot_create proposals';

-- Bringing bots back is a permission of its own: a token approved for bot_delete does not gain it.
ALTER TABLE agent_approval_tokens
    DROP CONSTRAINT agent_approval_tokens_requested_actions_check,
    DROP CONSTRAINT agent_approval_tokens_actions_check;
ALTER TABLE agent_approval_tokens
    ADD CONSTRAINT agent_approval_tokens_requested_actions_check
        CHECK (cardinality(requested_actions) > 0
            AND requested_actions <@ ARRAY[
                'approve', 'deny', 'input', 'launch', 'create',
                'proposal-approve', 'proposal-reject', 'proposal-edit', 'proposal-withdraw',
                'proposal-approve-privileged', 'bot_edit', 'bot_delete', 'bot_unarchive'
            ]::text[]),
    ADD CONSTRAINT agent_approval_tokens_actions_check
        CHECK (actions IS NULL OR (cardinality(actions) > 0
            AND actions <@ ARRAY[
                'approve', 'deny', 'input', 'launch', 'create',
                'proposal-approve', 'proposal-reject', 'proposal-edit', 'proposal-withdraw',
                'proposal-approve-privileged', 'bot_edit', 'bot_delete', 'bot_unarchive'
            ]::text[]));
COMMENT ON COLUMN agent_approval_tokens.requested_actions IS 'Actions the agent asked for: approve (sign-off), deny (refuse an ask or sign-off), input (reply to an ask or send more input), launch (start runs of the selected workflows), create (make a new workflow definition or non-primary bot), proposal-approve, proposal-reject, proposal-edit, proposal-withdraw, proposal-approve-privileged, bot_edit (edit any bot, its files and routines), bot_delete (archive a bot) or bot_unarchive (bring an archived bot back)';
COMMENT ON COLUMN agent_approval_token_uses.bot_id IS 'Bot the use touched (bot_create, bot_update, bot_delete, bot_unarchive, bot_file_put, bot_file_delete, bot_routine_create, bot_routine_update, bot_routine_delete, bot_message, bot_thread, bot_routine_run, bot_turn_cancel, bot_gate_test, bot_gate_test_command); NULL otherwise';

-- workflow_proposal_status, as 20261221T1553 has it: a bot_unarchive proposal is stale once its bot
-- is live again or changed since.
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
    p.reason
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
LEFT JOIN bots b ON b.id = p.bot_id;

-- workflow_prefills, as 20261223T1236 has it: advice on bringing the adviser itself back is about itself.
CREATE OR REPLACE VIEW workflow_prefills WITH (security_invoker = true) AS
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
       CASE
           WHEN pf.bot_id IS NOT NULL THEN 'primary_bot'
           WHEN pf.created_by LIKE 'mcp:%' THEN 'mcp'
           ELSE 'account'
       END AS source,
       pf.status,
       pf.created_at,
       pf.updated_at,
       pf.status = 'pending'
           AND (pf.bot_id IS NULL OR (b.id IS NOT NULL AND b.deleted_at IS NULL AND b.is_primary))
           AND CASE pf.target_kind
               WHEN 'proposal' THEN coalesce(ps.effective_status = 'pending', false)
                   AND (pf.bot_id IS NULL OR pf.revision = p.revision)
               WHEN 'permission' THEN coalesce(t.status = 'pending' AND t.request_expires_at > now(), false)
                   AND (pf.bot_id IS NULL OR pf.revision = 0)
               ELSE coalesce(r.status IN ('waiting', 'parked_signoff')
                   AND pf.ask_event_id = coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint), false)
           END AS active,
       pf.token_id,
       pf.revision,
       pf.bot_id,
       coalesce(b.name, '') AS bot_name,
       pf.turn_id,
       pf.asker_told_at,
       coalesce(pf.bot_id IS NOT NULL AND pf.target_kind = 'proposal'
           AND p.operation IN ('bot_update', 'bot_delete', 'bot_unarchive') AND p.bot_id = pf.bot_id, false) AS about_self
FROM workflow_prefill_entries pf
LEFT JOIN workflow_proposals p ON p.id = pf.proposal_id
LEFT JOIN workflow_proposal_status ps ON ps.id = pf.proposal_id
LEFT JOIN agent_approval_tokens t ON t.id = pf.token_id
LEFT JOIN workflow_runs r ON r.id = coalesce(pf.run_id, p.started_run_id)
LEFT JOIN bots b ON b.id = pf.bot_id;

-- needs_you, as 20261224T0146 has it, with the new operation and permission in words.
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
    -- A plain run is settled on the row. One with secret slots or on a burst devbox, which its page
    -- warns of, and a change to a workflow, or a bot made or archived, are not.
    SELECT 'proposal',
           p.id,
           p.account_id,
           k.bot_id,
           NULL::uuid,
           coalesce(
               CASE WHEN pa.asker_verified AND pa.asker_name <> '' THEN pa.asker_name END,
               (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
               -- a name, not an id or a path that the asker identified itself with
               substring(btrim(p.proposed_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
               'An agent'),
           CASE p.operation
               WHEN 'run' THEN 'Start ' || coalesce((SELECT nullif(btrim(f.name), '') FROM workflows f WHERE f.id = p.workflow_id), 'a run') || ': '
               WHEN 'create' THEN 'Make a workflow: '
               WHEN 'update' THEN 'Change a workflow: '
               WHEN 'delete' THEN 'Delete a workflow: '
               WHEN 'bot_create' THEN 'Make a bot: '
               WHEN 'bot_delete' THEN 'Archive a bot: '
               WHEN 'bot_unarchive' THEN 'Bring back an archived bot: '
               ELSE '' END || p.summary,
           CASE WHEN p.operation = 'run' AND octet_length(p.input) <= 200 AND btrim(p.input) <> btrim(p.summary) THEN p.input ELSE '' END,
           CASE WHEN p.operation <> 'run' OR jsonb_array_length(p.secret_slots) > 0
                     OR EXISTS (SELECT 1 FROM hosts h WHERE h.name = p.host AND h.ephemeral)
                THEN 'review'
                WHEN length(p.summary) <= 200 AND (octet_length(p.input) <= 200 OR btrim(p.input) = btrim(p.summary)) AND p.host = '' AND p.repo = ''
                     AND NOT EXISTS (SELECT 1 FROM workflow_proposal_dependencies n WHERE n.proposal_id = p.id)
                THEN 'decide' ELSE 'preview' END,
           p.revision,
           p.created_at,
           pa.asker_kind,
           pa.asker_verified,
           pa.asker_run_id,
           pa.asker_host,
           CASE WHEN pa.asker_kind = 'claimed' THEN pa.asker_name ELSE '' END,
           p.reason,
           p.operation,
           ''::text,
           1,
           ARRAY[p.id]::uuid[]
    FROM workflow_proposals p
    JOIN workflow_proposal_status e ON e.id = p.id
    CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) pa
    LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k ON true
    WHERE p.status = 'pending' AND p.operation <> 'bot_update' AND e.effective_status = 'pending'
    UNION ALL
    -- Pending bot_update proposals: one row per (account_id, asker_key, identical bot_update_diff).
    SELECT 'proposal',
           g.group_lead_id AS id,
           g.account_id,
           coalesce(g.asker_bot_id, g.asking_bot_id) AS bot_id,
           NULL::uuid,
           CASE
               WHEN g.asker_kind IN ('bot', 'run', 'agent') AND g.asker_name <> '' THEN g.asker_name
               WHEN g.asker_kind = 'claimed' AND g.asker_name <> '' THEN g.asker_name
               ELSE 'Unknown asker'
           END AS asker,
           CASE
               WHEN g.group_count > 1 THEN 'Change ' || g.group_count || ' bots'
               ELSE 'Change ' || coalesce(nullif(g.bot_name, ''), nullif(g.bot_slug, ''), 'a bot')
           END AS title,
           coalesce((SELECT string_agg(
               CASE WHEN coalesce(eff->>'effect', '') <> '' THEN eff->>'effect'
                    ELSE (eff->>'label') || ': ' || (eff->>'old') || ' → ' || (eff->>'new') END,
               ' ' ORDER BY ord)
               FROM jsonb_array_elements(g.bot_effects) WITH ORDINALITY AS t(eff, ord)), g.summary) AS detail,
           'preview'::text AS action,
           g.revision,
           g.group_asked_at AS asked_at,
           g.asker_kind,
           g.asker_verified,
           g.asker_run_id,
           g.asker_host,
           CASE WHEN g.asker_kind = 'claimed' THEN g.asker_name ELSE '' END AS asker_claimed,
           CASE WHEN EXISTS (SELECT 1 FROM bot_update_proposal_groups m WHERE m.account_id = g.account_id AND m.group_key = g.group_key AND m.reason <> g.reason)
                THEN '' ELSE g.reason END AS reason,
           'bot_update'::text AS operation,
           g.group_key,
           g.group_count,
           (SELECT array_agg(m.proposal_id ORDER BY lower(m.bot_name), m.created_at DESC, m.proposal_id)
            FROM bot_update_proposal_groups m
            WHERE m.account_id = g.account_id AND m.group_key = g.group_key) AS group_ids
    FROM bot_update_proposal_groups g
    WHERE g.proposal_id = g.group_lead_id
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
    LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at, t.id) k ON true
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
        UNION ALL
        -- or its bot, or another, brought its sign-off to the owner. By id: every run there ever was has
        -- a wait status.
        SELECT s.run_id, s.owner_bot_id, s.owner_bot_slug, s.bot_name, s.waited_since
        FROM workflow_run_wait_status s
        WHERE s.needs_owner IS NOT TRUE
          AND s.run_id = ANY (ARRAY(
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
      AND NOT EXISTS (SELECT 1 FROM bot_messages a WHERE a.role = 'bot' AND a.id > m.id AND a.turn_id IN (t.id, t.retry_of_turn_id))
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
-- the primary bot's advice on a request, as 20261223T1236_request_advice gives it
LEFT JOIN LATERAL (
    SELECT pf.bot_name, pf.recommendation, pf.note, pf.revision, pf.updated_at, pf.about_self
    FROM workflow_prefills pf
    WHERE pf.active
      AND pf.source = 'primary_bot'
      AND pf.target_kind = x.kind
      AND ((x.kind = 'proposal' AND pf.proposal_id = x.id AND pf.revision = x.revision)
           OR (x.kind = 'permission' AND pf.token_id = x.id AND pf.revision = 0))
    ORDER BY pf.created_at DESC, pf.id DESC
    LIMIT 1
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
