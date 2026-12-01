-- Hosts whose Paseo daemon stays disconnected while workflow runs depend on them (internal/hostwatch).
--
-- On 2026-12-01 a host kept reporting while its Paseo daemon link was down for minutes. It was never
-- silent, so no host alert opened. Runs that had not started yet now wait for such a host to
-- reconnect (workflow.ReconnectWaitLimit), so a long disconnect must be told: when a host with
-- active runs that still reports has had its daemon disconnected for 10 minutes, hostwatch opens a
-- 'daemon' alert, with one phone notification and Web Push, and one more when it reconnects.

-- Since when the host's reports have said its Paseo daemon is not connected; NULL while connected.
ALTER TABLE hosts ADD COLUMN disconnected_since timestamptz;
COMMENT ON COLUMN hosts.disconnected_since IS 'Since when the host''s reports have said its Paseo daemon is not connected (the first such report); NULL while connected';

-- 'silent': the host stopped reporting (last_seen is when it was last heard). 'daemon': it kept
-- reporting but its Paseo daemon was disconnected (last_seen is hosts.disconnected_since).
ALTER TABLE host_silence_alerts ADD COLUMN kind text NOT NULL DEFAULT 'silent' CHECK (kind IN ('silent', 'daemon'));
COMMENT ON COLUMN host_silence_alerts.kind IS 'silent: the host stopped reporting; daemon: it kept reporting but its Paseo daemon was disconnected since last_seen';
DROP INDEX host_silence_alerts_open;
CREATE UNIQUE INDEX host_silence_alerts_open ON host_silence_alerts (host, kind) WHERE recovered_at IS NULL;

-- The red banner names silent hosts only: a disconnected daemon is not silence.
CREATE OR REPLACE VIEW host_silence_current WITH (security_invoker = true) AS
SELECT a.id, a.host, h.last_seen, now() - h.last_seen AS silent_for, a.opened_at,
       (SELECT count(*) FROM workflow_runs r WHERE r.host = a.host
          AND r.status IN ('queued','finding_project','starting','running','waiting','stalled'))::integer AS active_runs,
       a.oom_kills, a.last_oom_at, a.oom_comms, a.notify, a.alert_sent_at, a.alert_error
FROM host_silence_alerts a JOIN hosts h ON h.name = a.host
WHERE a.recovered_at IS NULL AND a.kind = 'silent';
