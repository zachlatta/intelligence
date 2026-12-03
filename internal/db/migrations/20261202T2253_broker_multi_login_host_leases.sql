-- Centralized plan credentials, phase 1 (internal/subbroker): any number of broker logins per
-- provider, leased automatically to every host that opts in (long-lived Linux hosts and devboxes),
-- each written into its own RAM directory on the host, so every leased login is usable at once.
--
-- 1. broker_provider_logins.enabled: a disabled login keeps refreshing (so turning it back on
--    needs no new sign-in) but is leased to no host; its live leases end ('disabled').
-- 2. broker_lease_hosts: the hosts the broker leases to on its own, renewing each lease before it
--    ends. A long-lived host is added from the Credentials page (with the providers it takes: by
--    default not Antigravity, whose Google grant a trusted host keeps for itself); a devbox is
--    added when it turns ready and removed, with its leases revoked, when its teardown starts.
--    A host can never add itself: the row is written by a signed-in user or the reconciler.
-- 3. devbox_credential_leases.revoke_reason gains 'disabled' (the login was turned off) and
--    'policy' (the host no longer takes that provider, or no longer takes leases).
-- 4. plan_host_auth reads every broker-leased login on a host as active at once (each agent picks
--    its login at spawn through its own credential directory), never switchable: no
--    'Needs login switch' on broker hosts. model_group_candidates and grimm_quota read it.
-- 5. broker_login_health: one row per broker login for the Credentials page: its refresh health,
--    last refresh and live leases. No token, sealed or not.

ALTER TABLE broker_provider_logins ADD COLUMN enabled boolean NOT NULL DEFAULT true;

ALTER TABLE devbox_credential_leases DROP CONSTRAINT devbox_credential_leases_revoke_reason_check;
ALTER TABLE devbox_credential_leases ADD CONSTRAINT devbox_credential_leases_revoke_reason_check
    CHECK (revoke_reason IN ('', 'teardown', 'expired', 'manual', 'disabled', 'policy'));

CREATE TABLE broker_lease_hosts (
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    host        text NOT NULL CHECK (host <> ''),
    -- host: a long-lived host (added by hand); devbox: an ephemeral devbox (added at ready)
    kind        text NOT NULL CHECK (kind IN ('host', 'devbox')),
    providers   text[] NOT NULL CHECK (providers <@ ARRAY['claude', 'codex', 'antigravity']::text[]),
    lease_hours integer NOT NULL DEFAULT 24 CHECK (lease_hours BETWEEN 1 AND 24),
    enabled     boolean NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL,
    PRIMARY KEY (account_id, host)
);

ALTER TABLE broker_lease_hosts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON broker_lease_hosts FOR SELECT
    USING (account_id = (SELECT current_account_id()));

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
       (s.auth_source = 'broker' OR (la.account = s.account AND la.until > now() - interval '15 minutes') IS TRUE) AS active,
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
           WHEN s.auth_source = 'broker' THEN 'active'
           WHEN (la.account = s.account AND la.until > now() - interval '15 minutes') IS TRUE THEN 'active'
           ELSE 'standby'
       END AS status,
       (s.provider = 'claude'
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
WHERE s.account <> '';

-- One row per broker login: what the Credentials page shows. health is the first that holds:
-- disabled, needs_enroll (the provider refused the grant), refresh_failing, expired (the sign-in
-- ended), expiring (within 5 days), else ok.
CREATE VIEW broker_login_health WITH (security_invoker = true) AS
SELECT l.id,
       l.account_id,
       l.provider,
       l.login,
       l.plan,
       l.status,
       l.enabled,
       CASE
           WHEN NOT l.enabled THEN 'disabled'
           WHEN l.status = 'needs_enroll' THEN 'needs_enroll'
           WHEN l.status = 'refresh_failing' THEN 'refresh_failing'
           WHEN l.login_expires_at IS NOT NULL AND l.login_expires_at <= now() THEN 'expired'
           WHEN l.login_expires_at IS NOT NULL AND l.login_expires_at < now() + interval '5 days' THEN 'expiring'
           ELSE 'ok'
       END AS health,
       l.access_expires_at,
       l.login_expires_at,
       l.next_refresh_at,
       l.last_refreshed_at,
       l.refresh_failures,
       l.last_error,
       l.enrolled_at,
       l.enrolled_from,
       (SELECT r.at FROM broker_refreshes r WHERE r.login_id = l.id ORDER BY r.at DESC LIMIT 1) AS last_attempt_at,
       (SELECT r.ok FROM broker_refreshes r WHERE r.login_id = l.id ORDER BY r.at DESC LIMIT 1) AS last_attempt_ok,
       (SELECT count(*) FROM devbox_credential_leases d
         WHERE d.login_id = l.id AND d.revoked_at IS NULL AND d.expires_at > now())::int AS live_leases,
       coalesce((SELECT array_agg(DISTINCT d.host ORDER BY d.host) FROM devbox_credential_leases d
         WHERE d.login_id = l.id AND d.revoked_at IS NULL AND d.expires_at > now()), ARRAY[]::text[]) AS leased_hosts
FROM broker_provider_logins l;
