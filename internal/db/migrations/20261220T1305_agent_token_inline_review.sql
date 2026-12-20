-- Inline review of agent approval token requests in an MCP Apps chat (README, Agent approval
-- tokens). The owner decides a request in Intelligence's own framed panel by confirming the
-- account password there; the presigned link the chat holds only shows the request. decided_via
-- says where each decision was made, and agent_token_inline_attempts records every inline
-- confirmation, decided or refused (and why), which also bounds wrong passwords. Passwords are
-- never stored, only that one was wrong.

ALTER TABLE agent_approval_tokens
    ADD COLUMN decided_via text NOT NULL DEFAULT '' CHECK (decided_via IN ('', 'browser', 'mcp_card'));

UPDATE agent_approval_tokens SET decided_via = 'browser' WHERE status <> 'pending';

COMMENT ON COLUMN agent_approval_tokens.decided_via IS 'Where the human decided: browser (the signed-in /agent-tokens page) or mcp_card (the inline panel in an MCP Apps chat, confirmed with the account password); empty while pending';

CREATE TABLE agent_token_inline_attempts (
    id         bigserial PRIMARY KEY,
    token_id   uuid NOT NULL REFERENCES agent_approval_tokens(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    action     text NOT NULL CHECK (action IN ('approve', 'deny')),
    outcome    text NOT NULL CHECK (outcome IN ('approved', 'denied', 'bad_password', 'locked', 'refused')),
    detail     text NOT NULL DEFAULT '',
    at         timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX agent_token_inline_attempts_account ON agent_token_inline_attempts (account_id, at DESC);
CREATE INDEX agent_token_inline_attempts_token ON agent_token_inline_attempts (token_id, at DESC);

COMMENT ON TABLE agent_token_inline_attempts IS 'Every decision tried in the inline agent-token panel of an MCP Apps chat: approved, denied, or refused for a wrong password (bad_password), too many wrong passwords (locked) or another reason (refused, with detail). No password is kept.';

ALTER TABLE agent_token_inline_attempts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON agent_token_inline_attempts FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE OR REPLACE VIEW agent_approval_token_status WITH (security_invoker = true) AS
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
       (t.status = 'approved' AND t.revoked_at IS NULL AND t.claimed_at IS NOT NULL AND t.expires_at > now()) AS active,
       t.decided_via
FROM agent_approval_tokens t;
