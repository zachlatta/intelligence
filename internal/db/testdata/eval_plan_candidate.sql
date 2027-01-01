-- What makes a member of a model group eligible, written for one member at a time. TestModelGroupCandidatesMatchesReference
-- holds the view model_group_candidates, which reads them all at once, to it.
CREATE FUNCTION eval_plan_candidate(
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
          WHEN EXISTS (SELECT 1 FROM settings ps WHERE ps.account_id IS NULL AND ps.scope = 'provider' AND ps.key = p_provider AND NOT (ps.value->>'enabled')::boolean) THEN 'Provider disabled'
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
