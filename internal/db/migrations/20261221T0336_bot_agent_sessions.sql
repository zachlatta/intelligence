-- Bot agent sessions: a bot asks the owner, from one of its turns, for an agent approval token of
-- its own, so it can approve, deny, answer, give input to and launch workflow runs itself within
-- what the owner grants. The token belongs to the bot (bot_id), not to an agent on a host: it is
-- never claimed or shown to anyone. Approving it makes it live at once, and only the bot's own
-- turns use it, through /api/bot-turns/{id}/... A bot holds one session at a time: approving a
-- new one revokes the one before it, and archiving the bot revokes its session and denies its
-- pending request.

ALTER TABLE agent_approval_tokens
    ADD COLUMN bot_id uuid REFERENCES bots(id) ON DELETE SET NULL;

CREATE INDEX agent_approval_tokens_bot ON agent_approval_tokens (bot_id, created_at DESC) WHERE bot_id IS NOT NULL;

COMMENT ON COLUMN agent_approval_tokens.bot_id IS 'For a bot agent session: the bot that asked and holds it. Its token is never claimed or shown; only the bot''s own turns use it (README, Bots: Agent sessions). NULL for a token an agent on a host claims';

ALTER TABLE agent_approval_token_uses
    ADD COLUMN bot_turn_id uuid REFERENCES bot_turns(id) ON DELETE SET NULL;

COMMENT ON COLUMN agent_approval_token_uses.bot_turn_id IS 'For a use of a bot agent session: the bot turn that acted; NULL otherwise';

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
       t.decided_via,
       t.requested_workflow_ids,
       t.workflow_ids,
       t.requested_launch_repos,
       t.launch_repos,
       t.bot_id,
       coalesce(b.slug, '') AS bot_slug,
       coalesce(b.name, '') AS bot_name
FROM agent_approval_tokens t
LEFT JOIN bots b ON b.id = t.bot_id;

COMMENT ON VIEW agent_approval_token_status IS 'agent_approval_tokens without hashes, with effective_status (pending, request_expired, denied, approved = waiting for the agent to claim it, active, expired, revoked) and active; a bot agent session names its bot (bot_id, bot_slug, bot_name) and is active from its approval';
