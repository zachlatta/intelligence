-- The CPU a workflow's runs use, measured from their own agents (agent_minutes), instead of
-- host_run_footprint's straight-line fit of a whole host's load against how many runs were going,
-- which charged a small scheduled job as much as a build. The queue projects a host's load with it
-- and lets a measured-light workflow start past the default CPU and load limits
-- (internal/workflow/queue.go).
--
-- A run's cores: the CPU time its agents (workers included) used together, averaged over the minutes
-- they were measured in while it ran. As for memory estimates, only runs that succeeded count.
CREATE VIEW workflow_cpu_estimate WITH (security_invoker = true) AS
SELECT r.account_id, r.workflow_id, count(*) AS observed_runs,
    percentile_cont(0.95) WITHIN GROUP (ORDER BY c.cores) AS p95_cores
FROM workflow_runs r
CROSS JOIN LATERAL (
    SELECT sum(m.cpu_seconds::float8) / (60 * count(DISTINCT m.minute)) AS cores
    FROM workflow_run_agents h
    JOIN agent_minutes m ON m.host = h.host AND m.agent_id = h.agent_id
    WHERE h.run_id = r.id AND m.cpu_seconds IS NOT NULL
      AND m.minute >= date_trunc('minute', r.created_at) AND m.minute <= r.finished_at
    HAVING count(*) > 0
) c
WHERE r.status = 'succeeded' AND r.finished_at >= CURRENT_TIMESTAMP - interval '14 days'
  AND r.finished_at <= CURRENT_TIMESTAMP
GROUP BY r.account_id, r.workflow_id;

COMMENT ON VIEW workflow_cpu_estimate IS 'Each workflow''s measured CPU: the p95, across its runs that succeeded in the last 14 days, of the cores a run''s agents used together on average';

-- host_run_footprint stays for one release, though this server no longer reads it. A server from
-- before this migration reads it for every queue decision, and going back to an older image does not
-- undo migrations: with the view in place, a rolling deploy or a rollback needs no downtime and no
-- SQL by hand. A follow-up migration drops it.
