-- Performance fixes for host_current, recorded_agents/recorded_workspaces/recorded_workspace_status,
-- and diagnostic TTFB breakdown columns on page_loads.

-- 1. host_current: look up each host's newest minute via LATERAL on host_minutes_pkey
-- (host, minute DESC LIMIT 1) instead of scanning and sorting all of host_minutes.
-- Keeps the exact 41 columns, types, order, security_invoker = true, and archived/intermittent
-- availability semantics (hosts with no minutes emit no row).
CREATE OR REPLACE VIEW host_current WITH (security_invoker = true) AS
SELECT d.name AS host, c.minute, c.samples, c.cpus, c.cpu_avg_pct, c.cpu_max_pct,
       c.load1, c.load5, c.load15,
       c.mem_total, c.mem_available_min, c.swap_total, c.swap_used_max,
       c.disk_total, c.disk_available_min,
       c.psi_cpu_some, c.psi_mem_some, c.psi_mem_full, c.psi_io_some, c.psi_io_full,
       c.oom_kills, c.paseo_mem_max, c.paseo_mem_peak, c.paseo_oom_kills,
       c.disk_read_bps, c.disk_write_bps, c.disk_iops,
       c.disk_read_bps_max, c.disk_write_bps_max, c.disk_busy_avg_pct, c.disk_busy_max_pct,
       CASE WHEN c.mem_total > 0 THEN 1 - c.mem_available_min::double precision / c.mem_total END AS mem_used_frac,
       CASE WHEN c.disk_total > 0 THEN 1 - c.disk_available_min::double precision / c.disk_total END AS disk_used_frac,
       c.minute > now() - interval '3 minutes' AS fresh,
       CASE WHEN c.cpus > 0 THEN c.load1::double precision / c.cpus END AS load1_per_cpu,
       coalesce(d.intermittent, false) AS intermittent,
       coalesce(a.availability = 'available', false) AS available,
       coalesce(a.availability, 'offline') AS availability,
       c.cpu_steal_avg_pct,
       c.cpu_steal_max_pct,
       CASE WHEN c.cpu_avg_pct IS NOT NULL AND c.cpu_steal_avg_pct IS NOT NULL
            THEN greatest(c.cpu_avg_pct - c.cpu_steal_avg_pct, 0) END AS cpu_exec_avg_pct
FROM hosts d
CROSS JOIN LATERAL (
    SELECT h.*
    FROM host_minutes h
    WHERE h.host = d.name
    ORDER BY h.minute DESC
    LIMIT 1
) c
CROSS JOIN LATERAL (SELECT host_availability(d, now()) AS availability) a;

-- 2. workflow_run_agents stored generated text columns + indexes:
-- JSONB ->> is not leakproof in Postgres, so under row-level security (the account pool that
-- serves web pages), predicates on (agent ->> 'workspace_id') or (workspace ->> 'id') cannot be
-- pushed into index scans. Stored generated text columns let plain leakproof text = text quals
-- push directly into index scans under RLS.
ALTER TABLE workflow_run_agents
    ADD COLUMN agent_workspace_id text GENERATED ALWAYS AS (agent ->> 'workspace_id') STORED,
    ADD COLUMN workspace_id text GENERATED ALWAYS AS (workspace ->> 'id') STORED;

COMMENT ON COLUMN workflow_run_agents.agent_workspace_id IS 'captured agent''s workspace_id (stored generated column for leakproof index pushdown under RLS)';
COMMENT ON COLUMN workflow_run_agents.workspace_id IS 'captured workspace''s id (stored generated column for leakproof index pushdown under RLS)';

-- workflow_run_agents_host (host, agent_id) is a prefix of workflow_run_agents_agent_latest, and
-- the index on the expression (workspace ->> 'id') gives way to one on the column.
DROP INDEX workflow_run_agents_host;
DROP INDEX workflow_run_agents_workspace;

CREATE INDEX workflow_run_agents_agent_workspace
    ON workflow_run_agents (host, agent_workspace_id, agent_id);

CREATE INDEX workflow_run_agents_agent_latest
    ON workflow_run_agents (host, agent_id, captured_at DESC, run_id ASC);

CREATE INDEX workflow_run_agents_workspace
    ON workflow_run_agents (host, workspace_id, captured_at DESC, run_id ASC);

-- recorded_agents: exposes agent_workspace_id directly and keeps strictly one row per
-- (host, agent_id) — its newest capture (largest captured_at, smallest run_id on tie) — via
-- NOT EXISTS so moved agents never duplicate while WHERE host = ... AND workspace_id = ...
-- pushes cleanly into workflow_run_agents_agent_workspace under RLS.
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
AND NOT EXISTS (SELECT 1 FROM agents a WHERE a.host = h.host AND a.id = h.agent_id);

-- recorded_workspaces: uses the stored generated workspace_id column so WHERE host = ... AND
-- id = ... pushes into workflow_run_agents_workspace under RLS.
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
WHERE NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.host = h.host AND w.id = h.workspace_id);

-- 3. page_loads: nullable diagnostic TTFB breakdown columns beside unchanged ttfb_ms.
ALTER TABLE page_loads
    ADD COLUMN worker_start_ms double precision CHECK (worker_start_ms >= 0),
    ADD COLUMN connect_ms double precision CHECK (connect_ms >= 0),
    ADD COLUMN server_wait_ms double precision CHECK (server_wait_ms >= 0);

COMMENT ON COLUMN page_loads.worker_start_ms IS 'service worker boot and dispatch wait before fetchStart, in ms (NULL from older browsers)';
COMMENT ON COLUMN page_loads.connect_ms IS 'DNS, TCP, TLS, and network connect wait from fetchStart to requestStart, in ms (NULL from older browsers, or when requestStart is 0)';
COMMENT ON COLUMN page_loads.server_wait_ms IS 'request-to-first-byte wait from requestStart to responseStart, in ms (NULL from older browsers, or when requestStart is 0)';
