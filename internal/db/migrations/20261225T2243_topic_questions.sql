-- A topic keeps the questions it waits on the owner for (README, Bots: Channels), so that Needs you shows what was
-- asked and by whom, not whatever a bot wrote there last; and that its bots' turns are used up is a state of its
-- own, told to the account's main bot, not a question to the owner.
--
-- A server from before this keeps working: it names the columns it writes and reads, the views only gain a column
-- at the end, and the trigger fills in and clears what it does not know of.

ALTER TABLE comms_topics
    ADD COLUMN asking_message_ids bigint[] NOT NULL DEFAULT '{}',
    ADD COLUMN turns_out_message_id bigint,
    ADD COLUMN turns_out_told_at timestamptz;
COMMENT ON COLUMN comms_topics.asking_message_ids IS 'comms_messages.id of each question that waits on the owner here, oldest first; who asked is its sender_bot_id (none: the note that the topic is out of turns, when no main bot can be told). Empty while the topic does not wait';
COMMENT ON COLUMN comms_topics.turns_out_message_id IS 'comms_messages.id of the note that says which bots were not woken because the topic has used its turns; NULL once it has more, or is resolved';
COMMENT ON COLUMN comms_topics.turns_out_told_at IS 'When the account''s main bot was told of turns_out_message_id, or the topic was put in Needs you because there is none to tell; NULL while that is still to be done';

CREATE INDEX comms_topics_turns_out ON comms_topics (id) WHERE turns_out_message_id IS NOT NULL AND turns_out_told_at IS NULL;

CREATE FUNCTION comms_topics_asking() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status <> 'waiting_owner' THEN
        NEW.asking_message_ids := '{}';
    ELSIF cardinality(NEW.asking_message_ids) = 0 AND NEW.waiting_since IS NOT NULL THEN
        -- set by a server from before this: the message that asked was written at waiting_since
        NEW.asking_message_ids := ARRAY(SELECT m.id FROM comms_messages m
            WHERE m.topic_id = NEW.id AND m.sender_type = 'bot' AND m.created_at <= NEW.waiting_since
            ORDER BY m.created_at DESC, m.id DESC LIMIT 1);
    END IF;
    IF NEW.status = 'resolved' OR NEW.bot_turns_used < NEW.max_bot_turns THEN
        NEW.turns_out_message_id := NULL;
        NEW.turns_out_told_at := NULL;
    END IF;
    RETURN NEW;
END
$$;
COMMENT ON FUNCTION comms_topics_asking() IS 'Keeps comms_topics.asking_message_ids and turns_out_* true to its status and turns, also for a server that does not know them';

CREATE TRIGGER comms_topics_asking BEFORE INSERT OR UPDATE ON comms_topics
    FOR EACH ROW EXECUTE FUNCTION comms_topics_asking();

-- Topics that wait now: the trigger finds what asked from waiting_since.
UPDATE comms_topics SET waiting_since = waiting_since WHERE status = 'waiting_owner';

-- comms_topic_status, as 20261224T0146_bot_comms has it, with asking_message_ids at the end.
CREATE OR REPLACE VIEW comms_topic_status WITH (security_invoker = true) AS
SELECT t.id, t.account_id, t.channel_id, t.title, t.status, t.owner_bot_id, t.decision_summary, t.bot_turns_used, t.max_bot_turns,
       t.created_by, t.created_at, t.last_message_at, t.waiting_since, t.resolved_at,
       c.slug AS channel_slug,
       c.name AS channel_name,
       coalesce(ob.slug, '') AS owner_bot_slug,
       (SELECT count(*) FROM comms_messages m WHERE m.topic_id = t.id AND m.sender_type <> 'system') AS message_count,
       coalesce(l.id, 0) AS last_message_id,
       coalesce(l.sender_type, '') AS last_sender_type,
       l.sender_bot_id AS last_sender_bot_id,
       left(coalesce(l.body, ''), 300) AS last_message_preview,
       ARRAY(SELECT m.sender_bot_id FROM comms_messages m WHERE m.topic_id = t.id AND m.sender_bot_id IS NOT NULL
             GROUP BY m.sender_bot_id ORDER BY min(m.id)) AS bot_ids,
       (SELECT count(*) FROM comms_messages m WHERE m.topic_id = t.id AND m.sender_type = 'bot'
          AND m.id > coalesce((SELECT rd.last_read_message_id FROM comms_reads rd WHERE rd.topic_id = t.id AND rd.reader_type = 'owner'), 0)) AS unread_count,
       ARRAY(SELECT q.bot_id FROM bot_turns q WHERE q.topic_id = t.id AND q.status = 'queued' GROUP BY q.bot_id ORDER BY min(q.created_at), q.bot_id) AS queued_bot_ids,
       ARRAY(SELECT q.bot_id FROM bot_turns q WHERE q.topic_id = t.id AND q.status IN ('starting', 'running') GROUP BY q.bot_id ORDER BY min(q.created_at), q.bot_id) AS working_bot_ids,
       t.asking_message_ids
FROM comms_topics t
JOIN comms_channels c ON c.id = t.channel_id
LEFT JOIN bots ob ON ob.id = t.owner_bot_id
LEFT JOIN LATERAL (
    SELECT m.id, m.sender_type, m.sender_bot_id, m.body FROM comms_messages m
    WHERE m.topic_id = t.id ORDER BY m.sender_type = 'system', m.id DESC LIMIT 1
) l ON true;

-- needs_you, as 20261225T0641_needs_you_planned_once has it, but for the questions of a topic (the topic arm's
-- LATERAL).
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
    -- the questions it waits for, not what was said since; the row is the first asker's, and with more than one
    -- question each has its bot's name. One that no bot asked is Intelligence's own note that the topic is out of turns
    LEFT JOIN LATERAL (
        SELECT (array_agg(b.id ORDER BY m.id))[1] AS id,
               (array_agg(coalesce(b.name, 'Channels') ORDER BY m.id))[1] AS name,
               CASE WHEN count(*) > 1 THEN string_agg(coalesce(b.name, 'Channels') || ': ' || m.body, E'\n\n' ORDER BY m.id) ELSE min(m.body) END AS body
        FROM comms_messages m LEFT JOIN bots b ON b.id = m.sender_bot_id
        WHERE m.id = ANY (t.asking_message_ids) AND m.topic_id = t.id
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
