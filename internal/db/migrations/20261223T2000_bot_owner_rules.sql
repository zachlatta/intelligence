-- Account-level owner standing rules shared across all bots of an account, with append-only
-- revision history and warm-session change tracking on bot_turns.

CREATE TABLE bot_owner_rules (
    account_id bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    content    text NOT NULL,
    sha256     text NOT NULL,
    revision   integer NOT NULL DEFAULT 1,
    updated_by text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE bot_owner_rules IS 'Account-level owner standing rules injected into every bot of the account (UTF-8, up to 16 KiB; clipped at 4,000 chars in prompts)';
COMMENT ON COLUMN bot_owner_rules.account_id IS 'The account these standing rules belong to';
COMMENT ON COLUMN bot_owner_rules.content IS 'Standing rules text injected into every bot turn; empty omits the section';
COMMENT ON COLUMN bot_owner_rules.sha256 IS 'Hex SHA-256 of content; a write names the one it read (expectSha256)';
COMMENT ON COLUMN bot_owner_rules.revision IS 'Monotonically increasing revision number for this account''s standing rules';
COMMENT ON COLUMN bot_owner_rules.updated_by IS 'Actor who last updated the standing rules';
COMMENT ON COLUMN bot_owner_rules.updated_at IS 'When the standing rules were last updated';

ALTER TABLE bot_owner_rules ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_owner_rules FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE bot_owner_rule_revisions (
    id         bigserial PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    revision   integer NOT NULL,
    content    text NOT NULL,
    sha256     text NOT NULL,
    size_bytes integer NOT NULL,
    actor      text NOT NULL,
    at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (account_id, revision)
);

CREATE INDEX bot_owner_rule_revisions_account ON bot_owner_rule_revisions (account_id, revision DESC);

COMMENT ON TABLE bot_owner_rule_revisions IS 'Append-only revision history of account-level bot owner standing rules';
COMMENT ON COLUMN bot_owner_rule_revisions.id IS 'Unique revision row identifier';
COMMENT ON COLUMN bot_owner_rule_revisions.account_id IS 'The account whose standing rules changed';
COMMENT ON COLUMN bot_owner_rule_revisions.revision IS 'Revision number matching bot_owner_rules.revision at write time';
COMMENT ON COLUMN bot_owner_rule_revisions.content IS 'Full standing rules content at this revision';
COMMENT ON COLUMN bot_owner_rule_revisions.sha256 IS 'Hex SHA-256 of content at this revision';
COMMENT ON COLUMN bot_owner_rule_revisions.size_bytes IS 'UTF-8 byte length of content at this revision';
COMMENT ON COLUMN bot_owner_rule_revisions.actor IS 'Actor who wrote this revision';
COMMENT ON COLUMN bot_owner_rule_revisions.at IS 'When this revision was recorded';

ALTER TABLE bot_owner_rule_revisions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_owner_rule_revisions FOR SELECT
    USING (account_id = (SELECT current_account_id()));

ALTER TABLE bot_turns
    ADD COLUMN owner_rules_hash text NOT NULL DEFAULT '';

COMMENT ON COLUMN bot_turns.owner_rules_hash IS 'SHA-256 of bot_owner_rules.content when this turn started (empty when no standing rules were set); used to notify warm sessions when owner standing rules change';

ALTER TABLE bots
    ADD COLUMN legacy_prompt boolean NOT NULL DEFAULT false;

-- Every bot there now keeps the prompt it has: its owner moves it to the new one when they choose.
-- Bots made from here on start with the new one. updated_at stays, so open proposals stay valid.
UPDATE bots SET legacy_prompt = true;

COMMENT ON COLUMN bots.legacy_prompt IS 'When true, BuildPrompt uses the legacy prompt layout (pre-two-tier rules, bare skill paths) and omits account-level owner standing rules. True for every bot made before this column, false for a new one';

ALTER TABLE hosts
    ADD COLUMN bot_keep_files boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN hosts.bot_keep_files IS 'Its host client, as it last reported, syncs companion skill files and keeps on disk those a turn could not send (keepFiles); false for an older one, which neither syncs nor removes them';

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
       (SELECT max(th.last_message_at) FROM bot_threads th WHERE th.bot_id = b.id AND (th.is_default OR NOT b.owner_main)) AS last_message_at,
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
       b.bg_prefer_model,
       b.owner_main,
       (SELECT th.id FROM bot_threads th WHERE th.bot_id = b.id AND th.is_background) AS background_thread_id,
       (SELECT count(*) FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND NOT (th.is_default AND t.lane_id = th.id)) AS background_turns,
       (SELECT count(*) FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status = 'queued' AND th.is_default AND t.lane_id = th.id) AS main_queued_turns,
       (SELECT t.status FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND th.is_default AND t.lane_id = th.id LIMIT 1) AS main_turn_status,
       b.legacy_prompt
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
    FROM (SELECT * FROM bot_messages n WHERE n.id = CASE
              WHEN b.owner_main THEN (SELECT max(o.id) FROM bot_messages o WHERE o.thread_id = (SELECT th.id FROM bot_threads th WHERE th.bot_id = b.id AND th.is_default))
              ELSE (SELECT max(o.id) FROM bot_messages o WHERE o.bot_id = b.id) END) x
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
