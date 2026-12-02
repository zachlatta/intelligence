-- recorded_agents and recorded_workspaces: the same rows and columns, with host, id (and the
-- workspace's id) taken from workflow_run_agents' own columns rather than rebuilt from the captured
-- JSON. A filter on them now reaches the table: one agent's page reads that host's captures of
-- that agent, not all of them. Before, every query of these views rebuilt every capture
-- (jsonb_populate_record) to test its host and id; production's agent pages read all 6,246
-- captures, sorted on disk, for each lookup (2026-12-01).
--
-- The captures are equal to what the old views rebuilt: CaptureWorkflowAgents stores to_jsonb of
-- the agents and workspaces rows under their own host, agent_id and workspace id.

CREATE OR REPLACE VIEW recorded_agents WITH (security_invoker = true) AS
SELECT a.host, a.id, a.workspace_id, a.parent_id, a.title, a.provider, a.model, a.thinking, a.status, a.cwd,
       a.requires_attention, a.attention_reason, a.created_at, a.updated_at, a.last_user_message_at
FROM agents a
UNION ALL
SELECT h.host, h.agent_id, r.workspace_id, r.parent_id, r.title, r.provider, r.model, r.thinking, r.status, r.cwd,
       r.requires_attention, r.attention_reason, r.created_at, r.updated_at, r.last_user_message_at
FROM (SELECT DISTINCT ON (host, agent_id) host, agent_id, agent FROM workflow_run_agents
      ORDER BY host, agent_id, captured_at DESC, run_id) h
CROSS JOIN LATERAL jsonb_populate_record(NULL::agents,
    h.agent || '{"status":"closed","requires_attention":false,"attention_reason":""}'::jsonb) r
WHERE NOT EXISTS (SELECT 1 FROM agents a WHERE a.host = h.host AND a.id = h.agent_id);

CREATE OR REPLACE VIEW recorded_workspaces WITH (security_invoker = true) AS
SELECT w.host, w.id, w.listed, w.name, w.kind, w.status, w.directory, w.project, w.branch, w.dirty, w.additions,
       w.deletions, w.created_at, w.activity_at, w.last_user_message_at, w.project_root, w.tags
FROM workspaces w
UNION ALL
SELECT h.host, h.workspace_id, r.listed, r.name, r.kind, r.status, r.directory, r.project, r.branch, r.dirty, r.additions,
       r.deletions, r.created_at, r.activity_at, r.last_user_message_at, r.project_root, r.tags
FROM (SELECT DISTINCT ON (host, workspace ->> 'id') host, workspace ->> 'id' AS workspace_id, workspace FROM workflow_run_agents
      ORDER BY host, workspace ->> 'id', captured_at DESC, run_id) h
CROSS JOIN LATERAL jsonb_populate_record(NULL::workspaces,
    h.workspace || '{"listed":false,"status":"archived"}'::jsonb) r
WHERE NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.host = h.host AND w.id = h.workspace_id);

-- one workspace's captures, for recorded_workspaces' lookups by host and id
CREATE INDEX workflow_run_agents_workspace ON workflow_run_agents (host, (workspace ->> 'id'));
