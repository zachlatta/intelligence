-- The transcript of an agent that ran a bot's turn stays readable once Paseo archives the agent, as a
-- workflow run's does. An archived agent leaves `agents`, and with it went what its page needs: its
-- title, model and workspace. Its last row is kept here as it leaves (internal/fleet, keepBotAgents), and
-- the recorded views show it, closed. One row for each such agent, about 1.3 KB.
--
-- The views keep their columns, names, types and order: a server from before this reads them as it did.
CREATE TABLE bot_turn_agents (
    host         text NOT NULL REFERENCES hosts (name) ON DELETE CASCADE,
    agent_id     text NOT NULL,
    workspace_id text NOT NULL,
    agent        jsonb NOT NULL,
    workspace    jsonb NOT NULL,
    captured_at  timestamptz NOT NULL,
    archived     boolean NOT NULL DEFAULT false,
    PRIMARY KEY (host, agent_id)
);
-- For one workspace's agents. A column, not workspace ->> 'id': under row-level security an account's role cannot
-- use an index on that (->> is not leakproof), and read every row.
CREATE INDEX bot_turn_agents_workspace ON bot_turn_agents (host, workspace_id);

ALTER TABLE bot_turn_agents ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_hosts ON bot_turn_agents FOR SELECT
    USING (host IN (SELECT k.host FROM host_keys k WHERE k.account_id = (SELECT current_account_id())));

COMMENT ON TABLE bot_turn_agents IS 'Agents that ran a bot''s turn and are no longer in agents: the last each host reported of them. recorded_agents shows them, closed';
COMMENT ON COLUMN bot_turn_agents.agent IS 'Its last agents row';
COMMENT ON COLUMN bot_turn_agents.workspace IS 'The workspaces row it was in then';
COMMENT ON COLUMN bot_turn_agents.captured_at IS 'When the report came that no longer had it';
COMMENT ON COLUMN bot_turn_agents.archived IS 'A connected daemon''s report has confirmed it is archived; false while the daemon is away';

-- An agent that a run has too is shown from the run's capture alone.
CREATE OR REPLACE VIEW recorded_agents WITH (security_invoker = true) AS
SELECT a.host, a.id, a.workspace_id, a.parent_id, a.title, a.provider, a.model, a.thinking, a.status, a.cwd,
       a.requires_attention, a.attention_reason, a.created_at, a.updated_at, a.last_user_message_at
FROM agents a
UNION ALL
SELECT h.host, h.agent_id, h.agent_workspace_id, r.parent_id, r.title, r.provider, r.model, r.thinking, r.status, r.cwd,
       r.requires_attention, r.attention_reason, r.created_at, r.updated_at, r.last_user_message_at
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
       r.requires_attention, r.attention_reason, r.created_at, r.updated_at, r.last_user_message_at
FROM bot_turn_agents k
CROSS JOIN LATERAL jsonb_populate_record(NULL::agents,
    k.agent || '{"status":"closed","requires_attention":false,"attention_reason":""}'::jsonb) r
WHERE NOT EXISTS (SELECT 1 FROM agents a WHERE a.host = k.host AND a.id = k.agent_id)
  AND NOT EXISTS (SELECT 1 FROM workflow_run_agents h WHERE h.host = k.host AND h.agent_id = k.agent_id);

CREATE OR REPLACE VIEW recorded_workspaces WITH (security_invoker = true) AS
SELECT w.host, w.id, w.listed, w.name, w.kind, w.status, w.directory, w.project, w.branch, w.dirty, w.additions,
       w.deletions, w.created_at, w.activity_at, w.last_user_message_at, w.project_root, w.tags
FROM workspaces w
UNION ALL
SELECT h.host, h.workspace_id, r.listed, r.name, r.kind, r.status, r.directory, r.project, r.branch, r.dirty, r.additions,
       r.deletions, r.created_at, r.activity_at, r.last_user_message_at, r.project_root, r.tags
FROM (SELECT DISTINCT ON (host, workspace_id) host, workspace_id, workspace
      FROM workflow_run_agents
      ORDER BY host, workspace_id, captured_at DESC, run_id) h
CROSS JOIN LATERAL jsonb_populate_record(NULL::workspaces,
    h.workspace || '{"listed":false,"status":"archived"}'::jsonb) r
WHERE NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.host = h.host AND w.id = h.workspace_id)
UNION ALL
SELECT k.host, k.workspace_id, r.listed, r.name, r.kind, r.status, r.directory, r.project, r.branch, r.dirty, r.additions,
       r.deletions, r.created_at, r.activity_at, r.last_user_message_at, r.project_root, r.tags
FROM (SELECT DISTINCT ON (host, workspace_id) host, workspace_id, workspace FROM bot_turn_agents
      ORDER BY host, workspace_id, captured_at DESC, agent_id) k
CROSS JOIN LATERAL jsonb_populate_record(NULL::workspaces,
    k.workspace || '{"listed":false,"status":"archived"}'::jsonb) r
WHERE NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.host = k.host AND w.id = k.workspace_id)
  AND NOT EXISTS (SELECT 1 FROM workflow_run_agents h WHERE h.host = k.host AND h.workspace_id = k.workspace_id);

-- The archived agents that are read-only: of runs, and now of bots.
CREATE OR REPLACE VIEW archived_workflow_agents WITH (security_invoker = true) AS
SELECT h.host, h.agent_id
FROM workflow_run_agents h
WHERE h.archived OR EXISTS (
    SELECT 1 FROM workflow_runs r JOIN commands c ON c.id = r.archive_command
    WHERE r.id = h.run_id AND c.status = 'succeeded' AND r.workspace_id = h.agent->>'workspace_id'
)
UNION
SELECT k.host, k.agent_id FROM bot_turn_agents k WHERE k.archived;
