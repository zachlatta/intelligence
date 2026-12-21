-- bot_status.last_message_preview is the newest message's first line with something to read: blank
-- lines, code fence lines (``` or ~~~), thematic breaks (---, ***, ___), table delimiter rows and
-- bare pipes (|---|:--:|, |) and lines of nothing but block markers (#, >, -, *, +, 1., 2), > -) are
-- skipped, so a reply that opens with a fence previews its first line of code, not a bare fence. It
-- is up to 1,000 characters of that line, Markdown as written (the /bots roster shows it as plain
-- text and clamps it), so an inline link or code span is not cut short before the roster reads it.
-- NULL when no line has text. Its columns are unchanged.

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
LEFT JOIN model_groups bg ON bg.id = b.bg_model_group_id;
COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, living pages, threads, queued turns and routines, its newest message (when, its role and its first line with text) and finished turn, its active turn (active_turn_id, _status, _host, _agent_id), the names and tokens of its model groups (model_group, bg_model_group; NULL for a fixed model), and unread_count: its replies (bot_messages with role bot) past the account''s read cursor (bot_reads)';
COMMENT ON COLUMN bot_status.last_message_preview IS 'The newest message''s first line with text (blank lines, code fence lines, thematic breaks, table delimiter rows and lines of only block markers skipped), Markdown as written, up to 1,000 characters; NULL when it has none';
