-- One question is one record (README, Bots: Channels; The main chat). A question that a topic asks the owner has a
-- bot_owner_posts row, so that it is one row of Needs you and one notice wherever it is answered; other bots join a
-- question instead of asking it again; a question can be closed by the owner's own message elsewhere; and a decision
-- says which kind it is.
--
-- A server from before this keeps working: every new column is nullable and it names the columns it writes and reads,
-- needs_you keeps its columns, and the trigger below closes the record of a question that such a server ends in its
-- topic. No row is changed here: a topic that waits now keeps its own row until it is answered.

-- A. The record of a topic's question.
ALTER TABLE public.bot_owner_posts
    ADD COLUMN topic_id uuid REFERENCES public.comms_topics(id) ON DELETE SET NULL,
    ADD COLUMN topic_message_id bigint REFERENCES public.comms_messages(id) ON DELETE SET NULL,
    ADD COLUMN answer_topic_message_id bigint REFERENCES public.comms_messages(id) ON DELETE SET NULL,
-- C. The owner's message that settled it elsewhere.
    ADD COLUMN settled_message_id bigint REFERENCES public.bot_messages(id) ON DELETE SET NULL,
    ADD COLUMN settled_turn_id uuid REFERENCES public.bot_turns(id) ON DELETE SET NULL,
-- D. Its kind.
    ADD COLUMN decision_kind text CHECK (decision_kind IN
        ('money', 'message', 'new_access', 'cannot_be_undone', 'request', 'none')),
    ADD CONSTRAINT bot_owner_posts_topic_decision CHECK (topic_message_id IS NULL OR reason = 'decision'),
    ADD CONSTRAINT bot_owner_posts_settled CHECK (settled_message_id IS NULL OR status = 'answered'),
    ADD CONSTRAINT bot_owner_posts_decision_kind CHECK (decision_kind IS NULL OR reason = 'decision');
CREATE UNIQUE INDEX bot_owner_posts_topic_question ON public.bot_owner_posts (topic_message_id)
    WHERE topic_message_id IS NOT NULL;
COMMENT ON COLUMN public.bot_owner_posts.topic_id IS 'The topic that asks this too (comms_topics.id), which hears the answer; NULL for a question of no topic';
COMMENT ON COLUMN public.bot_owner_posts.topic_message_id IS 'The message that asks it there (comms_messages.id, one of comms_topics.asking_message_ids while it waits). One question has one record';
COMMENT ON COLUMN public.bot_owner_posts.answer_topic_message_id IS 'The owner''s message in a topic that answered it (comms_messages.id), written there or, with settled_turn_id, cited';
COMMENT ON COLUMN public.bot_owner_posts.settled_message_id IS 'The owner''s own chat message elsewhere that settled it (bot_messages.id), checked by the server; answer_message_id is NULL then';
COMMENT ON COLUMN public.bot_owner_posts.settled_turn_id IS 'The turn that named the owner''s message which settled it; NULL when they answered it themselves';
COMMENT ON COLUMN public.bot_owner_posts.decision_kind IS 'Why only the owner can decide it: money, message (to a person), new_access or cannot_be_undone; request: its proposal, permission or sign-off says; none: the bot named none, and was let through. NULL: not a decision, or asked before kinds';

-- A question that ends in its topic ends its record, in the same transaction, also under a server that knows of no
-- record. This one closes the record first, with who did and why, and then this finds nothing to do. It takes post
-- rows with the topic held; nothing takes a topic with a post held, so there is no reverse of it here.
CREATE FUNCTION public.comms_topic_question_ended() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    p record;
BEGIN
    FOR p IN
        UPDATE bot_owner_posts o
        SET status = CASE WHEN e.answer IS NULL THEN 'withdrawn' ELSE 'answered' END, closed_at = now(), answer_topic_message_id = e.answer
        FROM (SELECT q.id AS question,
                     (SELECT max(m.id) FROM comms_messages m WHERE m.topic_id = NEW.id AND m.sender_type = 'owner' AND m.id > q.id) AS answer
              FROM unnest(OLD.asking_message_ids) AS q(id)
              WHERE q.id <> ALL (NEW.asking_message_ids)) e
        WHERE o.topic_message_id = e.question AND o.status IN ('waiting', 'posted', 'released')
        RETURNING o.account_id, o.bot_id
    LOOP
        PERFORM pg_notify('fleet', 'bot:' || p.bot_id), pg_notify('fleet', 'bots:' || p.account_id), pg_notify('fleet', 'botposts');
    END LOOP;
    RETURN NULL;
END
$$;
COMMENT ON FUNCTION public.comms_topic_question_ended() IS 'Closes the bot_owner_posts row of a question that its topic waits for no more: answered when the owner wrote there since, else withdrawn';
CREATE TRIGGER comms_topic_question_ended AFTER UPDATE ON public.comms_topics
    FOR EACH ROW WHEN (OLD.asking_message_ids <> '{}' AND OLD.asking_message_ids IS DISTINCT FROM NEW.asking_message_ids)
    EXECUTE FUNCTION public.comms_topic_question_ended();

-- B. The bots that joined a question instead of asking it again. Each is told its answer once, by the scheduler.
CREATE TABLE public.bot_owner_post_joins (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id bigint NOT NULL REFERENCES public.accounts(id) ON DELETE CASCADE,
    post_id    uuid NOT NULL REFERENCES public.bot_owner_posts(id) ON DELETE CASCADE,
    bot_id     uuid NOT NULL REFERENCES public.bots(id) ON DELETE CASCADE,
    turn_id    uuid REFERENCES public.bot_turns(id) ON DELETE SET NULL,
    thread_id  uuid REFERENCES public.bot_threads(id) ON DELETE SET NULL,
    topic_id   uuid REFERENCES public.comms_topics(id) ON DELETE SET NULL,
    joined_at  timestamptz NOT NULL DEFAULT now(),
    told_at    timestamptz,
    UNIQUE (post_id, turn_id)
);
CREATE INDEX bot_owner_post_joins_untold ON public.bot_owner_post_joins (post_id) WHERE told_at IS NULL;
CREATE INDEX bot_owner_post_joins_account ON public.bot_owner_post_joins (account_id);
CREATE INDEX bot_owner_post_joins_bot ON public.bot_owner_post_joins (bot_id);
ALTER TABLE public.bot_owner_post_joins ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON public.bot_owner_post_joins FOR SELECT
    USING (account_id = (SELECT current_account_id()));
COMMENT ON TABLE public.bot_owner_post_joins IS 'Bots that joined a question to the owner (bot_owner_posts) instead of asking it again: each gets the same answer';
COMMENT ON COLUMN public.bot_owner_post_joins.turn_id IS 'The turn that joined';
COMMENT ON COLUMN public.bot_owner_post_joins.thread_id IS 'The thread of that turn, which hears the answer unless topic_id does';
COMMENT ON COLUMN public.bot_owner_post_joins.topic_id IS 'The topic it would have asked in, which hears the answer';
COMMENT ON COLUMN public.bot_owner_post_joins.told_at IS 'When it was given what became of the question; NULL while that is still to be done';

-- B, D. A decision is sent back to its bot at most once a turn.
ALTER TABLE public.bot_turns ADD COLUMN decision_sent_back_at timestamptz;
COMMENT ON COLUMN public.bot_turns.decision_sent_back_at IS 'When a decision of this turn was sent back to say its kind, or whether it joins a question that is open or was just answered; NULL: none was. The next is taken';

-- A. needs_you_candidates, as 20261225T2243_topic_questions has it (needs_you then), but for more_waiting and the
-- topic arm: a topic's question that has a record is that record's row. needs_you reads it as before.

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
