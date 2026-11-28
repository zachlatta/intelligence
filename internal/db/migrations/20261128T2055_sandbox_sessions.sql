-- Per-session Docker containers: host container capability and Grimm session container lifecycle.

ALTER TABLE hosts
    ADD COLUMN container_available     boolean NOT NULL DEFAULT false,
    ADD COLUMN container_runtime       text    NOT NULL DEFAULT '',
    ADD COLUMN container_default_image text    NOT NULL DEFAULT '',
    ADD COLUMN container_providers     text[]  NOT NULL DEFAULT '{}',
    ADD COLUMN container_error         text    NOT NULL DEFAULT '';

ALTER TABLE grimm_sessions
    ADD COLUMN container                   boolean NOT NULL DEFAULT false,
    ADD COLUMN container_image             text    NOT NULL DEFAULT '',
    ADD COLUMN container_status            text    NOT NULL DEFAULT ''
        CHECK (container_status IN ('', 'pending', 'creating', 'running', 'failed', 'removing', 'removed', 'remove_failed')),
    ADD COLUMN container_id                text    NOT NULL DEFAULT '',
    ADD COLUMN container_command_id        uuid,
    ADD COLUMN container_remove_command_id uuid,
    ADD COLUMN container_error             text    NOT NULL DEFAULT '';

CREATE INDEX grimm_sessions_container_removing ON grimm_sessions (host) WHERE container_status = 'removing';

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
       (SELECT count(*) FROM grimm_wakeups u WHERE u.session_id = s.id AND u.delivered_at IS NULL)::int AS pending_updates,
       h.online AS host_online
FROM grimm_sessions s
LEFT JOIN LATERAL (SELECT * FROM grimm_managers m WHERE m.session_id = s.id ORDER BY m.epoch DESC LIMIT 1) m ON true
LEFT JOIN agents a ON a.host = m.host AND a.id = m.agent_id AND m.agent_id <> ''
LEFT JOIN host_status h ON h.name = s.host;
