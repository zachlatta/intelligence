-- The secret broker (V2): `intelligence secret-broker`, its own process with its own database role
-- (intelligence_secret_broker) and its own sealing key. Nothing in V1 reads or writes these tables.
--
-- secret_catalog lists the secrets a run may be given: the name, where the value is (a Vaultwarden
-- item and field, read by the broker's static engine) and the policy (delivery, sensitivity,
-- approval, lease length). It never holds a value. secret_grants says who may receive which entry
-- (a workflow, a repository, or every run of the account); only a signed-in browser session
-- changes it, through the server's routes, and the broker's role cannot write it.
-- secret_requests is what each run or Grimm session asked for (its workflow's and repository's
-- declarations): a run receives only what it requested and was granted. secret_approvals holds the
-- approvals a per_run or per_use grant waits on; the broker asks, a browser session decides.
-- secret_broker_roots holds the broker's upstream root credentials (a GitHub App key, a PDW issuer
-- token), sealed with BROKER_SEALING_KEY, which the server never holds.
--
-- The broker's role can read the catalog, grants, run credentials and the run and session columns
-- it needs, and write only derived_credentials and secret_* tables, column by column: it can ask
-- for an approval but not decide one, and never touch a grant.

-- The group role the broker's login role belongs to (db.EnsureSecretBrokerRole). Roles belong to
-- the whole cluster, so another database may have made it already.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'intelligence_secret_broker') THEN
        CREATE ROLE intelligence_secret_broker NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
    END IF;
EXCEPTION WHEN duplicate_object OR unique_violation THEN
    NULL; -- made at the same moment by a migration of another database
END
$$;

-- What a run may be given, by name, and where the broker reads it. Metadata only, never a value.
CREATE TABLE secret_catalog (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id       bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name             text NOT NULL CHECK (name ~ '^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$'), -- e.g. acme/APIFY_TOKEN
    engine           text NOT NULL DEFAULT 'static' CHECK (engine IN ('static')),
    vault_item_id    text NOT NULL DEFAULT '' CHECK (length(vault_item_id) <= 128),
    field            text NOT NULL DEFAULT 'password' CHECK (field <> '' AND length(field) <= 128),
    kind             text NOT NULL DEFAULT 'static_api_key' CHECK (kind IN (
        'static_api_key', 'password', 'ssh_key', 'db_dsn', 'oauth_client', 'other')),
    delivery_default text NOT NULL DEFAULT 'proxy' CHECK (delivery_default IN ('proxy', 'exec_env', 'tmpfs_file')),
    proxy_rule       jsonb CHECK (proxy_rule IS NULL OR jsonb_typeof(proxy_rule) = 'object'),
    sensitivity      text NOT NULL DEFAULT 'high' CHECK (sensitivity IN ('low', 'high', 'spend')),
    approval         text CHECK (approval IN ('none', 'per_run', 'per_use')), -- NULL: by sensitivity
    max_lease        interval NOT NULL DEFAULT interval '8 hours'
        CHECK (max_lease > interval '0' AND max_lease <= interval '24 hours'),
    rotated_at       timestamptz,
    created_by       text NOT NULL DEFAULT '',
    notes            text NOT NULL DEFAULT '' CHECK (length(notes) <= 2000),
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (account_id, name),
    UNIQUE (id, account_id),
    CHECK (engine <> 'static' OR vault_item_id <> '')
);

COMMENT ON TABLE secret_catalog IS
    'Secrets the secret broker may give runs: name, Vaultwarden item and field, delivery, sensitivity, approval and lease; never a value';
COMMENT ON COLUMN secret_catalog.approval IS
    'none, per_run or per_use; NULL takes it from sensitivity: spend is per_use, high per_run, low none';

ALTER TABLE secret_catalog ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON secret_catalog FOR SELECT USING (account_id = (SELECT current_account_id()));

-- Who may receive which catalog entry. Changed only from a browser session; a revoked grant keeps
-- its row (revoked_at) as the record of who had it when.
CREATE TABLE secret_grants (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    catalog_id     uuid NOT NULL,
    principal_kind text NOT NULL CHECK (principal_kind IN ('workflow', 'repo', 'account_default')),
    principal      text NOT NULL DEFAULT '' CHECK (length(principal) <= 512), -- a workflow id or a repository; '' for account_default
    delivery       text CHECK (delivery IN ('proxy', 'exec_env', 'tmpfs_file')), -- NULL: as requested, else the catalog's
    approval       text CHECK (approval IN ('none', 'per_run', 'per_use')),      -- NULL: the catalog's; never below it
    expires_at     timestamptz,
    granted_by     text NOT NULL CHECK (granted_by <> ''),
    granted_at     timestamptz NOT NULL DEFAULT now(),
    revoked_at     timestamptz,
    revoked_by     text NOT NULL DEFAULT '',
    FOREIGN KEY (catalog_id, account_id) REFERENCES secret_catalog (id, account_id) ON DELETE CASCADE,
    CHECK ((principal_kind = 'account_default') = (principal = '')),
    CHECK ((revoked_at IS NULL) = (revoked_by = ''))
);

CREATE UNIQUE INDEX secret_grants_one_live ON secret_grants (catalog_id, principal_kind, principal) WHERE revoked_at IS NULL;
CREATE INDEX secret_grants_account ON secret_grants (account_id, granted_at DESC);

COMMENT ON TABLE secret_grants IS
    'Who may receive which catalog secret (a workflow, a repository or the whole account), with delivery and approval; changed only from a browser session';

ALTER TABLE secret_grants ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON secret_grants FOR SELECT USING (account_id = (SELECT current_account_id()));

-- What a workflow run or Grimm session asked for, from its workflow's or repository's declarations
-- (source). A request grants nothing: the run receives what it requested and was granted.
CREATE TABLE secret_requests (
    id               bigserial PRIMARY KEY,
    account_id       bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id           uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    grimm_session_id uuid REFERENCES grimm_sessions(id) ON DELETE CASCADE,
    name             text NOT NULL CHECK (name <> '' AND length(name) <= 128),
    delivery         text CHECK (delivery IN ('proxy', 'exec_env', 'tmpfs_file')),
    source           text NOT NULL CHECK (source IN ('workflow', 'repo', 'run')),
    why              text NOT NULL DEFAULT '' CHECK (length(why) <= 500),
    requested_at     timestamptz NOT NULL DEFAULT now(),
    CHECK ((run_id IS NULL) <> (grimm_session_id IS NULL)),
    UNIQUE NULLS NOT DISTINCT (run_id, grimm_session_id, name)
);

CREATE INDEX secret_requests_account ON secret_requests (account_id, requested_at DESC);
CREATE INDEX secret_requests_session ON secret_requests (grimm_session_id) WHERE grimm_session_id IS NOT NULL;

COMMENT ON TABLE secret_requests IS
    'Secrets each workflow run or Grimm session asked for (from its workflow, its repository or the run); a request grants nothing';

ALTER TABLE secret_requests ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON secret_requests FOR SELECT USING (account_id = (SELECT current_account_id()));

-- An approval a per_run or per_use grant waits on. The broker asks (pending); a browser session
-- approves or denies; the broker marks a per_use approval used when it delivers. per_run is asked
-- once per run or session and catalog entry; per_use once per delivery.
CREATE TABLE secret_approvals (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id       bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    catalog_id       uuid NOT NULL,
    run_id           uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    grimm_session_id uuid REFERENCES grimm_sessions(id) ON DELETE CASCADE,
    scope            text NOT NULL CHECK (scope IN ('per_run', 'per_use')),
    why              text NOT NULL DEFAULT '' CHECK (length(why) <= 500),
    cost_estimate    text NOT NULL DEFAULT '' CHECK (length(cost_estimate) <= 200),
    status           text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'denied')),
    requested_at     timestamptz NOT NULL DEFAULT now(),
    decided_at       timestamptz,
    decided_by       text NOT NULL DEFAULT '',
    used_at          timestamptz,
    FOREIGN KEY (catalog_id, account_id) REFERENCES secret_catalog (id, account_id) ON DELETE CASCADE,
    CHECK ((run_id IS NULL) <> (grimm_session_id IS NULL)),
    CHECK ((status = 'pending') = (decided_at IS NULL)),
    CHECK ((status = 'pending') = (decided_by = '')),
    CHECK (used_at IS NULL OR (status = 'approved' AND scope = 'per_use'))
);

CREATE UNIQUE INDEX secret_approvals_one_per_run ON secret_approvals (catalog_id, run_id, grimm_session_id)
    NULLS NOT DISTINCT WHERE scope = 'per_run';
CREATE UNIQUE INDEX secret_approvals_one_pending_use ON secret_approvals (catalog_id, run_id, grimm_session_id)
    NULLS NOT DISTINCT WHERE scope = 'per_use' AND status = 'pending';
CREATE INDEX secret_approvals_pending ON secret_approvals (account_id, requested_at) WHERE status = 'pending';

COMMENT ON TABLE secret_approvals IS
    'Approvals per_run and per_use catalog grants wait on: asked by the secret broker, decided from a browser session, used once (per_use)';

ALTER TABLE secret_approvals ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON secret_approvals FOR SELECT USING (account_id = (SELECT current_account_id()));

-- The broker's upstream root credentials, sealed with BROKER_SEALING_KEY (bound to account and
-- name), which only the broker holds. Readable as ciphertext; nothing but the broker can open it.
CREATE TABLE secret_broker_roots (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name       text NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9_.-]{0,63}$'),
    sealed     bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, name)
);

COMMENT ON TABLE secret_broker_roots IS
    'The secret broker''s upstream root credentials (GitHub App key, PDW issuer token), sealed with BROKER_SEALING_KEY; ciphertext only';

ALTER TABLE secret_broker_roots ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON secret_broker_roots FOR SELECT USING (account_id = (SELECT current_account_id()));

-- What the broker's role may do, and nothing more. Row-level security binds it like any role, so
-- each grant has a policy for intelligence_secret_broker beside it.
GRANT USAGE ON SCHEMA public TO intelligence_secret_broker;

GRANT SELECT ON secret_catalog, secret_grants, secret_requests, secret_approvals, secret_broker_roots,
    run_credentials, derived_credentials TO intelligence_secret_broker;
GRANT SELECT (id, account_id, workflow_id, repo, status) ON workflow_runs TO intelligence_secret_broker;
GRANT SELECT (id, account_id, repo, status) ON grimm_sessions TO intelligence_secret_broker;
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['secret_catalog', 'secret_grants', 'secret_requests', 'secret_approvals',
        'secret_broker_roots', 'run_credentials', 'derived_credentials', 'workflow_runs', 'grimm_sessions']
    LOOP
        EXECUTE format('CREATE POLICY secret_broker_reads ON %I FOR SELECT TO intelligence_secret_broker USING (true)', t);
    END LOOP;
END
$$;

-- The audit: append only (its trigger refuses the rest).
GRANT INSERT ON secret_events TO intelligence_secret_broker;
GRANT USAGE ON SEQUENCE secret_events_id_seq TO intelligence_secret_broker;
CREATE POLICY secret_broker_appends ON secret_events FOR INSERT TO intelligence_secret_broker WITH CHECK (true);

-- Requests.
GRANT INSERT (account_id, run_id, grimm_session_id, name, delivery, source, why) ON secret_requests TO intelligence_secret_broker;
GRANT USAGE ON SEQUENCE secret_requests_id_seq TO intelligence_secret_broker;
CREATE POLICY secret_broker_requests ON secret_requests FOR INSERT TO intelligence_secret_broker WITH CHECK (true);

-- Approvals: asked (pending, by default) and used, never decided.
GRANT INSERT (account_id, catalog_id, run_id, grimm_session_id, scope, why, cost_estimate) ON secret_approvals TO intelligence_secret_broker;
GRANT UPDATE (used_at) ON secret_approvals TO intelligence_secret_broker;
CREATE POLICY secret_broker_asks ON secret_approvals FOR INSERT TO intelligence_secret_broker
    WITH CHECK (status = 'pending' AND used_at IS NULL);
CREATE POLICY secret_broker_uses ON secret_approvals FOR UPDATE TO intelligence_secret_broker
    USING (status = 'approved' AND scope = 'per_use' AND used_at IS NULL)
    WITH CHECK (status = 'approved' AND scope = 'per_use');

-- Leases: the broker mints and revokes what it derives, never a gateway token.
GRANT INSERT (account_id, run_credential_id, kind, host, upstream_ref, delivery, minted_at, expires_at)
    ON derived_credentials TO intelligence_secret_broker;
GRANT UPDATE (revoked_at, revoke_result, last_used_at) ON derived_credentials TO intelligence_secret_broker;
CREATE POLICY secret_broker_mints ON derived_credentials FOR INSERT TO intelligence_secret_broker
    WITH CHECK (kind <> 'gateway' AND run_credential_id IS NOT NULL AND token_hash IS NULL);
CREATE POLICY secret_broker_revokes ON derived_credentials FOR UPDATE TO intelligence_secret_broker
    USING (kind <> 'gateway') WITH CHECK (kind <> 'gateway');

-- Its sealed roots.
GRANT INSERT, UPDATE (sealed, updated_at) ON secret_broker_roots TO intelligence_secret_broker;
CREATE POLICY secret_broker_seals ON secret_broker_roots FOR INSERT TO intelligence_secret_broker WITH CHECK (true);
CREATE POLICY secret_broker_reseals ON secret_broker_roots FOR UPDATE TO intelligence_secret_broker USING (true) WITH CHECK (true);
