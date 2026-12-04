-- Ephemeral PDW access for devboxes (internal/pdwtokens). With DEVBOXES_PDW_ADMIN_TOKEN set, the
-- server mints one short-lived, idle-expiring, agent-scope PDW token per host the broker leases
-- to (every ephemeral devbox, and a long-lived host whose broker_lease_hosts.pdw is on), hands it
-- over in the host's lease sync (RAM only, never on disk), rotates it before its hard end, and
-- revokes it in PDW when the host's teardown starts or it stops being eligible. Like a Tailscale
-- ephemeral key: a box that dies holds a token that ends on its own at its TTL, or sooner if idle.
--
-- The bearer secret is kept only as AES-256-GCM ciphertext sealed with INTELLIGENCE_SECRETS_KEY
-- and bound to the row (id, account, host), so read-only SQL sees bytes it cannot open. PDW's
-- token id is not a secret: it is what `pdw token revoke` and PDW's own token list name.

ALTER TABLE broker_lease_hosts ADD COLUMN pdw boolean NOT NULL DEFAULT false;
UPDATE broker_lease_hosts SET pdw = true WHERE kind = 'devbox';

CREATE TABLE host_pdw_tokens (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    host              text NOT NULL CHECK (host <> ''),
    token_id          text NOT NULL CHECK (token_id <> ''),  -- PDW's id for the token
    client_name       text NOT NULL,                         -- the client name it authenticates as
    sealed            bytea NOT NULL,                        -- the bearer secret, sealed
    issued_at         timestamptz NOT NULL,
    expires_at        timestamptz NOT NULL,                  -- its hard end in PDW
    idle_timeout_s    integer NOT NULL,                      -- PDW ends it after this long unused
    last_synced_at    timestamptz,
    syncs             integer NOT NULL DEFAULT 0,
    revoked_at        timestamptz,
    -- teardown: the host's teardown started; policy: the host no longer takes PDW access;
    -- rotated: replaced by a newer token before its end; expired: past expires_at; manual
    revoke_reason     text NOT NULL DEFAULT '' CHECK (revoke_reason IN ('', 'teardown', 'policy', 'rotated', 'expired', 'manual')),
    remote_revoked_at timestamptz,                           -- when PDW confirmed the revoke
    remote_error      text NOT NULL DEFAULT '',              -- the last failed revoke; never a token
    CHECK ((revoked_at IS NULL) = (revoke_reason = ''))
);

-- One live token per host.
CREATE UNIQUE INDEX host_pdw_tokens_live ON host_pdw_tokens (host) WHERE revoked_at IS NULL;
CREATE INDEX host_pdw_tokens_account ON host_pdw_tokens (account_id, issued_at DESC);
-- The sweep's queue: revoked here, not yet in PDW.
CREATE INDEX host_pdw_tokens_unrevoked ON host_pdw_tokens (revoked_at)
    WHERE revoked_at IS NOT NULL AND remote_revoked_at IS NULL;

ALTER TABLE host_pdw_tokens ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON host_pdw_tokens FOR SELECT
    USING (account_id = (SELECT current_account_id()));
