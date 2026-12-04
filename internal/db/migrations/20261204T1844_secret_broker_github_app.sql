-- The secret broker's github_app engine (V2): repository-scoped GitHub App installation tokens.
-- Nothing in V1 reads or writes these.
--
-- workflow_runs.repo_url is a V2 run's canonical repository (github.com/<owner>/<repo>); V1 keeps
-- repo as the checkout's directory on its host. A run may get a read token for its own repo_url,
-- and for any other repository the secret catalog lists (engine github_app, named
-- github.com/<owner>/<repo>) that the run requested and was granted.
--
-- repo_land_leases is the per-repository land lease (the land service holds it while it rebases,
-- rechecks and pushes): a run gets a write (land) token only while it holds a live one.
--
-- secret_github_tokens is each installation token the broker minted: its repository, profile
-- (read or land), permissions and expiry, beside its derived_credentials row, and the token
-- sealed with BROKER_SEALING_KEY until it is revoked upstream (DELETE /installation/token needs
-- the token itself), then cleared.

ALTER TABLE workflow_runs ADD COLUMN repo_url text
    CHECK (repo_url IS NULL OR repo_url ~ '^[a-z0-9.-]+/[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$');

COMMENT ON COLUMN workflow_runs.repo_url IS
    'V2: the run''s canonical repository, like github.com/acme/app (V1 runs: NULL; repo is the checkout''s directory)';

-- A catalog entry can name a GitHub repository instead of a vault item: granting it lets a run
-- reach that repository with read tokens (and land tokens under its land lease).
ALTER TABLE secret_catalog DROP CONSTRAINT secret_catalog_engine_check;
ALTER TABLE secret_catalog ADD CONSTRAINT secret_catalog_engine_check CHECK (engine IN ('static', 'pdw', 'github_app'));
ALTER TABLE secret_catalog ADD CONSTRAINT secret_catalog_github_repo CHECK (engine <> 'github_app' OR (
    name ~ '^github\.com/[a-z0-9-]{1,39}/[a-z0-9._-]{1,100}$' AND vault_item_id = ''));

COMMENT ON COLUMN secret_catalog.engine IS
    'static: a Vaultwarden item; pdw: a per-run PDW child token minted by the broker, only through the gateway''s /pdw/ route; github_app: the GitHub repository the entry is named after (github.com/<owner>/<repo>), reached with installation tokens';

-- The per-repository land lease. At most one live (unreleased) lease per repository; one past its
-- expires_at is over even before it is released.
CREATE TABLE repo_land_leases (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo        text NOT NULL CHECK (repo ~ '^[a-z0-9.-]+/[a-z0-9-]{1,39}/[a-z0-9._-]{1,100}$'), -- lower case
    run_id      uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    acquired_at timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    released_at timestamptz,
    CHECK (expires_at > acquired_at)
);

CREATE UNIQUE INDEX repo_land_leases_one_live ON repo_land_leases (account_id, repo) WHERE released_at IS NULL;
CREATE INDEX repo_land_leases_run ON repo_land_leases (run_id);

COMMENT ON TABLE repo_land_leases IS
    'Per-repository land leases: the run that may push to the repository (through the gateway''s /git/ route) until expires_at or released_at';

ALTER TABLE repo_land_leases ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_land_leases FOR SELECT USING (account_id = (SELECT current_account_id()));

-- Each installation token the broker minted, beside its derived_credentials row.
CREATE TABLE secret_github_tokens (
    derived_credential_id uuid PRIMARY KEY REFERENCES derived_credentials(id) ON DELETE CASCADE,
    account_id            bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo                  text NOT NULL CHECK (repo ~ '^github\.com/[a-z0-9-]{1,39}/[a-z0-9._-]{1,100}$'),
    profile               text NOT NULL CHECK (profile IN ('read', 'land')),
    installation_id       bigint NOT NULL CHECK (installation_id > 0),
    permissions           jsonb NOT NULL CHECK (jsonb_typeof(permissions) = 'object'),
    land_lease_id         uuid REFERENCES repo_land_leases(id) ON DELETE SET NULL,
    sealed                bytea, -- the token, sealed with BROKER_SEALING_KEY; NULL once revoked or expired
    minted_at             timestamptz NOT NULL,
    expires_at            timestamptz NOT NULL,
    CHECK (profile = 'land' OR land_lease_id IS NULL),
    -- never a permission to change CI, settings or secrets
    CHECK (NOT permissions ?| ARRAY['workflows', 'administration', 'secrets']),
    CHECK (coalesce(permissions ->> 'actions', 'read') = 'read'),
    CHECK (profile = 'land' OR coalesce(permissions ->> 'contents', 'read') = 'read')
);

CREATE INDEX secret_github_tokens_account ON secret_github_tokens (account_id, minted_at DESC);
CREATE INDEX secret_github_tokens_live ON secret_github_tokens (expires_at) WHERE sealed IS NOT NULL;

COMMENT ON TABLE secret_github_tokens IS
    'GitHub App installation tokens the secret broker minted: repository, profile (read or land), permissions and expiry; the token only sealed with BROKER_SEALING_KEY, until it is revoked';
COMMENT ON COLUMN secret_github_tokens.sealed IS
    'The token, sealed with BROKER_SEALING_KEY (which the server never holds), kept to revoke it upstream; NULL once revoked or expired';

ALTER TABLE secret_github_tokens ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON secret_github_tokens FOR SELECT USING (account_id = (SELECT current_account_id()));

-- The broker reads the runs' repositories and the land leases, and writes its tokens.
GRANT SELECT (repo_url) ON workflow_runs TO intelligence_secret_broker;
GRANT SELECT ON repo_land_leases, secret_github_tokens TO intelligence_secret_broker;
CREATE POLICY secret_broker_reads ON repo_land_leases FOR SELECT TO intelligence_secret_broker USING (true);
CREATE POLICY secret_broker_reads ON secret_github_tokens FOR SELECT TO intelligence_secret_broker USING (true);
GRANT INSERT (derived_credential_id, account_id, repo, profile, installation_id, permissions, land_lease_id, sealed,
    minted_at, expires_at) ON secret_github_tokens TO intelligence_secret_broker;
GRANT UPDATE (sealed) ON secret_github_tokens TO intelligence_secret_broker;
CREATE POLICY secret_broker_mints ON secret_github_tokens FOR INSERT TO intelligence_secret_broker WITH CHECK (true);
-- It may only clear a sealed token, never put one back.
CREATE POLICY secret_broker_clears ON secret_github_tokens FOR UPDATE TO intelligence_secret_broker
    USING (true) WITH CHECK (sealed IS NULL);
