-- Notification urgency for channel routing on Android, and bot_status.unread_count excluding
-- the replies of turns that had no owner message and did not ask the owner anything.

ALTER TABLE notification_events
    ADD COLUMN urgency text NOT NULL DEFAULT 'normal'
    CHECK (urgency IN ('low', 'normal', 'urgent'));

COMMENT ON COLUMN notification_events.urgency IS 'Notice urgency: low, normal or urgent (urgent notices use a separate high-priority channel on Android)';

ALTER TABLE bot_turns
    ADD COLUMN asked_owner boolean NOT NULL DEFAULT false,
    ADD COLUMN start_alerted boolean NOT NULL DEFAULT false,
    ADD COLUMN urgent_notified boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN bot_turns.asked_owner IS 'Whether the turn explicitly asked or escalated to the owner (e.g. bot notify even when held back by notify_policy or quiet_hours, or a goal needing owner input/completion/pause)';
COMMENT ON COLUMN bot_turns.start_alerted IS 'Whether a start-failure notice (10-minute delayed-start alert or final start-failed alert) already notified the owner for this start attempt (cleared on RetryTurn; separate from notify_count)';
COMMENT ON COLUMN bot_turns.retry_alerted_at IS 'When the owner was alerted that this turn failed (a retry, or a turn that left the owner''s message unanswered), or when it was settled that no alert is due; NULL until then';
COMMENT ON COLUMN bot_turns.urgent_notified IS 'Whether this turn has already sent an urgent notice (at most one ordinary and one urgent notice per turn)';

-- unread_count asks this of every reply past the read cursor.
CREATE INDEX bot_messages_owner_turn ON bot_messages (turn_id) WHERE role = 'user' AND origin_class = 'owner';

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
                               WHERE rd.account_id = b.account_id AND rd.bot_id = b.id), 0)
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
                                            WHERE r.retry_of_turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner'))))) AS unread_count,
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

COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, living pages, threads, queued turns, routines and open goals, its newest message (when, its role and its first line with text) and finished turn, how many of its turns run now (active_turns) and one of them (active_turn_id, _status, _host, _agent_id: the main chat''s when it runs; bot_thread_status has each thread''s), its active/auditing/needs_input goal summary, the names and tokens of its model groups (model_group, bg_model_group; NULL for a fixed model), and unread_count: its replies for the owner past the account''s read cursor (bot_reads)';
COMMENT ON COLUMN bot_status.unread_count IS 'The bot''s messages (role bot) newer than bot_reads.last_read_message_id (0 when never read), counting turns with an owner message, posted routine replies, or an explicit owner ask (bot notify, even if held back, or a goal needing owner attention)';
