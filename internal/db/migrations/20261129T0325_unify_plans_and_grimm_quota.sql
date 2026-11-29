-- Unify plan auth, headroom/pace, disabled providers, and eligibility across the Plans page,
-- model groups, workflows, and Grimm.
--
-- 1. plan_host_auth exposes per-host `switchable` (Claude cswap slot on that host, never
--    `claude_cli` and never borrowing another host's slot from usage_accounts). On a cswap host a
--    standby Claude login reports status='standby', switchable=true -> 'Needs login switch'; on a
--    claude_cli host it reports switchable=false -> 'Inactive login'.
-- 2. usage_pace is the single SQL formula for expected remaining % (window_left_pct) and headroom
--    (pace), including rolling-window forward-reset detection and greatest(..., 0) clamping. Both
--    the Plans page (plans.List) and model_group_candidates/grimm_quota read from usage_pace.
-- 3. model_group_candidates joins plan_host_auth and usage_pace instead of re-deriving
--    active/switchable/broken state or rolling-window pace inline. Windows without a fresh
--    usage_pace row (stale > 15m, elapsed, missing resets_at, or unknown window_seconds <= 0 such
--    as non-weekly/non-5h Antigravity buckets) remain ineligible ('Meter unknown or stale') so
--    automated hiring never dispatches work on an unpaced or stale meter.
-- 4. grimm_quota reads expected_remaining_pct, needs_switch, and host_auth_status directly from
--    model_group_candidates (without re-joining usage_current) and filters out both providers
--    disabled in provider_plan_settings and non-subscription providers Grimm never hires
--    (copilot, opencode, pi, omp). Grimm intentionally skips needs_switch logins rather than
--    switching the host's shared cswap slot during a hire.

CREATE OR REPLACE VIEW plan_host_auth WITH (security_invoker = true) AS
WITH latest_active AS (
    SELECT DISTINCT ON (host, provider)
           host, provider, account, until
    FROM usage_active
    ORDER BY host, provider, since DESC
)
SELECT s.provider,
       s.account,
       coalesce(nullif(a.label, ''), s.account) AS label,
       s.host,
       coalesce(hs.online, false) AS host_online,
       (la.account = s.account AND la.until > now() - interval '15 minutes') IS TRUE AS active,
       s.slot,
       s.auth_source,
       s.ok,
       s.error,
       s.note,
       s.observed_at,
       s.received_at,
       s.login_expires_at,
       (s.received_at < now() - interval '15 minutes') AS stale,
       li.id AS incident_id,
       coalesce(li.reason, '') AS incident_reason,
       coalesce(li.message, '') AS incident_message,
       CASE
           WHEN li.id IS NOT NULL THEN 'broken'
           WHEN s.login_expires_at IS NOT NULL AND s.login_expires_at < now() + interval '5 days' THEN 'expiring'
           WHEN NOT s.ok AND s.received_at > now() - interval '15 minutes' THEN 'error'
           WHEN s.received_at < now() - interval '15 minutes' THEN 'stale'
           WHEN (la.account = s.account AND la.until > now() - interval '15 minutes') IS TRUE THEN 'active'
           ELSE 'standby'
       END AS status,
       (s.provider = 'claude'
        AND s.ok
        AND s.received_at > now() - interval '15 minutes'
        AND s.auth_source <> 'claude_cli'
        AND (s.slot IS NOT NULL OR (s.auth_source = '' AND a.slot IS NOT NULL))) AS switchable
FROM usage_sources s
LEFT JOIN usage_accounts a ON a.provider = s.provider AND a.account = s.account
LEFT JOIN host_status hs ON hs.name = s.host
LEFT JOIN latest_active la ON la.host = s.host AND la.provider = s.provider
LEFT JOIN LATERAL (
    SELECT i.id, i.reason, i.message
    FROM login_incidents i
    WHERE i.host = s.host AND i.provider = s.provider AND i.resolved_at IS NULL
      AND (i.login = s.account OR (i.login = '' AND (la.account = s.account AND la.until > now() - interval '15 minutes') IS TRUE))
    ORDER BY i.login <> '' DESC, i.opened_at ASC
    LIMIT 1
) li ON true
WHERE s.account <> '';

CREATE OR REPLACE VIEW usage_pace WITH (security_invoker = true) AS
SELECT c.*,
       expected.window_left_pct,
       c.remaining_pct - expected.window_left_pct AS pace
FROM usage_current c
LEFT JOIN LATERAL (
    SELECT r.resets_at, r.last_observed, r.used_pct
    FROM usage_readings r
    WHERE r.provider = c.provider AND r.account = c.account AND r.window_id = c.window_id
      AND r.last_observed < c.last_observed
    ORDER BY r.first_observed DESC LIMIT 1
) prior ON true
CROSS JOIN LATERAL (
    SELECT CASE
        -- When an in-progress window's reset moves forward between readings, its deadline is
        -- rolling rather than fixed: compare remaining headroom directly (expected = 0).
        WHEN c.used_pct > 0 AND prior.used_pct > 0
          AND extract(epoch FROM c.resets_at - c.last_observed) < c.window_seconds - 60
          AND extract(epoch FROM prior.resets_at - prior.last_observed) < c.window_seconds - 60
          AND prior.last_observed >= c.last_observed - interval '15 minutes'
          AND prior.resets_at > c.last_observed
          AND c.resets_at > prior.resets_at + interval '1 minute'
        THEN 0::numeric
        ELSE 100 * extract(epoch FROM greatest(c.resets_at - now(), interval '0')) / c.window_seconds
    END AS window_left_pct
) expected
WHERE c.window_seconds > 0 AND c.resets_at IS NOT NULL AND NOT c.elapsed;

DROP VIEW grimm_quota;
DROP VIEW model_group_candidates;

CREATE VIEW model_group_candidates WITH (security_invoker = true) AS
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

-- The balancer's view of a session's host: each distinct enabled plan entry the account's model
-- groups offer there (model_group_candidates), with Grimm's spread penalty for the session's live
-- workers on the same login and window (15 points each), so hires spread across plans.
CREATE VIEW grimm_quota WITH (security_invoker = true) AS
SELECT s.id AS session_id, c.provider, c.model, c.thinking, c.login, c.long_window, c.remaining_pct, c.resets_at,
       c.last_observed, c.score AS raw_score,
       c.expected_remaining_pct,
       live.n AS live_workers, 15.0 * live.n AS spread_penalty, c.score - 15.0 * live.n AS score,
       c.eligible, c.reason, c.needs_switch, c.host_auth_status
FROM grimm_sessions s
CROSS JOIN LATERAL (
    SELECT DISTINCT ON (c.provider, c.model, c.thinking, c.login, c.long_window) c.*
    FROM model_group_candidates c
    WHERE c.account_id = s.account_id AND c.host = s.host
      AND NOT EXISTS (SELECT 1 FROM provider_plan_settings ps WHERE ps.provider = c.provider AND NOT ps.enabled)
      AND c.provider NOT IN ('copilot', 'opencode', 'pi', 'omp')
    ORDER BY c.provider, c.model, c.thinking, c.login, c.long_window, c.eligible DESC, c.score DESC NULLS LAST
) c
CROSS JOIN LATERAL (
    SELECT count(*)::int AS n FROM grimm_workers w
    WHERE w.session_id = s.id AND w.status IN ('starting', 'running', 'idle')
      AND w.provider = c.provider AND w.login = c.login AND w.long_window = c.long_window
) live;
