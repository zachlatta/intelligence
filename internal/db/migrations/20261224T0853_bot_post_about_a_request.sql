-- A decision post can be about a request that waits by itself: a proposal, a request for an agent approval
-- token, or a run at its sign-off (bot_owner_posts.request_kind, request_id). The two are one question, so
-- the owner has one row for it (needs_you), the request's own, with the post's words as the reason. When
-- the request is settled, by whoever and wherever, the post is closed in the same transaction by the
-- triggers below. A post settles nothing: who may approve what is as it was.
--
-- A server from before this keeps working on this schema: it names no request, and reads a post that
-- closed this way as withdrawn.

ALTER TABLE bot_owner_posts
    ADD COLUMN request_kind    text NOT NULL DEFAULT '' CHECK (request_kind IN ('', 'proposal', 'permission', 'run')),
    ADD COLUMN request_id      uuid,
    ADD COLUMN request_ask_id  bigint NOT NULL DEFAULT 0,
    ADD COLUMN request_outcome text NOT NULL DEFAULT ''
        CHECK (request_outcome IN ('', 'approved', 'not_now', 'answered', 'withdrawn', 'expired', 'stale', 'canceled')),
    ADD CONSTRAINT bot_owner_posts_request CHECK ((request_kind = '') = (request_id IS NULL) AND (request_kind <> '' OR request_outcome = '')),
    ADD CONSTRAINT bot_owner_posts_request_decision CHECK (request_kind = '' OR reason = 'decision');
CREATE INDEX bot_owner_posts_request ON bot_owner_posts (request_id, created_at DESC) WHERE request_id IS NOT NULL;
CREATE INDEX bot_owner_posts_goal ON bot_owner_posts (goal_id, created_at DESC) WHERE goal_id IS NOT NULL;
COMMENT ON COLUMN bot_owner_posts.request_kind IS 'What a decision is about, when that waits for the owner by itself: proposal, permission (agent_approval_tokens) or run (at its sign-off); '''' for none. The bot named it, or the post links to exactly one that was pending';
COMMENT ON COLUMN bot_owner_posts.request_id IS 'workflow_proposals.id, agent_approval_tokens.id or workflow_runs.id, by request_kind';
COMMENT ON COLUMN bot_owner_posts.request_ask_id IS 'Of a run: its newest event (workflow_run_events.id) at its ask as the post was made, so a later ask is another question; else 0';
COMMENT ON COLUMN bot_owner_posts.request_outcome IS 'What became of the request, when that closed the post (status withdrawn): approved, not_now, answered (a sign-off answered without approval), withdrawn, expired, stale (what it would change has changed) or canceled; '''' otherwise';
COMMENT ON COLUMN bot_owner_posts.status IS 'waiting (a decision behind an open one), posted (open), answered, dismissed (by the owner), withdrawn (the bot or its goal needs it no more, or the request it is about was settled: request_outcome) or released (it waited as bots.owner_main was turned off, and was posted then)';

CREATE FUNCTION owner_request_outcome(kind text, request uuid, ask bigint) RETURNS text
LANGUAGE sql STABLE AS $$
SELECT coalesce(CASE owner_request_outcome.kind
    WHEN 'proposal' THEN (
        SELECT CASE e.effective_status WHEN 'pending' THEN '' WHEN 'applied' THEN 'approved' WHEN 'undone' THEN 'approved' WHEN 'rejected' THEN 'not_now' ELSE e.effective_status END
        FROM workflow_proposal_status e WHERE e.id = owner_request_outcome.request)
    WHEN 'permission' THEN (
        SELECT CASE WHEN t.status = 'approved' THEN 'approved'
                    WHEN t.status = 'denied' THEN CASE WHEN t.decided_by LIKE 'account:%' THEN 'not_now' ELSE 'withdrawn' END
                    WHEN t.request_expires_at <= now() THEN 'expired'
                    ELSE '' END
        FROM agent_approval_tokens t WHERE t.id = owner_request_outcome.request)
    WHEN 'run' THEN (
        SELECT CASE WHEN EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > owner_request_outcome.ask AND e.kind = 'signoff_approved') THEN 'approved'
                    WHEN EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > owner_request_outcome.ask AND e.kind = 'denied') THEN 'not_now'
                    WHEN r.status = 'canceled' THEN 'canceled'
                    WHEN EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > owner_request_outcome.ask AND e.kind = 'reply') THEN 'answered'
                    WHEN r.status IN ('waiting', 'parked_signoff')
                         AND (r.status = 'parked_signoff'
                              OR coalesce((v.definition->'steps'->r.step)->>'kind', '') = 'signoff'
                              OR coalesce(((v.definition->'steps'->r.step)->>'requireHumanSignoff')::boolean, false))
                         AND NOT EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > owner_request_outcome.ask AND e.kind = 'ask') THEN ''
                    ELSE 'withdrawn' END
        FROM workflow_runs r
        LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
        WHERE r.id = owner_request_outcome.request)
END, 'withdrawn')
$$;
COMMENT ON FUNCTION owner_request_outcome(text, uuid, bigint) IS 'What became of a request that a decision post is about (bot_owner_posts.request_kind, request_id, request_ask_id), as of now: '''' while it still waits for the owner';

-- Closes the posts about a request as it is settled. The live pages hear of it (bot:, bots:), and so does
-- the bots' engine (botposts), which then posts the bot's next decision. What ends by the clock alone (an
-- expiry) or by a change to something else (stale) writes no row: the engine looks for it (Engine.tendPosts).
CREATE FUNCTION bot_owner_post_settled() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    settled uuid;
    p record;
BEGIN
    IF TG_TABLE_NAME = 'workflow_run_events' THEN
        settled := NEW.run_id;
    ELSE
        settled := NEW.id;
    END IF;
    FOR p IN
        UPDATE bot_owner_posts o
        SET status = 'withdrawn', closed_at = now(), request_outcome = owner_request_outcome(o.request_kind, o.request_id, o.request_ask_id)
        WHERE o.request_id = settled AND o.request_kind = TG_ARGV[0] AND o.status IN ('waiting', 'posted')
          AND owner_request_outcome(o.request_kind, o.request_id, o.request_ask_id) <> ''
        RETURNING o.account_id, o.bot_id
    LOOP
        PERFORM pg_notify('fleet', 'bot:' || p.bot_id), pg_notify('fleet', 'bots:' || p.account_id), pg_notify('fleet', 'botposts');
    END LOOP;
    RETURN NULL;
END
$$;
CREATE TRIGGER workflow_proposals_settle_posts AFTER UPDATE OF status ON workflow_proposals
    FOR EACH ROW WHEN (OLD.status = 'pending' AND NEW.status <> 'pending') EXECUTE FUNCTION bot_owner_post_settled('proposal');
CREATE TRIGGER agent_approval_tokens_settle_posts AFTER UPDATE OF status ON agent_approval_tokens
    FOR EACH ROW WHEN (OLD.status = 'pending' AND NEW.status <> 'pending') EXECUTE FUNCTION bot_owner_post_settled('permission');
-- A run says in its events how its ask ended, before or after its status changes: both are there at the commit.
CREATE CONSTRAINT TRIGGER workflow_runs_settle_posts AFTER UPDATE OF status ON workflow_runs DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (OLD.status IN ('waiting', 'parked_signoff') AND NEW.status NOT IN ('waiting', 'parked_signoff')) EXECUTE FUNCTION bot_owner_post_settled('run');
CREATE CONSTRAINT TRIGGER workflow_run_events_settle_posts AFTER INSERT ON workflow_run_events DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.kind IN ('signoff_approved', 'denied', 'ask')) EXECUTE FUNCTION bot_owner_post_settled('run');

-- A bot sometimes files a request without its name, and then says in a post that it asks. It is the bot's
-- then, for who is said to ask and who hears the decision. It is not when a bot or agent that is known
-- filed it, when it was filed under another name while none of the bot's turns was at work, or when the
-- bot gave its advice on it, as the primary bot does on what others ask. Nothing that decides who may
-- approve a request reads this.
CREATE FUNCTION asking_bot(account bigint, owner_bot uuid, at_host text, agent text, named text, asked_at timestamptz, request uuid)
RETURNS TABLE (bot_id uuid, turn_id uuid) LANGUAGE sql STABLE AS $$
WITH known AS MATERIALIZED (
    SELECT k.bot_id, k.turn_id
    FROM asking_bot(asking_bot.account, asking_bot.owner_bot, asking_bot.at_host, asking_bot.agent, asking_bot.named, asking_bot.asked_at) k
)
SELECT k.bot_id, k.turn_id FROM known k
UNION ALL
(SELECT o.bot_id, o.turn_id
 FROM bot_owner_posts o
 JOIN bots b ON b.id = o.bot_id AND b.deleted_at IS NULL
 WHERE o.request_id = asking_bot.request AND o.account_id = asking_bot.account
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
COMMENT ON FUNCTION asking_bot(bigint, uuid, text, text, text, timestamptz, uuid) IS 'asking_bot, and for a request (workflow_proposals.id or agent_approval_tokens.id) that no known bot or agent filed, the bot whose decision post names it';

-- needs_you, as 20261224T0146_bot_comms has it, with the posts.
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
       coalesce(w.body, '') AS post_body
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
           g.updated_at AS asked_at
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
           coalesce(o.posted_at, o.created_at)
    FROM bot_owner_posts o
    JOIN bots b ON b.id = o.bot_id
    WHERE o.reason = 'decision' AND o.status = 'posted' AND o.request_id IS NULL AND b.owner_main AND b.deleted_at IS NULL
    UNION ALL
    -- A plain run is settled on the row. One with secret slots or on a burst devbox, which its page
    -- warns of, and a change to a workflow or bot, are not.
    SELECT 'proposal',
           p.id,
           p.account_id,
           k.bot_id,
           NULL::uuid,
           coalesce(
               (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
               (SELECT nullif(btrim(a.title), '') FROM agents a WHERE p.filed_by_agent_id <> '' AND a.id = p.filed_by_agent_id AND 'host:' || a.host = p.proposer LIMIT 1),
               -- a name, not an id or a path that the asker identified itself with
               substring(btrim(p.proposed_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
               'An agent'),
           CASE p.operation
               WHEN 'run' THEN 'Start ' || coalesce((SELECT nullif(btrim(f.name), '') FROM workflows f WHERE f.id = p.workflow_id), 'a run') || ': '
               WHEN 'create' THEN 'Make a workflow: '
               WHEN 'update' THEN 'Change a workflow: '
               WHEN 'delete' THEN 'Delete a workflow: '
               WHEN 'bot_create' THEN 'Make a bot: '
               WHEN 'bot_update' THEN 'Change a bot: '
               WHEN 'bot_delete' THEN 'Archive a bot: '
               ELSE '' END || p.summary,
           CASE WHEN p.operation = 'run' AND octet_length(p.input) <= 200 AND btrim(p.input) <> btrim(p.summary) THEN p.input ELSE '' END,
           CASE WHEN p.operation <> 'run' OR jsonb_array_length(p.secret_slots) > 0
                     OR EXISTS (SELECT 1 FROM hosts h WHERE h.name = p.host AND h.ephemeral)
                THEN 'review'
                WHEN length(p.summary) <= 200 AND (octet_length(p.input) <= 200 OR btrim(p.input) = btrim(p.summary)) AND p.host = '' AND p.repo = ''
                     AND NOT EXISTS (SELECT 1 FROM workflow_proposal_dependencies n WHERE n.proposal_id = p.id)
                THEN 'decide' ELSE 'preview' END,
           p.revision,
           p.created_at
    FROM workflow_proposals p
    JOIN workflow_proposal_status e ON e.id = p.id
    LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k ON true
    WHERE p.status = 'pending' AND e.effective_status = 'pending'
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
           t.created_at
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
           w.waited_since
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
           coalesce(t.finished_at, t.created_at)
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
           coalesce(t.waiting_since, t.last_message_at)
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
-- more, nor does one about an earlier ask of a run.
LEFT JOIN LATERAL (
    SELECT o.id, o.bot_id, o.status, o.title, o.body, o.created_at, b.name AS bot_name
    FROM bot_owner_posts o
    JOIN bots b ON b.id = o.bot_id AND b.deleted_at IS NULL
    WHERE x.kind IN ('proposal', 'permission', 'run')
      AND o.request_id = x.id AND o.request_kind = x.kind AND o.reason = 'decision'
      AND (o.status <> 'withdrawn' OR o.request_outcome <> '')
      AND (x.kind <> 'run' OR NOT EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = x.id AND e.kind = 'ask' AND e.id > o.request_ask_id))
    ORDER BY o.created_at DESC, o.id
    LIMIT 1
) w ON true;

COMMENT ON VIEW needs_you IS 'One row for each thing that waits on the owner: a bot''s goal that asks (goal), the decision open in a bot''s main chat (decision; bots.owner_main), a pending proposal (proposal) or request for an agent approval token (permission), a workflow run that waits for their answer (run; workflow_run_wait_status.needs_owner, or a bot''s decision about its sign-off), a message of theirs that a bot failed to answer (failed, its turn) and a topic in Channels that waits on them (topic). A decision about a proposal, permission or sign-off has no row of its own: that one''s has its words (post_*). The Bots page''s Needs you list and the menu''s badge read it';
COMMENT ON COLUMN needs_you.more_waiting IS 'Of a decision, or a request that the open decision is about: how many of the bot''s other decisions wait behind it with no row of their own, one of which is posted once it is settled';
COMMENT ON COLUMN needs_you.post_id IS 'bot_owner_posts.id of the newest decision a bot posted about this proposal, permission or run; NULL when none';
COMMENT ON COLUMN needs_you.post_bot_id IS 'The bot that posted it (bots.id); NULL when none';
COMMENT ON COLUMN needs_you.post_bot_name IS 'That bot''s name; empty when none';
COMMENT ON COLUMN needs_you.post_title IS 'The post''s title; empty when none';
COMMENT ON COLUMN needs_you.post_body IS 'The post''s words, as Markdown: why the bot asks; empty when none';
