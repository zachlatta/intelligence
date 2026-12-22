-- What the Bots app needs to say who wrote a message, where the unread ones start, and what a goal
-- that waits for the owner asks, also while another goal of the bot runs.

ALTER TABLE bot_messages ADD COLUMN goal_id uuid REFERENCES bot_goals(id) ON DELETE SET NULL;
CREATE INDEX bot_messages_goal ON bot_messages (goal_id) WHERE goal_id IS NOT NULL;

COMMENT ON COLUMN bot_messages.goal_id IS 'The goal that asked and that this message of the owner''s answers; NULL for any other message. With turn_id NULL, the answer waits for the goal''s next round, as another goal of the bot runs';
COMMENT ON COLUMN bot_messages.author IS 'account:<username>, agent-token:<id>, turn:<id> or bot:<slug>:turn:<id> (another bot''s turn); bot_message_senders has its name';

CREATE VIEW bot_message_senders WITH (security_invoker = true) AS
SELECT m.id AS message_id,
       m.account_id,
       m.bot_id,
       m.thread_id,
       m.role = 'user' AND m.origin_class = 'owner' AS from_owner,
       CASE
           WHEN m.role = 'user' AND m.origin_class = 'owner' THEN ''
           WHEN m.role = 'system' THEN 'System'
           WHEN m.role = 'bot' THEN (SELECT o.name FROM bots o WHERE o.id = m.bot_id)
           ELSE coalesce(
               (SELECT s.name FROM bot_turns t JOIN bots s ON s.id = t.bot_id
                WHERE t.id = substring(m.author FROM '^(?:bot:[^:]*:)?turn:([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$')::uuid),
               (SELECT s.name FROM bots s
                WHERE s.account_id = m.account_id AND s.slug = substring(m.author FROM '^bot:([^:]+)')
                ORDER BY s.deleted_at DESC NULLS FIRST LIMIT 1),
               (SELECT coalesce(nullif(btrim(a.title), ''), s.name)
                FROM agent_approval_tokens k
                LEFT JOIN agents a ON a.host = k.requested_host AND a.id = k.requested_agent_id
                LEFT JOIN bots s ON s.id = k.bot_id
                WHERE k.id = substring(m.author FROM '^agent-token:([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$')::uuid),
               CASE m.origin_class WHEN 'external_untrusted' THEN 'An agent' WHEN 'bot' THEN 'Another bot' WHEN 'routine' THEN 'A routine' ELSE 'System' END)
       END AS sender
FROM bot_messages m;

COMMENT ON VIEW bot_message_senders IS 'Who wrote each of bot_messages: from_owner is true for the owner''s own words alone, and sender names anyone else (a bot by its name, an agent by its title), empty for the owner';

-- The rule of bot_status.unread_count, message by message.
CREATE VIEW bot_unread_messages WITH (security_invoker = true) AS
SELECT x.id AS message_id,
       x.account_id,
       x.bot_id,
       x.thread_id,
       x.created_at
FROM bots b
CROSS JOIN LATERAL (
    SELECT coalesce((SELECT rd.last_read_message_id FROM bot_reads rd
                     WHERE rd.account_id = b.account_id AND rd.bot_id = b.id), 0) AS read_to
) r
JOIN bot_messages x ON x.bot_id = b.id AND x.id > r.read_to
WHERE x.role = 'bot'
  AND (x.turn_id IS NULL
         OR EXISTS (SELECT 1 FROM bot_turns t
                    WHERE t.id = x.turn_id
                      AND (t.kind = 'routine'
                           OR t.asked_owner
                           OR t.notify_count > 0
                           OR EXISTS (SELECT 1 FROM bot_messages u
                                      WHERE u.turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner')
                           OR EXISTS (SELECT 1 FROM bot_messages u
                                      WHERE u.id = t.trigger_message_id AND u.role = 'user' AND u.origin_class = 'owner')
                           OR EXISTS (SELECT 1 FROM bot_turns r
                                      JOIN bot_messages u ON u.turn_id = r.id
                                      WHERE r.retry_of_turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner'))));

COMMENT ON VIEW bot_unread_messages IS 'The messages bot_status.unread_count counts: a bot''s replies past the account''s read cursor (bot_reads), from turns with an owner message, routines, explicit owner asks, or no turn. A thread''s first unread message is min(message_id) of its rows';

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
       w.blocked_reason AS waiting_goal_question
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

COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, living pages, threads, queued turns, routines and open goals, its newest message (when, its role, who wrote it and its first line with text) and finished turn, how many of its turns run now (active_turns) and one of them (active_turn_id, _status, _host, _agent_id: the main chat''s when it runs; bot_thread_status has each thread''s), its active/auditing/needs_input goal summary, how many goals wait for the owner (waiting_goals) and the one that asked last (waiting_goal_*, also while another goal runs), the names and tokens of its model groups (model_group, bg_model_group; NULL for a fixed model), and unread_count: its replies for the owner past the account''s read cursor (bot_unread_messages)';
COMMENT ON COLUMN bot_status.last_message_from_owner IS 'Whether the owner wrote the newest message';
COMMENT ON COLUMN bot_status.last_message_sender IS 'Who wrote the newest message (bot_message_senders.sender): empty for the owner';
COMMENT ON COLUMN bot_status.waiting_goals IS 'Goals that wait for the owner''s answer (status needs_input)';
COMMENT ON COLUMN bot_status.waiting_goal_question IS 'What the waiting goal that asked last needs from the owner (bot_goals.blocked_reason)';
