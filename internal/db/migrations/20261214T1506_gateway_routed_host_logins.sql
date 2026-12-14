-- A host whose agents reach a provider through Intelligence's gateway (its client gateway is set
-- up for it: `intelligence client install`, clientgw.RoutedProviders) no longer reads its own
-- sign-ins for that provider: they are not what its CLIs and Paseo agents use. Its read says so
-- (usage.Source.Gateway), and the server keeps that on the provider's row (account '') as
-- usage_sources.gateway. login_alerts then shows nothing about that host's own logins for the
-- provider: neither a broken one (the server also closes its open incidents, resolved_by
-- 'gateway') nor one whose sign-in ends soon, which the host last saw before it moved to the
-- gateway. A leased broker login the host still reports (auth_source 'broker') keeps its alerts.
-- The broker's own logins, which the gateway uses, still alert as before (host 'broker').
ALTER TABLE usage_sources ADD COLUMN gateway boolean NOT NULL DEFAULT false;

ALTER TABLE login_incidents DROP CONSTRAINT login_incidents_resolved_by_check;
ALTER TABLE login_incidents ADD CONSTRAINT login_incidents_resolved_by_check
  CHECK (resolved_by IN ('', 'reading', 'manual', 'gateway'));

CREATE OR REPLACE VIEW login_alerts WITH (security_invoker = true) AS
SELECT 'broken'::text AS kind, i.id AS incident_id, i.host, i.provider, i.login,
       coalesce(nullif(a.label, ''), nullif(i.login, ''), i.provider) AS label,
       i.reason, i.message, login_fix(i.provider, i.login, coalesce(s.auth_source, '')) AS fix,
       login_fix_command(i.provider, i.login, coalesce(s.auth_source, '')) AS command,
       login_fix_first_step(i.provider, i.login, coalesce(s.auth_source, '')) AS first_step,
       i.source, i.opened_at AS since, s.login_expires_at AS expires_at,
       (SELECT count(*) FROM agent_interruptions x WHERE x.incident_id = i.id)::int AS interrupted,
       (SELECT count(*) FROM agent_interruptions x WHERE x.incident_id = i.id AND x.status = 'waiting')::int AS waiting,
       (SELECT count(*) FROM agent_interruptions x WHERE x.incident_id = i.id AND x.status IN ('resumed','parent_notified'))::int AS recovered,
       (SELECT count(*) FROM agent_interruptions x WHERE x.incident_id = i.id AND x.status IN ('gave_up','expired'))::int AS stuck
FROM login_incidents i
LEFT JOIN usage_accounts a ON a.provider = i.provider AND a.account = i.login
LEFT JOIN usage_sources s ON s.host = i.host AND s.provider = i.provider AND s.account = i.login
WHERE i.resolved_at IS NULL
  AND (coalesce(s.auth_source, '') = 'broker'
       OR NOT EXISTS (SELECT 1 FROM usage_sources g WHERE g.host = i.host AND g.provider = i.provider AND g.account = '' AND g.gateway))
UNION ALL
SELECT 'expiring', NULL, s.host, s.provider, s.account,
       coalesce(nullif(a.label, ''), s.account),
       'login_expiring', 'The sign-in ends ' || to_char(s.login_expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI') || ' UTC',
       'Renew it before then. ' || login_fix(s.provider, s.account, s.auth_source),
       login_fix_command(s.provider, s.account, s.auth_source),
       login_fix_first_step(s.provider, s.account, s.auth_source),
       'meter', s.observed_at, s.login_expires_at, 0, 0, 0, 0
FROM usage_sources s
LEFT JOIN usage_accounts a ON a.provider = s.provider AND a.account = s.account
WHERE s.account <> '' AND s.login_expires_at IS NOT NULL AND s.login_expires_at < now() + interval '5 days'
  AND s.auth_source <> 'broker'
  AND NOT EXISTS (SELECT 1 FROM login_incidents i WHERE i.host = s.host AND i.provider = s.provider
                  AND i.login = s.account AND i.resolved_at IS NULL)
  AND NOT EXISTS (SELECT 1 FROM usage_sources g WHERE g.host = s.host AND g.provider = s.provider AND g.account = '' AND g.gateway)
UNION ALL
SELECT 'broken', NULL, 'broker', b.provider, b.login, b.login,
       CASE WHEN b.login_expires_at <= now() THEN 'login_expired' ELSE 'refused' END,
       CASE WHEN b.status = 'needs_enroll' THEN 'The provider refused the broker''s refresh: ' ELSE 'The broker cannot refresh it: ' END || b.last_error,
       login_fix(b.provider, b.login, 'broker'), login_fix_command(b.provider, b.login, 'broker'),
       login_fix_first_step(b.provider, b.login, 'broker'),
       'broker', b.updated_at, b.login_expires_at, 0, 0, 0, 0
FROM broker_provider_logins b
WHERE b.status = 'needs_enroll' OR (b.status = 'refresh_failing' AND b.access_expires_at <= now())
UNION ALL
SELECT 'expiring', NULL, 'broker', b.provider, b.login, b.login,
       'login_expiring', 'The sign-in ends ' || to_char(b.login_expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI') || ' UTC',
       'Renew it before then. ' || login_fix(b.provider, b.login, 'broker'),
       login_fix_command(b.provider, b.login, 'broker'),
       login_fix_first_step(b.provider, b.login, 'broker'),
       'broker', b.updated_at, b.login_expires_at, 0, 0, 0, 0
FROM broker_provider_logins b
WHERE b.login_expires_at IS NOT NULL AND b.login_expires_at < now() + interval '5 days'
  AND NOT (b.status = 'needs_enroll' OR (b.status = 'refresh_failing' AND b.access_expires_at <= now()));
