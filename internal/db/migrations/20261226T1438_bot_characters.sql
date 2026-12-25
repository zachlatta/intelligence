-- A bot's character: one of 14 shapes in one of 11 colours (internal/bot/look.go), which the Bots app and the
-- Android app draw with eyes. Empty is what no one chose: it comes from the bot's slug, and the primary bot's is
-- a white orb. The emoji stays, for what draws no character.
--
-- bot_status gets both columns at its end, and a proposal's card says in plain words what changing them does;
-- the rest of the view and of the two functions is as it was.

ALTER TABLE bots
    ADD COLUMN avatar_shape text NOT NULL DEFAULT ''
        CHECK (avatar_shape IN ('', 'orb', 'cloud', 'squircle', 'spark', 'clover', 'heart', 'flower', 'drop', 'pill', 'tri', 'house', 'burst', 'hex', 'flake')),
    ADD COLUMN avatar_color text NOT NULL DEFAULT ''
        CHECK (avatar_color IN ('', 'white', 'earth', 'coral', 'orange', 'amber', 'emerald', 'teal', 'blue', 'violet', 'pink', 'slate'));

COMMENT ON COLUMN bots.avatar_shape IS 'Shape of the bot''s character (orb, cloud, squircle, ...), as chosen; empty for the one picked from its slug, or the primary bot''s orb';
COMMENT ON COLUMN bots.avatar_color IS 'Colour of the bot''s character (white, earth, coral, ...), as chosen; empty for the one picked from its slug, or the primary bot''s white';

CREATE OR REPLACE FUNCTION bot_setting_value_text(key text, val jsonb)
RETURNS text LANGUAGE sql IMMUTABLE AS $$
SELECT CASE
    WHEN val IS NULL OR val = 'null'::jsonb THEN
        CASE
            WHEN key LIKE 'file:%' THEN '(not present)'
            WHEN key IN ('quietHours', 'modelGroup', 'bgModelGroup', 'host', 'repo', 'repoUrl', 'emoji') THEN '(none)'
            ELSE '(empty)'
        END
    WHEN key = 'quietHours' AND jsonb_typeof(val) = 'object' THEN
        CASE
            WHEN coalesce(val->>'start', '') = '' AND coalesce(val->>'end', '') = '' THEN '(none)'
            WHEN coalesce(val->>'tz', '') <> '' THEN (val->>'start') || '–' || (val->>'end') || ' (' || (val->>'tz') || ')'
            ELSE (val->>'start') || '–' || (val->>'end')
        END
    WHEN key = 'maxTurns' AND jsonb_typeof(val) = 'number' THEN
        CASE WHEN (val::text)::int <= 1 THEN '1 (default)' ELSE val::text END
    WHEN jsonb_typeof(val) = 'string' THEN
        CASE
            WHEN (val #>> '{}') = '' THEN
                CASE
                    WHEN key IN ('thinking', 'bgThinking') THEN '(default)'
                    WHEN key = 'bgModelGroup' THEN '(same as chat)'
                    WHEN key IN ('avatarShape', 'avatarColor') THEN '(from its slug)'
                    ELSE '(none)'
                END
            ELSE val #>> '{}'
        END
    ELSE val::text
END
$$;

CREATE OR REPLACE FUNCTION bot_setting_effect(key text, old_val jsonb, new_val jsonb)
RETURNS TABLE (label text, effect text, old_text text, new_text text, owner_only boolean)
LANGUAGE sql IMMUTABLE AS $$
SELECT
    CASE
        WHEN key = 'legacyPrompt' THEN 'Legacy prompt'
        WHEN key = 'ownerMain' THEN 'Main chat'
        WHEN key = 'maxTurns' THEN 'Turns at once'
        WHEN key = 'primary' THEN 'Primary bot'
        WHEN key = 'status' THEN 'Status'
        WHEN key = 'modelGroup' THEN 'Model group'
        WHEN key = 'preferModel' THEN 'Prefer fixed model'
        WHEN key = 'provider' THEN 'Provider'
        WHEN key = 'model' THEN 'Model'
        WHEN key = 'thinking' THEN 'Thinking'
        WHEN key = 'bgModelGroup' THEN 'Background model group'
        WHEN key = 'bgPreferModel' THEN 'Background prefer fixed model'
        WHEN key = 'bgProvider' THEN 'Background provider'
        WHEN key = 'bgModel' THEN 'Background model'
        WHEN key = 'bgThinking' THEN 'Background thinking'
        WHEN key = 'runtime' THEN 'Runtime'
        WHEN key = 'host' THEN 'Host'
        WHEN key = 'repo' THEN 'Repository'
        WHEN key = 'repoUrl' THEN 'Repository URL'
        WHEN key = 'notifyPolicy' THEN 'Notifications'
        WHEN key = 'quietHours' THEN 'Quiet hours'
        WHEN key = 'allowEmergencyNotices' THEN 'Emergency notices'
        WHEN key = 'name' THEN 'Bot name'
        WHEN key = 'emoji' THEN 'Emoji'
        WHEN key = 'avatarShape' THEN 'Shape'
        WHEN key = 'avatarColor' THEN 'Colour'
        WHEN key = 'role' THEN 'Role'
        WHEN key = 'slug' THEN 'Bot slug'
        WHEN key = 'template' THEN 'Template'
        WHEN key LIKE 'file:%' THEN 'File "' || substr(key, 6) || '"'
        ELSE key
    END AS label,
    CASE
        WHEN key = 'legacyPrompt' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Keeps the older prompt format and leaves out your standing rules.'
                 ELSE 'Uses the new instructions about skills, and your standing rules.' END
        WHEN key = 'ownerMain' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Keeps the main chat to just you and the bot; background work stays in its own thread.'
                 ELSE 'Shows all messages, goals, and routines in the main chat again.' END
        WHEN key = 'maxTurns' THEN
            CASE WHEN jsonb_typeof(new_val) = 'number' AND (new_val::text)::int > 1
                 THEN 'Lets the bot run up to ' || new_val::text || ' turns at once so it can chat while background work runs.'
                 ELSE 'Runs one turn at a time (the default).' END
        WHEN key = 'primary' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Makes this your primary bot, which advises on requests and can delegate to other bots.'
                 ELSE 'Stops this bot from being your primary bot.' END
        WHEN key = 'status' THEN
            CASE coalesce(new_val #>> '{}', '')
                 WHEN 'paused' THEN 'Pauses the bot so it stops taking turns and running routines.'
                 WHEN 'active' THEN 'Resumes the bot so it takes turns and runs routines again.'
                 WHEN 'archived' THEN 'Archives the bot so it no longer runs.'
                 ELSE '' END
        WHEN key = 'modelGroup' THEN
            CASE WHEN coalesce(new_val #>> '{}', '') <> ''
                 THEN 'Picks the best available model from this group for new chat sessions.'
                 ELSE 'Stops using a model group for chat sessions.' END
        WHEN key = 'preferModel' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Runs the fixed model first and uses the model group only as backup.'
                 ELSE 'Picks from the model group first and uses the fixed model only as fallback.' END
        WHEN key = 'provider' THEN 'Changes which AI provider runs this bot''s chat turns.'
        WHEN key = 'model' THEN 'Changes which AI model runs this bot''s chat turns.'
        WHEN key = 'thinking' THEN 'Changes how much thinking effort the model uses for chat turns.'
        WHEN key = 'bgModelGroup' THEN
            CASE WHEN coalesce(new_val #>> '{}', '') <> ''
                 THEN 'Picks the best available model from this group for routines and background work.'
                 ELSE 'Has background work follow the chat model settings.' END
        WHEN key = 'bgPreferModel' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Runs the fixed background model first and uses the background group only as backup.'
                 ELSE 'Picks from the background model group first.' END
        WHEN key = 'bgProvider' THEN 'Changes which AI provider runs this bot''s routines and background turns.'
        WHEN key = 'bgModel' THEN 'Changes which AI model runs this bot''s routines and background turns.'
        WHEN key = 'bgThinking' THEN 'Changes how much thinking effort the model uses for background turns.'
        WHEN key = 'runtime' THEN
            CASE coalesce(new_val #>> '{}', '')
                 WHEN 'container' THEN 'Runs the bot''s turns inside an isolated container instead of directly on the host.'
                 WHEN 'paseo' THEN 'Runs the bot''s turns directly on the host''s Paseo daemon.'
                 ELSE '' END
        WHEN key = 'host' THEN 'Changes which computer runs this bot''s turns.'
        WHEN key = 'repo' THEN 'Changes the checkout directory this bot works in.'
        WHEN key = 'repoUrl' THEN 'Changes the Git repository this bot clones in container turns.'
        WHEN key = 'notifyPolicy' THEN
            CASE coalesce(new_val #>> '{}', '')
                 WHEN 'all' THEN 'Sends notifications for all bot messages.'
                 WHEN 'important' THEN 'Sends notifications only for important messages and asks.'
                 WHEN 'urgent_only' THEN 'Sends notifications only for urgent messages.'
                 WHEN 'none' THEN 'Turns off notifications from this bot.'
                 ELSE '' END
        WHEN key = 'quietHours' THEN
            CASE WHEN new_val IS NULL OR new_val = 'null'::jsonb OR new_val = '{}'::jsonb
                 THEN 'Removes quiet hours so notifications are no longer held overnight.'
                 ELSE 'Holds non-urgent notifications during quiet hours.' END
        WHEN key = 'allowEmergencyNotices' THEN
            CASE WHEN new_val = 'true'::jsonb
                 THEN 'Lets the bot send emergency notices, which sound an alarm on your phone day and night, even in quiet hours.'
                 ELSE 'Stops the bot from sending emergency notices, which sound an alarm on your phone day and night.' END
        WHEN key = 'name' THEN 'Renames how this bot appears across Intelligence.'
        WHEN key = 'emoji' THEN 'Changes this bot''s emoji.'
        WHEN key = 'avatarShape' THEN 'Changes the shape of this bot''s character.'
        WHEN key = 'avatarColor' THEN 'Changes the colour of this bot''s character.'
        WHEN key = 'role' THEN 'Changes the role description that tells the bot and you what it is responsible for.'
        WHEN key LIKE 'file:%' THEN
            CASE
                WHEN old_val IS NULL OR old_val = 'null'::jsonb THEN 'Adds a file to the bot''s own workspace.'
                WHEN new_val IS NULL OR new_val = 'null'::jsonb THEN 'Deletes a file from the bot''s own workspace.'
                ELSE 'Changes a file in the bot''s own workspace.'
            END
        ELSE ''
    END AS effect,
    bot_setting_value_text(key, old_val) AS old_text,
    bot_setting_value_text(key, new_val) AS new_text,
    -- What no agent approval token may approve (approveBotProposalWithAgentTokenTx): either way for the
    -- prompt with your standing rules; for emergency notices, only allowing them. A token may take them away.
    (key = 'legacyPrompt' OR (key = 'allowEmergencyNotices' AND coalesce(new_val = 'true'::jsonb, false))) AS owner_only
$$;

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
       rf.at AS last_reflect_at,
       b.avatar_shape,
       b.avatar_color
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
    FROM (SELECT n.id, n.role, n.body FROM bot_messages n WHERE n.id = CASE
              WHEN b.owner_main THEN (SELECT max(o.id) FROM bot_messages o WHERE o.thread_id = (SELECT th.id FROM bot_threads th WHERE th.bot_id = b.id AND th.is_default))
              ELSE (SELECT max(l.id) FROM bot_threads h
                    CROSS JOIN LATERAL (SELECT o.id FROM bot_messages o WHERE o.thread_id = h.id ORDER BY o.id DESC LIMIT 1) l
                    WHERE h.bot_id = b.id AND h.topic_id IS NULL) END
          LIMIT 1) x
    CROSS JOIN LATERAL (SELECT f.from_owner, f.sender FROM bot_message_senders f WHERE f.message_id = x.id LIMIT 1) s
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
