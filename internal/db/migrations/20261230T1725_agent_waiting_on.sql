-- A turn can be idle while the agent still has work. Old hosts omit the count.
ALTER TABLE agents ADD COLUMN waiting_on bigint;

COMMENT ON COLUMN agents.waiting_on IS
    'Active background work and awaited agents in the last Paseo report. Zero if omitted, NULL before the first report.';

-- Keep the same columns as agents, with the new column last.
CREATE OR REPLACE VIEW recorded_agents WITH (security_invoker = true) AS
SELECT a.host, a.id, a.workspace_id, a.parent_id, a.title, a.provider, a.model, a.thinking, a.status, a.cwd,
       a.requires_attention, a.attention_reason, a.created_at, a.updated_at, a.last_user_message_at, a.context_tokens, a.context_window, a.waiting_on
FROM agents a
UNION ALL
SELECT h.host, h.agent_id, h.agent_workspace_id, r.parent_id, r.title, r.provider, r.model, r.thinking, r.status, r.cwd,
       r.requires_attention, r.attention_reason, r.created_at, r.updated_at, r.last_user_message_at, r.context_tokens, r.context_window, r.waiting_on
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
       r.requires_attention, r.attention_reason, r.created_at, r.updated_at, r.last_user_message_at, r.context_tokens, r.context_window, r.waiting_on
FROM bot_turn_agents k
CROSS JOIN LATERAL jsonb_populate_record(NULL::agents,
    k.agent || '{"status":"closed","requires_attention":false,"attention_reason":""}'::jsonb) r
WHERE NOT EXISTS (SELECT 1 FROM agents a WHERE a.host = k.host AND a.id = k.agent_id)
  AND NOT EXISTS (SELECT 1 FROM workflow_run_agents h WHERE h.host = k.host AND h.agent_id = k.agent_id);
