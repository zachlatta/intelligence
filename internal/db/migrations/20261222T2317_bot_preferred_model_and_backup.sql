-- A bot's preferred model with a model group as its backup, and turns that keep their session's model.
--
-- 1. bots.prefer_model and bg_prefer_model turn the order round for a bot that has both a fixed
--    provider/model and a model group: the fixed one runs whenever it can, and the group is asked
--    only when it cannot. false, as every bot starts, asks the group first, as before.
-- 2. bots.model_changed_at and bg_model_changed_at say when someone last changed those settings: a
--    turn keeps the model of its session's last turn unless that began before then.
-- 3. bot_turns.backup_for marks a turn that ran on the backup, for its chat to say so.

ALTER TABLE bots
    ADD COLUMN prefer_model        boolean NOT NULL DEFAULT false,
    ADD COLUMN bg_prefer_model     boolean NOT NULL DEFAULT false,
    ADD COLUMN model_changed_at    timestamptz,
    ADD COLUMN bg_model_changed_at timestamptz,
    ADD CONSTRAINT bots_prefer_model CHECK (NOT prefer_model OR (model_group_id IS NOT NULL AND provider <> '' AND model <> '')),
    ADD CONSTRAINT bots_bg_prefer_model CHECK (NOT bg_prefer_model OR (bg_model_group_id IS NOT NULL AND bg_provider <> '' AND bg_model <> ''));

COMMENT ON COLUMN bots.provider IS 'Foreground model provider for chat turns (claude, codex, ...); with model_group_id, the fallback when the group has nothing eligible (the first choice with prefer_model), or empty';
COMMENT ON COLUMN bots.model IS 'Foreground model for chat turns; with model_group_id, the fallback (the first choice with prefer_model) or empty';
COMMENT ON COLUMN bots.bg_provider IS 'Background model provider for routines and heartbeats; with bg_model_group_id, the fallback (the first choice with bg_prefer_model) or empty';
COMMENT ON COLUMN bots.bg_model IS 'Background model for routines and heartbeats; with bg_model_group_id, the fallback (the first choice with bg_prefer_model) or empty';
COMMENT ON COLUMN bots.model_group_id IS 'model_groups.id its foreground (chat) turns take their provider, model and thinking from, chosen when a session starts and kept while it can run; NULL for the fixed provider/model';
COMMENT ON COLUMN bots.prefer_model IS 'With both provider/model and model_group_id: true runs provider/model whenever it can and the group only as its backup; false asks the group first, provider/model being the fallback';
COMMENT ON COLUMN bots.bg_prefer_model IS 'prefer_model for background (routine) turns: bg_provider/bg_model and bg_model_group_id';
COMMENT ON COLUMN bots.model_changed_at IS 'When someone last changed the foreground model settings (provider, model, thinking, model_group_id or prefer_model); a session whose last turn began before then chooses its model again; NULL for not since this was recorded';
COMMENT ON COLUMN bots.bg_model_changed_at IS 'model_changed_at for the background model settings';

ALTER TABLE bot_turns
    ADD COLUMN backup_for text NOT NULL DEFAULT '';

COMMENT ON COLUMN bot_turns.backup_for IS 'What this turn''s provider/model stood in for, when it ran on the bot''s backup: the preferred provider/model that could not run, or for a bot that asks its group first, the name of the group that had nothing eligible; empty otherwise';
COMMENT ON COLUMN bot_turns.model_group_id IS 'The model group asked for its provider/model/thinking when it started (also when that had nothing eligible and the fixed model ran), or that the model it kept from its session came from; NULL for a fixed model run without asking';
COMMENT ON COLUMN bot_turns.model_suggestion_id IS 'The workflow_model_suggestions row its model group answered with (its candidates and why); NULL for a fixed model, or one kept from its session''s last turn without asking the group again';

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
       (SELECT count(*) FROM bot_unread_messages x WHERE x.bot_id = b.id) AS unread_count,
       g.id AS active_goal_id,
       g.title AS active_goal_title,
       g.status AS active_goal_status,
       g.round_count AS active_goal_round,
       g.max_rounds AS active_goal_max_rounds,
       (SELECT count(*) FROM bot_goals og
        WHERE og.bot_id = b.id AND og.status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')) AS open_goals,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')) AS active_turns,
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
       b.bg_prefer_model
FROM bots b
LEFT JOIN LATERAL (
    SELECT t.id, t.status, t.host, t.agent_id FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
    WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')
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
    FROM (SELECT * FROM bot_messages n WHERE n.bot_id = b.id ORDER BY n.id DESC LIMIT 1) x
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
) w ON true;
