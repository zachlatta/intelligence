-- Run credentials and the agent API gateway's records (V2). Nothing in the app writes these yet:
-- they are the schema the run-credential library and the gateway build on.
--
-- run_credentials holds the root credential a run's container gets (irt_: an opaque 256-bit
-- token). derived_credentials holds every credential minted from one (the gateway bearer igt_,
-- PDW and GitHub tokens, catalog and human secrets, ...), so revoking the root can walk and revoke
-- them all. Revocation is the revoked_at column on each, not a separate table. secret_events is
-- the secret broker's append-only audit. gateway_requests, gateway_login_state, gateway_affinity
-- and gateway_egress are what the gateway records about each provider request, each subscription
-- login's quota state, which login each session is bound to and CONNECT egress per minute.
-- model_prices holds list API prices, for the usage views' cost estimates.
--
-- No row holds a token, a secret's value or a request or response body: tokens are kept only as
-- their SHA-256 (token_hash), and requests only as counts.

-- The root credential of one run's container. A run has at most one live credential: a new
-- container (or a restarted one, generation + 1) is minted a new one once the old is revoked.
-- Suspended (host lost) refuses use but keeps the row; revoked ends it.
CREATE TABLE run_credentials (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id      bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id          uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    host            text NOT NULL CHECK (host <> ''),
    container_id    text NOT NULL CHECK (container_id <> ''),
    generation      integer NOT NULL DEFAULT 0 CHECK (generation >= 0),
    token_hash      bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32), -- SHA-256 of the irt_ token
    scopes          text[] NOT NULL DEFAULT '{}',
    created_at      timestamptz NOT NULL DEFAULT now(),
    last_used_at    timestamptz,                                                 -- the host agent's last heartbeat
    idle_timeout    interval NOT NULL DEFAULT interval '30 minutes' CHECK (idle_timeout > interval '0'),
    hard_expires_at timestamptz NOT NULL,
    suspended_at    timestamptz,
    revoked_at      timestamptz,
    revoke_reason   text NOT NULL DEFAULT '' CHECK (revoke_reason IN (
        '', 'container_exit', 'run_ended', 'host_lost', 'idle', 'ttl', 'generation', 'manual', 'anomaly')),
    CHECK (hard_expires_at > created_at),
    CHECK ((revoked_at IS NULL) = (revoke_reason = ''))
);

CREATE UNIQUE INDEX run_credentials_one_live_per_run ON run_credentials (run_id) WHERE revoked_at IS NULL;
CREATE INDEX run_credentials_run ON run_credentials (run_id, generation);
CREATE INDEX run_credentials_account ON run_credentials (account_id, created_at DESC);
CREATE INDEX run_credentials_live_expiry ON run_credentials (hard_expires_at) WHERE revoked_at IS NULL;

COMMENT ON TABLE run_credentials IS
    'Each run container''s root credential (irt_): its run, host, container and generation, the SHA-256 of the token (never the token), its expiry and its revocation';

ALTER TABLE run_credentials ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_credentials FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Every credential minted from a run credential, and host-scoped gateway tokens (kind gateway, no
-- run credential, host set), which carry their own budget. upstream_ref names the upstream thing
-- (a PDW token id, a GitHub token hash prefix, a catalog entry, a Postgres role), never a value.
-- revoke_result says what revoking it upstream did: ok, already_expired, failed:<why>, or exposed
-- for a static or human secret, which cannot be recalled and is listed for rotation instead.
CREATE TABLE derived_credentials (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_credential_id uuid REFERENCES run_credentials(id) ON DELETE CASCADE,
    kind              text NOT NULL CHECK (kind IN (
        'gateway', 'pdw_token', 'github_installation', 'vault_secret', 'human_secret',
        'provider_access', 'pg_role', 'ssh_cert')),
    host              text NOT NULL DEFAULT '',             -- the host a gateway token may be used from
    token_hash        bytea UNIQUE CHECK (token_hash IS NULL OR octet_length(token_hash) = 32), -- SHA-256 of an igt_ token
    upstream_ref      text NOT NULL DEFAULT '',
    delivery          text NOT NULL CHECK (delivery IN ('proxy', 'tmpfs_file', 'exec_env', 'credential_helper')),
    providers         text[] NOT NULL DEFAULT '{}',         -- gateway: the providers it may call
    routes            text[] NOT NULL DEFAULT '{}',         -- gateway: the secret-injection routes it may use
    budget_usd        numeric(12, 4) CHECK (budget_usd >= 0), -- gateway: estimated spend allowed; NULL: none set
    minted_at         timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz,
    last_used_at      timestamptz,
    revoked_at        timestamptz,
    revoke_result     text NOT NULL DEFAULT '' CHECK (
        revoke_result IN ('', 'ok', 'already_expired', 'exposed') OR revoke_result LIKE 'failed:%'),
    CHECK (run_credential_id IS NOT NULL OR (kind = 'gateway' AND host <> '')),
    CHECK (revoke_result = '' OR revoked_at IS NOT NULL)
);

CREATE INDEX derived_credentials_root ON derived_credentials (run_credential_id) WHERE run_credential_id IS NOT NULL;
CREATE INDEX derived_credentials_account ON derived_credentials (account_id, minted_at DESC);
CREATE INDEX derived_credentials_live_host ON derived_credentials (host) WHERE run_credential_id IS NULL AND revoked_at IS NULL;

COMMENT ON TABLE derived_credentials IS
    'Every credential minted from a run credential (and host-scoped gateway tokens): kind, delivery, upstream reference, expiry and revocation result; never a value';

ALTER TABLE derived_credentials ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON derived_credentials FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- The secret broker's audit: every mint, fetch, proxied use (aggregated: use_count, first and last
-- use, destination), revocation, exposure and refusal, by secret name, never by value. Append-only:
-- rows cannot be changed or removed, except with their account. Runs and credentials are named by
-- id without a foreign key, so the history outlives them.
CREATE TABLE secret_events (
    id                    bigserial PRIMARY KEY,
    account_id            bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    at                    timestamptz NOT NULL DEFAULT now(),
    kind                  text NOT NULL CHECK (kind IN ('mint', 'fetch', 'proxy_use', 'revoke', 'expose', 'deny')),
    run_id                uuid,
    run_credential_id     uuid,
    derived_credential_id uuid,
    host                  text NOT NULL DEFAULT '',
    container_id          text NOT NULL DEFAULT '',
    secret_name           text NOT NULL DEFAULT '',          -- the catalog entry or human secret's name
    delivery              text NOT NULL DEFAULT '' CHECK (delivery IN ('', 'proxy', 'tmpfs_file', 'exec_env', 'credential_helper')),
    destination           text NOT NULL DEFAULT '',          -- proxy_use: where the request went
    use_count             bigint NOT NULL DEFAULT 1 CHECK (use_count >= 1),
    first_use_at          timestamptz,
    last_use_at           timestamptz,
    detail                text NOT NULL DEFAULT ''
);

CREATE INDEX secret_events_account_at ON secret_events (account_id, at DESC);
CREATE INDEX secret_events_run ON secret_events (run_id, at) WHERE run_id IS NOT NULL;
CREATE INDEX secret_events_secret ON secret_events (account_id, secret_name, at DESC);

COMMENT ON TABLE secret_events IS
    'The secret broker''s append-only audit: each mint, fetch, proxied use, revocation, exposure and refusal, by secret name, never by value';

ALTER TABLE secret_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON secret_events FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE FUNCTION secret_events_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- Deleting an account deletes its audit with it (ON DELETE CASCADE runs after the account row
    -- is gone); nothing else removes a row.
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM accounts WHERE id = OLD.account_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'secret_events is append-only: % refused', TG_OP;
END
$$;

CREATE TRIGGER secret_events_append_only
    BEFORE UPDATE OR DELETE ON secret_events
    FOR EACH ROW EXECUTE FUNCTION secret_events_append_only();

CREATE TRIGGER secret_events_no_truncate
    BEFORE TRUNCATE ON secret_events
    FOR EACH STATEMENT EXECUTE FUNCTION secret_events_append_only();

-- List API prices per million tokens, from effective_from until a newer row for the same model.
-- The same for every account. Costs computed from them are estimates: subscription use is not
-- billed per token.
CREATE TABLE model_prices (
    provider                 text NOT NULL CHECK (provider <> ''),
    model                    text NOT NULL CHECK (model <> ''),
    effective_from           timestamptz NOT NULL,
    input_usd_per_mtok       numeric(12, 4) NOT NULL DEFAULT 0 CHECK (input_usd_per_mtok >= 0),
    cache_write_usd_per_mtok numeric(12, 4) NOT NULL DEFAULT 0 CHECK (cache_write_usd_per_mtok >= 0),
    cache_read_usd_per_mtok  numeric(12, 4) NOT NULL DEFAULT 0 CHECK (cache_read_usd_per_mtok >= 0),
    output_usd_per_mtok      numeric(12, 4) NOT NULL DEFAULT 0 CHECK (output_usd_per_mtok >= 0),
    source                   text NOT NULL DEFAULT '',
    PRIMARY KEY (provider, model, effective_from)
);

COMMENT ON TABLE model_prices IS
    'List API prices per million tokens by provider and model, in effect from effective_from; the usage views'' est_cost_usd';

ALTER TABLE model_prices ENABLE ROW LEVEL SECURITY;
CREATE POLICY every_account ON model_prices FOR SELECT USING (true);

-- One provider (or secret-injection) request through the gateway: who made it (run or host-scoped
-- token, agent), which login served it, what it was (model, path, status) and what it used, in
-- counts. reasoning_tokens is the part of output_tokens the provider reports as reasoning, not
-- extra. failover_from is the request this one retried on another login. Secret routes are
-- provider 'secret:<name>'. Never a body.
CREATE TABLE gateway_requests (
    id                 bigserial PRIMARY KEY,
    account_id         bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id             uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    credential_id      uuid REFERENCES derived_credentials(id) ON DELETE SET NULL,
    agent_id           text NOT NULL DEFAULT '',
    host               text NOT NULL,
    provider           text NOT NULL CHECK (provider <> ''),
    login_id           uuid REFERENCES broker_provider_logins(id) ON DELETE SET NULL,
    model              text NOT NULL DEFAULT '',
    path               text NOT NULL DEFAULT '',
    status             integer NOT NULL CHECK (status BETWEEN 0 AND 999), -- 0: no response
    error_type         text NOT NULL DEFAULT '',
    input_tokens       bigint NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    cache_write_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    cache_read_tokens  bigint NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    output_tokens      bigint NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    reasoning_tokens   bigint NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0),
    bytes_up           bigint NOT NULL DEFAULT 0 CHECK (bytes_up >= 0),
    bytes_down         bigint NOT NULL DEFAULT 0 CHECK (bytes_down >= 0),
    started_at         timestamptz NOT NULL,
    ttfb_ms            integer CHECK (ttfb_ms >= 0),
    duration_ms        integer CHECK (duration_ms >= 0),
    failover_from      bigint REFERENCES gateway_requests(id) ON DELETE SET NULL
);

CREATE INDEX gateway_requests_account_at ON gateway_requests (account_id, started_at DESC);
CREATE INDEX gateway_requests_run ON gateway_requests (run_id, started_at) WHERE run_id IS NOT NULL;
CREATE INDEX gateway_requests_login ON gateway_requests (login_id, started_at) WHERE login_id IS NOT NULL;

COMMENT ON TABLE gateway_requests IS
    'Each request through the agent API gateway: run, host, provider, login, model, status, token and byte counts, timings; never a body or a token';

ALTER TABLE gateway_requests ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gateway_requests FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Each subscription login's state as the gateway sees it: cooling (skipped) until the provider's
-- reset after a rate limit, and the newest quota headers (quota headers only, never auth).
CREATE TABLE gateway_login_state (
    login_id       uuid PRIMARY KEY REFERENCES broker_provider_logins(id) ON DELETE CASCADE,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    cooling_until  timestamptz,
    cooling_reason text NOT NULL DEFAULT '',
    last_status    integer,
    last_headers   jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(last_headers) = 'object'),
    last_seen_at   timestamptz,
    updated_at     timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE gateway_login_state IS
    'Each subscription login''s gateway state: cooling until when and why, and its newest quota headers (no auth headers)';

ALTER TABLE gateway_login_state ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gateway_login_state FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Which login a session is bound to, so its prompt cache and server state stay on one account.
-- Keyed by (provider, run, session) for a run, or (provider, host, session) for a host-scoped token.
CREATE TABLE gateway_affinity (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    provider    text NOT NULL CHECK (provider <> ''),
    run_id      uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    host        text NOT NULL DEFAULT '',
    session_key text NOT NULL,
    login_id    uuid NOT NULL REFERENCES broker_provider_logins(id) ON DELETE CASCADE,
    bound_at    timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    CHECK ((run_id IS NOT NULL) <> (host <> '')),
    UNIQUE NULLS NOT DISTINCT (provider, run_id, host, session_key)
);

CREATE INDEX gateway_affinity_login ON gateway_affinity (login_id);
CREATE INDEX gateway_affinity_expiry ON gateway_affinity (expires_at);

COMMENT ON TABLE gateway_affinity IS
    'Which subscription login each session (provider, run or host, session key) is bound to, until expires_at';

ALTER TABLE gateway_affinity ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gateway_affinity FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- CONNECT egress through the gateway, per run (or host) and destination (TLS SNI), per minute.
CREATE TABLE gateway_egress (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id      uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    host        text NOT NULL DEFAULT '',
    host_sni    text NOT NULL CHECK (host_sni <> ''),
    minute      timestamptz NOT NULL CHECK (minute = date_trunc('minute', minute)),
    bytes_up    bigint NOT NULL DEFAULT 0 CHECK (bytes_up >= 0),
    bytes_down  bigint NOT NULL DEFAULT 0 CHECK (bytes_down >= 0),
    connections integer NOT NULL DEFAULT 0 CHECK (connections >= 0),
    CHECK (run_id IS NOT NULL OR host <> ''),
    UNIQUE NULLS NOT DISTINCT (account_id, run_id, host, host_sni, minute)
);

CREATE INDEX gateway_egress_account_minute ON gateway_egress (account_id, minute DESC);
CREATE INDEX gateway_egress_run ON gateway_egress (run_id, minute) WHERE run_id IS NOT NULL;

COMMENT ON TABLE gateway_egress IS
    'CONNECT egress through the gateway per run or host, destination (SNI) and minute: bytes each way and connections';

ALTER TABLE gateway_egress ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gateway_egress FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Each run's provider use per provider and model. est_cost_usd prices each request at the list
-- price in effect when it started (model_prices); NULL when any request has no price.
CREATE VIEW run_llm_usage WITH (security_invoker = true) AS
SELECT g.account_id,
       g.run_id,
       r.workflow_id,
       g.provider,
       g.model,
       count(*)::bigint AS requests,
       count(*) FILTER (WHERE g.status >= 400 OR g.error_type <> '')::bigint AS errors,
       count(*) FILTER (WHERE g.status IN (429, 529) OR g.error_type = 'rate_limited')::bigint AS rate_limited,
       sum(g.input_tokens)::bigint AS input_tokens,
       sum(g.cache_write_tokens)::bigint AS cache_write_tokens,
       sum(g.cache_read_tokens)::bigint AS cache_read_tokens,
       sum(g.output_tokens)::bigint AS output_tokens,
       sum(g.reasoning_tokens)::bigint AS reasoning_tokens,
       sum(g.bytes_up)::bigint AS bytes_up,
       sum(g.bytes_down)::bigint AS bytes_down,
       min(g.started_at) AS first_at,
       max(g.started_at) AS last_at,
       CASE WHEN bool_and(p.model IS NOT NULL) THEN
           round(sum(g.input_tokens * p.input_usd_per_mtok
                     + g.cache_write_tokens * p.cache_write_usd_per_mtok
                     + g.cache_read_tokens * p.cache_read_usd_per_mtok
                     + g.output_tokens * p.output_usd_per_mtok) / 1000000, 6)
       END AS est_cost_usd
FROM gateway_requests g
JOIN workflow_runs r ON r.id = g.run_id
LEFT JOIN LATERAL (
    SELECT mp.model, mp.input_usd_per_mtok, mp.cache_write_usd_per_mtok, mp.cache_read_usd_per_mtok, mp.output_usd_per_mtok
    FROM model_prices mp
    WHERE mp.provider = g.provider AND mp.model = g.model AND mp.effective_from <= g.started_at
    ORDER BY mp.effective_from DESC
    LIMIT 1
) p ON true
GROUP BY g.account_id, g.run_id, r.workflow_id, g.provider, g.model;

COMMENT ON VIEW run_llm_usage IS
    'Each run''s gateway use per provider and model: requests, errors, tokens, bytes and an estimated list-price cost (security_invoker: account rows only)';

-- Each workflow's provider use per provider and model, over all its runs.
CREATE VIEW workflow_llm_usage WITH (security_invoker = true) AS
SELECT u.account_id,
       u.workflow_id,
       w.name AS workflow_name,
       u.provider,
       u.model,
       count(*)::bigint AS runs,
       sum(u.requests)::bigint AS requests,
       sum(u.errors)::bigint AS errors,
       sum(u.rate_limited)::bigint AS rate_limited,
       sum(u.input_tokens)::bigint AS input_tokens,
       sum(u.cache_write_tokens)::bigint AS cache_write_tokens,
       sum(u.cache_read_tokens)::bigint AS cache_read_tokens,
       sum(u.output_tokens)::bigint AS output_tokens,
       sum(u.reasoning_tokens)::bigint AS reasoning_tokens,
       min(u.first_at) AS first_at,
       max(u.last_at) AS last_at,
       CASE WHEN bool_and(u.est_cost_usd IS NOT NULL) THEN sum(u.est_cost_usd) END AS est_cost_usd
FROM run_llm_usage u
JOIN workflows w ON w.id = u.workflow_id
GROUP BY u.account_id, u.workflow_id, w.name, u.provider, u.model;

COMMENT ON VIEW workflow_llm_usage IS
    'Each workflow''s gateway use per provider and model over all its runs, with an estimated list-price cost (security_invoker: account rows only)';

-- Each subscription login's use through the gateway, per hour: quota burn and rate limits.
CREATE VIEW login_llm_usage_hourly WITH (security_invoker = true) AS
SELECT g.account_id,
       g.login_id,
       l.provider,
       l.login,
       date_trunc('hour', g.started_at) AS hour,
       count(*)::bigint AS requests,
       count(*) FILTER (WHERE g.status >= 400 OR g.error_type <> '')::bigint AS errors,
       count(*) FILTER (WHERE g.status IN (429, 529) OR g.error_type = 'rate_limited')::bigint AS rate_limited,
       count(*) FILTER (WHERE g.failover_from IS NOT NULL)::bigint AS failovers,
       count(DISTINCT g.run_id)::bigint AS runs,
       sum(g.input_tokens)::bigint AS input_tokens,
       sum(g.cache_write_tokens)::bigint AS cache_write_tokens,
       sum(g.cache_read_tokens)::bigint AS cache_read_tokens,
       sum(g.output_tokens)::bigint AS output_tokens,
       sum(g.reasoning_tokens)::bigint AS reasoning_tokens,
       CASE WHEN bool_and(p.model IS NOT NULL) THEN
           round(sum(g.input_tokens * p.input_usd_per_mtok
                     + g.cache_write_tokens * p.cache_write_usd_per_mtok
                     + g.cache_read_tokens * p.cache_read_usd_per_mtok
                     + g.output_tokens * p.output_usd_per_mtok) / 1000000, 6)
       END AS est_cost_usd
FROM gateway_requests g
JOIN broker_provider_logins l ON l.id = g.login_id
LEFT JOIN LATERAL (
    SELECT mp.model, mp.input_usd_per_mtok, mp.cache_write_usd_per_mtok, mp.cache_read_usd_per_mtok, mp.output_usd_per_mtok
    FROM model_prices mp
    WHERE mp.provider = g.provider AND mp.model = g.model AND mp.effective_from <= g.started_at
    ORDER BY mp.effective_from DESC
    LIMIT 1
) p ON true
GROUP BY g.account_id, g.login_id, l.provider, l.login, date_trunc('hour', g.started_at);

COMMENT ON VIEW login_llm_usage_hourly IS
    'Each subscription login''s gateway use per hour: requests, errors, rate limits, failovers, tokens and an estimated list-price cost (security_invoker: account rows only)';

-- Each subscription login's health over the last hour: error and rate-limit counts, time to first
-- byte and duration percentiles, and whether the gateway is skipping it (cooling).
CREATE VIEW gateway_health WITH (security_invoker = true) AS
WITH recent AS (
    SELECT g.login_id,
           count(*)::bigint AS requests,
           count(*) FILTER (WHERE g.status >= 400 OR g.error_type <> '')::bigint AS errors,
           count(*) FILTER (WHERE g.status IN (429, 529) OR g.error_type = 'rate_limited')::bigint AS rate_limited,
           count(*) FILTER (WHERE g.failover_from IS NOT NULL)::bigint AS failovers,
           percentile_cont(0.5) WITHIN GROUP (ORDER BY g.ttfb_ms) AS ttfb_p50_ms,
           percentile_cont(0.95) WITHIN GROUP (ORDER BY g.ttfb_ms) AS ttfb_p95_ms,
           percentile_cont(0.95) WITHIN GROUP (ORDER BY g.duration_ms) AS duration_p95_ms,
           max(g.started_at) AS last_request_at
    FROM gateway_requests g
    WHERE g.login_id IS NOT NULL AND g.started_at > now() - interval '1 hour'
    GROUP BY g.login_id
)
SELECT l.account_id,
       l.id AS login_id,
       l.provider,
       l.login,
       l.status AS login_status,
       coalesce(s.requests, 0) AS requests_1h,
       coalesce(s.errors, 0) AS errors_1h,
       coalesce(s.rate_limited, 0) AS rate_limited_1h,
       coalesce(s.failovers, 0) AS failovers_1h,
       CASE WHEN s.requests > 0 THEN s.errors::double precision / s.requests END AS error_rate_1h,
       s.ttfb_p50_ms,
       s.ttfb_p95_ms,
       s.duration_p95_ms,
       s.last_request_at,
       st.cooling_until,
       st.cooling_reason,
       coalesce(st.cooling_until > now(), false) AS cooling,
       st.last_status,
       st.last_seen_at
FROM broker_provider_logins l
LEFT JOIN recent s ON s.login_id = l.id
LEFT JOIN gateway_login_state st ON st.login_id = l.id;

COMMENT ON VIEW gateway_health IS
    'Each subscription login''s gateway health over the last hour: requests, errors, rate limits, failovers, TTFB p50/p95, duration p95, and whether it is cooling (security_invoker: account rows only)';
