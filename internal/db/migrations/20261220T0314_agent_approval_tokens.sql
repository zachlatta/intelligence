-- Agent approval tokens: an agent on an enrolled host asks for a temporary token that lets it
-- approve, deny or give input to workflow runs on its own, within a scope (every run, one
-- repository, one workflow or one run) and until an expiry. The human approves the request in a
-- signed-in browser (and may narrow or widen its scope, actions and lifetime), or denies it. The
-- token is minted only when the requesting agent claims it with the claim secret it alone holds,
-- and shown that once: only SHA-256 hashes of the claim secret and the token are kept.

CREATE TABLE agent_approval_tokens (
    id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id            bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    status                text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'denied')),
    requested_host        text NOT NULL,
    requested_agent_id    text NOT NULL DEFAULT '',
    reason                text NOT NULL DEFAULT '',
    requested_scope       text NOT NULL CHECK (requested_scope IN ('all', 'repo', 'workflow', 'run')),
    requested_scope_value text NOT NULL DEFAULT '',
    requested_actions     text[] NOT NULL CHECK (cardinality(requested_actions) > 0
                              AND requested_actions <@ ARRAY['approve', 'deny', 'input']::text[]),
    requested_ttl_seconds integer NOT NULL CHECK (requested_ttl_seconds > 0 AND requested_ttl_seconds <= 2592000),
    claim_hash            text NOT NULL UNIQUE,
    created_at            timestamptz NOT NULL DEFAULT now(),
    request_expires_at    timestamptz NOT NULL,
    scope                 text CHECK (scope IN ('all', 'repo', 'workflow', 'run')),
    scope_value           text,
    actions               text[] CHECK (actions IS NULL OR (cardinality(actions) > 0
                              AND actions <@ ARRAY['approve', 'deny', 'input']::text[])),
    ttl_seconds           integer CHECK (ttl_seconds IS NULL OR (ttl_seconds > 0 AND ttl_seconds <= 2592000)),
    decided_at            timestamptz,
    decided_by            text NOT NULL DEFAULT '',
    decision_note         text NOT NULL DEFAULT '',
    expires_at            timestamptz,
    claimed_at            timestamptz,
    token_hash            text UNIQUE,
    token_prefix          text NOT NULL DEFAULT '',
    revoked_at            timestamptz,
    revoked_by            text NOT NULL DEFAULT '',
    revoke_reason         text NOT NULL DEFAULT '',
    last_used_at          timestamptz,
    use_count             integer NOT NULL DEFAULT 0,
    CHECK (status <> 'approved' OR (scope IS NOT NULL AND scope_value IS NOT NULL AND actions IS NOT NULL
        AND ttl_seconds IS NOT NULL AND decided_at IS NOT NULL AND expires_at IS NOT NULL)),
    CHECK ((claimed_at IS NULL) = (token_hash IS NULL)),
    CHECK (claimed_at IS NULL OR status = 'approved')
);

CREATE INDEX agent_approval_tokens_account_created ON agent_approval_tokens (account_id, created_at DESC, id DESC);

COMMENT ON TABLE agent_approval_tokens IS 'Agent approval tokens: an agent''s request for a temporary token to approve, deny or give input to workflow runs within a scope and until an expiry; the human''s decision in a browser; and the token once claimed. Only SHA-256 hashes of the claim secret and token are kept. Nothing is deleted when denied, expired or revoked.';
COMMENT ON COLUMN agent_approval_tokens.status IS 'pending (waiting on the human), approved or denied; see agent_approval_token_status.effective_status for expiry, claim and revocation';
COMMENT ON COLUMN agent_approval_tokens.requested_host IS 'Enrolled host whose key requested the token; only it can claim the token';
COMMENT ON COLUMN agent_approval_tokens.requested_agent_id IS 'PASEO_AGENT_ID of the requesting agent, when the CLI had one';
COMMENT ON COLUMN agent_approval_tokens.requested_scope IS 'Scope the agent asked for: all (every run of the account), repo, workflow or run';
COMMENT ON COLUMN agent_approval_tokens.requested_scope_value IS 'Repository (directory, name or URL), workflow UUID or run UUID for the requested scope; empty for all';
COMMENT ON COLUMN agent_approval_tokens.requested_actions IS 'Actions the agent asked for: approve (sign-off), deny (refuse an ask or sign-off), input (reply to an ask or send more input)';
COMMENT ON COLUMN agent_approval_tokens.scope IS 'Scope the human granted (NULL until approved)';
COMMENT ON COLUMN agent_approval_tokens.actions IS 'Actions the human granted (NULL until approved)';
COMMENT ON COLUMN agent_approval_tokens.expires_at IS 'When the token stops working: the approval time plus ttl_seconds';
COMMENT ON COLUMN agent_approval_tokens.claim_hash IS 'SHA-256 (hex) of the claim secret only the requesting agent holds; never the secret';
COMMENT ON COLUMN agent_approval_tokens.token_hash IS 'SHA-256 (hex) of the token, set when the agent claims it (shown once); never the token';
COMMENT ON COLUMN agent_approval_tokens.token_prefix IS 'First characters of the token, to recognise it';

ALTER TABLE agent_approval_tokens ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON agent_approval_tokens FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE agent_approval_token_uses (
    id         bigserial PRIMARY KEY,
    token_id   uuid NOT NULL REFERENCES agent_approval_tokens(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id     uuid REFERENCES workflow_runs(id) ON DELETE SET NULL,
    action     text NOT NULL,
    agent_id   text NOT NULL DEFAULT '',
    at         timestamptz NOT NULL DEFAULT now(),
    allowed    boolean NOT NULL,
    refusal    text NOT NULL DEFAULT ''
);

CREATE INDEX agent_approval_token_uses_token ON agent_approval_token_uses (token_id, at DESC);
CREATE INDEX agent_approval_token_uses_account ON agent_approval_token_uses (account_id, at DESC);

COMMENT ON TABLE agent_approval_token_uses IS 'Every use of an agent approval token on a workflow run, allowed or refused (and why): the audit trail of what agents did on the human''s behalf';

ALTER TABLE agent_approval_token_uses ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON agent_approval_token_uses FOR SELECT
    USING (account_id = (SELECT current_account_id()));

ALTER TABLE workflow_run_events
    ADD COLUMN agent_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL;

COMMENT ON COLUMN workflow_run_events.agent_token_id IS 'Agent approval token (agent_approval_tokens.id) an agent used to send this reply, approval, denial or input on the human''s behalf; NULL otherwise';

CREATE VIEW agent_approval_token_status WITH (security_invoker = true) AS
SELECT t.id,
       t.account_id,
       t.status,
       t.requested_host,
       t.requested_agent_id,
       t.reason,
       t.requested_scope,
       t.requested_scope_value,
       t.requested_actions,
       t.requested_ttl_seconds,
       t.created_at,
       t.request_expires_at,
       t.scope,
       t.scope_value,
       t.actions,
       t.ttl_seconds,
       t.decided_at,
       t.decided_by,
       t.decision_note,
       t.expires_at,
       t.claimed_at,
       t.token_prefix,
       t.revoked_at,
       t.revoked_by,
       t.revoke_reason,
       t.last_used_at,
       t.use_count,
       CASE
           WHEN t.status = 'denied' THEN 'denied'
           WHEN t.status = 'pending' AND t.request_expires_at <= now() THEN 'request_expired'
           WHEN t.status = 'pending' THEN 'pending'
           WHEN t.revoked_at IS NOT NULL THEN 'revoked'
           WHEN t.expires_at <= now() THEN 'expired'
           WHEN t.claimed_at IS NULL THEN 'approved'
           ELSE 'active'
       END AS effective_status,
       (t.status = 'approved' AND t.revoked_at IS NULL AND t.claimed_at IS NOT NULL AND t.expires_at > now()) AS active
FROM agent_approval_tokens t;

COMMENT ON VIEW agent_approval_token_status IS 'agent_approval_tokens without hashes, with effective_status (pending, request_expired, denied, approved = waiting for the agent to claim it, active, expired, revoked) and active';
