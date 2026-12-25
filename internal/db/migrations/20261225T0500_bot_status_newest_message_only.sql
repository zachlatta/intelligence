-- bot_status reads each bot's newest message, and who wrote it, by its id. Before, the planner joined every
-- message to its bot: it read them all, with who wrote each and its first line, and then kept one for each
-- bot, which took as long for one bot as for all of them, and longer with each message.
--
-- Its unread count went through every reply of each bot too: bot_unread_messages looked at the read cursor only
-- after it had read them. It now looks them up from the cursor on.
--
-- Each LIMIT 1 below is of a lookup that gives one row, so it drops none. It is there for the planner, which
-- does not join what has one to anything, but runs it once for each bot. The newest message of a bot without
-- owner_main is the newest of its threads' newest ones, so that neither a long thread nor a busy topic of
-- Channels (which is no chat of its) is read through. The columns, their values and row-level security are as
-- they were.

CREATE OR REPLACE VIEW bot_unread_messages WITH (security_invoker = true) AS
SELECT x.id AS message_id,
       x.account_id,
       x.bot_id,
       x.thread_id,
       x.created_at
FROM bots b
CROSS JOIN LATERAL (
    SELECT coalesce((SELECT rd.last_read_message_id FROM bot_reads rd
                     WHERE rd.account_id = b.account_id AND rd.bot_id = b.id), 0) AS read_to
    LIMIT 1
) r
JOIN bot_messages x ON x.bot_id = b.id AND x.id > r.read_to
JOIN bot_threads h ON h.id = x.thread_id
WHERE x.role = 'bot'
  AND NOT h.is_background
  AND (h.is_default OR NOT b.owner_main)
  AND (x.turn_id IS NULL
         OR EXISTS (SELECT 1 FROM bot_turns t
                    WHERE t.id = x.turn_id
                      AND (t.kind = 'routine'
                           OR t.main_seen_id IS NOT NULL
                           OR t.asked_owner
                           OR t.notify_count > 0
                           OR EXISTS (SELECT 1 FROM bot_messages u
                                      WHERE u.turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner')
                           OR EXISTS (SELECT 1 FROM bot_messages u
                                      WHERE u.id = t.trigger_message_id AND u.role = 'user' AND u.origin_class = 'owner')
                           OR EXISTS (SELECT 1 FROM bot_turns r
                                      JOIN bot_messages u ON u.turn_id = r.id
                                      WHERE r.retry_of_turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner'))));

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
