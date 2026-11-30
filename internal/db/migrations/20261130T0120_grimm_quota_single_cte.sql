-- Rewrite grimm_quota to evaluate model_group_candidates (and its single usage_current CTE)
-- once per query and aggregate live grimm_workers once instead of running correlated lateral
-- subqueries per session and candidate row. Exact column and semantic parity.

CREATE OR REPLACE VIEW grimm_quota WITH (security_invoker = true) AS
WITH candidates AS (
    SELECT DISTINCT ON (c.account_id, c.host, c.provider, c.model, c.thinking, c.login, c.long_window)
           c.account_id,
           c.host,
           c.provider,
           c.model,
           c.thinking,
           c.login,
           c.long_window,
           c.remaining_pct,
           c.resets_at,
           c.last_observed,
           c.score,
           c.expected_remaining_pct,
           c.eligible,
           c.reason,
           c.needs_switch,
           c.host_auth_status
    FROM model_group_candidates c
    WHERE NOT EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = c.provider AND NOT ps.enabled)
      AND c.provider NOT IN ('copilot', 'opencode', 'pi', 'omp')
    ORDER BY c.account_id, c.host, c.provider, c.model, c.thinking, c.login, c.long_window,
             c.eligible DESC, c.score DESC NULLS LAST
), live AS (
    SELECT w.session_id, w.provider, w.login, w.long_window, count(*)::int AS n
    FROM grimm_workers w
    WHERE w.status IN ('starting', 'running', 'idle')
    GROUP BY w.session_id, w.provider, w.login, w.long_window
)
SELECT s.id AS session_id,
       c.provider,
       c.model,
       c.thinking,
       c.login,
       c.long_window,
       c.remaining_pct,
       c.resets_at,
       c.last_observed,
       c.score AS raw_score,
       c.expected_remaining_pct,
       coalesce(live.n, 0) AS live_workers,
       15.0 * coalesce(live.n, 0) AS spread_penalty,
       c.score - 15.0 * coalesce(live.n, 0) AS score,
       c.eligible,
       c.reason,
       c.needs_switch,
       c.host_auth_status
FROM grimm_sessions s
JOIN candidates c ON c.account_id = s.account_id AND c.host = s.host
LEFT JOIN live ON live.session_id = s.id
              AND live.provider = c.provider
              AND live.login = c.login
              AND live.long_window = c.long_window;
