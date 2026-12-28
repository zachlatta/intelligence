-- V2 container burst devbox autoscaling and guarded opt-in auto-approve (internal/devbox).
--
-- Adds runtime ('paseo', 'container', 'both') and target container pool to devbox_proposals and
-- devbox_instances, plus an opt-in auto_approve flag on devbox_spend_limits (default false) so
-- burst devbox proposals strictly within an account's configured spend and max-active limits can
-- be approved automatically with full audit logging.

ALTER TABLE devbox_proposals
    ADD COLUMN runtime text NOT NULL DEFAULT 'paseo' CHECK (runtime IN ('paseo', 'container', 'both')),
    ADD COLUMN pool text NOT NULL DEFAULT '',
    ADD COLUMN auto_approved boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN devbox_proposals.runtime IS 'Runtime mode for the proposed burst host: paseo (V1), container (V2 pool runner) or both';
COMMENT ON COLUMN devbox_proposals.pool IS 'Target V2 container scheduler pool when runtime is container or both; empty for paseo-only proposals';
COMMENT ON COLUMN devbox_proposals.auto_approved IS 'True when approved automatically under the account''s opted-in guarded auto-approve policy';

ALTER TABLE devbox_instances
    ADD COLUMN runtime text NOT NULL DEFAULT 'paseo' CHECK (runtime IN ('paseo', 'container', 'both')),
    ADD COLUMN pool text NOT NULL DEFAULT '';

COMMENT ON COLUMN devbox_instances.runtime IS 'Runtime mode provisioned on the burst host: paseo (V1), container (V2 pool runner) or both';
COMMENT ON COLUMN devbox_instances.pool IS 'Target V2 container scheduler pool when runtime is container or both; empty for paseo-only instances';

ALTER TABLE devbox_spend_limits
    ADD COLUMN auto_approve boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN devbox_spend_limits.auto_approve IS 'Opt-in guarded auto-approve for burst devbox proposals strictly within configured monthly, per-box and active-box limits (default false)';

-- Keep devbox_proposal_status's existing columns in order and append runtime, pool and auto_approved.
CREATE OR REPLACE VIEW devbox_proposal_status WITH (security_invoker = true) AS
SELECT p.id,
       p.account_id,
       p.status,
       CASE WHEN p.status = 'pending' AND p.expires_at <= now() THEN 'expired' ELSE p.status END AS effective_status,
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
       p.repos,
       p.runtime,
       p.pool,
       p.auto_approved
FROM devbox_proposals p
LEFT JOIN devbox_instances d ON d.id = p.devbox_id;

COMMENT ON VIEW devbox_proposal_status IS
    'Burst devbox proposals with live expiry (effective_status), runtime/pool target, auto_approved flag and linked devbox instance state, account-isolated via security_invoker RLS';

-- Keep devbox_status's existing columns in order and append runtime and pool.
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
         FROM host_repositories r WHERE r.host = d.host_name), '{}'::text[]) AS reported_repos,
       d.runtime,
       d.pool
FROM devbox_instances d
LEFT JOIN host_status h ON h.name = d.host_name
LEFT JOIN LATERAL (
    SELECT hm.minute, hm.cpus, hm.cpu_avg_pct, hm.load1, hm.mem_total, hm.mem_available_min
    FROM host_minutes hm
    WHERE hm.host = d.host_name
    ORDER BY hm.minute DESC
    LIMIT 1
) m ON true;

COMMENT ON VIEW devbox_status IS
    'Live burst devbox status, resource usage, readiness, runtime and container pool, account-isolated via security_invoker RLS';

-- Keep devbox_spend_limit_status's existing columns in order and append auto_approve.
CREATE OR REPLACE VIEW devbox_spend_limit_status WITH (security_invoker = true) AS
SELECT a.id AS account_id,
       coalesce(l.monthly_usd, s.monthly_usd) AS monthly_usd,
       coalesce(l.box_usd, s.box_usd) AS box_usd,
       l.monthly_usd AS saved_monthly_usd,
       l.box_usd AS saved_box_usd,
       s.monthly_usd AS server_monthly_usd,
       s.box_usd AS server_box_usd,
       (SELECT coalesce(sum(i.accrued_usd), 0) FROM devbox_instances i
        WHERE i.account_id = a.id
          AND i.created_at >= date_trunc('month', now(), 'UTC')
          AND i.created_at < date_trunc('month', now(), 'UTC') + interval '1 month') AS month_spent_usd,
       l.updated_at,
       l.updated_by,
       coalesce(l.max_active, s.max_active) AS max_active,
       l.max_active AS saved_max_active,
       s.max_active AS server_max_active,
       (SELECT count(*)::int FROM devbox_instances i
        WHERE i.account_id = a.id
          AND i.state IN ('provisioning', 'bootstrapping', 'verifying', 'ready', 'draining')) AS active_now,
       coalesce(l.auto_approve, false) AS auto_approve
FROM accounts a
LEFT JOIN devbox_spend_limits l ON l.account_id = a.id
LEFT JOIN devbox_spend_limit_server s ON true;

COMMENT ON VIEW devbox_spend_limit_status IS
    'Each account''s burst devbox limits in force (saved, else the server''s), its devbox spend this UTC month, how many of its devboxes are active now, and whether guarded auto-approve is enabled';
