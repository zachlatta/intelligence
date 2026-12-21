-- Bots on model groups: a bot's foreground and background models can each be one of the account's
-- model groups (model_groups, such as Frontier Models) instead of a fixed provider/model. Each turn
-- asks the group, when it starts on a host, for its best eligible provider, model and thinking
-- (the same suggestion engine as workflows and `intelligence workflow suggest`), recorded in
-- workflow_model_suggestions with requested_by 'bot:<bot id>'. A fixed provider/model given as
-- well is the fallback when nothing in the group is eligible; with a group, it may be left empty.

ALTER TABLE bots
    ADD COLUMN model_group_id uuid,
    ADD COLUMN bg_model_group_id uuid,
    ADD FOREIGN KEY (account_id, model_group_id) REFERENCES model_groups (account_id, id),
    ADD FOREIGN KEY (account_id, bg_model_group_id) REFERENCES model_groups (account_id, id),
    DROP CONSTRAINT bots_provider_check,
    DROP CONSTRAINT bots_model_check,
    DROP CONSTRAINT bots_bg_provider_check,
    DROP CONSTRAINT bots_bg_model_check,
    ADD CONSTRAINT bots_model_or_group CHECK (model_group_id IS NOT NULL OR (provider <> '' AND model <> '')),
    ADD CONSTRAINT bots_bg_model_or_group CHECK (bg_model_group_id IS NOT NULL OR (bg_provider <> '' AND bg_model <> ''));

CREATE INDEX bots_model_group ON bots (model_group_id) WHERE model_group_id IS NOT NULL;
CREATE INDEX bots_bg_model_group ON bots (bg_model_group_id) WHERE bg_model_group_id IS NOT NULL;

COMMENT ON COLUMN bots.provider IS 'Foreground model provider for chat turns (claude, codex, ...); with model_group_id, the fallback when the group has nothing eligible, or empty';
COMMENT ON COLUMN bots.model IS 'Foreground model for chat turns; with model_group_id, the fallback or empty';
COMMENT ON COLUMN bots.bg_provider IS 'Background model provider for routines and heartbeats; with bg_model_group_id, the fallback or empty';
COMMENT ON COLUMN bots.bg_model IS 'Background model for routines and heartbeats; with bg_model_group_id, the fallback or empty';
COMMENT ON COLUMN bots.model_group_id IS 'model_groups.id its foreground (chat) turns take their provider, model and thinking from, chosen when each turn starts; NULL for the fixed provider/model';
COMMENT ON COLUMN bots.bg_model_group_id IS 'model_groups.id its background (routine) turns take their provider, model and thinking from; NULL for the fixed bg_provider/bg_model';

ALTER TABLE bot_turns
    ADD COLUMN model_group_id uuid REFERENCES model_groups (id),
    ADD COLUMN model_suggestion_id uuid REFERENCES workflow_model_suggestions (id) ON DELETE SET NULL;

COMMENT ON COLUMN bot_turns.model_group_id IS 'The model group its provider/model/thinking were asked of when it started; NULL for a fixed model';
COMMENT ON COLUMN bot_turns.model_suggestion_id IS 'The workflow_model_suggestions row its model group answered with (its candidates and why); NULL for a fixed model';

COMMENT ON COLUMN workflow_model_suggestions.requested_by IS 'run, or for a suggestion outside a run: host:<name>, session, mcp:<token id> or bot:<bot id> (a bot turn''s start)';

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
       bg.token AS bg_model_group_token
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
COMMENT ON VIEW bot_status IS 'Each bot (deleted ones too: deleted_at) with its counts of files, living pages, threads, queued turns and routines, its newest message (when, its role and its first line) and finished turn, its active turn (active_turn_id, _status, _host, _agent_id), and the names and tokens of its model groups (model_group, bg_model_group; NULL for a fixed model)';
