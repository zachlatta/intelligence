-- Client gateway tokens: long-lived, named, host-scoped igt_ tokens a signed-in user mints for an
-- interactive client (T3 Code's Claude and Codex instances) on one of the account's hosts
-- (POST /api/gateway-tokens). They are derived_credentials rows of kind gateway with no run
-- credential, like the host key's 24-hour host-scoped token, and differ only in carrying a name,
-- lasting up to ten years and having no token cap unless one is asked for. They are stored hashed,
-- bound to their host, and revoked at once by POST /api/gateway-tokens/{id}/revoke (the
-- run_credential_revoked NOTIFY tells the gateway).

ALTER TABLE derived_credentials
    ADD COLUMN client_name text CHECK (client_name IS NULL OR (
        kind = 'gateway' AND run_credential_id IS NULL
        AND client_name = btrim(client_name) AND char_length(client_name) BETWEEN 1 AND 100));

COMMENT ON COLUMN derived_credentials.client_name IS
    'A client gateway token''s name (a long-lived host-scoped igt_ minted by a signed-in user for an interactive client); NULL for every other credential';

CREATE VIEW client_gateway_tokens WITH (security_invoker = true) AS
SELECT d.id,
       d.account_id,
       d.client_name AS name,
       d.host,
       d.providers,
       d.cap_tokens,
       d.budget_usd,
       d.minted_at,
       u.last_used_at,
       u.tokens AS used_tokens,
       d.expires_at,
       d.revoked_at,
       d.revoked_at IS NULL AND d.expires_at > now() AS active
FROM derived_credentials d
CROSS JOIN LATERAL (
    SELECT max(g.started_at) AS last_used_at,
           coalesce(sum(g.input_tokens + g.cache_write_tokens + g.cache_read_tokens + g.output_tokens), 0)::bigint AS tokens
    FROM gateway_requests g
    WHERE g.credential_id = d.id
) u
WHERE d.kind = 'gateway' AND d.client_name IS NOT NULL;

COMMENT ON VIEW client_gateway_tokens IS
    'Each client gateway token (a long-lived, named, host-scoped igt_ for an interactive client such as T3 Code): name, host, providers, cap (NULL: none), budget, when minted, last used, tokens used, expiry and revocation; never a token or its hash (security_invoker: account rows only)';

-- A host that leaves the account (its host_keys row deleted: Remove on the account page, a devbox
-- torn down) ends the account's live gateway tokens for it, so a token left on the machine stops
-- working at once (derived_credentials_revoked_notify tells the gateway). host is host_keys' key,
-- so a deleted row is the host's only one; re-keying a host updates its row and ends nothing.
CREATE FUNCTION host_keys_revoke_gateway_tokens() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE derived_credentials
       SET revoked_at = now(), revoke_result = 'ok'
     WHERE account_id = OLD.account_id AND host = OLD.host AND kind = 'gateway' AND revoked_at IS NULL;
    RETURN OLD;
END;
$$;

CREATE TRIGGER host_keys_revoke_gateway_tokens
    AFTER DELETE ON host_keys
    FOR EACH ROW
    EXECUTE FUNCTION host_keys_revoke_gateway_tokens();
