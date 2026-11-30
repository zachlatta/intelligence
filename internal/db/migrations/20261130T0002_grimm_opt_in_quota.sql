-- Share a single SQL candidate eligibility, headroom, and recent-suggestion penalty function
-- (eval_plan_candidate) between model_group_candidates and grimm_opt_in_quota so opt-in
-- host-catalog models (such as claude/claude-fable-5-2) are readable via /api/sql and enforce
-- the exact same rules (host connected / paseo_error, thinking, login_incidents, usage_current /
-- usage_pace, Fable/shared/5h gates, workflow_model_suggestions penalty, and Grimm spread penalty)
-- without duplicating SQL logic or slowing query planning.

CREATE OR REPLACE FUNCTION eval_plan_candidate(
    p_account_id bigint,
    p_host text,
    p_provider text,
    p_model text,
    p_thinking text,
    p_login text,
    p_long_window text,
    p_enabled boolean,
    p_eligible_until timestamptz
) RETURNS TABLE (
    penalty numeric,
    remaining_pct double precision,
    last_observed timestamptz,
    resets_at timestamptz,
    expected_remaining_pct numeric,
    score double precision,
    host_auth_status text,
    reason text,
    eligible boolean,
    needs_switch boolean
) LANGUAGE plpgsql STABLE SECURITY INVOKER AS $$
BEGIN
RETURN QUERY
WITH pooled AS (
 SELECT (SELECT count(*) FROM workflow_model_suggestions s
         WHERE s.account_id = p_account_id AND s.provider = p_provider
           AND s.login = p_login
           -- Fable also spends the shared Claude weekly allowance.
           AND (s.long_window = p_long_window OR
                (p_provider = 'claude' AND p_long_window IN ('7d', 'fable/7d')
                 AND s.long_window IN ('7d', 'fable/7d')))
           AND s.created_at > now() - interval '60 minutes'
           -- A later reading shows much of the spend of earlier suggestions.
           AND s.created_at > coalesce((SELECT min(u.last_observed) FROM usage_current u
               WHERE u.provider = p_provider AND u.account = p_login
                 AND (u.window_id = p_long_window OR
                      (p_provider = 'claude' AND p_model LIKE 'claude-fable-%'
                       AND u.window_id IN ('7d', 'fable/7d')))), '-infinity'))
        -- Each charges 2 points of a 5-hour window, and the same work as a share of a
        -- longer one, but at least half a point: a weekly Claude meter moved about 0.15
        -- points per suggestion under a busy fleet.
        * coalesce((SELECT greatest(0.5, 36000.0 / u.window_seconds) FROM usage_current u
                    WHERE u.provider = p_provider AND u.account = p_login AND u.window_id = p_long_window
                      AND u.window_seconds > 0), 2) AS penalty
), inputs AS (
 SELECT m.penalty,
        c.remaining_pct,
        c.last_observed,
        c.resets_at,
        expected.pct AS expected_remaining_pct,
        headroom.remaining_pct - expected.pct - m.penalty AS score,
        coalesce(pha.status, CASE WHEN standing.broken THEN 'broken' ELSE 'inactive' END) AS host_auth_status,
        CASE
          WHEN EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = p_provider AND NOT ps.enabled) THEN 'Provider disabled'
          WHEN NOT p_enabled THEN 'Disabled'
          WHEN p_eligible_until <= now() THEN 'Plan ended'
          WHEN NOT h.connected AND h.paseo_error <> '' THEN 'Host not connected to Paseo'
          WHEN NOT EXISTS (SELECT 1 FROM jsonb_array_elements(h.providers) p
                           WHERE p->>'name' = p_provider AND p->>'available' = 'true') THEN 'Provider unavailable'
          WHEN NOT EXISTS (SELECT 1 FROM provider_models p WHERE p.host = h.name AND p.provider = p_provider
                           AND p.id = p_model AND ((cardinality(p.thinking) = 0 AND p_thinking = '') OR p_thinking = ANY(p.thinking))) THEN 'Model or thinking unavailable'
          WHEN standing.broken THEN 'Login broken'
          WHEN NOT standing.active AND NOT standing.switchable THEN 'Inactive login'
          WHEN c.remaining_pct IS NULL OR c.stale OR up.window_left_pct IS NULL THEN 'Meter unknown or stale'
          WHEN limits.fable AND (shared.remaining_pct IS NULL OR shared.stale OR shared.resets_at IS NULL
                               OR scoped.remaining_pct IS NULL OR scoped.stale OR scoped.resets_at IS NULL) THEN 'Fable or shared weekly meter unknown or stale'
          WHEN headroom.remaining_pct <= 5 THEN 'Quota reserve'
          WHEN EXISTS (SELECT 1 FROM usage_current gate
                       WHERE gate.provider = p_provider AND gate.account = p_login
                         AND gate.window_id <> p_long_window
                         AND ((regexp_replace(gate.window_id, '[^/]+$', '') = regexp_replace(p_long_window, '[^/]+$', '')
                               AND (gate.window_seconds < c.window_seconds OR gate.window_seconds IS NULL))
                              OR (limits.fable AND gate.window_id = '5h'))
                         AND (gate.remaining_pct IS NULL OR gate.stale OR gate.resets_at IS NULL OR gate.remaining_pct <= 5)) THEN 'Short-window quota unavailable'
          WHEN headroom.remaining_pct - m.penalty <= 5 THEN 'Quota reserved for recent suggestions'
          WHEN NOT standing.active THEN 'Needs login switch'
          ELSE '' END AS reason
 FROM pooled m
 JOIN hosts h ON h.name = p_host
 LEFT JOIN plan_host_auth pha ON pha.host = h.name AND pha.provider = p_provider AND pha.account = p_login
 LEFT JOIN usage_current c ON c.provider = p_provider AND c.account = p_login AND c.window_id = p_long_window
 LEFT JOIN usage_pace up ON up.provider = p_provider AND up.account = p_login AND up.window_id = p_long_window
 CROSS JOIN LATERAL (SELECT p_provider = 'claude' AND p_model LIKE 'claude-fable-%' AS fable) limits
 LEFT JOIN usage_current shared ON limits.fable AND shared.provider = p_provider AND shared.account = p_login AND shared.window_id = '7d'
 LEFT JOIN usage_current scoped ON limits.fable AND scoped.provider = p_provider AND scoped.account = p_login AND scoped.window_id = 'fable/7d'
 CROSS JOIN LATERAL (SELECT least(c.remaining_pct, shared.remaining_pct, scoped.remaining_pct) AS remaining_pct) headroom
 CROSS JOIN LATERAL (
   SELECT CASE
     WHEN up.window_left_pct IS NULL THEN NULL
     -- When the plan's eligible_until expires before the window resets, cap the remaining
     -- horizon at eligible_until so expiring quota is spent before the plan ends.
     WHEN p_eligible_until IS NOT NULL AND p_eligible_until < c.resets_at
       THEN 100 * extract(epoch FROM greatest(p_eligible_until - now(), interval '0')) / nullif(c.window_seconds, 0)
     ELSE up.window_left_pct
   END AS pct
 ) expected
 CROSS JOIN LATERAL (SELECT
   coalesce(pha.active, false) AS active,
   coalesce(pha.switchable, false) AS switchable,
   (coalesce(pha.status = 'broken', false)
    OR EXISTS (SELECT 1 FROM login_incidents li WHERE li.host = h.name AND li.provider = p_provider
               AND li.login = p_login AND li.resolved_at IS NULL)) AS broken
 ) standing
)
SELECT inputs.penalty,
       inputs.remaining_pct,
       inputs.last_observed,
       inputs.resets_at,
       inputs.expected_remaining_pct,
       inputs.score,
       inputs.host_auth_status,
       inputs.reason,
       inputs.reason = '' AS eligible,
       inputs.reason = 'Needs login switch' AS needs_switch
FROM inputs;
END;
$$;

CREATE OR REPLACE VIEW model_group_candidates WITH (security_invoker = true) AS
SELECT m.id,
       m.account_id,
       m.group_id,
       m.position,
       m.provider,
       m.model,
       m.thinking,
       m.login,
       m.long_window,
       m.eligible_until,
       m.enabled,
       ev.penalty,
       g.token,
       g.name AS group_name,
       g.revision,
       h.name AS host,
       ev.remaining_pct,
       ev.last_observed,
       ev.resets_at,
       ev.expected_remaining_pct,
       ev.score,
       ev.host_auth_status,
       ev.reason,
       ev.eligible,
       ev.needs_switch
FROM model_group_members m
JOIN model_groups g ON g.id = m.group_id AND g.account_id = m.account_id AND g.deleted_at IS NULL
JOIN host_keys k ON k.account_id = m.account_id
JOIN hosts h ON h.name = k.host
CROSS JOIN LATERAL eval_plan_candidate(
    m.account_id, h.name, m.provider, m.model, m.thinking, m.login, m.long_window, m.enabled, m.eligible_until
) ev;

-- Opt-in host-catalog models (reported on the session host in provider_models and not in any
-- active model group for the session's account), evaluated with the same eval_plan_candidate
-- rules and Grimm live-worker spread penalty as grimm_quota.
CREATE OR REPLACE VIEW grimm_opt_in_quota WITH (security_invoker = true) AS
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
    SELECT DISTINCT ON (pm.provider, pm.id, opt.thinking, opt.login, opt.long_window)
           pm.provider,
           pm.id AS model,
           opt.thinking,
           opt.login,
           opt.long_window,
           ev.remaining_pct,
           ev.resets_at,
           ev.last_observed,
           ev.score,
           ev.expected_remaining_pct,
           ev.eligible,
           ev.reason,
           ev.needs_switch,
           ev.host_auth_status
    FROM provider_models pm
    LEFT JOIN LATERAL (
        SELECT DISTINCT us.account
        FROM usage_sources us
        WHERE us.host = s.host AND us.provider = pm.provider AND us.account <> ''
    ) src ON true
    CROSS JOIN LATERAL (
        SELECT CASE
                 WHEN cardinality(pm.thinking) = 0 THEN ''
                 WHEN pm.default_thinking = ANY(pm.thinking) THEN pm.default_thinking
                 ELSE pm.thinking[1]
               END AS thinking,
               coalesce(src.account, '') AS login,
               CASE
                 WHEN pm.provider = 'claude' AND pm.id LIKE 'claude-fable-%' THEN 'fable/7d'
                 WHEN pm.provider = 'antigravity' AND lower(pm.id) LIKE '%gemini%' THEN 'gemini/7d'
                 WHEN pm.provider = 'antigravity' THEN 'claude-gpt/7d'
                 ELSE '7d'
               END AS long_window
    ) opt
    CROSS JOIN LATERAL eval_plan_candidate(
        s.account_id, s.host, pm.provider, pm.id, opt.thinking, opt.login, opt.long_window, true, NULL::timestamptz
    ) ev
    WHERE pm.host = s.host
      AND NOT EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = pm.provider AND NOT ps.enabled)
      AND pm.provider NOT IN ('copilot', 'opencode', 'pi', 'omp')
      AND NOT EXISTS (
          SELECT 1 FROM model_group_members mgm
          JOIN model_groups mg ON mg.id = mgm.group_id AND mg.account_id = mgm.account_id AND mg.deleted_at IS NULL
          WHERE mgm.account_id = s.account_id AND mgm.provider = pm.provider AND mgm.model = pm.id
      )
    ORDER BY pm.provider, pm.id, opt.thinking, opt.login, opt.long_window, ev.eligible DESC, ev.score DESC NULLS LAST
) c
CROSS JOIN LATERAL (
    SELECT count(*)::int AS n FROM grimm_workers w
    WHERE w.session_id = s.id AND w.status IN ('starting', 'running', 'idle')
      AND w.provider = c.provider AND w.login = c.login AND w.long_window = c.long_window
) live;
