-- Two views that agents read answered in seconds. Both keep their columns and rows.

-- A CASE in the WHERE kept Postgres from using an index, so each token's use was summed from every
-- request the gateway ever had. Each of the two sums now reads its own requests. run_gateway_budgets
-- reads this view and is faster with it.
CREATE OR REPLACE VIEW gateway_token_budgets WITH (security_invoker = true) AS
SELECT d.id AS credential_id,
       d.account_id,
       rc.run_id,
       d.host,
       CASE WHEN rc.run_id IS NOT NULL THEN 'run' ELSE 'credential' END AS scope,
       d.cap_tokens,
       d.cap_source,
       u.tokens AS used_tokens,
       CASE WHEN d.cap_tokens IS NOT NULL THEN greatest(d.cap_tokens - u.tokens, 0) END AS remaining_tokens,
       CASE WHEN d.cap_tokens IS NOT NULL THEN round(u.tokens::numeric / d.cap_tokens, 4) END AS used_fraction,
       coalesce(u.tokens >= d.cap_tokens, false) AS over_cap,
       d.cap_exceeded_at,
       d.minted_at,
       d.expires_at,
       d.revoked_at
FROM derived_credentials d
LEFT JOIN run_credentials rc ON rc.id = d.run_credential_id
CROSS JOIN LATERAL (
    SELECT coalesce(CASE WHEN rc.run_id IS NOT NULL THEN (
        SELECT sum(g.input_tokens + g.cache_write_tokens + g.cache_read_tokens + g.output_tokens)
        FROM gateway_requests g WHERE g.run_id = rc.run_id
    ) ELSE (
        SELECT sum(g.input_tokens + g.cache_write_tokens + g.cache_read_tokens + g.output_tokens)
        FROM gateway_requests g WHERE g.credential_id = d.id
    ) END, 0)::bigint AS tokens
) u
WHERE d.kind = 'gateway';

-- It grouped by the run's whole workflow definition, which Postgres unpacked and compared for every
-- visit of every run. It now adds up each run's own visits, and reads the definition for the titles.
-- run_id is workflow_runs' own, so that a filter or join on it leaves runs out before their visits are read.
CREATE OR REPLACE VIEW workflow_run_step_times WITH (security_invoker = true) AS
SELECT r.id AS run_id, t.account_id, t.step,
    coalesce(v.definition -> 'steps' -> t.step ->> 'id', '') AS step_id,
    coalesce(v.definition -> 'steps' -> t.step ->> 'title', '') AS title,
    t.visits, t.time_spent, t.current
FROM workflow_runs r
JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
CROSS JOIN LATERAL (
    SELECT s.account_id, s.step,
        count(*)::integer AS visits,
        sum(coalesce(s.ended_at, now()) - s.started_at) AS time_spent,
        bool_or(s.ended_at IS NULL) AS current
    FROM workflow_run_step_visits s
    WHERE s.run_id = r.id
    GROUP BY s.account_id, s.step
) t;
