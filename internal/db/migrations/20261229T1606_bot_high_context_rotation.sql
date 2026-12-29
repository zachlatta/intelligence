-- A bot's warm session that has grown large and stays so: every turn reads its whole context again. Each
-- host reports how full its agents' contexts are, a bot's turn keeps what its agent had, and the next turn
-- starts a new session once the old one was left alone, or has been that large for hours (internal/bot, rotate.go).

ALTER TABLE agents
    ADD COLUMN context_tokens bigint,
    ADD COLUMN context_window bigint;

COMMENT ON COLUMN agents.context_tokens IS
    'Tokens in the agent''s context, as its provider last told its Paseo daemon; NULL when it has not, or the daemon has closed the agent';
COMMENT ON COLUMN agents.context_window IS
    'The most tokens its model''s context takes, as its provider last said; NULL when it has not';

-- Its columns are those of agents, the new ones last: a server from before this reads it as it did.
CREATE OR REPLACE VIEW recorded_agents WITH (security_invoker = true) AS
SELECT a.host, a.id, a.workspace_id, a.parent_id, a.title, a.provider, a.model, a.thinking, a.status, a.cwd,
       a.requires_attention, a.attention_reason, a.created_at, a.updated_at, a.last_user_message_at, a.context_tokens, a.context_window
FROM agents a
UNION ALL
SELECT h.host, h.agent_id, h.agent_workspace_id, r.parent_id, r.title, r.provider, r.model, r.thinking, r.status, r.cwd,
       r.requires_attention, r.attention_reason, r.created_at, r.updated_at, r.last_user_message_at, r.context_tokens, r.context_window
FROM workflow_run_agents h
CROSS JOIN LATERAL jsonb_populate_record(NULL::agents,
    h.agent || '{"status":"closed","requires_attention":false,"attention_reason":""}'::jsonb) r
WHERE NOT EXISTS (
    SELECT 1 FROM workflow_run_agents newer
    WHERE newer.host = h.host
      AND newer.agent_id = h.agent_id
      AND (newer.captured_at > h.captured_at
           OR (newer.captured_at = h.captured_at AND newer.run_id < h.run_id))
)
AND NOT EXISTS (SELECT 1 FROM agents a WHERE a.host = h.host AND a.id = h.agent_id)
UNION ALL
SELECT k.host, k.agent_id, k.workspace_id, r.parent_id, r.title, r.provider, r.model, r.thinking, r.status, r.cwd,
       r.requires_attention, r.attention_reason, r.created_at, r.updated_at, r.last_user_message_at, r.context_tokens, r.context_window
FROM bot_turn_agents k
CROSS JOIN LATERAL jsonb_populate_record(NULL::agents,
    k.agent || '{"status":"closed","requires_attention":false,"attention_reason":""}'::jsonb) r
WHERE NOT EXISTS (SELECT 1 FROM agents a WHERE a.host = k.host AND a.id = k.agent_id)
  AND NOT EXISTS (SELECT 1 FROM workflow_run_agents h WHERE h.host = k.host AND h.agent_id = k.agent_id);

ALTER TABLE bot_turns
    ADD COLUMN context_tokens bigint,
    ADD COLUMN context_window bigint,
    ADD COLUMN context_low_at timestamptz,
    ADD COLUMN replaced_agent_id text NOT NULL DEFAULT '',
    ADD COLUMN replaced_agent_host text NOT NULL DEFAULT '',
    ADD COLUMN replaced_archive_command_id uuid,
    ADD COLUMN replaced_agent_archived_at timestamptz;

CREATE INDEX bot_turns_replaced_agent ON bot_turns (replaced_agent_host, replaced_agent_id, started_at DESC)
    WHERE replaced_agent_id <> '' AND replaced_agent_archived_at IS NULL AND status = 'succeeded';

COMMENT ON COLUMN bot_turns.context_tokens IS
    'Tokens in its agent''s context at the turn''s end (while it runs: now), from agents.context_tokens; NULL when its host or provider does not say, and on older rows';
COMMENT ON COLUMN bot_turns.context_window IS
    'The most tokens its model''s context takes; NULL when its host or provider does not say';
COMMENT ON COLUMN bot_turns.context_low_at IS
    'When its agent''s context was last seen to change and not be large in the turn (under 200,000 tokens, or three quarters of a smaller window), as before it grew or after a compaction; NULL when it was not: how long a session has been large counts from such a turn''s end at the earliest';
COMMENT ON COLUMN bot_turns.replaced_agent_id IS
    'The warm agent this turn did not go on with because of its large context (session_break_reason high_context_idle or high_context_sustained), its transcript having been handed over: it is archived once this turn has succeeded on an agent of its own, and kept, as its lane goes on with it, when this turn fails or is canceled; empty otherwise';
COMMENT ON COLUMN bot_turns.replaced_agent_host IS
    'The host of replaced_agent_id; empty without one';
COMMENT ON COLUMN bot_turns.replaced_archive_command_id IS
    'The last archive_agent command (onlyIfIdle) sent for replaced_agent_id; NULL before one. Another is sent five minutes or more after one that failed, expired or found the agent or a sub-agent at work (commands.result agentBusy)';
COMMENT ON COLUMN bot_turns.replaced_agent_archived_at IS
    'When replaced_agent_id was known to be archived, or gone from its host; NULL until then, and for one that is kept: this turn did not succeed, or a later turn went on with it';

COMMENT ON COLUMN bot_turns.session_break_reason IS
    'Why this turn started a new session instead of continuing its lane''s warm agent (the server''s: no_prior_session, prev_turn_failed, isolated_session, provider_error_retry, container_runtime, rules_untracked, rules_changed, host_moved, model_changed, agent_closed, high_context_idle (its context was large and it had been idle for 30 minutes), high_context_sustained (its context had been large for 3 hours), new_session; the host''s: agent_missing, agent_errored, agent_closed, cwd_changed, provider_changed, model_changed, env_untracked, env_changed, refresh_failed, note_turn_failed, send_refused); empty when reused_agent is true or on older rows';
