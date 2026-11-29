-- The subscription credential broker (internal/subbroker). Intelligence holds one dedicated OAuth
-- grant per subscription login (Claude, Codex, Antigravity), enrolled with
-- `intelligence broker enroll` and kept apart from every host's own logins, and is the only thing
-- that refreshes them. Ephemeral devboxes get access-token-only leases. Refresh tokens are kept
-- only as AES-256-GCM ciphertext sealed with INTELLIGENCE_SECRETS_KEY and bound to the row (id,
-- account, provider, login), so read-only SQL sees bytes it cannot open.

CREATE TABLE broker_provider_logins (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    provider          text NOT NULL CHECK (provider IN ('claude', 'codex', 'antigravity')),
    login             text NOT NULL CHECK (login <> ''),     -- the login's email, as usage names it
    plan              text NOT NULL DEFAULT '',
    -- active: refreshing on its cadence; refresh_failing: the last refresh failed and is retried
    -- with backoff; needs_enroll: the provider refused the grant, so it waits for a new enrollment.
    status            text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'refresh_failing', 'needs_enroll')),
    sealed            bytea NOT NULL,                        -- the grant (subbroker.Credential), sealed
    access_expires_at timestamptz NOT NULL,                  -- when the held access token ends
    login_expires_at  timestamptz,                           -- the sign-in's hard end (Claude: about 30 days)
    next_refresh_at   timestamptz,                           -- NULL: not refreshing (needs_enroll)
    last_refreshed_at timestamptz,
    refresh_failures  integer NOT NULL DEFAULT 0,
    last_error        text NOT NULL DEFAULT '',              -- never a token
    enrolled_at       timestamptz NOT NULL,
    enrolled_from     text NOT NULL DEFAULT '',              -- the host that enrolled it
    updated_at        timestamptz NOT NULL,
    UNIQUE (account_id, provider, login)
);

CREATE INDEX broker_provider_logins_due ON broker_provider_logins (next_refresh_at);

ALTER TABLE broker_provider_logins ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON broker_provider_logins FOR SELECT
    USING (account_id = current_account_id());

-- Every refresh the broker made: when, whether it worked, and the access token's new end. No token.
CREATE TABLE broker_refreshes (
    id                bigserial PRIMARY KEY,
    login_id          uuid NOT NULL REFERENCES broker_provider_logins(id) ON DELETE CASCADE,
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    at                timestamptz NOT NULL,
    ok                boolean NOT NULL,
    error             text NOT NULL DEFAULT '',
    access_expires_at timestamptz
);

CREATE INDEX broker_refreshes_login ON broker_refreshes (login_id, at DESC);

ALTER TABLE broker_refreshes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON broker_refreshes FOR SELECT
    USING (account_id = current_account_id());

-- A devbox's lease of one broker login: what the host may pull (access token only) and until when.
-- Revoked at teardown (or by hand); expired past expires_at. A revoked or expired lease syncs nothing.
CREATE TABLE devbox_credential_leases (
    id                       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id               bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    host                     text NOT NULL,
    login_id                 uuid NOT NULL REFERENCES broker_provider_logins(id) ON DELETE CASCADE,
    provider                 text NOT NULL,
    login                    text NOT NULL,
    slot                     integer,                         -- Claude: the login's slot on the devbox
    initially_active         boolean NOT NULL DEFAULT false,  -- Claude: the login the devbox starts on
    issued_at                timestamptz NOT NULL,
    expires_at               timestamptz NOT NULL,
    last_synced_at           timestamptz,
    synced_access_expires_at timestamptz,                     -- the end of the access token last handed over
    syncs                    integer NOT NULL DEFAULT 0,
    revoked_at               timestamptz,
    revoke_reason            text NOT NULL DEFAULT '' CHECK (revoke_reason IN ('', 'teardown', 'expired', 'manual')),
    CHECK ((revoked_at IS NULL) = (revoke_reason = ''))
);

CREATE UNIQUE INDEX devbox_credential_leases_live ON devbox_credential_leases (host, login_id) WHERE revoked_at IS NULL;
-- One live lease per Claude slot on a host: the devbox keeps each slot's login in its own file.
CREATE UNIQUE INDEX devbox_credential_leases_slot ON devbox_credential_leases (host, slot) WHERE revoked_at IS NULL AND slot IS NOT NULL;
CREATE INDEX devbox_credential_leases_account ON devbox_credential_leases (account_id, issued_at DESC);

ALTER TABLE devbox_credential_leases ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON devbox_credential_leases FOR SELECT
    USING (account_id = current_account_id());

-- A devbox reports its leased logins with auth_source 'broker'. Their fix is a new broker
-- enrollment, never a sign-in on the devbox (which holds no refresh token).
CREATE OR REPLACE FUNCTION login_fix_first_step(provider text, login text, auth_source text) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT CASE
  WHEN auth_source = 'broker' THEN false
  WHEN provider = 'claude' AND auth_source = 'claude_cli' THEN false
  ELSE login_fix_first_step(provider, login)
 END
$$;

CREATE OR REPLACE FUNCTION login_fix_command(provider text, login text, auth_source text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT CASE
  WHEN auth_source = 'broker' THEN
   'intelligence broker enroll ' || provider || ' --login ''' || replace(split_part(login, '#', 1), '''', '') || ''''
  WHEN provider = 'claude' AND auth_source = 'claude_cli' AND position('@' IN login) > 0 THEN
   'claude auth login --claudeai --email ''' || replace(split_part(login, '#', 1), '''', '') || ''''
  WHEN provider = 'claude' AND auth_source = 'claude_cli' THEN
   'claude auth login --claudeai'
  ELSE login_fix_command(provider, login)
 END
$$;

CREATE OR REPLACE FUNCTION login_fix(provider text, login text, auth_source text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT CASE
  WHEN auth_source = 'broker' THEN
   'This is a broker login (devboxes lease it). Paste Copy command into a terminal on an enrolled host, not a devbox:'
   || ' it signs ' || split_part(login, '#', 1) || ' in inside a throwaway directory, so no host''s own login is touched,'
   || ' and seals the new grant in Intelligence. Devboxes pick it up on their next lease sync.'
  WHEN provider = 'claude' AND auth_source = 'claude_cli' AND position('@' IN login) > 0 THEN
   'Run `claude auth login --claudeai --email ' || split_part(login, '#', 1) || '` on the host and finish the sign-in it starts.'
  WHEN provider = 'claude' AND auth_source = 'claude_cli' THEN
   'Run `claude auth login --claudeai` on the host and finish the sign-in it starts.'
  ELSE login_fix(provider, login)
 END
$$;

-- login_alerts also warns about the broker's own logins: one that no longer refreshes (refused,
-- or failing with its access token gone) is broken, and one whose sign-in ends within 5 days is
-- expiring. Devboxes report the same end for their leased logins; the broker's row stands for
-- them, so they add no alert of their own.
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
