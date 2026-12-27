-- The mean beside the p95 of what a workflow's runs use (workflow_cpu_estimate, 20261224T0249). Runs that go
-- together do not all come to their p95 at once, so the queue's dynamic check charges most of them the mean
-- (internal/workflow/dynamic.go). One more column at the end of the same view, over the same runs: a server from
-- before it reads the view as before.
CREATE OR REPLACE VIEW workflow_cpu_estimate WITH (security_invoker = true) AS
SELECT r.account_id, r.workflow_id, count(*) AS observed_runs,
    percentile_cont(0.95) WITHIN GROUP (ORDER BY c.cores) AS p95_cores,
    avg(c.cores) AS mean_cores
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

COMMENT ON VIEW workflow_cpu_estimate IS 'Each workflow''s measured CPU: the p95 (p95_cores) and the mean (mean_cores), across its runs that succeeded in the last 14 days, of the cores a run''s agents used together on average';
