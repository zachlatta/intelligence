-- Record the bot that owns a workflow run (started or proposed by a bot) so asks and sign-offs
-- wait on the bot rather than the account owner, while preserving escalations (--blocked-by
-- credential/money/destructive/security, explicit escalation) and safety fallbacks (>12h wait,
-- deleted/paused bot, or no active session that can answer the run). Backfills nothing.

ALTER TABLE workflow_runs
    ADD COLUMN owner_bot_id uuid REFERENCES bots(id) ON DELETE SET NULL,
    ADD COLUMN owner_bot_slug text NOT NULL DEFAULT '',
    ADD COLUMN ask_blocked_by text NOT NULL DEFAULT '',
    ADD COLUMN escalated_to_owner boolean NOT NULL DEFAULT false,
    ADD COLUMN escalated_reason text NOT NULL DEFAULT '';

CREATE INDEX workflow_runs_owner_bot
    ON workflow_runs (owner_bot_id)
    WHERE owner_bot_id IS NOT NULL;

COMMENT ON COLUMN workflow_runs.owner_bot_id IS 'Bot that owns this run (started or proposed it); NULL when owned by the account owner';
COMMENT ON COLUMN workflow_runs.owner_bot_slug IS 'Slug of the bot that owns this run at creation; empty when owned by the account owner';
COMMENT ON COLUMN workflow_runs.ask_blocked_by IS 'Normalized --blocked-by reason of the current ask (credential, money, destructive, security, scope-change, other); empty when none or after reply';
COMMENT ON COLUMN workflow_runs.escalated_to_owner IS 'True when a bot explicitly escalated the current ask or sign-off to the account owner; cleared on reply';
COMMENT ON COLUMN workflow_runs.escalated_reason IS 'Optional reason given when a bot explicitly escalated the current ask or sign-off to the account owner';

ALTER TABLE workflow_proposals
    ADD COLUMN owner_bot_id uuid REFERENCES bots(id) ON DELETE SET NULL,
    ADD COLUMN owner_bot_slug text NOT NULL DEFAULT '';

COMMENT ON COLUMN workflow_proposals.owner_bot_id IS 'Bot that proposed this run proposal (copied to workflow_runs.owner_bot_id on approval); NULL otherwise';
COMMENT ON COLUMN workflow_proposals.owner_bot_slug IS 'Slug of the bot that proposed this run proposal (copied to workflow_runs.owner_bot_slug on approval); empty otherwise';
