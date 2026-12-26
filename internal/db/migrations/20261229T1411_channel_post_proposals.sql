-- An agent may propose a message for a topic of Channels (docs/workflows.md): the
-- operation channel_post. Approved, it is posted as the owner's, and the message says which proposal it is.
--
-- A server from before this keeps working: it names the columns it writes and reads, and the views keep theirs.
-- It shows such a proposal with no workflow, and cannot approve it.

ALTER TABLE workflow_proposals DROP CONSTRAINT workflow_proposals_operation_check;
ALTER TABLE workflow_proposals ADD CONSTRAINT workflow_proposals_operation_check
    CHECK (operation IN ('create', 'update', 'delete', 'run', 'bot_create', 'bot_update', 'bot_delete', 'bot_unarchive', 'channel_post'));

ALTER TABLE comms_messages ADD COLUMN proposal_id uuid REFERENCES workflow_proposals(id)
    CHECK (proposal_id IS NULL OR sender_type = 'owner');
COMMENT ON COLUMN comms_messages.proposal_id IS 'The channel_post proposal whose approval posted this owner''s message: an agent wrote it and the owner approved it (workflow_proposals.decided_by, proposal_asker). NULL for what the owner wrote themselves';
-- one proposal posts once, whatever approves it twice
CREATE UNIQUE INDEX comms_messages_proposal ON comms_messages (proposal_id) WHERE proposal_id IS NOT NULL;

-- Whether what a channel_post proposal was made for still holds: a reply's topic is there, and is resolved only if
-- it was; a new topic's channel is there and open, with no open topic of that title that it would join instead.
-- Its body is bound to its tables here, as a view's is, not looked up by name when needs_you reads it.
CREATE FUNCTION channel_post_fresh(account bigint, post jsonb) RETURNS boolean
LANGUAGE sql STABLE
RETURN CASE WHEN coalesce(post->>'topicId', '') <> '' THEN EXISTS (
        SELECT 1 FROM comms_topics t
        WHERE t.account_id = channel_post_fresh.account AND t.id = (post->>'topicId')::uuid
          AND (t.status = 'resolved') = (coalesce(post->>'topicStatus', '') = 'resolved'))
    ELSE EXISTS (
        SELECT 1 FROM comms_channels c
        WHERE c.account_id = channel_post_fresh.account AND c.slug = post->>'channel' AND c.archived_at IS NULL
          AND NOT EXISTS (SELECT 1 FROM comms_topics t WHERE t.channel_id = c.id AND lower(t.title) = lower(post->>'topic') AND t.status <> 'resolved'))
    END;
COMMENT ON FUNCTION channel_post_fresh(bigint, jsonb) IS 'Whether a channel_post proposal (its proposed_state) can still be approved as it was reviewed; workflow_proposal_status has it stale when not';

-- workflow_proposal_status, as 20261224T1601_bot_archives has it, with channel_post.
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

-- comms_message_refs, as 20261224T0146_bot_comms has it: the title of a message that an agent wrote
-- and the owner approved says so, and approved is true.
CREATE OR REPLACE VIEW comms_message_refs WITH (security_invoker = true) AS
SELECT m.id AS message_id,
       m.account_id,
       m.topic_id,
       r.n::integer AS position,
       r.kind,
       r.ref_id,
       r.bot_slug,
       r.path,
       CASE r.kind
           WHEN 'owner_message' THEN bm.id IS NOT NULL OR cm.id IS NOT NULL
           WHEN 'run' THEN wr.id IS NOT NULL
           WHEN 'proposal' THEN wp.id IS NOT NULL
           WHEN 'page' THEN pg.id IS NOT NULL
           ELSE false END AS verified,
       coalesce(CASE r.kind
           WHEN 'owner_message' THEN CASE WHEN bm.id IS NOT NULL THEN 'To ' || bm.bot_name WHEN cm.id IS NOT NULL THEN 'In ' || cm.topic_title || CASE WHEN cm.proposal_id IS NOT NULL THEN ' (an agent wrote it, the owner approved it)' ELSE '' END END
           WHEN 'run' THEN coalesce(nullif(wr.task_summary, ''), wr.title)
           WHEN 'proposal' THEN wp.summary
           WHEN 'page' THEN pg.bot_name || ': ' || r.path END, '') AS title,
       coalesce(bm.body, cm.body, '') AS body,
       coalesce(bm.created_at, cm.created_at) AS said_at,
       coalesce(CASE
           WHEN bm.id IS NOT NULL THEN '/bots/' || bm.bot_slug || '?thread=' || bm.thread_id || '&message=' || bm.id
           WHEN cm.id IS NOT NULL THEN '/bots/channels/' || cm.channel_slug || '/' || cm.topic_id
           WHEN wr.id IS NOT NULL THEN '/workflow-runs/' || wr.id
           WHEN wp.id IS NOT NULL THEN '/workflow-proposals/' || wp.id
           WHEN pg.id IS NOT NULL AND r.path ~ '^pages/[^/]+\.md$' THEN '/bots/' || pg.bot_slug || '/pages/' || substring(r.path FROM '^pages/(.*)\.md$')
           WHEN pg.id IS NOT NULL THEN '/bots/' || pg.bot_slug END, '') AS link,
       cm.proposal_id IS NOT NULL AS approved
FROM comms_messages m
CROSS JOIN LATERAL (
    SELECT e.n, coalesce(e.ref->>'kind', '') AS kind, coalesce(e.ref->>'id', '') AS ref_id,
           coalesce(e.ref->>'bot', '') AS bot_slug, coalesce(e.ref->>'path', '') AS path
    FROM jsonb_array_elements(m.refs) WITH ORDINALITY AS e(ref, n)
) r
LEFT JOIN LATERAL (
    SELECT x.id, x.body, x.created_at, x.thread_id, b.name AS bot_name, b.slug AS bot_slug
    FROM bot_messages x JOIN bots b ON b.id = x.bot_id
    WHERE r.kind = 'owner_message' AND x.id = CASE WHEN r.ref_id ~ '^[0-9]{1,18}$' THEN r.ref_id::bigint END
      AND x.account_id = m.account_id AND x.role = 'user' AND x.origin_class = 'owner' AND x.author LIKE 'account:%'
) bm ON true
LEFT JOIN LATERAL (
    SELECT x.id, x.body, x.created_at, x.topic_id, x.proposal_id, t.title AS topic_title, c.slug AS channel_slug
    FROM comms_messages x JOIN comms_topics t ON t.id = x.topic_id JOIN comms_channels c ON c.id = t.channel_id
    WHERE r.kind = 'owner_message' AND x.id = CASE WHEN r.ref_id ~ '^m[0-9]{1,18}$' THEN substr(r.ref_id, 2)::bigint END
      AND x.account_id = m.account_id AND x.sender_type = 'owner'
) cm ON true
LEFT JOIN workflow_runs wr ON r.kind = 'run' AND wr.account_id = m.account_id
    AND wr.id = CASE WHEN r.ref_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN r.ref_id::uuid END
LEFT JOIN workflow_proposals wp ON r.kind = 'proposal' AND wp.account_id = m.account_id
    AND wp.id = CASE WHEN r.ref_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN r.ref_id::uuid END
LEFT JOIN LATERAL (
    SELECT f.id, b.name AS bot_name, b.slug AS bot_slug
    FROM bots b JOIN bot_files f ON f.bot_id = b.id AND f.path = r.path
    WHERE r.kind = 'page' AND r.path LIKE 'pages/%.md' AND b.account_id = m.account_id AND b.slug = r.bot_slug AND b.deleted_at IS NULL
) pg ON true;
COMMENT ON COLUMN comms_message_refs.approved IS 'An owner_message that an agent wrote and the owner approved (a channel_post proposal)';

-- needs_you_candidates, as 20261229T1107_bot_request_failure_cards has it, with a title for channel_post.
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
