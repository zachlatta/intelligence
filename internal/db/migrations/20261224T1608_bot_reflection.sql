-- A bot's reflection: now and then, when it has been used since the last time, a background turn of its
-- own (kind 'reflect') folds what it learned into its files and skills. It posts and notifies nothing.
--
-- It lands off for every bot there is, and on for one made from here on. A server from before this keeps
-- working on this schema: it makes and edits bots without naming the new columns, and starts no
-- reflection. Before going back to one, turn reflection off and cancel what is queued (README, Bots:
-- Reflection), as it would take a queued one for a heartbeat.

ALTER TABLE bots
    ADD COLUMN reflect_enabled     boolean NOT NULL DEFAULT true,
    ADD COLUMN reflect_every_hours integer NOT NULL DEFAULT 24 CONSTRAINT bots_reflect_every_hours_check CHECK (reflect_every_hours BETWEEN 1 AND 168),
    ADD COLUMN last_reflected_at   timestamptz;

-- updated_at stays, so open proposals stay valid.
UPDATE bots SET reflect_enabled = false;

COMMENT ON COLUMN bots.reflect_enabled IS 'It reflects in the background by itself: a silent turn that folds what it learned into its files and skills. False for every bot made before this column, true for a new one';
COMMENT ON COLUMN bots.reflect_every_hours IS 'At most one reflection in this many hours (1 to 168), and none while there is nothing new to learn from';
COMMENT ON COLUMN bots.last_reflected_at IS 'When its last reflection that succeeded began: the next one reads what came after. NULL before the first';

ALTER TABLE bot_turns DROP CONSTRAINT bot_turns_kind_check;
ALTER TABLE bot_turns ADD CONSTRAINT bot_turns_kind_check CHECK (kind IN ('message', 'routine', 'heartbeat', 'goal', 'comms', 'reflect'));
COMMENT ON COLUMN bot_turns.kind IS 'message (answer the thread''s new messages), routine (a routine fired), heartbeat, goal (an autonomous goal round), comms (it answers in a topic of Channels) or reflect (it goes over its own files and skills, silently)';

-- What a reflection writes says so. A message never does: a reflection posts none.
ALTER TABLE bot_files DROP CONSTRAINT bot_files_origin_class_check;
ALTER TABLE bot_files ADD CONSTRAINT bot_files_origin_class_check
    CHECK (origin_class IN ('owner', 'bot', 'routine', 'external_untrusted', 'system', 'reflect'));
ALTER TABLE bot_file_revisions DROP CONSTRAINT bot_file_revisions_origin_class_check;
ALTER TABLE bot_file_revisions ADD CONSTRAINT bot_file_revisions_origin_class_check
    CHECK (origin_class IN ('owner', 'bot', 'routine', 'external_untrusted', 'system', 'reflect'));
COMMENT ON COLUMN bot_files.origin_class IS 'Provenance of the current content: owner (the account in a browser), bot (a chat turn), routine (a routine or heartbeat turn), reflect (a reflection), external_untrusted (another agent through an agent approval token) or system (a template)';
COMMENT ON COLUMN bot_file_revisions.origin_class IS 'Provenance: owner, bot, routine, reflect, external_untrusted or system (as bot_files.origin_class)';

-- A bot's reflections are a lane of their own: never its chat's.
CREATE OR REPLACE FUNCTION bot_turns_lane() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- the lane is fixed when the turn is queued: deleting its routine (routine_id NULL) keeps it
    IF NEW.lane_id IS NULL THEN
        NEW.lane_id := CASE NEW.kind
            WHEN 'routine' THEN coalesce(NEW.routine_id, NEW.thread_id)
            WHEN 'reflect' THEN md5('reflect:' || NEW.bot_id::text)::uuid
            ELSE NEW.thread_id END;
    END IF;
    -- a turn queued again has no folder until its next start gives it one: an older server, which
    -- knows no lanes, starts it in the main folder
    IF NEW.status = 'queued' THEN
        NEW.own_folder := false;
        NEW.lane_collect_command_id := NULL;
        NEW.written_files := '{}';
    END IF;
    -- collect_command_id is a sync of the bot's main folder, all an older server knows to ask for:
    -- its result is not this turn's work
    IF NEW.own_folder THEN
        NEW.collect_command_id := NULL;
    END IF;
    RETURN NEW;
END
$$;

COMMENT ON COLUMN bot_turns.lane_id IS 'What the turn is serialized with: its thread (thread_id) for a chat or goal turn, its routine (routine_id) for a routine''s, its topic (topic_id) for a comms turn, and one id of the bot''s own for its reflections';

CREATE INDEX bot_turns_reflect ON bot_turns (bot_id, created_at DESC) WHERE kind = 'reflect';
-- What the check for something new to learn from reads, for each bot that is due.
CREATE INDEX bot_turns_finished ON bot_turns (bot_id, finished_at) WHERE finished_at IS NOT NULL;
CREATE INDEX bot_messages_owner ON bot_messages (bot_id, created_at) WHERE role = 'user' AND origin_class = 'owner';

CREATE OR REPLACE VIEW bot_status WITH (security_invoker = true) AS
SELECT b.id,
       b.account_id,
       b.slug,
       b.name,
       b.role,
       b.is_primary,
       b.template,
       b.status,
       b.provider,
       b.model,
       b.thinking,
       b.bg_provider,
       b.bg_model,
       b.bg_thinking,
       b.runtime,
       b.host,
       b.repo,
       b.repo_url,
       b.notify_policy,
       b.quiet_hours,
       b.created_by,
       b.created_by_agent_token_id,
       b.created_at,
       b.updated_at,
       b.deleted_at,
       (SELECT count(*) FROM bot_files f WHERE f.bot_id = b.id) AS files,
       (SELECT count(*) FROM bot_threads th WHERE th.bot_id = b.id AND th.archived_at IS NULL) AS threads,
       (SELECT max(th.last_message_at) FROM bot_threads th WHERE th.bot_id = b.id AND (th.is_default OR NOT b.owner_main) AND th.topic_id IS NULL) AS last_message_at,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status = 'queued' AND t.kind NOT IN ('comms', 'reflect')) AS queued_turns,
       a.id AS active_turn_id,
       a.status AS active_turn_status,
       a.host AS active_turn_host,
       (SELECT max(t.finished_at) FROM bot_turns t WHERE t.bot_id = b.id) AS last_turn_finished_at,
       (SELECT count(*) FROM bot_routines r WHERE r.bot_id = b.id AND r.status = 'active') AS active_routines,
       (SELECT count(*) FROM bot_routines r WHERE r.bot_id = b.id AND r.status = 'pending_approval') AS pending_routines,
       b.emoji,
       (SELECT count(*) FROM bot_files f WHERE f.bot_id = b.id AND f.path LIKE 'pages/%.md') AS pages,
       m.role AS last_message_role,
       m.preview AS last_message_preview,
       a.agent_id AS active_turn_agent_id,
       b.model_group_id,
       fg.name AS model_group,
       fg.token AS model_group_token,
       b.bg_model_group_id,
       bg.name AS bg_model_group,
       bg.token AS bg_model_group_token,
       (SELECT count(*) FROM bot_unread_messages x WHERE x.bot_id = b.id) AS unread_count,
       g.id AS active_goal_id,
       g.title AS active_goal_title,
       g.status AS active_goal_status,
       g.round_count AS active_goal_round,
       g.max_rounds AS active_goal_max_rounds,
       (SELECT count(*) FROM bot_goals og
        WHERE og.bot_id = b.id AND og.status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')) AS open_goals,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND t.kind <> 'comms') AS active_turns,
       g.thread_id AS active_goal_thread_id,
       b.max_turns,
       m.from_owner AS last_message_from_owner,
       m.sender AS last_message_sender,
       (SELECT count(*) FROM bot_goals wg WHERE wg.bot_id = b.id AND wg.status = 'needs_input') AS waiting_goals,
       w.id AS waiting_goal_id,
       w.title AS waiting_goal_title,
       w.thread_id AS waiting_goal_thread_id,
       w.blocked_reason AS waiting_goal_question,
       b.prefer_model,
       b.bg_prefer_model,
       b.owner_main,
       (SELECT th.id FROM bot_threads th WHERE th.bot_id = b.id AND th.is_background) AS background_thread_id,
       (SELECT count(*) FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND NOT (th.is_default AND t.lane_id = th.id) AND t.kind <> 'comms') AS background_turns,
       (SELECT count(*) FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status = 'queued' AND th.is_default AND t.lane_id = th.id) AS main_queued_turns,
       (SELECT t.status FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND th.is_default AND t.lane_id = th.id LIMIT 1) AS main_turn_status,
       b.legacy_prompt,
       b.allow_emergency_notices,
       b.reflect_enabled,
       b.reflect_every_hours,
       b.last_reflected_at,
       rf.id AS last_reflect_turn_id,
       rf.status AS last_reflect_status,
       rf.said AS last_reflect_summary,
       rf.at AS last_reflect_at
FROM bots b
LEFT JOIN LATERAL (
    SELECT t.id, t.status, t.host, t.agent_id FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
    WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND t.kind NOT IN ('comms', 'reflect')
    ORDER BY (th.is_default AND t.lane_id = th.id) DESC, t.kind = 'message' DESC, t.created_at, t.id
    LIMIT 1
) a ON true
LEFT JOIN LATERAL (
    SELECT x.role, s.from_owner, s.sender,
           (SELECT left(l.t, 1000)
            FROM regexp_split_to_table(x.body, E'\n') WITH ORDINALITY AS r(line, n),
                 LATERAL (SELECT btrim(r.line, E' \t\r') AS t, r.n) l
            WHERE l.t <> ''
              AND l.t !~ '^(```|~~~)'
              AND l.t !~ '^([-*_][ \t]*){3,}$'
              AND l.t !~ '^(([#>]+|[-*+]|[0-9]+[.)])[ \t]*)+$'
              AND NOT (l.t ~ '\|' AND l.t ~ '^[-|: \t]+$')
            ORDER BY l.n LIMIT 1) AS preview
    FROM (SELECT * FROM bot_messages n WHERE n.id = CASE
              WHEN b.owner_main THEN (SELECT max(o.id) FROM bot_messages o WHERE o.thread_id = (SELECT th.id FROM bot_threads th WHERE th.bot_id = b.id AND th.is_default))
              ELSE (SELECT o.id FROM bot_messages o WHERE o.bot_id = b.id
                        AND NOT EXISTS (SELECT 1 FROM bot_threads h WHERE h.id = o.thread_id AND h.topic_id IS NOT NULL)
                    ORDER BY o.id DESC LIMIT 1) END) x
    JOIN bot_message_senders s ON s.message_id = x.id
) m ON true
LEFT JOIN model_groups fg ON fg.id = b.model_group_id
LEFT JOIN model_groups bg ON bg.id = b.bg_model_group_id
LEFT JOIN LATERAL (
    SELECT bg.id, bg.title, bg.status, bg.round_count, bg.max_rounds, bg.thread_id
    FROM bot_goals bg
    WHERE bg.bot_id = b.id AND bg.status IN ('active', 'auditing', 'needs_input')
    ORDER BY CASE WHEN bg.status IN ('active', 'auditing') THEN 0 ELSE 1 END, bg.updated_at DESC
    LIMIT 1
) g ON true
LEFT JOIN LATERAL (
    SELECT q.id, q.title, q.thread_id, q.blocked_reason
    FROM bot_goals q
    WHERE q.bot_id = b.id AND q.status = 'needs_input'
    ORDER BY q.updated_at DESC, q.id
    LIMIT 1
) w ON true
LEFT JOIN LATERAL (
    SELECT t.id, t.status, CASE WHEN t.status = 'failed' THEN t.error ELSE t.summary END AS said, coalesce(t.finished_at, t.started_at, t.created_at) AS at
    FROM bot_turns t
    WHERE t.bot_id = b.id AND t.kind = 'reflect'
    ORDER BY t.created_at DESC, t.id
    LIMIT 1
) rf ON true;

CREATE OR REPLACE VIEW bot_thread_status WITH (security_invoker = true) AS
SELECT th.id,
       th.account_id,
       th.bot_id,
       th.title,
       th.is_default,
       th.created_by,
       th.created_at,
       th.last_message_at,
       th.archived_at,
       a.id AS active_turn_id,
       a.kind AS active_turn_kind,
       a.status AS active_turn_status,
       a.host AS active_turn_host,
       a.agent_id AS active_turn_agent_id,
       a.started_at AS active_turn_started_at,
       (SELECT count(*) FROM bot_turns q WHERE q.bot_id = th.bot_id AND q.lane_id = th.id AND q.status = 'queued') AS queued_turns,
       (SELECT count(*) FROM bot_turns r WHERE r.bot_id = th.bot_id AND r.thread_id = th.id AND r.lane_id <> th.id
          AND r.kind <> 'reflect' AND r.status IN ('starting', 'running')) AS running_routines,
       g.id AS goal_id,
       g.title AS goal_title,
       g.status AS goal_status,
       g.round_count AS goal_round,
       g.max_rounds AS goal_max_rounds,
       g.blocked_reason AS goal_blocked_reason,
       th.is_background
FROM bot_threads th
LEFT JOIN bot_turns a ON a.bot_id = th.bot_id AND a.lane_id = th.id AND a.status IN ('starting', 'running')
LEFT JOIN LATERAL (
    SELECT x.id, x.title, x.status, x.round_count, x.max_rounds, x.blocked_reason FROM bot_goals x
    WHERE x.thread_id = th.id
    ORDER BY CASE x.status WHEN 'active' THEN 0 WHEN 'auditing' THEN 0 WHEN 'needs_input' THEN 1 WHEN 'queued' THEN 2 WHEN 'paused' THEN 3 ELSE 4 END,
             x.updated_at DESC
    LIMIT 1
) g ON true;

COMMENT ON COLUMN bot_status.active_turn_id IS 'One of its turns that run now: the main chat''s when it runs. Never a topic''s (comms_topic_status) nor a reflection (last_reflect_*)';
COMMENT ON COLUMN bot_status.queued_turns IS 'Turns that wait to start, over all its threads and routines, but for topics'' and a reflection';
COMMENT ON COLUMN bot_status.active_turns IS 'Turns starting or running now, over all its threads and routines, and a reflection, which takes one of its max_turns places too; not topics'', which take none';
COMMENT ON COLUMN bot_status.background_turns IS 'How many of its turns run now outside its main chat, a reflection included and topics'' not';
COMMENT ON COLUMN bot_status.last_reflect_turn_id IS 'Its newest reflection (bot_turns.id), whatever became of it; NULL before the first';
COMMENT ON COLUMN bot_status.last_reflect_status IS 'That turn''s status: queued, starting, running, succeeded, failed or canceled';
COMMENT ON COLUMN bot_status.last_reflect_summary IS 'What it says it changed, or why it failed';
COMMENT ON COLUMN bot_status.last_reflect_at IS 'When it ended, else when it started or was queued';
COMMENT ON COLUMN bot_thread_status.running_routines IS 'Routine turns starting or running that post to this thread; they never hold up its chat. A reflection, which posts nowhere, is not one';
