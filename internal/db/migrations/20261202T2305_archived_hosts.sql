-- Archived hosts: an old host put away on purpose (POST /api/hosts/{host}/archived). It keeps its
-- key and everything it reported, but leaves Host monitoring, the machines page and the host
-- pickers, takes no new work and raises no silent-host alert. It stays archived if it reports
-- again, until it is unarchived. Remove (DELETE /api/hosts/{host}) still deletes a host outright.

ALTER TABLE hosts ADD COLUMN archived_at timestamptz;

COMMENT ON COLUMN hosts.archived_at IS 'when the host was archived (NULL: not archived); an archived host takes no new work and is left out of Host monitoring (host_status.availability = archived)';

-- An archived host is unavailable whatever else is true of it.
CREATE OR REPLACE FUNCTION host_availability(d hosts, at timestamptz) RETURNS text
LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN d.archived_at IS NOT NULL THEN 'archived'
        WHEN d.draining THEN 'draining'
        WHEN NOT (d.stream_id IS NOT NULL AND d.last_seen > at - interval '1 minute') THEN
            CASE WHEN d.intermittent THEN 'away' ELSE 'offline' END
        WHEN NOT d.intermittent THEN 'available'
        WHEN d.online_since IS NOT NULL AND d.online_since <= at - interval '1 minute'
             AND EXISTS (SELECT 1 FROM host_minutes m WHERE m.host = d.name AND m.minute > at - interval '3 minutes') THEN 'available'
        ELSE 'returning'
    END
$$;

-- Keep host_status's existing columns in order and append archived and archived_at.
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
       a.availability,
       d.ephemeral,
       d.draining,
       d.archived_at IS NOT NULL AS archived,
       d.archived_at
FROM hosts d
CROSS JOIN LATERAL (SELECT host_availability(d, now()) AS availability) a;

-- The red banner leaves out archived hosts: an alert left open from before archiving shows no more.
CREATE OR REPLACE VIEW host_silence_current WITH (security_invoker = true) AS
SELECT a.id, a.host, h.last_seen, now() - h.last_seen AS silent_for, a.opened_at,
       (SELECT count(*) FROM workflow_runs r WHERE r.host = a.host
          AND r.status IN ('queued','finding_project','starting','running','waiting','stalled'))::integer AS active_runs,
       a.oom_kills, a.last_oom_at, a.oom_comms, a.notify, a.alert_sent_at, a.alert_error
FROM host_silence_alerts a JOIN hosts h ON h.name = a.host
WHERE a.recovered_at IS NULL AND a.kind = 'silent' AND h.archived_at IS NULL;
