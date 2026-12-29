-- An enrollment is the lifetime of the row (signing in again replaces its
-- grant in place). NULL awaits the first reading, [] is done. Between them
-- are just the original group choices still waiting for their quota pool.
-- Owner removals can precede even the first reading. Keep them on this
-- enrollment too, so deleting the login also clears its exclusions.
ALTER TABLE broker_provider_logins
    ADD COLUMN model_group_pending jsonb,
    ADD COLUMN model_group_exclusions jsonb NOT NULL DEFAULT '[]';

-- Leave any existing selection, including a disabled member, to its owner.
UPDATE broker_provider_logins b SET model_group_pending = '[]'
WHERE EXISTS (
    SELECT 1 FROM model_group_members m JOIN model_groups g ON g.id = m.group_id
    WHERE m.account_id = b.account_id AND g.deleted_at IS NULL
      AND m.provider = b.provider AND m.login = b.login
);

-- A lease report can outlive the lease. A disabled grant cannot authenticate
-- a leased or gateway route, even if a previous report still lists it as
-- active or switchable. A host using its own sign-in is independent.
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
       (NOT disabled.value AND (s.auth_source = 'broker' OR
        (la.account = s.account AND la.until > now() - interval '15 minutes') IS TRUE)) AS active,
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
           WHEN disabled.value THEN 'inactive'
           WHEN li.id IS NOT NULL THEN 'broken'
           WHEN s.login_expires_at IS NOT NULL AND s.login_expires_at < now() + interval '5 days' THEN 'expiring'
           WHEN NOT s.ok AND s.received_at > now() - interval '15 minutes' THEN 'error'
           WHEN s.received_at < now() - interval '15 minutes' THEN 'stale'
           WHEN s.auth_source = 'broker' THEN 'active'
           WHEN (la.account = s.account AND la.until > now() - interval '15 minutes') IS TRUE THEN 'active'
           ELSE 'standby'
       END AS status,
       (NOT disabled.value AND s.provider = 'claude'
        AND s.ok
        AND s.received_at > now() - interval '15 minutes'
        AND s.auth_source NOT IN ('claude_cli', 'broker')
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
CROSS JOIN LATERAL (SELECT EXISTS (
    SELECT 1 FROM host_keys k JOIN broker_provider_logins b ON b.account_id = k.account_id
    WHERE k.host = s.host AND b.provider = s.provider AND b.login = s.account AND NOT b.enabled
      AND (s.auth_source = 'broker' OR EXISTS (
          SELECT 1 FROM usage_sources gw WHERE gw.host = s.host AND gw.provider = s.provider
            AND gw.account = '' AND gw.gateway))
) AS value) disabled
WHERE s.account <> '';
