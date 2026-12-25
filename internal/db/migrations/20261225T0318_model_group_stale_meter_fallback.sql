-- A quiet meter no longer blocks a model group outright. usage_current.stale still means 15 minutes
-- without a reading (Plans shows it), and model_group_candidates, otherwise as 20261222T2316 made it:
--
-- 1. Takes a login whose meter is stale as a last resort (reason 'Stale meter fallback', eligible,
--    scored below every candidate with a fresh meter) while each window that limits the model was
--    read in the last 2 hours, has not reset since, and had more than the reserve + 10 points left
--    then (never 15 or less). The login must be in use on the host and healthy: no open incident of
--    it, or of an unknown login of its provider, on any of the account's hosts, and its broker
--    login, if any, active and not cooling. Each of those windows is charged for the suggestions
--    made since its own reading, at its own rate, and the fallback ends once one is down to the
--    reserve. That is an estimate: work that asked no group for its model, and work already under
--    way at the reading, is not charged, and a suggestion can cost more than its charge. For a
--    fallback, last_observed is the oldest of those windows' readings.
-- 2. Counts an enabled, active broker login on a connected host routed through the gateway however
--    late that host's usage read is. A disconnected host, and any other login, keeps the 15 minutes.
-- 3. Charges a pool (penalty) for the suggestions since its long window's reading for up to 2 hours,
--    not 1: as long as a fallback may rest on that reading.
CREATE OR REPLACE VIEW model_group_candidates WITH (security_invoker = true) AS
WITH cur AS MATERIALIZED (
 SELECT u.*,
        -- What a reading must still show for its window to count in a stale-meter fallback.
        coalesce(u.last_observed >= now() - interval '2 hours' AND u.resets_at > now()
                 AND u.remaining_pct > greatest(model_group_reserve_pct() + 10, 15), false) AS fallback_ok
 FROM usage_current u
), pooled AS (
 SELECT m.*, (SELECT count(*) FROM workflow_model_suggestions s
                  WHERE s.account_id=m.account_id AND s.provider=m.provider
                    AND s.login=m.login
                    -- Fable also spends the shared Claude weekly allowance.
                    AND (s.long_window=m.long_window OR
                         (m.provider='claude' AND m.long_window IN ('7d','fable/7d')
                          AND s.long_window IN ('7d','fable/7d')))
                    -- As long as a fallback may rest on an old reading.
                    AND s.created_at > now() - interval '2 hours'
                    -- A later reading shows much of the spend of earlier suggestions.
                    AND s.created_at > coalesce((SELECT min(u.last_observed) FROM cur u
                        WHERE u.provider=m.provider AND u.account=m.login
                          AND (u.window_id=m.long_window OR
                               (m.provider='claude' AND m.model LIKE 'claude-fable-%'
                                AND u.window_id IN ('7d','fable/7d')))), '-infinity'))
        -- Each charges 2 points of a 5-hour window, and the same work as a share of a
        -- longer one, but at least half a point: a weekly Claude meter moved about 0.15
        -- points per suggestion under a busy fleet.
        * coalesce((SELECT greatest(0.5, 36000.0 / u.window_seconds) FROM cur u
                    WHERE u.provider=m.provider AND u.account=m.login AND u.window_id=m.long_window
                      AND u.window_seconds > 0), 2) AS penalty
 FROM model_group_members m
), inputs AS (
 SELECT m.*, g.token, g.name AS group_name, g.revision, h.name AS host,
        c.remaining_pct,
        CASE WHEN fallback.used THEN windows.oldest ELSE c.last_observed END AS last_observed,
        c.resets_at,
        expected.pct AS expected_remaining_pct,
        -- An eligible score is above -95 (over the reserve left, at most 100 expected) and at most
        -- 100, so 200 off puts every fallback below every candidate with a fresh meter.
        headroom.remaining_pct - expected.pct - m.penalty - CASE WHEN fallback.used THEN 200 ELSE 0 END AS score,
        CASE
          WHEN standing.broken THEN 'broken'
          WHEN bpl.id IS NOT NULL THEN
            CASE
              WHEN bpl.login_expires_at IS NOT NULL AND bpl.login_expires_at < now() + interval '5 days' THEN 'expiring'
              ELSE 'active'
            END
          ELSE coalesce(pha.status, 'inactive')
        END AS host_auth_status,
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
          WHEN c.remaining_pct IS NULL OR (c.stale AND NOT fallback.used) OR up.window_left_pct IS NULL THEN 'Meter unknown or stale'
          WHEN limits.fable AND (shared.remaining_pct IS NULL OR (shared.stale AND NOT fallback.used) OR shared.resets_at IS NULL
                               OR scoped.remaining_pct IS NULL OR (scoped.stale AND NOT fallback.used) OR scoped.resets_at IS NULL) THEN 'Fable or shared weekly meter unknown or stale'
          WHEN headroom.remaining_pct <= model_group_reserve_pct() THEN 'Quota reserve'
          WHEN windows.short_blocked OR (windows.short_stale AND NOT fallback.used) THEN 'Short-window quota unavailable'
          WHEN headroom.remaining_pct - m.penalty <= model_group_reserve_pct()
            OR charged.least_left <= model_group_reserve_pct() THEN 'Quota reserved for recent suggestions'
          WHEN NOT standing.active THEN 'Needs login switch'
          WHEN fallback.used THEN 'Stale meter fallback'
          ELSE '' END AS reason
 FROM pooled m JOIN model_groups g ON g.id=m.group_id AND g.account_id=m.account_id AND g.deleted_at IS NULL
 JOIN host_keys k ON k.account_id=m.account_id JOIN hosts h ON h.name=k.host
 LEFT JOIN plan_host_auth pha ON pha.host=h.name AND pha.provider=m.provider AND pha.account=m.login
 LEFT JOIN usage_sources gw ON gw.host=h.name AND gw.provider=m.provider AND gw.account=''
   AND gw.gateway AND gw.ok AND (h.connected OR gw.received_at > now() - interval '15 minutes')
 LEFT JOIN broker_provider_logins bpl ON gw.host IS NOT NULL AND bpl.account_id=m.account_id
   AND bpl.provider=m.provider AND bpl.login=m.login AND bpl.enabled
   -- The gateway, not the host, calls with the broker's login, so a connected host's late usage
   -- read says nothing about one that works.
   AND (gw.received_at > now() - interval '15 minutes' OR bpl.status='active')
 LEFT JOIN cur c ON c.provider=m.provider AND c.account=m.login AND c.window_id=m.long_window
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
 CROSS JOIN LATERAL (SELECT m.provider='claude' AND m.model LIKE 'claude-fable-%' AS fable) limits
 LEFT JOIN cur shared ON limits.fable AND shared.provider=m.provider AND shared.account=m.login AND shared.window_id='7d'
 LEFT JOIN cur scoped ON limits.fable AND scoped.provider=m.provider AND scoped.account=m.login AND scoped.window_id='fable/7d'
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
   (bpl.id IS NOT NULL AND (bpl.status = 'needs_enroll'
    OR (bpl.status = 'refresh_failing' AND bpl.access_expires_at <= now()))) AS bpl_broken
 ) gw_auth
 CROSS JOIN LATERAL (SELECT
   (coalesce(pha.active, false) OR (bpl.id IS NOT NULL AND NOT gw_auth.bpl_broken)) AS active,
   coalesce(pha.switchable, false) AS switchable,
   (coalesce(pha.status = 'broken', false)
    OR gw_auth.bpl_broken
    OR EXISTS (SELECT 1 FROM login_incidents li WHERE li.host=h.name AND li.provider=m.provider
               AND li.login=m.login AND li.resolved_at IS NULL)) AS broken
 ) standing
 -- The windows that limit the member: its own, both of Fable's weeks, and the pool's shorter ones.
 CROSS JOIN LATERAL (
   SELECT array_agg(w.window_id) AS ids, min(w.last_observed) AS oldest,
          coalesce(bool_or(w.stale), false) AS stale,
          coalesce(bool_and(w.fallback_ok), false) AS fallback_ok,
          coalesce(bool_or(w.short AND (w.remaining_pct IS NULL OR w.resets_at IS NULL
                                        OR w.remaining_pct<=model_group_reserve_pct())), false) AS short_blocked,
          coalesce(bool_or(w.short AND w.stale), false) AS short_stale
   FROM (SELECT gate.*, coalesce(gate.window_id<>m.long_window
                  AND ((regexp_replace(gate.window_id,'[^/]+$','')=regexp_replace(m.long_window,'[^/]+$','')
                        AND (gate.window_seconds<c.window_seconds OR gate.window_seconds IS NULL))
                       OR (limits.fable AND gate.window_id='5h')), false) AS short
         FROM cur gate WHERE gate.provider=m.provider AND gate.account=m.login) w
   WHERE w.short OR w.window_id=m.long_window OR (limits.fable AND w.window_id IN ('7d','fable/7d'))
 ) windows
 -- A login in use whose meter went quiet keeps serving on its last reading for up to 2 hours, when
 -- every window that limits the member allows it and nothing says the login itself is in trouble.
 CROSS JOIN LATERAL (SELECT
   windows.stale AND windows.fallback_ok AND standing.active AND NOT standing.broken
   AND (bpl.id IS NOT NULL OR coalesce(pha.login_expires_at > now(), true))
   AND NOT EXISTS (SELECT 1 FROM broker_provider_logins b LEFT JOIN gateway_login_state st ON st.login_id=b.id
                   WHERE b.account_id=m.account_id AND b.provider=m.provider AND b.login=m.login
                     AND (b.status<>'active' OR b.login_expires_at <= now() OR st.cooling_until > now()))
   AND NOT EXISTS (SELECT 1 FROM login_incidents li JOIN host_keys ik ON ik.host=li.host AND ik.account_id=m.account_id
                   WHERE li.provider=m.provider AND li.login IN (m.login, '') AND li.resolved_at IS NULL) AS used
 ) fallback
 -- What a fallback has left in its tightest window: each one's last reading less the suggestions
 -- made since it that spend it, at penalty's rates. A window with no pool in its name is spent by
 -- every model of the login; Claude's plain and Fable windows are charged for each other's.
 CROSS JOIN LATERAL (SELECT CASE WHEN fallback.used THEN (
   SELECT min(w.remaining_pct - CASE WHEN w.window_seconds > 0 THEN greatest(0.5, 36000.0 / w.window_seconds) ELSE 2 END * (
            SELECT count(*) FROM workflow_model_suggestions s
            WHERE s.account_id=m.account_id AND s.provider=m.provider AND s.login=m.login
              AND s.created_at > w.last_observed
              AND (w.window_id NOT LIKE '%/%'
                   OR regexp_replace(s.long_window,'[^/]+$','')=regexp_replace(w.window_id,'[^/]+$','')
                   OR (m.provider='claude' AND w.window_id LIKE 'fable/%' AND s.long_window NOT LIKE '%/%'))))
   FROM cur w WHERE w.provider=m.provider AND w.account=m.login AND w.window_id=ANY(windows.ids)
 ) END AS least_left) charged
)
SELECT *, reason IN ('', 'Stale meter fallback') AS eligible, reason='Needs login switch' AS needs_switch
FROM inputs;
