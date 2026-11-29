-- Filter non-actionable Grimm manager wakeups (repeated queue re-checks, routine status/step
-- transitions) while folding them into the next real wakeup as one-line summaries.

ALTER TABLE grimm_workflow_runs
    ADD COLUMN last_queue_category text NOT NULL DEFAULT '',
    ADD COLUMN queued_since timestamptz,
    ADD COLUMN last_queue_notified_at timestamptz;

COMMENT ON COLUMN grimm_workflow_runs.last_queue_category IS 'Normalized category of the last queue reason that woke the Grimm manager';
COMMENT ON COLUMN grimm_workflow_runs.queued_since IS 'When this linked run entered its current queued period';
COMMENT ON COLUMN grimm_workflow_runs.last_queue_notified_at IS 'When the Grimm manager was last woken for this run''s current queued period';

ALTER TABLE grimm_wakeups
    ADD COLUMN wakes_manager boolean NOT NULL DEFAULT true,
    ADD COLUMN fold_key text NOT NULL DEFAULT '';

COMMENT ON COLUMN grimm_wakeups.wakes_manager IS 'Whether this row triggers a manager wakeup turn; false rows fold into the next real wakeup';
COMMENT ON COLUMN grimm_wakeups.fold_key IS 'Deduplication key for pending folded status lines (for example run:<uuid>)';

CREATE INDEX grimm_wakeups_folded_pending
    ON grimm_wakeups (session_id, fold_key)
    WHERE delivered_at IS NULL AND NOT wakes_manager AND fold_key <> '';

-- Keep grimm_session_status column order identical to 20261128T2124_intermittent_hosts.sql;
-- only pending_updates changes to count wakeups that actually wake the manager.
CREATE OR REPLACE VIEW grimm_session_status WITH (security_invoker = true) AS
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
       (SELECT count(*) FROM grimm_wakeups u WHERE u.session_id = s.id AND u.delivered_at IS NULL AND u.wakes_manager)::int AS pending_updates,
       h.online AS host_online,
       coalesce(h.available, false) AS host_available,
       coalesce(h.availability, 'offline') AS host_availability
FROM grimm_sessions s
LEFT JOIN LATERAL (SELECT * FROM grimm_managers m WHERE m.session_id = s.id ORDER BY m.epoch DESC LIMIT 1) m ON true
LEFT JOIN agents a ON a.host = m.host AND a.id = m.agent_id AND m.agent_id <> ''
LEFT JOIN host_status h ON h.name = s.host;
