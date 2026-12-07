-- Make the memory estimate views answer a filtered question from the matching runs alone. Each
-- run's estimate (repositoryMemory) reads them eight times, filtered to one host, workflow and
-- repository, and each read aggregated every run's agent minutes first: 2.6 s per run start in
-- production, also inside a host's queue lock. The views keep their columns and their answers.

-- A run's peak, from that run's own agent minutes: a filter on run_id (or a join to a filtered
-- set of runs) reaches agent_minutes through its primary key. Runs without minutes have no row.
CREATE OR REPLACE VIEW workflow_run_memory WITH (security_invoker = true) AS
SELECT r.id AS run_id, p.peak_memory_bytes
FROM workflow_runs r
CROSS JOIN LATERAL (
    SELECT max(minutes.memory_bytes)::bigint AS peak_memory_bytes
    FROM (
        SELECT sum(m.mem_max) AS memory_bytes
        FROM workflow_run_agents h
        JOIN agent_minutes m ON m.host = h.host AND m.agent_id = h.agent_id
        WHERE h.run_id = r.id
          AND m.minute >= date_trunc('minute', r.created_at)
          AND (r.finished_at IS NULL OR m.minute <= r.finished_at)
        GROUP BY m.minute
    ) minutes
    HAVING count(*) > 0
) p;

COMMENT ON VIEW workflow_run_memory IS 'Each run''s peak memory: the most its agents (workers included) used together in one minute; runs without agent minutes have no row';

-- recent is inlined into each grouping, so a filter on a grouping's columns reaches workflow_runs.
CREATE OR REPLACE VIEW workflow_memory_estimate WITH (security_invoker = true) AS
WITH recent AS NOT MATERIALIZED (
    SELECT r.account_id, r.host, r.workflow_id, r.repo, r.finished_at, r.id, m.peak_memory_bytes
    FROM workflow_runs r JOIN workflow_run_memory m ON m.run_id = r.id
    WHERE r.status = 'succeeded' AND r.finished_at >= CURRENT_TIMESTAMP - interval '14 days'
        AND r.finished_at <= CURRENT_TIMESTAMP
        AND r.project_selected AND r.repo <> '' AND m.peak_memory_bytes > 0
),
by_wf_repo AS (
    SELECT account_id, host, workflow_id, repo, peak_memory_bytes,
        row_number() OVER (PARTITION BY account_id, host, workflow_id, repo ORDER BY finished_at DESC, id DESC) AS rn
    FROM recent
),
by_repo AS (
    SELECT account_id, host, repo, peak_memory_bytes,
        row_number() OVER (PARTITION BY account_id, host, repo ORDER BY finished_at DESC, id DESC) AS rn
    FROM recent
),
by_wf AS (
    SELECT account_id, host, workflow_id, peak_memory_bytes,
        row_number() OVER (PARTITION BY account_id, host, workflow_id ORDER BY finished_at DESC, id DESC) AS rn
    FROM recent
)
SELECT account_id, host, workflow_id, repo, count(*) AS observed_runs,
    CASE
        WHEN count(*) >= 5 THEN greatest(1073741824, least(
            ceil(percentile_cont(0.85) WITHIN GROUP (ORDER BY peak_memory_bytes)),
            ceil(percentile_cont(0.50) WITHIN GROUP (ORDER BY peak_memory_bytes) FILTER (WHERE rn <= 5))
        ))::bigint
        ELSE greatest(1073741824,
            ceil(percentile_cont(0.85) WITHIN GROUP (ORDER BY peak_memory_bytes))
        )::bigint
    END AS estimated_memory_bytes
FROM by_wf_repo
GROUP BY account_id, host, workflow_id, repo
UNION ALL
SELECT account_id, host, NULL::uuid AS workflow_id, repo, count(*) AS observed_runs,
    CASE
        WHEN count(*) >= 5 THEN greatest(1073741824, least(
            ceil(percentile_cont(0.85) WITHIN GROUP (ORDER BY peak_memory_bytes)),
            ceil(percentile_cont(0.50) WITHIN GROUP (ORDER BY peak_memory_bytes) FILTER (WHERE rn <= 5))
        ))::bigint
        ELSE greatest(1073741824,
            ceil(percentile_cont(0.85) WITHIN GROUP (ORDER BY peak_memory_bytes))
        )::bigint
    END AS estimated_memory_bytes
FROM by_repo
GROUP BY account_id, host, repo
UNION ALL
SELECT account_id, host, workflow_id, NULL::text AS repo, count(*) AS observed_runs,
    CASE
        WHEN count(*) >= 5 THEN greatest(1073741824, least(
            ceil(percentile_cont(0.85) WITHIN GROUP (ORDER BY peak_memory_bytes)),
            ceil(percentile_cont(0.50) WITHIN GROUP (ORDER BY peak_memory_bytes) FILTER (WHERE rn <= 5))
        ))::bigint
        ELSE greatest(1073741824,
            ceil(percentile_cont(0.85) WITHIN GROUP (ORDER BY peak_memory_bytes))
        )::bigint
    END AS estimated_memory_bytes
FROM by_wf
GROUP BY account_id, host, workflow_id;

-- The same three groupings as before, one branch each: a filter on workflow_id or repo cannot
-- pass below GROUPING SETS, where those columns are null in some sets.
CREATE OR REPLACE VIEW workflow_memory_estimate_history WITH (security_invoker = true) AS
WITH runs AS NOT MATERIALIZED (
    SELECT r.account_id, r.host, r.workflow_id, r.repo, m.peak_memory_bytes
    FROM workflow_runs r JOIN workflow_run_memory m ON m.run_id = r.id
    WHERE r.status = 'succeeded' AND r.finished_at >= CURRENT_TIMESTAMP - interval '90 days'
        AND r.finished_at <= CURRENT_TIMESTAMP
        AND r.project_selected AND r.repo <> '' AND m.peak_memory_bytes > 0
)
SELECT account_id, host, workflow_id, repo, count(*) AS observed_runs,
    greatest(1073741824, ceil(percentile_cont(0.85) WITHIN GROUP (ORDER BY peak_memory_bytes)))::bigint
        AS estimated_memory_bytes
FROM runs GROUP BY account_id, host, workflow_id, repo
UNION ALL
SELECT account_id, host, NULL::uuid, repo, count(*),
    greatest(1073741824, ceil(percentile_cont(0.85) WITHIN GROUP (ORDER BY peak_memory_bytes)))::bigint
FROM runs GROUP BY account_id, host, repo
UNION ALL
SELECT account_id, host, workflow_id, NULL::text, count(*),
    greatest(1073741824, ceil(percentile_cont(0.85) WITHIN GROUP (ORDER BY peak_memory_bytes)))::bigint
FROM runs GROUP BY account_id, host, workflow_id;
