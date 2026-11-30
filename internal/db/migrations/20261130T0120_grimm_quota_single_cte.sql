-- Rewrite grimm_quota to share a single materialized usage_current CTE while keeping a
-- per-session lateral filtered to s.account_id and s.host, so per-session production queries
-- (WHERE session_id = $1) only evaluate candidates for that session's account and host while
-- evaluating usage_current once. Exact column and semantic parity.

CREATE OR REPLACE VIEW grimm_quota WITH (security_invoker = true) AS
WITH cur AS MATERIALIZED (
    SELECT * FROM usage_current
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
       live.n AS live_workers,
       15.0 * live.n AS spread_penalty,
       c.score - 15.0 * live.n AS score,
       c.eligible,
       c.reason,
       c.needs_switch,
       c.host_auth_status
FROM grimm_sessions s
CROSS JOIN LATERAL (
    SELECT DISTINCT ON (inputs.provider, inputs.model, inputs.thinking, inputs.login, inputs.long_window)
           inputs.provider,
           inputs.model,
           inputs.thinking,
           inputs.login,
           inputs.long_window,
           inputs.remaining_pct,
           inputs.resets_at,
           inputs.last_observed,
           inputs.score,
           inputs.expected_remaining_pct,
           inputs.reason = '' AS eligible,
           inputs.reason,
           inputs.reason = 'Needs login switch' AS needs_switch,
           inputs.host_auth_status
    FROM (
        SELECT m.provider,
               m.model,
               m.thinking,
               m.login,
               m.long_window,
               c.remaining_pct,
               c.last_observed,
               c.resets_at,
               expected.pct AS expected_remaining_pct,
               headroom.remaining_pct - expected.pct - pen.penalty AS score,
               coalesce(pha.status, CASE WHEN standing.broken THEN 'broken' ELSE 'inactive' END) AS host_auth_status,
               CASE
                 WHEN EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = m.provider AND NOT ps.enabled) THEN 'Provider disabled'
                 WHEN NOT m.enabled THEN 'Disabled'
                 WHEN m.eligible_until <= now() THEN 'Plan ended'
                 WHEN NOT h.connected AND h.paseo_error <> '' THEN 'Host not connected to Paseo'
                 WHEN NOT EXISTS (SELECT 1 FROM jsonb_array_elements(h.providers) p
                                  WHERE p->>'name' = m.provider AND p->>'available' = 'true') THEN 'Provider unavailable'
                 WHEN NOT EXISTS (SELECT 1 FROM provider_models p WHERE p.host = h.name AND p.provider = m.provider
                                  AND p.id = m.model AND ((cardinality(p.thinking) = 0 AND m.thinking = '') OR m.thinking = ANY(p.thinking))) THEN 'Model or thinking unavailable'
                 WHEN standing.broken THEN 'Login broken'
                 WHEN NOT standing.active AND NOT standing.switchable THEN 'Inactive login'
                 WHEN c.remaining_pct IS NULL OR c.stale OR up.window_left_pct IS NULL THEN 'Meter unknown or stale'
                 WHEN limits.fable AND (shared.remaining_pct IS NULL OR shared.stale OR shared.resets_at IS NULL
                                      OR scoped.remaining_pct IS NULL OR scoped.stale OR scoped.resets_at IS NULL) THEN 'Fable or shared weekly meter unknown or stale'
                 WHEN headroom.remaining_pct <= 5 THEN 'Quota reserve'
                 WHEN EXISTS (SELECT 1 FROM cur gate
                              WHERE gate.provider = m.provider AND gate.account = m.login
                                AND gate.window_id <> m.long_window
                                AND ((regexp_replace(gate.window_id, '[^/]+$', '') = regexp_replace(m.long_window, '[^/]+$', '')
                                      AND (gate.window_seconds < c.window_seconds OR gate.window_seconds IS NULL))
                                     OR (limits.fable AND gate.window_id = '5h'))
                                AND (gate.remaining_pct IS NULL OR gate.stale OR gate.resets_at IS NULL OR gate.remaining_pct <= 5)) THEN 'Short-window quota unavailable'
                 WHEN headroom.remaining_pct - pen.penalty <= 5 THEN 'Quota reserved for recent suggestions'
                 WHEN NOT standing.active THEN 'Needs login switch'
                 ELSE '' END AS reason
        FROM host_keys k
        JOIN hosts h ON h.name = k.host
        JOIN model_groups g ON g.account_id = k.account_id AND g.deleted_at IS NULL
        JOIN model_group_members m ON m.group_id = g.id AND m.account_id = g.account_id
        CROSS JOIN LATERAL (
            SELECT (SELECT count(*) FROM workflow_model_suggestions ws
                    WHERE ws.account_id = m.account_id AND ws.provider = m.provider
                      AND ws.login = m.login
                      AND (ws.long_window = m.long_window OR
                           (m.provider = 'claude' AND m.long_window IN ('7d', 'fable/7d')
                            AND ws.long_window IN ('7d', 'fable/7d')))
                      AND ws.created_at > now() - interval '60 minutes'
                      AND ws.created_at > coalesce((SELECT min(u.last_observed) FROM cur u
                          WHERE u.provider = m.provider AND u.account = m.login
                            AND (u.window_id = m.long_window OR
                                 (m.provider = 'claude' AND m.model LIKE 'claude-fable-%'
                                  AND u.window_id IN ('7d', 'fable/7d')))), '-infinity'))
                   * coalesce((SELECT greatest(0.5, 36000.0 / u.window_seconds) FROM cur u
                               WHERE u.provider = m.provider AND u.account = m.login AND u.window_id = m.long_window
                                 AND u.window_seconds > 0), 2) AS penalty
        ) pen
        LEFT JOIN plan_host_auth pha ON pha.host = h.name AND pha.provider = m.provider AND pha.account = m.login
        LEFT JOIN cur c ON c.provider = m.provider AND c.account = m.login AND c.window_id = m.long_window
        LEFT JOIN LATERAL (
            SELECT r.resets_at, r.last_observed, r.used_pct
            FROM usage_readings r
            WHERE c.provider IS NOT NULL
              AND c.window_seconds > 0 AND c.resets_at IS NOT NULL AND NOT c.elapsed
              AND r.provider = c.provider AND r.account = c.account AND r.window_id = c.window_id
              AND r.last_observed < c.last_observed
            ORDER BY r.first_observed DESC LIMIT 1
        ) prior ON true
        CROSS JOIN LATERAL (
            SELECT CASE
                WHEN c.provider IS NULL OR c.window_seconds IS NULL OR c.window_seconds <= 0 OR c.resets_at IS NULL OR c.elapsed
                  THEN NULL::numeric
                WHEN c.used_pct > 0 AND prior.used_pct > 0
                  AND extract(epoch FROM c.resets_at - c.last_observed) < c.window_seconds - 60
                  AND extract(epoch FROM prior.resets_at - prior.last_observed) < c.window_seconds - 60
                  AND prior.last_observed >= c.last_observed - interval '15 minutes'
                  AND prior.resets_at > c.last_observed
                  AND c.resets_at > prior.resets_at + interval '1 minute'
                THEN 0::numeric
                ELSE 100 * extract(epoch FROM greatest(c.resets_at - now(), interval '0')) / c.window_seconds
            END AS window_left_pct
        ) up
        CROSS JOIN LATERAL (SELECT m.provider = 'claude' AND m.model LIKE 'claude-fable-%' AS fable) limits
        LEFT JOIN cur shared ON limits.fable AND shared.provider = m.provider AND shared.account = m.login AND shared.window_id = '7d'
        LEFT JOIN cur scoped ON limits.fable AND scoped.provider = m.provider AND scoped.account = m.login AND scoped.window_id = 'fable/7d'
        CROSS JOIN LATERAL (SELECT least(c.remaining_pct, shared.remaining_pct, scoped.remaining_pct) AS remaining_pct) headroom
        CROSS JOIN LATERAL (
            SELECT CASE
                WHEN up.window_left_pct IS NULL THEN NULL
                WHEN m.eligible_until IS NOT NULL AND m.eligible_until < c.resets_at
                  THEN 100 * extract(epoch FROM greatest(m.eligible_until - now(), interval '0')) / nullif(c.window_seconds, 0)
                ELSE up.window_left_pct
            END AS pct
        ) expected
        CROSS JOIN LATERAL (SELECT
            coalesce(pha.active, false) AS active,
            coalesce(pha.switchable, false) AS switchable,
            (coalesce(pha.status = 'broken', false)
             OR EXISTS (SELECT 1 FROM login_incidents li WHERE li.host = h.name AND li.provider = m.provider
                        AND li.login = m.login AND li.resolved_at IS NULL)) AS broken
        ) standing
        WHERE k.account_id = s.account_id
          AND k.host = s.host
          AND NOT EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = m.provider AND NOT ps.enabled)
          AND m.provider NOT IN ('copilot', 'opencode', 'pi', 'omp')
    ) inputs
    ORDER BY inputs.provider, inputs.model, inputs.thinking, inputs.login, inputs.long_window,
             (inputs.reason = '') DESC, inputs.score DESC NULLS LAST
) c
CROSS JOIN LATERAL (
    SELECT count(*)::int AS n FROM grimm_workers w
    WHERE w.session_id = s.id AND w.status IN ('starting', 'running', 'idle')
      AND w.provider = c.provider AND w.login = c.login AND w.long_window = c.long_window
) live;
