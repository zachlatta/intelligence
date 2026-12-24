-- workspace_status: count each workspace's agents in one grouped pass, as recorded_workspace_status
-- does. The correlated counts read every agent of the workspace's host, twice for each workspace.
-- Same columns, in the same order, and the same rows.
CREATE OR REPLACE VIEW workspace_status WITH (security_invoker = true) AS
SELECT w.*,
       coalesce(c.agents, 0)::int AS agents,
       coalesce(c.running_agents, 0)::int AS running_agents
FROM workspaces w
LEFT JOIN (SELECT host, workspace_id, count(*) AS agents,
                  count(*) FILTER (WHERE status = 'running') AS running_agents
           FROM agents GROUP BY host, workspace_id) c
       ON c.host = w.host AND c.workspace_id = w.id;

-- One workspace's agents by index: its row of workspace_status, and the foreign key's cascade,
-- which looks them up for each workspace a host's report replaces.
CREATE INDEX agents_workspace ON agents (host, workspace_id);
