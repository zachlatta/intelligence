-- A bot's turns run one at a time per lane, not per bot. A lane is a thread's chat and goal turns, or
-- one routine's turns. Turns of different lanes run at once, each in a folder of its own on a host
-- that keeps them (hosts.bot_lanes), and what two of them did to one file is merged when they end;
-- what could not be merged is in bot_file_conflicts.
--
-- A server or host from before this keeps working, in either order: the trigger below gives its
-- inserts their lane, its own check still starts one turn per bot, and the workspace sync it queues
-- (always of the bot's main folder) is never attached to a turn that ran in a folder of its own.

ALTER TABLE hosts ADD COLUMN bot_lanes boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN hosts.bot_lanes IS 'Its host client, as it last reported, gives each bot thread and routine a folder of its own; false for an older one, which runs one turn per bot at a time';

ALTER TABLE bot_turns
    ADD COLUMN lane_id uuid,
    ADD COLUMN own_folder boolean NOT NULL DEFAULT false,
    ADD COLUMN lane_collect_command_id uuid,
    ADD COLUMN written_files jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(written_files) = 'object');

ALTER TABLE bots ADD COLUMN max_turns integer CHECK (max_turns BETWEEN 1 AND 20);
COMMENT ON COLUMN bots.max_turns IS 'How many of its turns run at once, one place always kept for chat; NULL for the default (1). 1 is one turn at a time in its main folder, as before lanes; a bot opts into more, and going back to 1 needs no deploy';

UPDATE bot_turns SET lane_id = CASE WHEN kind = 'routine' THEN coalesce(routine_id, thread_id) ELSE thread_id END;
ALTER TABLE bot_turns ALTER COLUMN lane_id SET NOT NULL;

CREATE FUNCTION bot_turns_lane() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- the lane is fixed when the turn is queued: deleting its routine (routine_id NULL) keeps it
    IF NEW.lane_id IS NULL THEN
        NEW.lane_id := CASE WHEN NEW.kind = 'routine' THEN coalesce(NEW.routine_id, NEW.thread_id) ELSE NEW.thread_id END;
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

CREATE TRIGGER bot_turns_lane BEFORE INSERT OR UPDATE ON bot_turns
    FOR EACH ROW EXECUTE FUNCTION bot_turns_lane();

DROP INDEX bot_turns_one_active;
CREATE UNIQUE INDEX bot_turns_one_active ON bot_turns (bot_id, lane_id) WHERE status IN ('starting', 'running');
CREATE UNIQUE INDEX bot_turns_one_in_main_folder ON bot_turns (bot_id)
    WHERE status IN ('starting', 'running') AND NOT own_folder AND runtime = 'paseo';
CREATE INDEX bot_turns_lane_started ON bot_turns (lane_id, started_at DESC);
CREATE INDEX bot_turns_lane_collect_command ON bot_turns (lane_collect_command_id) WHERE lane_collect_command_id IS NOT NULL;
CREATE INDEX bot_turns_uncollected ON bot_turns (bot_id, finished_at) WHERE own_folder AND collected_at IS NULL;

COMMENT ON TABLE bot_turns IS 'Each execution turn of a bot: queued when a message is posted, a goal''s round is due or a routine fires, then starting, running and succeeded, failed or canceled. One turn per lane (lane_id) starts or runs at a time; turns of different lanes run at once.';
COMMENT ON COLUMN bot_turns.lane_id IS 'What the turn is serialized with: its thread (thread_id) for a chat or goal turn, its routine (routine_id) for a routine''s';
COMMENT ON COLUMN bot_turns.own_folder IS 'It ran in its lane''s own folder on the host; false: in the bot''s main folder, or a container';
COMMENT ON COLUMN bot_turns.collect_command_id IS 'commands.id of the bot_workspace_collect that syncs what it changed in the bot''s main folder or its container back into bot_files; always NULL with own_folder';
COMMENT ON COLUMN bot_turns.lane_collect_command_id IS 'commands.id of the bot_workspace_collect that syncs what it changed in its lane''s own folder back into bot_files; NULL without own_folder';
COMMENT ON COLUMN bot_turns.written_files IS 'JSON {path: sha256} of what the turn itself last wrote with intelligence bot file (empty for a deletion): with base_files, the copy its next write there is merged against';

CREATE TABLE bot_file_conflicts (
    id           bigserial PRIMARY KEY,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id       uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    turn_id      uuid NOT NULL REFERENCES bot_turns(id) ON DELETE CASCADE,
    path         text NOT NULL CHECK (path <> ''),
    stored_path  text NOT NULL DEFAULT '',
    kind         text NOT NULL CHECK (kind IN ('both_edited', 'edited_after_delete', 'deleted_after_edit', 'broken_json')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    told_turn_id uuid REFERENCES bot_turns(id) ON DELETE SET NULL
);

CREATE INDEX bot_file_conflicts_bot ON bot_file_conflicts (bot_id, created_at DESC);
CREATE INDEX bot_file_conflicts_account ON bot_file_conflicts (account_id, created_at DESC);

COMMENT ON TABLE bot_file_conflicts IS 'Edits a bot''s turn made to one of its files that could not be merged with what another turn or the owner saved during the turn: the saved version stays at path, and the turn''s is kept as a bot file at stored_path (broken_json: the valid version stays, whichever it is).';
COMMENT ON COLUMN bot_file_conflicts.turn_id IS 'The turn whose edit was not merged';
COMMENT ON COLUMN bot_file_conflicts.stored_path IS 'Bot file holding the version that is not at path (conflicts/...); empty for a deletion, which has none';
COMMENT ON COLUMN bot_file_conflicts.kind IS 'both_edited (the same lines two ways), edited_after_delete (the turn edited a file deleted meanwhile; it stays deleted) deleted_after_edit (the turn deleted a file edited meanwhile; it stays) or broken_json (one of the two versions of a .json file was not valid JSON: the valid one stays, or takes its place, and stored_path has the other)';
COMMENT ON COLUMN bot_file_conflicts.told_turn_id IS 'The later turn whose prompt told the bot; NULL until one has';

ALTER TABLE bot_file_conflicts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_file_conflicts FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Each thread with its own live activity.
CREATE VIEW bot_thread_status WITH (security_invoker = true) AS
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
          AND r.status IN ('starting', 'running')) AS running_routines,
       g.id AS goal_id,
       g.title AS goal_title,
       g.status AS goal_status,
       g.round_count AS goal_round,
       g.max_rounds AS goal_max_rounds,
       g.blocked_reason AS goal_blocked_reason
FROM bot_threads th
LEFT JOIN bot_turns a ON a.bot_id = th.bot_id AND a.lane_id = th.id AND a.status IN ('starting', 'running')
LEFT JOIN LATERAL (
    SELECT x.id, x.title, x.status, x.round_count, x.max_rounds, x.blocked_reason FROM bot_goals x
    WHERE x.thread_id = th.id
    ORDER BY CASE x.status WHEN 'active' THEN 0 WHEN 'auditing' THEN 0 WHEN 'needs_input' THEN 1 WHEN 'queued' THEN 2 WHEN 'paused' THEN 3 ELSE 4 END,
             x.updated_at DESC
    LIMIT 1
) g ON true;

COMMENT ON VIEW bot_thread_status IS 'Each bot thread with its own live activity: its chat or goal turn starting or running (active_turn_*), how many wait behind it, the routines running that post to it, and its goal (the running one, else the newest open or finished)';
COMMENT ON COLUMN bot_thread_status.running_routines IS 'Routine turns starting or running that post to this thread; they never hold up its chat';
COMMENT ON COLUMN bot_thread_status.goal_id IS 'The thread''s goal: active or auditing first, then needs_input, queued, paused, and the last finished';

-- bot_status: which of several active turns active_turn_* names, and how many there are.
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
       (SELECT max(th.last_message_at) FROM bot_threads th WHERE th.bot_id = b.id) AS last_message_at,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status = 'queued') AS queued_turns,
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
       (SELECT count(*) FROM bot_messages x
        WHERE x.bot_id = b.id AND x.role = 'bot'
          AND x.id > coalesce((SELECT rd.last_read_message_id FROM bot_reads rd
                               WHERE rd.account_id = b.account_id AND rd.bot_id = b.id), 0)) AS unread_count,
       g.id AS active_goal_id,
       g.title AS active_goal_title,
       g.status AS active_goal_status,
       g.round_count AS active_goal_round,
       g.max_rounds AS active_goal_max_rounds,
       (SELECT count(*) FROM bot_goals og
        WHERE og.bot_id = b.id AND og.status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')) AS open_goals,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')) AS active_turns,
       g.thread_id AS active_goal_thread_id,
       b.max_turns
FROM bots b
LEFT JOIN LATERAL (
    SELECT t.id, t.status, t.host, t.agent_id FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
    WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')
    ORDER BY (th.is_default AND t.lane_id = th.id) DESC, t.kind = 'message' DESC, t.created_at, t.id
    LIMIT 1
) a ON true
LEFT JOIN LATERAL (
    SELECT x.role,
           (SELECT left(l.t, 1000)
            FROM regexp_split_to_table(x.body, E'\n') WITH ORDINALITY AS r(line, n),
                 LATERAL (SELECT btrim(r.line, E' \t\r') AS t, r.n) l
            WHERE l.t <> ''
              AND l.t !~ '^(```|~~~)'
              AND l.t !~ '^([-*_][ \t]*){3,}$'
              AND l.t !~ '^(([#>]+|[-*+]|[0-9]+[.)])[ \t]*)+$'
              AND NOT (l.t ~ '\|' AND l.t ~ '^[-|: \t]+$')
            ORDER BY l.n LIMIT 1) AS preview
    FROM bot_messages x
    WHERE x.bot_id = b.id ORDER BY x.id DESC LIMIT 1
) m ON true
LEFT JOIN model_groups fg ON fg.id = b.model_group_id
LEFT JOIN model_groups bg ON bg.id = b.bg_model_group_id
LEFT JOIN LATERAL (
    SELECT bg.id, bg.title, bg.status, bg.round_count, bg.max_rounds, bg.thread_id
    FROM bot_goals bg
    WHERE bg.bot_id = b.id AND bg.status IN ('active', 'auditing', 'needs_input')
    ORDER BY CASE WHEN bg.status IN ('active', 'auditing') THEN 0 ELSE 1 END, bg.updated_at DESC
    LIMIT 1
) g ON true;

COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, living pages, threads, queued turns, routines and open goals, its newest message (when, its role and its first line with text) and finished turn, how many of its turns run now (active_turns) and one of them (active_turn_id, _status, _host, _agent_id: the main chat''s when it runs; bot_thread_status has each thread''s), its active/auditing/needs_input goal summary, the names and tokens of its model groups (model_group, bg_model_group; NULL for a fixed model), and unread_count: its replies (bot_messages with role bot) past the account''s read cursor (bot_reads)';
COMMENT ON COLUMN bot_status.active_turns IS 'Turns starting or running now, over all its threads and routines';
COMMENT ON COLUMN bot_status.active_goal_thread_id IS 'Thread active_goal_id works in';
COMMENT ON COLUMN bot_status.max_turns IS 'How many of its turns run at once (bots.max_turns); NULL for the default (1)';
