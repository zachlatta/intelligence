-- Bots (phase 3 of 4): the bot pages. A bot gets an emoji (its avatar on /bots and its chat), and
-- bot_status gains what the roster shows for each bot without another read: its emoji, how many
-- living pages (pages/*.md) it keeps, and its newest message's role and opening line.

ALTER TABLE bots ADD COLUMN emoji text NOT NULL DEFAULT ''
    CHECK (char_length(emoji) <= 16 AND emoji !~ '[[:cntrl:]]');
COMMENT ON COLUMN bots.emoji IS 'Its avatar: an emoji (or a few characters) shown beside its name; empty for none';

-- a bot's newest message, for the roster
CREATE INDEX bot_messages_bot ON bot_messages (bot_id, id DESC);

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
       b.pdw_capabilities,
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
       a.agent_id AS active_turn_agent_id
FROM bots b
LEFT JOIN LATERAL (
    SELECT t.id, t.status, t.host, t.agent_id FROM bot_turns t
    WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')
    LIMIT 1
) a ON true
LEFT JOIN LATERAL (
    SELECT x.role, left(split_part(btrim(x.body), E'\n', 1), 200) AS preview FROM bot_messages x
    WHERE x.bot_id = b.id ORDER BY x.id DESC LIMIT 1
) m ON true;
COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, living pages, threads, queued turns and routines, its newest message (when, its role and its first line) and finished turn, and its active turn (active_turn_id, _status, _host, _agent_id)';
