-- Cap each fourteen-day p85 estimate by the median of the five most recent
-- succeeded runs in that group once at least five runs exist. A single high
-- outlier or fix run that benchmarked the old baseline no longer holds the
-- estimate high for the next four runs: once three of the last five runs are
-- low, the estimate follows them, while 1-2 light runs cannot drop a genuinely
-- heavy repo's estimate and sparse histories (< 5 runs) keep p85.
CREATE OR REPLACE VIEW workflow_memory_estimate WITH (security_invoker = true) AS
WITH recent AS (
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

COMMENT ON VIEW workflow_memory_estimate IS 'Fourteen-day continuous p85 capped by the median of the 5 most recent succeeded runs when at least 5 runs exist; repo null means the workflow across repositories; workflow_id null means the repository across workflows';

-- Refresh unfinished selected runs; completed runs keep their charged estimate.
UPDATE workflow_runs r SET estimated_memory_bytes = coalesce(
    (SELECT estimated_memory_bytes FROM workflow_memory_estimate m WHERE m.account_id=r.account_id AND m.host=r.host AND m.workflow_id=r.workflow_id AND m.repo=r.repo),
    (SELECT estimated_memory_bytes FROM workflow_memory_estimate_history m WHERE m.account_id=r.account_id AND m.host=r.host AND m.workflow_id=r.workflow_id AND m.repo=r.repo),
    (SELECT estimated_memory_bytes FROM workflow_memory_estimate m WHERE m.account_id=r.account_id AND m.host=r.host AND m.workflow_id=r.workflow_id AND m.repo IS NULL),
    (SELECT estimated_memory_bytes FROM workflow_memory_estimate_history m WHERE m.account_id=r.account_id AND m.host=r.host AND m.workflow_id=r.workflow_id AND m.repo IS NULL),
    (SELECT estimated_memory_bytes FROM workflow_memory_estimate m WHERE m.account_id=r.account_id AND m.host=r.host AND m.workflow_id IS NULL AND m.repo=r.repo),
    (SELECT estimated_memory_bytes FROM workflow_memory_estimate_history m WHERE m.account_id=r.account_id AND m.host=r.host AND m.workflow_id IS NULL AND m.repo=r.repo), 4294967296)
WHERE r.status NOT IN ('succeeded','failed','canceled') AND r.project_selected;
