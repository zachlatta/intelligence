-- deploy: overlap (old writers omit quota_windows and its empty object default satisfies the object check)
-- schema-growth: columns +3, functions +2 (per-login ceiling and quota observation time are independent of fees and response timestamps; share the effective windows across readers)
ALTER TABLE plan_fees ADD COLUMN limit_pct smallint CHECK (limit_pct BETWEEN 0 AND 100);
COMMENT ON COLUMN plan_fees.limit_pct IS
    'Maximum percent used in each applicable quota window. NULL keeps the default reserve. Zero pauses selection.';

ALTER TABLE gateway_login_state ADD COLUMN headers_at timestamptz,
    ADD COLUMN quota_windows jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(quota_windows) = 'object');
COMMENT ON COLUMN gateway_login_state.quota_windows IS
    'Latest quota by window length, with percent used, reset (Unix seconds) and observation time.';
COMMENT ON COLUMN gateway_login_state.headers_at IS
    'Observation time of last_headers. A response without headers advances only last_seen_at.';

-- Before per-window observations, only Claude's five-hour value had no
-- usage_readings row. Carry it forward on the first write, even when
-- that response reports only the week or comes from an older spool.
CREATE FUNCTION gateway_quota_windows(s gateway_login_state) RETURNS jsonb LANGUAGE sql STABLE AS $$
 SELECT CASE WHEN s.quota_windows ? '5h' OR seen IS NULL OR fraction IS NULL
                  OR fraction !~ '^[0-9]{1,4}([.][0-9]{1,16})?$'
             THEN s.quota_windows
             ELSE s.quota_windows || jsonb_build_object('5h', jsonb_build_object(
                  'used', round(fraction::numeric*100,2), 'at', seen,
                  'reset', CASE WHEN epoch ~ '^[0-9]{1,11}$' THEN epoch::bigint ELSE 0 END))
        END
 FROM (SELECT coalesce(s.headers_at,s.last_seen_at) AS seen,
              btrim(s.last_headers->>'anthropic-ratelimit-unified-5h-utilization') AS fraction,
              btrim(s.last_headers->>'anthropic-ratelimit-unified-5h-reset') AS epoch) h
$$;

-- Claude's five-hour meter is only in gateway headers. Fold it into
-- explicitly limited plans without making default suggestions depend on
-- gateway traffic. Ignore malformed headers, expired windows and older
-- observations. SQL callers keep their own row-level permissions.
CREATE FUNCTION plan_windows(owner_id bigint) RETURNS SETOF usage_current LANGUAGE sql STABLE AS $$
 WITH headers AS (
    SELECT l.provider, l.login, gateway_quota_windows(s)->'5h' AS reading
    FROM plan_fees f
    JOIN broker_provider_logins l USING (account_id,provider,login)
    JOIN gateway_login_state s ON s.login_id=l.id AND s.account_id=l.account_id
    WHERE f.account_id=owner_id AND f.limit_pct IS NOT NULL AND f.provider='claude'
 ), short AS (
    SELECT provider,login,(reading->>'at')::timestamptz AS seen,
           (reading->>'used')::double precision AS used,
           to_timestamp(nullif(reading->>'reset','0')::double precision) AS reset_at
    FROM headers
 )
 SELECT DISTINCT ON (provider,account,window_id) w.*
 FROM (
    SELECT * FROM usage_current
    UNION ALL
    SELECT a.provider,a.account,a.label,a.plan,a.slot,'5h',18000,s.used,100-s.used,
           s.reset_at,false,s.seen,s.seen < now()-interval '15 minutes'
    FROM short s JOIN usage_accounts a ON a.provider=s.provider AND a.account=s.login
    WHERE s.used IS NOT NULL AND s.seen IS NOT NULL AND (s.reset_at IS NULL OR s.reset_at>now())
 ) w ORDER BY provider,account,window_id,last_observed DESC,used_pct DESC
$$;

-- Resolve the reserve beside the member, including for the stale fallback safety margin.
CREATE OR REPLACE VIEW model_group_candidates WITH (security_invoker = true) AS
WITH cur AS MATERIALIZED (
 SELECT o.account_id,u.* FROM (SELECT DISTINCT account_id FROM model_group_members) o
 CROSS JOIN LATERAL plan_windows(o.account_id) u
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
                        WHERE u.account_id=m.account_id AND u.provider=m.provider AND u.account=m.login
                          AND (u.window_id=m.long_window OR
                               (m.provider='claude' AND m.model LIKE 'claude-fable-%'
                                AND u.window_id IN ('7d','fable/7d')))), '-infinity'))
        -- Each charges 2 points of a 5-hour window, and the same work as a share of a
        -- longer one, but at least half a point: a weekly Claude meter moved about 0.15
        -- points per suggestion under a busy fleet.
        * coalesce((SELECT greatest(0.5, 36000.0 / u.window_seconds) FROM cur u
                    WHERE u.account_id=m.account_id AND u.provider=m.provider AND u.account=m.login AND u.window_id=m.long_window
                      AND u.window_seconds > 0), 2) AS penalty
 FROM model_group_members m
), inputs AS (
 SELECT m.*, g.token, g.name AS group_name, g.revision, h.name AS host,
        c.remaining_pct,
        CASE WHEN fallback.used THEN windows.oldest ELSE c.last_observed END AS last_observed,
        c.resets_at,
        expected.pct AS expected_remaining_pct,
        -- An eligible score is above -100 (over the reserve left, at most 100 expected) and at most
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
          WHEN EXISTS (SELECT 1 FROM settings ps WHERE ps.account_id IS NULL AND ps.scope='provider' AND ps.key=m.provider AND ps.value->>'enabled'='false') THEN 'Provider disabled'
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
          WHEN headroom.remaining_pct <= budget.reserve_pct THEN 'Quota reserve'
          WHEN windows.short_blocked OR (windows.short_stale AND NOT fallback.used)
            THEN CASE WHEN f.limit_pct IS NULL THEN 'Short-window quota unavailable' ELSE 'Quota window unavailable' END
          WHEN headroom.remaining_pct - m.penalty <= budget.reserve_pct
            OR charged.least_left <= budget.reserve_pct THEN 'Quota reserved for recent suggestions'
          WHEN NOT standing.active THEN 'Needs login switch'
          WHEN fallback.used THEN 'Stale meter fallback'
          ELSE '' END AS reason
 FROM pooled m JOIN model_groups g ON g.id=m.group_id AND g.account_id=m.account_id AND g.deleted_at IS NULL
 JOIN host_keys k ON k.account_id=m.account_id JOIN hosts h ON h.name=k.host
 LEFT JOIN plan_fees f ON f.account_id=m.account_id AND f.provider=m.provider AND f.login=m.login
 CROSS JOIN LATERAL (SELECT coalesce(100 - f.limit_pct, model_group_reserve_pct()) AS reserve_pct) budget
 LEFT JOIN plan_host_auth pha ON pha.host=h.name AND pha.provider=m.provider AND pha.account=m.login
 LEFT JOIN usage_sources gw ON gw.host=h.name AND gw.provider=m.provider AND gw.account=''
   AND gw.gateway AND gw.ok AND (h.connected OR gw.received_at > now() - interval '15 minutes')
 LEFT JOIN broker_provider_logins bpl ON gw.host IS NOT NULL AND bpl.account_id=m.account_id
   AND bpl.provider=m.provider AND bpl.login=m.login AND bpl.enabled
   -- The gateway, not the host, calls with the broker's login, so a connected host's late usage
   -- read says nothing about one that works.
   AND (gw.received_at > now() - interval '15 minutes' OR bpl.status='active')
 LEFT JOIN cur c ON c.account_id=m.account_id AND c.provider=m.provider AND c.account=m.login AND c.window_id=m.long_window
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
 LEFT JOIN cur shared ON shared.account_id=m.account_id AND limits.fable AND shared.provider=m.provider AND shared.account=m.login AND shared.window_id='7d'
 LEFT JOIN cur scoped ON scoped.account_id=m.account_id AND limits.fable AND scoped.provider=m.provider AND scoped.account=m.login AND scoped.window_id='fable/7d'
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
 -- A longer window can appear after the member chose its pool. A
 -- custom limit applies to every window of that pool, regardless of age.
 CROSS JOIN LATERAL (
   SELECT array_agg(w.window_id) AS ids, min(w.last_observed) AS oldest,
          coalesce(bool_or(w.stale), false) AS stale,
          coalesce(bool_and(coalesce(w.last_observed >= now() - interval '2 hours' AND w.resets_at > now()
                     AND w.remaining_pct > greatest(budget.reserve_pct + 10, 15), false)), false) AS fallback_ok,
          coalesce(bool_or(w.short AND (w.remaining_pct IS NULL OR w.resets_at IS NULL
                                        OR w.remaining_pct<=budget.reserve_pct)), false) AS short_blocked,
          coalesce(bool_or(w.short AND w.stale), false) AS short_stale
   FROM (SELECT gate.*, coalesce(gate.window_id<>m.long_window
                  AND ((regexp_replace(gate.window_id,'[^/]+$','')=regexp_replace(m.long_window,'[^/]+$','')
                        AND (f.limit_pct IS NOT NULL OR gate.window_seconds<c.window_seconds OR gate.window_seconds IS NULL))
                       OR (limits.fable AND gate.window_id='5h')), false) AS short
         FROM cur gate WHERE gate.account_id=m.account_id AND gate.provider=m.provider AND gate.account=m.login) w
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
   AND NOT EXISTS (SELECT 1 FROM gateway_holds gh
                   WHERE gh.account_id=m.account_id AND gh.provider=m.provider AND gh.login=m.login
                     AND gh.scope='group' AND starts_with(m.long_window, gh.name || '/') AND gh.held)
   AND NOT EXISTS (SELECT 1 FROM login_incidents li JOIN host_keys ik ON ik.host=li.host AND ik.account_id=m.account_id
                   WHERE li.provider=m.provider AND li.login IN (m.login, '') AND li.resolved_at IS NULL) AS used
 ) fallback
 -- For stale fallback or an explicit limit, charge every window separately.
 -- Use each window's last reading less the suggestions
 -- made since it that spend it, at penalty's rates. A window with no pool in its name is spent by
 -- every model of the login; Claude's plain and Fable windows are charged for each other's.
 CROSS JOIN LATERAL (SELECT CASE WHEN fallback.used OR f.limit_pct IS NOT NULL THEN (
   SELECT min(w.remaining_pct - CASE WHEN w.window_seconds > 0 THEN greatest(0.5, 36000.0 / w.window_seconds) ELSE 2 END * (
            SELECT count(*) FROM workflow_model_suggestions s
            WHERE s.account_id=m.account_id AND s.provider=m.provider AND s.login=m.login
              AND s.created_at > w.last_observed
              AND (w.window_id NOT LIKE '%/%'
                   OR regexp_replace(s.long_window,'[^/]+$','')=regexp_replace(w.window_id,'[^/]+$','')
                   OR (m.provider='claude' AND w.window_id LIKE 'fable/%' AND s.long_window NOT LIKE '%/%'))))
   FROM cur w WHERE w.account_id=m.account_id AND w.provider=m.provider AND w.account=m.login AND w.window_id=ANY(windows.ids)
 ) END AS least_left) charged
)
SELECT *, reason IN ('', 'Stale meter fallback') AS eligible, reason='Needs login switch' AS needs_switch
FROM inputs;
