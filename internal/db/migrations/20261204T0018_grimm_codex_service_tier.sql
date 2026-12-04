-- Grimm Codex speeds: a Codex manager or worker can run at a Codex service tier (priority, i.e.
-- Fast, or ultrafast), as a workflow's Codex orchestrator can (serviceTier in its definition).
-- Paseo passes it to Codex as the service_tier feature value on every turn. '' is Paseo's default.

ALTER TABLE grimm_sessions
    ADD COLUMN requested_manager_service_tier text NOT NULL DEFAULT '';

COMMENT ON COLUMN grimm_sessions.requested_manager_service_tier IS 'Codex speed asked for the manager: '''' (Paseo''s default), priority (Fast) or ultrafast; Codex managers only';

ALTER TABLE grimm_managers
    ADD COLUMN service_tier text NOT NULL DEFAULT '';

COMMENT ON COLUMN grimm_managers.service_tier IS 'Codex speed this manager agent was started at ('''' is the default)';

ALTER TABLE grimm_workers
    ADD COLUMN service_tier text NOT NULL DEFAULT '';

COMMENT ON COLUMN grimm_workers.service_tier IS 'Codex speed this worker was hired at (ctl hire --speed; '''' is the default)';

-- w.* was expanded when the view was made, so it is recreated to carry service_tier. As in
-- 20261129T2229_grimm_worker_trees.sql.
DROP VIEW grimm_worker_status;
CREATE VIEW grimm_worker_status WITH (security_invoker = true) AS
SELECT w.*, coalesce(a.status, '') AS agent_status, coalesce(a.requires_attention, false) AS requires_attention,
       coalesce(a.attention_reason, '') AS attention_reason, last.item AS activity, last.at AS activity_at
FROM grimm_workers w
LEFT JOIN agents a ON a.host = w.host AND a.id = w.agent_id AND w.agent_id <> ''
LEFT JOIN LATERAL (
    SELECT e.item, e.at FROM transcript_entries e
    WHERE w.agent_id <> '' AND e.host = w.host AND e.agent_id = w.agent_id AND e.kind IN ('tool_call', 'assistant_message', 'reasoning')
    ORDER BY e.seq_start DESC LIMIT 1
) last ON true;

-- s.* gains requested_manager_service_tier, so the view is recreated, as in
-- 20261129T2229_grimm_worker_trees.sql plus manager_service_tier.
DROP VIEW grimm_session_status;
CREATE VIEW grimm_session_status WITH (security_invoker = true) AS
SELECT s.*,
       coalesce(m.epoch, 0) AS manager_epoch, coalesce(m.agent_id, '') AS manager_agent_id,
       coalesce(m.status, '') AS manager_status, coalesce(m.error, '') AS manager_error,
       coalesce(nullif(m.provider, ''), s.requested_manager_provider) AS manager_provider,
       coalesce(nullif(m.model, ''), s.requested_manager_model) AS manager_model,
       coalesce(nullif(m.thinking, ''), s.requested_manager_thinking) AS manager_thinking,
       coalesce(m.login, '') AS manager_login,
       CASE
         WHEN s.workspace_error <> '' OR s.container_error <> '' THEN 'offline'
         WHEN s.container AND s.container_status IN ('pending', 'creating') THEN 'starting'
         WHEN EXISTS (
           SELECT 1 FROM grimm_messages gm
           WHERE gm.session_id = s.id AND gm.kind = 'human' AND gm.delivered_at IS NULL
         ) AND (m.status IS NULL OR m.status <> 'failed') THEN 'working'
         WHEN m.status IS NULL OR m.status IN ('ended', 'failed') THEN 'offline'
         WHEN m.status IN ('pending', 'starting') THEN 'starting'
         WHEN EXISTS (
           SELECT 1 FROM commands c
           WHERE c.host = s.host AND c.status IN ('queued', 'sent', 'running')
             AND c.kind = 'create_agent' AND c.id = m.command_id
         ) THEN 'starting'
         WHEN EXISTS (
           SELECT 1 FROM commands c
           WHERE c.host = s.host AND c.status IN ('queued', 'sent', 'running')
             AND c.kind = 'send_message' AND m.agent_id <> '' AND c.args->>'agentId' = m.agent_id
         ) THEN 'working'
         WHEN a.status IS NULL THEN 'offline'
         WHEN a.status IN ('running', 'initializing')
              AND m.prestarted
              AND NOT EXISTS (SELECT 1 FROM grimm_messages gm WHERE gm.session_id = s.id AND gm.kind = 'human')
           THEN 'starting'
         WHEN a.status IN ('running', 'initializing') THEN 'working'
         ELSE 'idle'
       END AS manager_state,
       CASE WHEN a.status = 'running' THEN a.updated_at END AS manager_turn_at,
       (SELECT count(*) FROM grimm_workers w WHERE w.session_id = s.id AND w.status IN ('starting', 'running', 'idle'))::int AS live_workers,
       (SELECT count(*) FROM grimm_workers w WHERE w.session_id = s.id AND w.status IN ('starting', 'running'))::int AS working_workers,
       (SELECT count(*) FROM grimm_wakeups u WHERE u.session_id = s.id AND u.delivered_at IS NULL AND u.wakes_manager AND u.recipient = '')::int AS pending_updates,
       h.online AS host_online,
       coalesce(h.available, false) AS host_available,
       coalesce(h.availability, 'offline') AS host_availability,
       coalesce(ws.directory, '') AS worktree,
       -- a live manager's own speed; else (none yet, or the last one ended) the speed asked for
       CASE WHEN m.status IN ('pending', 'starting', 'live') THEN m.service_tier ELSE s.requested_manager_service_tier END AS manager_service_tier
FROM grimm_sessions s
LEFT JOIN LATERAL (SELECT * FROM grimm_managers m WHERE m.session_id = s.id ORDER BY m.epoch DESC LIMIT 1) m ON true
LEFT JOIN agents a ON a.host = m.host AND a.id = m.agent_id AND m.agent_id <> ''
LEFT JOIN host_status h ON h.name = s.host
LEFT JOIN workspaces ws ON ws.host = s.host AND ws.id = s.workspace_id AND s.workspace_id <> '';
