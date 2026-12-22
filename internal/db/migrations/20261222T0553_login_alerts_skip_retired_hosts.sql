-- login_alerts skips a host nobody signs in on any more, in both of its host branches (broken and
-- expiring): an archived host (hosts.archived_at), and a burst devbox (hosts.ephemeral) that is
-- retired or whose teardown has begun or ended (devbox_instances.state wiping, deleting, deleted or
-- failed), archived or not. A draining box still finishes its runs, so it still alerts. Nothing is
-- deleted: the view reads the host's state, so unarchiving a host brings its alerts back. The
-- broker's own logins (host 'broker') alert as before.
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
  AND NOT EXISTS (SELECT 1 FROM hosts h WHERE h.name = i.host
                  AND (h.archived_at IS NOT NULL
                       OR (h.ephemeral AND (h.lifecycle = 'retired'
                           OR EXISTS (SELECT 1 FROM devbox_instances d WHERE d.host_name = h.name
                                      AND d.state IN ('wiping', 'deleting', 'deleted', 'failed'))))))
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
  AND NOT EXISTS (SELECT 1 FROM hosts h WHERE h.name = s.host
                  AND (h.archived_at IS NOT NULL
                       OR (h.ephemeral AND (h.lifecycle = 'retired'
                           OR EXISTS (SELECT 1 FROM devbox_instances d WHERE d.host_name = h.name
                                      AND d.state IN ('wiping', 'deleting', 'deleted', 'failed'))))))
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
