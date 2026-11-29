-- Grimm worker trees: a worker the manager (or the human) gives a hire budget can hire and manage
-- its own sub-workers. parent names the worker that hired it (NULL: the Grimm manager), depth is
-- how many workers sit above it (0: hired by the manager), and hire_budget is how many more hires
-- its subtree may make. A wakeup now has a recipient: '' is the manager, else the parent worker
-- that a sub-worker's news wakes.

ALTER TABLE grimm_sessions
    ADD COLUMN max_depth integer NOT NULL DEFAULT 2 CHECK (max_depth BETWEEN 1 AND 3);

COMMENT ON COLUMN grimm_sessions.max_depth IS 'How many levels of workers the tree may have (1: the manager''s workers only; 2: they may hire sub-workers; at most 3)';

ALTER TABLE grimm_workers
    ADD COLUMN parent text,
    ADD COLUMN depth integer NOT NULL DEFAULT 0 CHECK (depth >= 0),
    ADD COLUMN hire_budget integer NOT NULL DEFAULT 0 CHECK (hire_budget >= 0),
    ADD CONSTRAINT grimm_workers_parent_fkey FOREIGN KEY (session_id, parent) REFERENCES grimm_workers (session_id, name);

CREATE INDEX grimm_workers_parent ON grimm_workers (session_id, parent) WHERE parent IS NOT NULL;

COMMENT ON COLUMN grimm_workers.parent IS 'The worker that hired it and receives its news; NULL is the Grimm manager';
COMMENT ON COLUMN grimm_workers.depth IS 'Workers above it in the tree: 0 for one the manager or the human hired';
COMMENT ON COLUMN grimm_workers.hire_budget IS 'Hires its subtree may still make (each child hire costs 1 plus the budget it hands down); 0 cannot hire';

ALTER TABLE grimm_wakeups
    ADD COLUMN recipient text NOT NULL DEFAULT '';

CREATE INDEX grimm_wakeups_pending_recipient ON grimm_wakeups (session_id, recipient) WHERE delivered_at IS NULL;

COMMENT ON COLUMN grimm_wakeups.recipient IS 'Who the news wakes: '''' is the Grimm manager, else the parent worker it is addressed to';

-- w.* was expanded when the view was made, so it is recreated to carry the new columns (and those
-- added since: seen_at, gone_at, archive_reason, resume_*).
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

-- s.* gains max_depth, so the view is recreated. As in 20261129T1854_grimm_session_worktree.sql,
-- except pending_updates counts only news for the manager (recipient '').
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
       coalesce(ws.directory, '') AS worktree
FROM grimm_sessions s
LEFT JOIN LATERAL (SELECT * FROM grimm_managers m WHERE m.session_id = s.id ORDER BY m.epoch DESC LIMIT 1) m ON true
LEFT JOIN agents a ON a.host = m.host AND a.id = m.agent_id AND m.agent_id <> ''
LEFT JOIN host_status h ON h.name = s.host
LEFT JOIN workspaces ws ON ws.host = s.host AND ws.id = s.workspace_id AND s.workspace_id <> '';
