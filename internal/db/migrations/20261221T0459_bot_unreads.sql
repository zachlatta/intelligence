-- Per-bot unread counts: bot_reads keeps how far the account's owner has read each bot's messages
-- (POST /api/bots/{id}/read, which a bot's page calls as it is opened and as new messages arrive
-- while it is in view), and bot_status gains unread_count: the bot's replies (role bot, from chats
-- and routines) newer than that. The roster and the Bots menu item show them.

CREATE TABLE bot_reads (
    account_id           bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id               uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    last_read_message_id bigint NOT NULL DEFAULT 0,
    updated_at           timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, bot_id)
);

COMMENT ON TABLE bot_reads IS 'How far the account has read each bot''s messages: its read cursor, moved by POST /api/bots/{id}/read';
COMMENT ON COLUMN bot_reads.account_id IS 'The account that read';
COMMENT ON COLUMN bot_reads.bot_id IS 'The bot whose messages were read';
COMMENT ON COLUMN bot_reads.last_read_message_id IS 'bot_messages.id of the newest message read (0: none); it only moves forward';
COMMENT ON COLUMN bot_reads.updated_at IS 'When it was last marked read';

ALTER TABLE bot_reads ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_reads FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- unread_count counts a bot's replies past its read cursor.
CREATE INDEX bot_messages_bot_replies ON bot_messages (bot_id, id) WHERE role = 'bot';

DROP VIEW bot_status;
CREATE VIEW bot_status WITH (security_invoker = true) AS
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
                               WHERE rd.account_id = b.account_id AND rd.bot_id = b.id), 0)) AS unread_count
FROM bots b
LEFT JOIN LATERAL (
    SELECT t.id, t.status, t.host, t.agent_id FROM bot_turns t
    WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')
    LIMIT 1
) a ON true
LEFT JOIN LATERAL (
    SELECT x.role, left(split_part(btrim(x.body), E'\n', 1), 200) AS preview FROM bot_messages x
    WHERE x.bot_id = b.id ORDER BY x.id DESC LIMIT 1
) m ON true
LEFT JOIN model_groups fg ON fg.id = b.model_group_id
LEFT JOIN model_groups bg ON bg.id = b.bg_model_group_id;
COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, living pages, threads, queued turns and routines, its newest message (when, its role and its first line) and finished turn, its active turn (active_turn_id, _status, _host, _agent_id), the names and tokens of its model groups (model_group, bg_model_group; NULL for a fixed model), and unread_count: its replies (bot_messages with role bot) past the account''s read cursor (bot_reads)';
COMMENT ON COLUMN bot_status.unread_count IS 'The bot''s messages (role bot: chat replies and routine alerts) newer than bot_reads.last_read_message_id (0 when never read)';
