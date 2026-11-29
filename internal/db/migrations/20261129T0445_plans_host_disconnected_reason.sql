-- Distinguish a host disconnected from its Paseo daemon from a genuinely unavailable provider
-- in model_group_candidates (and therefore grimm_quota), since hosts.providers is now preserved
-- across transient Paseo reconnects.

CREATE OR REPLACE VIEW model_group_candidates WITH (security_invoker = true) AS
WITH pooled AS (
 SELECT m.*, (SELECT count(*) FROM workflow_model_suggestions s
                  WHERE s.account_id=m.account_id AND s.provider=m.provider
                    AND s.login=m.login
                    -- Fable also spends the shared Claude weekly allowance.
                    AND (s.long_window=m.long_window OR
                         (m.provider='claude' AND m.long_window IN ('7d','fable/7d')
                          AND s.long_window IN ('7d','fable/7d')))
                    AND s.created_at > now() - interval '60 minutes'
                    -- A later reading shows much of the spend of earlier suggestions.
                    AND s.created_at > coalesce((SELECT min(u.last_observed) FROM usage_current u
                        WHERE u.provider=m.provider AND u.account=m.login
                          AND (u.window_id=m.long_window OR
                               (m.provider='claude' AND m.model LIKE 'claude-fable-%'
                                AND u.window_id IN ('7d','fable/7d')))), '-infinity'))
        -- Each charges 2 points of a 5-hour window, and the same work as a share of a
        -- longer one, but at least half a point: a weekly Claude meter moved about 0.15
        -- points per suggestion under a busy fleet.
        * coalesce((SELECT greatest(0.5, 36000.0 / u.window_seconds) FROM usage_current u
                    WHERE u.provider=m.provider AND u.account=m.login AND u.window_id=m.long_window
                      AND u.window_seconds > 0), 2) AS penalty
 FROM model_group_members m
), inputs AS (
 SELECT m.*, g.token, g.name AS group_name, g.revision, h.name AS host,
        c.remaining_pct, c.last_observed, c.resets_at,
        expected.pct AS expected_remaining_pct,
        headroom.remaining_pct - expected.pct - m.penalty AS score,
        coalesce(pha.status, CASE WHEN standing.broken THEN 'broken' ELSE 'inactive' END) AS host_auth_status,
        CASE
          WHEN EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider=m.provider AND NOT ps.enabled) THEN 'Provider disabled'
          WHEN NOT m.enabled THEN 'Disabled'
          WHEN m.eligible_until <= now() THEN 'Plan ended'
          WHEN NOT h.connected AND h.paseo_error <> '' THEN 'Host not connected to Paseo'
          WHEN NOT EXISTS (SELECT 1 FROM jsonb_array_elements(h.providers) p
                           WHERE p->>'name'=m.provider AND p->>'available'='true') THEN 'Provider unavailable'
          WHEN NOT EXISTS (SELECT 1 FROM provider_models p WHERE p.host=h.name AND p.provider=m.provider
                           AND p.id=m.model AND ((cardinality(p.thinking)=0 AND m.thinking='') OR m.thinking=ANY(p.thinking))) THEN 'Model or thinking unavailable'
          WHEN standing.broken THEN 'Login broken'
          WHEN NOT standing.active AND NOT standing.switchable THEN 'Inactive login'
          WHEN c.remaining_pct IS NULL OR c.stale OR up.window_left_pct IS NULL THEN 'Meter unknown or stale'
          WHEN limits.fable AND (shared.remaining_pct IS NULL OR shared.stale OR shared.resets_at IS NULL
                               OR scoped.remaining_pct IS NULL OR scoped.stale OR scoped.resets_at IS NULL) THEN 'Fable or shared weekly meter unknown or stale'
          WHEN headroom.remaining_pct <= 5 THEN 'Quota reserve'
          WHEN EXISTS (SELECT 1 FROM usage_current gate
                       WHERE gate.provider=m.provider AND gate.account=m.login
                         AND gate.window_id<>m.long_window
                         AND ((regexp_replace(gate.window_id,'[^/]+$','')=regexp_replace(m.long_window,'[^/]+$','')
                               AND (gate.window_seconds<c.window_seconds OR gate.window_seconds IS NULL))
                              OR (limits.fable AND gate.window_id='5h'))
                         AND (gate.remaining_pct IS NULL OR gate.stale OR gate.resets_at IS NULL OR gate.remaining_pct<=5)) THEN 'Short-window quota unavailable'
          WHEN headroom.remaining_pct - m.penalty <= 5 THEN 'Quota reserved for recent suggestions'
          WHEN NOT standing.active THEN 'Needs login switch'
          ELSE '' END AS reason
 FROM pooled m JOIN model_groups g ON g.id=m.group_id AND g.account_id=m.account_id AND g.deleted_at IS NULL
 JOIN host_keys k ON k.account_id=m.account_id JOIN hosts h ON h.name=k.host
 LEFT JOIN plan_host_auth pha ON pha.host=h.name AND pha.provider=m.provider AND pha.account=m.login
 LEFT JOIN usage_current c ON c.provider=m.provider AND c.account=m.login AND c.window_id=m.long_window
 LEFT JOIN usage_pace up ON up.provider=m.provider AND up.account=m.login AND up.window_id=m.long_window
 CROSS JOIN LATERAL (SELECT m.provider='claude' AND m.model LIKE 'claude-fable-%' AS fable) limits
 LEFT JOIN usage_current shared ON limits.fable AND shared.provider=m.provider AND shared.account=m.login AND shared.window_id='7d'
 LEFT JOIN usage_current scoped ON limits.fable AND scoped.provider=m.provider AND scoped.account=m.login AND scoped.window_id='fable/7d'
 CROSS JOIN LATERAL (SELECT least(c.remaining_pct, shared.remaining_pct, scoped.remaining_pct) AS remaining_pct) headroom
 CROSS JOIN LATERAL (
   SELECT CASE
     WHEN up.window_left_pct IS NULL THEN NULL
     -- When the plan's eligible_until expires before the window resets, cap the remaining
     -- horizon at eligible_until so expiring quota is spent before the plan ends.
     WHEN m.eligible_until IS NOT NULL AND m.eligible_until < c.resets_at
       THEN 100 * extract(epoch FROM greatest(m.eligible_until - now(), interval '0')) / nullif(c.window_seconds, 0)
     ELSE up.window_left_pct
   END AS pct
 ) expected
 CROSS JOIN LATERAL (SELECT
   coalesce(pha.active, false) AS active,
   coalesce(pha.switchable, false) AS switchable,
   (coalesce(pha.status = 'broken', false)
    OR EXISTS (SELECT 1 FROM login_incidents li WHERE li.host=h.name AND li.provider=m.provider
               AND li.login=m.login AND li.resolved_at IS NULL)) AS broken
 ) standing
)
SELECT *, reason='' AS eligible, reason='Needs login switch' AS needs_switch
FROM inputs;
