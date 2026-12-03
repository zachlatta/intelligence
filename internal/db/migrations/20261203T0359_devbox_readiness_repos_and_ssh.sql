-- Burst devbox readiness gate, requested repositories, SSH trust material, and dead ephemeral
-- host cleanup.
--
-- A burst devbox stays in state 'verifying' after its host connects until its automatic readiness
-- gate passes (Paseo connected, required providers working including antigravity gemini-4-neon,
-- git credentials able to fetch and land, and requested repositories cloned and reported in
-- host_repositories). Readiness check details and failures live in devbox_instances.readiness_json
-- so every check and failure reason is readable with SQL and shown live in the UI.

ALTER TABLE devbox_proposals
    ADD COLUMN repos jsonb NOT NULL DEFAULT '[]'::jsonb;

COMMENT ON COLUMN devbox_proposals.repos IS
    'Repositories to clone and register on the proposed devbox: JSON array of {repo, directory} specs';

ALTER TABLE devbox_instances
    DROP CONSTRAINT IF EXISTS devbox_instances_state_check;

ALTER TABLE devbox_instances
    ADD CONSTRAINT devbox_instances_state_check
    CHECK (state IN ('provisioning', 'bootstrapping', 'verifying', 'ready', 'draining', 'wiping', 'deleting', 'deleted', 'failed'));

ALTER TABLE devbox_instances
    DROP CONSTRAINT IF EXISTS devbox_instances_step_check;

ALTER TABLE devbox_instances
    ADD CONSTRAINT devbox_instances_step_check
    CHECK (step IN ('', 'order', 'robot_ready', 'rescue', 'install', 'reboot', 'unlock', 'connect', 'repos', 'verify'));

ALTER TABLE devbox_instances
    ADD COLUMN repos jsonb NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN ssh_host_key text NOT NULL DEFAULT '',
    ADD COLUMN ssh_fingerprint text NOT NULL DEFAULT '',
    ADD COLUMN ssh_authorized_keys_synced_at timestamptz,
    ADD COLUMN readiness_json jsonb,
    ADD COLUMN readiness_checked_at timestamptz,
    ADD COLUMN readiness_command_id text NOT NULL DEFAULT '',
    ADD COLUMN verify_requested_at timestamptz;

COMMENT ON COLUMN devbox_instances.step IS
    'provisioning step under way: order, robot_ready, rescue, install, reboot, unlock, connect, repos, verify ('''' before the first)';
COMMENT ON COLUMN devbox_instances.repos IS
    'Target repositories for this devbox: JSON array of {repo, directory} specs';
COMMENT ON COLUMN devbox_instances.ssh_host_key IS
    'Pinned OpenSSH ed25519 host public key recorded at install time (or reported over the authenticated host stream for legacy instances)';
COMMENT ON COLUMN devbox_instances.ssh_fingerprint IS
    'SHA256 fingerprint of ssh_host_key';
COMMENT ON COLUMN devbox_instances.ssh_authorized_keys_synced_at IS
    'When fleet SSH authorized_keys were last synced onto this devbox';
COMMENT ON COLUMN devbox_instances.readiness_json IS
    'Latest structured readiness report ({ok, checkedAt, checks, summary}) from the automatic readiness gate';
COMMENT ON COLUMN devbox_instances.readiness_checked_at IS
    'When readiness_json was recorded';
COMMENT ON COLUMN devbox_instances.readiness_command_id IS
    'Last processed devbox_check_readiness command id';
COMMENT ON COLUMN devbox_instances.verify_requested_at IS
    'When an explicit readiness re-check was requested (cleared once processed)';

-- Fleet host SSH public keys and host identity metadata (no secrets; public keys and tailnet IP only).
ALTER TABLE hosts
    ADD COLUMN ssh_public_key text NOT NULL DEFAULT '',
    ADD COLUMN ssh_host_key text NOT NULL DEFAULT '',
    ADD COLUMN ssh_fingerprint text NOT NULL DEFAULT '',
    ADD COLUMN tailscale_ip text NOT NULL DEFAULT '';

COMMENT ON COLUMN hosts.ssh_public_key IS
    'OpenSSH user public key reported by this host for fleet SSH authorization';
COMMENT ON COLUMN hosts.ssh_host_key IS
    'OpenSSH host ed25519 public key reported by this host';
COMMENT ON COLUMN hosts.ssh_fingerprint IS
    'SHA256 fingerprint of ssh_host_key';
COMMENT ON COLUMN hosts.tailscale_ip IS
    'Tailscale IPv4 address reported by this host';

-- Clean up legacy failed or deleted ephemeral host records so hosts that never existed or are gone
-- never appear in host pickers.
DELETE FROM host_keys k
USING devbox_instances d
WHERE k.host = d.host_name
  AND d.state IN ('failed', 'deleted');

DELETE FROM hosts h
USING devbox_instances d
WHERE h.name = d.host_name
  AND h.ephemeral
  AND d.state = 'failed'
  AND d.ready_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM workflow_runs r WHERE r.host = h.name);

UPDATE hosts h
SET archived_at = coalesce(h.archived_at, d.deleted_at, now()),
    draining = true
FROM devbox_instances d
WHERE h.name = d.host_name
  AND h.ephemeral
  AND d.state IN ('failed', 'deleted')
  AND h.archived_at IS NULL;

-- Ephemeral hosts whose instance is failed or deleted count as archived; those still provisioning,
-- bootstrapping or verifying count as provisioning (available = false) until the readiness gate passes.
CREATE OR REPLACE FUNCTION host_availability(d hosts, at timestamptz) RETURNS text
LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN d.archived_at IS NOT NULL THEN 'archived'
        WHEN d.ephemeral AND EXISTS (
            SELECT 1 FROM devbox_instances i
            WHERE i.host_name = d.name AND i.state IN ('failed', 'deleted')
        ) THEN 'archived'
        WHEN d.draining THEN 'draining'
        WHEN d.ephemeral AND EXISTS (
            SELECT 1 FROM devbox_instances i
            WHERE i.host_name = d.name AND i.state IN ('provisioning', 'bootstrapping', 'verifying')
        ) THEN 'provisioning'
        WHEN NOT (d.stream_id IS NOT NULL AND d.last_seen > at - interval '1 minute') THEN
            CASE WHEN d.intermittent THEN 'away' ELSE 'offline' END
        WHEN NOT d.intermittent THEN 'available'
        WHEN d.online_since IS NOT NULL AND d.online_since <= at - interval '1 minute'
             AND EXISTS (SELECT 1 FROM host_minutes m WHERE m.host = d.name AND m.minute > at - interval '3 minutes') THEN 'available'
        ELSE 'returning'
    END
$$;

CREATE OR REPLACE FUNCTION devbox_instance_changed() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    happened timestamptz;
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO devbox_instance_events (instance_id, account_id, at, state)
        VALUES (NEW.id, NEW.account_id, NEW.created_at, NEW.state);
    ELSIF NEW.state IS DISTINCT FROM OLD.state THEN
        happened := CASE NEW.state
            WHEN 'ready' THEN NEW.ready_at
            WHEN 'wiping' THEN NEW.wiping_started_at
            WHEN 'deleting' THEN NEW.wipe_verified_at
            WHEN 'deleted' THEN NEW.deleted_at
        END;
        INSERT INTO devbox_instance_events (instance_id, account_id, at, state, detail, error)
        VALUES (NEW.id, NEW.account_id, coalesce(happened, now()), NEW.state,
                CASE NEW.state
                    WHEN 'wiping' THEN NEW.delete_reason
                    WHEN 'deleting' THEN NEW.wipe_method
                    WHEN 'failed' THEN NEW.delete_reason
                    ELSE ''
                END,
                CASE WHEN NEW.state IN ('failed', 'verifying') THEN NEW.last_error ELSE '' END);
    ELSIF NEW.last_error <> '' AND NEW.last_error IS DISTINCT FROM OLD.last_error THEN
        INSERT INTO devbox_instance_events (instance_id, account_id, state, error)
        VALUES (NEW.id, NEW.account_id, NEW.state, NEW.last_error);
    END IF;

    IF TG_OP = 'INSERT'
       OR (OLD.state, OLD.step, OLD.accrued_usd, OLD.idle_since, OLD.last_error, OLD.delete_reason,
           OLD.wipe_method, OLD.hard_cap_warned_at, OLD.provider_instance_id, OLD.repos,
           OLD.ssh_host_key, OLD.ssh_fingerprint, OLD.readiness_checked_at, OLD.readiness_json)
          IS DISTINCT FROM
          (NEW.state, NEW.step, NEW.accrued_usd, NEW.idle_since, NEW.last_error, NEW.delete_reason,
           NEW.wipe_method, NEW.hard_cap_warned_at, NEW.provider_instance_id, NEW.repos,
           NEW.ssh_host_key, NEW.ssh_fingerprint, NEW.readiness_checked_at, NEW.readiness_json) THEN
        -- fleet.DevboxTopic(account): keep the two in step (TestReconcilerNotifiesDevboxTopic).
        PERFORM pg_notify('fleet', 'devbox:' || NEW.account_id);
    END IF;
    RETURN NULL;
END
$$;

-- Keep devbox_proposal_status's existing columns in order and append repos.
CREATE OR REPLACE VIEW devbox_proposal_status WITH (security_invoker = true) AS
SELECT p.id,
       p.account_id,
       p.session_id,
       p.status,
       CASE
           WHEN p.status = 'pending' AND p.expires_at <= now() THEN 'expired'
           ELSE p.status
       END AS effective_status,
       p.provider,
       p.spec_json,
       p.hourly_usd,
       p.est_hours,
       p.est_total_usd,
       p.idle_timeout_min,
       p.hard_lifetime_min,
       p.spend_cap_usd,
       p.trigger_reason,
       p.queued_run_ids,
       p.created_at,
       p.expires_at,
       p.decided_at,
       p.decided_by,
       p.devbox_id,
       coalesce(d.host_name, '') AS devbox_host_name,
       coalesce(d.state, '') AS devbox_state,
       coalesce(d.last_error, '') AS devbox_error,
       p.repos
FROM devbox_proposals p
LEFT JOIN devbox_instances d ON d.id = p.devbox_id;

-- Keep devbox_status's existing columns in order and append repos, SSH identity, readiness report
-- and currently reported repositories from host_repositories.
CREATE OR REPLACE VIEW devbox_status WITH (security_invoker = true) AS
SELECT d.id,
       d.account_id,
       d.host_name,
       d.provider,
       d.hourly_usd,
       d.monthly_usd,
       d.state,
       d.step,
       d.step_at,
       d.created_at,
       d.ready_at,
       d.last_active_at,
       d.idle_since,
       d.idle_timeout_min,
       d.hard_expires_at,
       d.spend_cap_usd,
       d.accrued_usd,
       d.hard_cap_warned_at,
       d.wiping_started_at,
       d.wipe_method,
       d.wipe_verified_at,
       d.deleted_at,
       d.delete_reason,
       d.last_error,
       d.state NOT IN ('deleted', 'failed') AS active,
       coalesce(h.online, false) AS online,
       coalesce(h.availability, '') AS availability,
       coalesce(h.draining, false) AS host_draining,
       coalesce(h.agents, 0) AS agents,
       coalesce(h.running_agents, 0) AS running_agents,
       m.minute,
       coalesce(m.cpus, 0) AS cpus,
       m.cpu_avg_pct,
       m.load1,
       coalesce(m.mem_total, 0) AS mem_total,
       coalesce(m.mem_available_min, 0) AS mem_available_min,
       CASE WHEN m.mem_total > 0
            THEN round((100.0 * (m.mem_total - m.mem_available_min) / m.mem_total)::numeric, 1)::double precision
       END AS mem_used_pct,
       (SELECT count(*) FROM workflow_runs r
         WHERE r.host = d.host_name
           AND r.status IN ('queued', 'finding_project', 'starting', 'running', 'waiting', 'stalled'))::int AS active_runs,
       (SELECT count(*) FROM workflow_run_host_moves mv
         WHERE mv.to_host = d.host_name AND mv.kind = 'burst')::int AS burst_moves,
       d.repos,
       d.ssh_host_key,
       d.ssh_fingerprint,
       d.readiness_json,
       d.readiness_checked_at,
       coalesce((SELECT array_agg(DISTINCT r.directory ORDER BY r.directory)
         FROM host_repositories r WHERE r.host = d.host_name), '{}'::text[]) AS reported_repos
FROM devbox_instances d
LEFT JOIN host_status h ON h.name = d.host_name
LEFT JOIN LATERAL (
    SELECT hm.minute, hm.cpus, hm.cpu_avg_pct, hm.load1, hm.mem_total, hm.mem_available_min
    FROM host_minutes hm
    WHERE hm.host = d.host_name
    ORDER BY hm.minute DESC
    LIMIT 1
) m ON true;

-- Expose each git repository's sanitized origin remote URL from hosts.projects while keeping
-- one row per (host, directory, project) when both hosts.projects and workspaces list the checkout.
CREATE OR REPLACE VIEW host_repositories WITH (security_invoker = true) AS
SELECT host, directory, project, max(origin_url) AS origin_url
FROM (
    SELECT h.name AS host,
           p ->> 'directory' AS directory,
           p ->> 'name' AS project,
           coalesce(p ->> 'originUrl', '') AS origin_url
    FROM hosts h
    CROSS JOIN LATERAL jsonb_array_elements(h.projects) p
    WHERE p ->> 'kind' = 'git' AND coalesce(p ->> 'directory', '') <> ''
    UNION ALL
    SELECT host, project_root AS directory, project, '' AS origin_url
    FROM workspaces
    WHERE project_root <> '' AND kind <> 'directory'
) r
GROUP BY host, directory, project;
