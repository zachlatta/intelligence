-- Keep the login outside the recursion so a filtered lookup starts at that login.
-- Walking the primary key backwards finds each window's latest reading in one probe.
-- Each step has just one predecessor. Limit the recursive term as well as the probe
-- so the planner accounts for that when this view is used repeatedly in a query.
CREATE OR REPLACE VIEW usage_current WITH (security_invoker = true) AS
SELECT a.provider,
       a.account,
       a.label,
       a.plan,
       a.slot,
       r.window_id,
       r.window_seconds,
       r.used_pct,
       CASE WHEN r.resets_at IS NOT NULL AND r.resets_at <= now() THEN NULL::double precision
            ELSE 100::double precision - r.used_pct END AS remaining_pct,
       r.resets_at,
       r.resets_at IS NOT NULL AND r.resets_at <= now() AS elapsed,
       r.last_observed,
       r.last_observed < now() - interval '15 minutes' AS stale
FROM usage_accounts a
CROSS JOIN LATERAL (
  WITH RECURSIVE latest AS (
    (SELECT u.window_id, u.window_seconds, u.used_pct, u.resets_at, u.last_observed
     FROM usage_readings u
     WHERE u.provider = a.provider AND u.account = a.account
     ORDER BY u.window_id DESC, u.first_observed DESC
     LIMIT 1)
    UNION ALL
    (SELECT prior.*
     FROM latest l
     CROSS JOIN LATERAL (
       SELECT u.window_id, u.window_seconds, u.used_pct, u.resets_at, u.last_observed
       FROM usage_readings u
       WHERE u.provider = a.provider AND u.account = a.account AND u.window_id < l.window_id
       ORDER BY u.window_id DESC, u.first_observed DESC
       LIMIT 1
     ) prior
     LIMIT 1)
  )
  SELECT * FROM latest
) r
ORDER BY a.provider, a.account, r.window_id;
