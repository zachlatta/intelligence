-- Hosts that come and go (a laptop that sleeps, closes its lid or leaves the network). Such a host
-- can hold a stream for a moment on a dark wake, or keep one while it stops measuring itself, so
-- "online" alone overstates it. An intermittent host is available only once it has held its stream
-- for a minute and sent a resource minute in the last three; until then it is "returning", and
-- without a stream it is "away". Every other host is available while it is online, as before.
ALTER TABLE hosts ADD COLUMN intermittent boolean NOT NULL DEFAULT false;
ALTER TABLE hosts ADD COLUMN online_since timestamptz;

COMMENT ON COLUMN hosts.intermittent IS 'the host comes and goes (a laptop): it takes new work only while available (host_status.available)';
COMMENT ON COLUMN hosts.online_since IS 'when the host''s current run of being online began: a stream attached while it had none';

-- host_availability is host d's availability at at: available, returning (an intermittent host
-- online for under a minute, or with no resource minute in the last three), away (an
-- intermittent host with no stream) or offline. The server's placement (internal/workflow) calls
-- it with its own clock; the views call it with now().
CREATE FUNCTION host_availability(d hosts, at timestamptz) RETURNS text
LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN NOT (d.stream_id IS NOT NULL AND d.last_seen > at - interval '1 minute') THEN
            CASE WHEN d.intermittent THEN 'away' ELSE 'offline' END
        WHEN NOT d.intermittent THEN 'available'
        WHEN d.online_since IS NOT NULL AND d.online_since <= at - interval '1 minute'
             AND EXISTS (SELECT 1 FROM host_minutes m WHERE m.host = d.name AND m.minute > at - interval '3 minutes') THEN 'available'
        ELSE 'returning'
    END
$$;

-- host_status keeps its columns, in order, and adds intermittent, online_since, available and
-- availability.
CREATE OR REPLACE VIEW host_status WITH (security_invoker = true) AS
SELECT d.name, d.client_version, d.collected_at, d.last_seen, d.paseo_error, d.paseo_version, d.hostname,
       d.listen, d.pid, d.started_at, d.providers, d.providers_at, d.connected, d.status_error, d.stream_id,
       d.stream_id IS NOT NULL AND d.last_seen > now() - interval '1 minute' AS online,
       (SELECT count(*) FROM workspaces w WHERE w.host = d.name)::int AS workspaces,
       (SELECT count(*) FROM agents ag WHERE ag.host = d.name)::int AS agents,
       (SELECT count(*) FROM agents ag WHERE ag.host = d.name AND ag.status = 'running')::int AS running_agents,
       d.intermittent,
       d.online_since,
       a.availability = 'available' AS available,
       a.availability
FROM hosts d
CROSS JOIN LATERAL (SELECT host_availability(d, now()) AS availability) a;

-- host_current says, beside each host's newest minute, whether the host can take work now.
CREATE OR REPLACE VIEW host_current WITH (security_invoker = true) AS
SELECT c.*,
       coalesce(s.intermittent, false) AS intermittent,
       coalesce(s.available, false) AS available,
       coalesce(s.availability, 'offline') AS availability
FROM (
    SELECT DISTINCT ON (host) h.*,
           CASE WHEN mem_total > 0 THEN 1 - mem_available_min::double precision / mem_total END AS mem_used_frac,
           CASE WHEN disk_total > 0 THEN 1 - disk_available_min::double precision / disk_total END AS disk_used_frac,
           minute > now() - interval '3 minutes' AS fresh,
           CASE WHEN cpus > 0 THEN load1::double precision / cpus END AS load1_per_cpu
    FROM host_minutes h
    ORDER BY host, minute DESC
) c
LEFT JOIN host_status s ON s.name = c.host;

-- Grimm reads the same: a session's host is available, returning, away or offline.
CREATE OR REPLACE VIEW grimm_session_status WITH (security_invoker = true) AS
 SELECT s.id,
    s.account_id,
    s.host,
    s.repo,
    s.title,
    s.branch,
    s.base,
    s.workspace_id,
    s.workspace_command_id,
    s.workspace_error,
    s.max_workers,
    s.status,
    s.created_at,
    s.archived_at,
    s.requested_manager_provider,
    s.requested_manager_model,
    s.requested_manager_thinking,
    COALESCE(m.epoch, 0) AS manager_epoch,
    COALESCE(m.agent_id, ''::text) AS manager_agent_id,
    COALESCE(m.status, ''::text) AS manager_status,
    COALESCE(m.error, ''::text) AS manager_error,
    COALESCE(NULLIF(m.provider, ''::text), s.requested_manager_provider) AS manager_provider,
    COALESCE(NULLIF(m.model, ''::text), s.requested_manager_model) AS manager_model,
    COALESCE(NULLIF(m.thinking, ''::text), s.requested_manager_thinking) AS manager_thinking,
    COALESCE(m.login, ''::text) AS manager_login,
        CASE
            WHEN (s.workspace_error <> ''::text) THEN 'offline'::text
            WHEN ((EXISTS ( SELECT 1
               FROM grimm_messages gm
              WHERE ((gm.session_id = s.id) AND (gm.kind = 'human'::text) AND (gm.delivered_at IS NULL)))) AND ((m.status IS NULL) OR (m.status <> 'failed'::text))) THEN 'working'::text
            WHEN ((m.status IS NULL) OR (m.status = ANY (ARRAY['ended'::text, 'failed'::text]))) THEN 'offline'::text
            WHEN (m.status = ANY (ARRAY['pending'::text, 'starting'::text])) THEN 'starting'::text
            WHEN (EXISTS ( SELECT 1
               FROM commands c
              WHERE ((c.host = s.host) AND (c.status = ANY (ARRAY['queued'::text, 'sent'::text, 'running'::text])) AND (c.kind = 'create_agent'::text) AND (c.id = m.command_id)))) THEN 'starting'::text
            WHEN (EXISTS ( SELECT 1
               FROM commands c
              WHERE ((c.host = s.host) AND (c.status = ANY (ARRAY['queued'::text, 'sent'::text, 'running'::text])) AND (c.kind = 'send_message'::text) AND (m.agent_id <> ''::text) AND ((c.args ->> 'agentId'::text) = m.agent_id)))) THEN 'working'::text
            WHEN (a.status IS NULL) THEN 'offline'::text
            WHEN ((a.status = ANY (ARRAY['running'::text, 'initializing'::text])) AND m.prestarted AND (NOT (EXISTS ( SELECT 1
               FROM grimm_messages gm
              WHERE ((gm.session_id = s.id) AND (gm.kind = 'human'::text)))))) THEN 'starting'::text
            WHEN (a.status = ANY (ARRAY['running'::text, 'initializing'::text])) THEN 'working'::text
            ELSE 'idle'::text
        END AS manager_state,
        CASE
            WHEN (a.status = 'running'::text) THEN a.updated_at
            ELSE NULL::timestamp with time zone
        END AS manager_turn_at,
    (( SELECT count(*) AS count
           FROM grimm_workers w
          WHERE ((w.session_id = s.id) AND (w.status = ANY (ARRAY['starting'::text, 'running'::text, 'idle'::text])))))::integer AS live_workers,
    (( SELECT count(*) AS count
           FROM grimm_workers w
          WHERE ((w.session_id = s.id) AND (w.status = ANY (ARRAY['starting'::text, 'running'::text])))))::integer AS working_workers,
    (( SELECT count(*) AS count
           FROM grimm_wakeups u
          WHERE ((u.session_id = s.id) AND (u.delivered_at IS NULL))))::integer AS pending_updates,
    h.online AS host_online,
    COALESCE(h.available, false) AS host_available,
    COALESCE(h.availability, 'offline'::text) AS host_availability
   FROM (((grimm_sessions s
     LEFT JOIN LATERAL ( SELECT m_1.session_id,
            m_1.account_id,
            m_1.epoch,
            m_1.host,
            m_1.agent_id,
            m_1.command_id,
            m_1.provider,
            m_1.model,
            m_1.thinking,
            m_1.login,
            m_1.long_window,
            m_1.score,
            m_1.status,
            m_1.error,
            m_1.created_at,
            m_1.ended_at,
            m_1.prestarted
           FROM grimm_managers m_1
          WHERE (m_1.session_id = s.id)
          ORDER BY m_1.epoch DESC
         LIMIT 1) m ON (true))
     LEFT JOIN agents a ON (((a.host = m.host) AND (a.id = m.agent_id) AND (m.agent_id <> ''::text))))
     LEFT JOIN host_status h ON ((h.name = s.host)));

CREATE OR REPLACE VIEW grimm_host_resources WITH (security_invoker = true) AS
 SELECT s.id AS session_id,
    s.host,
    COALESCE(hs.online, false) AS host_online,
    (c.minute IS NOT NULL) AS has_reading,
    c.minute,
    COALESCE(c.fresh, false) AS fresh,
    COALESCE(c.cpus, 0) AS cpus,
    c.cpu_avg_pct,
    c.cpu_max_pct,
    c.load1,
    c.load5,
    c.load15,
    c.load1_per_cpu,
    c.mem_total,
    c.mem_available_min,
    c.mem_used_frac,
    c.swap_total,
    c.swap_used_max,
    c.disk_total,
    c.disk_available_min,
    c.disk_used_frac,
    c.disk_read_bps,
    c.disk_write_bps,
    c.disk_iops,
    c.disk_read_bps_max,
    c.disk_write_bps_max,
    c.disk_busy_avg_pct,
    c.disk_busy_max_pct,
    c.psi_cpu_some,
    c.psi_mem_some,
    c.psi_mem_full,
    c.psi_io_some,
    c.psi_io_full,
    c.oom_kills,
    c.paseo_mem_max,
    c.paseo_mem_peak,
    c.paseo_oom_kills,
    p.running AS probe_running,
    COALESCE(p.version, ''::text) AS probe_version,
    COALESCE(p.error, ''::text) AS probe_error,
    COALESCE(p.tracked, 0) AS probe_tracked,
    COALESCE(( SELECT jsonb_agg(jsonb_build_object('mount', f.mount, 'device', f.device, 'fs_type', f.fs_type, 'total', f.total, 'available', f.available, 'used_frac', f.used_frac) ORDER BY f.used_frac DESC NULLS LAST, f.mount) AS jsonb_agg
           FROM host_filesystems f
          WHERE (f.host = s.host)), '[]'::jsonb) AS filesystems,
    COALESCE(( SELECT jsonb_agg(jsonb_build_object('at', o.at, 'pid', o.pid, 'comm', o.comm, 'agent_id', o.agent_id, 'anon_rss', o.anon_rss) ORDER BY o.at DESC) AS jsonb_agg
           FROM ( SELECT oom_kills.at,
                    oom_kills.pid,
                    oom_kills.comm,
                    oom_kills.agent_id,
                    oom_kills.anon_rss
                   FROM oom_kills
                  WHERE ((oom_kills.host = s.host) AND (oom_kills.at > (now() - '24:00:00'::interval)))
                  ORDER BY oom_kills.at DESC
                 LIMIT 8) o), '[]'::jsonb) AS recent_ooms,
    COALESCE(( SELECT jsonb_agg(jsonb_build_object('name', a.name, 'role', a.role, 'agent_id', a.agent_id, 'mem_max', a.mem_max, 'cpu_seconds', a.cpu_seconds, 'processes_max', a.processes_max, 'last_minute', a.last_minute) ORDER BY a.mem_max DESC, a.cpu_seconds DESC, a.name) AS jsonb_agg
           FROM ( SELECT ga.name,
                    ga.role,
                    ga.agent_id,
                    max(am.mem_max) AS mem_max,
                    COALESCE(sum(am.cpu_seconds), (0)::real) AS cpu_seconds,
                    max(am.processes_max) AS processes_max,
                    max(am.minute) AS last_minute
                   FROM (grimm_agents ga
                     JOIN agent_minutes am ON (((am.host = ga.host) AND (am.agent_id = ga.agent_id) AND (am.minute >= (COALESCE(c.minute, now()) - '00:15:00'::interval)))))
                  WHERE (ga.session_id = s.id)
                  GROUP BY ga.name, ga.role, ga.agent_id
                  ORDER BY (max(am.mem_max)) DESC, COALESCE(sum(am.cpu_seconds), (0)::real) DESC, ga.name
                 LIMIT 8) a), '[]'::jsonb) AS session_agents,
    COALESCE(hs.intermittent, false) AS host_intermittent,
    COALESCE(hs.available, false) AS host_available,
    COALESCE(hs.availability, 'offline'::text) AS host_availability
   FROM (((grimm_sessions s
     LEFT JOIN host_status hs ON ((hs.name = s.host)))
     LEFT JOIN host_current c ON ((c.host = s.host)))
     LEFT JOIN host_probes p ON ((p.host = s.host)));
