-- Agent approval tokens and bot agent sessions can handle the full proposal lifecycle
-- (proposal-approve, proposal-reject, proposal-edit, proposal-withdraw) plus a separate
-- permission (proposal-approve-privileged) for approving proposals that create or change a
-- workflow, schedule, secret, or token. Each permission is off by default unless granted.
-- Every proposal edit records a new revision in workflow_proposal_revisions and resets any prior
-- approval; every action/decision records who acted (and which token or bot session, on the
-- owner's behalf) in workflow_proposal_events and agent_approval_token_uses.

ALTER TABLE agent_approval_tokens
    DROP CONSTRAINT agent_approval_tokens_requested_actions_check,
    DROP CONSTRAINT agent_approval_tokens_actions_check;

ALTER TABLE agent_approval_tokens
    ADD CONSTRAINT agent_approval_tokens_requested_actions_check
        CHECK (cardinality(requested_actions) > 0
            AND requested_actions <@ ARRAY[
                'approve', 'deny', 'input', 'launch', 'create',
                'proposal-approve', 'proposal-reject', 'proposal-edit', 'proposal-withdraw',
                'proposal-approve-privileged'
            ]::text[]),
    ADD CONSTRAINT agent_approval_tokens_actions_check
        CHECK (actions IS NULL OR (cardinality(actions) > 0
            AND actions <@ ARRAY[
                'approve', 'deny', 'input', 'launch', 'create',
                'proposal-approve', 'proposal-reject', 'proposal-edit', 'proposal-withdraw',
                'proposal-approve-privileged'
            ]::text[])),
    ADD CONSTRAINT agent_approval_tokens_requested_privileged_needs_approve
        CHECK (NOT ('proposal-approve-privileged' = ANY (requested_actions))
            OR 'proposal-approve' = ANY (requested_actions)),
    ADD CONSTRAINT agent_approval_tokens_granted_privileged_needs_approve
        CHECK (actions IS NULL
            OR NOT ('proposal-approve-privileged' = ANY (actions))
            OR 'proposal-approve' = ANY (actions));

COMMENT ON COLUMN agent_approval_tokens.requested_actions IS 'Actions the agent asked for: approve, deny, input, launch, create, proposal-approve, proposal-reject, proposal-edit, proposal-withdraw, proposal-approve-privileged';
COMMENT ON COLUMN agent_approval_tokens.actions IS 'Actions the human granted (NULL until approved)';

ALTER TABLE agent_approval_token_uses
    ADD COLUMN proposal_id uuid REFERENCES workflow_proposals(id) ON DELETE SET NULL;

CREATE INDEX agent_approval_token_uses_proposal ON agent_approval_token_uses (proposal_id, at DESC)
    WHERE proposal_id IS NOT NULL;

COMMENT ON COLUMN agent_approval_token_uses.proposal_id IS 'Workflow proposal (workflow_proposals.id) the use touched; NULL for non-proposal uses';

ALTER TABLE workflow_proposals
    ADD COLUMN revision               integer NOT NULL DEFAULT 1 CHECK (revision > 0),
    ADD COLUMN approved_at            timestamptz,
    ADD COLUMN approved_by            text NOT NULL DEFAULT '',
    ADD COLUMN decided_by             text NOT NULL DEFAULT '',
    ADD COLUMN decided_agent_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL,
    ADD COLUMN decided_agent_id       text NOT NULL DEFAULT '',
    ADD COLUMN filed_by_agent_id      text NOT NULL DEFAULT '';

COMMENT ON COLUMN workflow_proposals.revision IS 'Monotonic proposal revision number, starting at 1 and incremented on each edit (see workflow_proposal_revisions)';
COMMENT ON COLUMN workflow_proposals.approved_at IS 'When the proposal was approved; reset to NULL if a pending proposal is edited';
COMMENT ON COLUMN workflow_proposals.approved_by IS 'Who approved the proposal; reset to empty string if a pending proposal is edited';
COMMENT ON COLUMN workflow_proposals.decided_by IS 'Actor that decided (approved, rejected, or withdrew) the proposal';
COMMENT ON COLUMN workflow_proposals.decided_agent_token_id IS 'Agent approval token or bot agent session (agent_approval_tokens.id) that decided this proposal on the owner''s behalf; NULL for human decisions';
COMMENT ON COLUMN workflow_proposals.decided_agent_id IS 'PASEO_AGENT_ID or bot:<slug> that decided this proposal with an agent approval token or bot agent session';
COMMENT ON COLUMN workflow_proposals.filed_by_agent_id IS 'Server-recorded PASEO_AGENT_ID (X-Paseo-Agent header) or bot actor that filed this proposal; not caller-overridable via JSON';

-- Append new columns at the end of workflow_proposal_status to preserve existing column order.
CREATE OR REPLACE VIEW workflow_proposal_status WITH (security_invoker = true) AS
SELECT p.id, p.account_id, p.proposer, p.operation, p.workflow_id, p.summary, p.proposed_by, p.run_id,
    p.withdraw_reason, p.replaces_id, p.before_state, p.proposed_state, p.after_state, p.status,
    p.created_at, p.expires_at, p.decided_at, p.undone_at, p.undo_state, p.input, p.started_run_id,
    CASE
    WHEN p.status <> 'pending' THEN p.status
    WHEN p.expires_at <= now() THEN 'expired'
    WHEN p.operation <> 'create' AND p.before_state IS DISTINCT FROM
        jsonb_build_object('name', w.name, 'description', w.description,
          'version', w.version, 'isDefault', w.is_default,
          'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition) THEN 'stale'
    ELSE 'pending'
END AS effective_status,
    p.host,
    p.reject_reason,
    p.repo,
    p.secret_slots,
    p.revision,
    p.approved_at,
    p.approved_by,
    p.decided_by,
    p.decided_agent_token_id,
    p.decided_agent_id,
    p.filed_by_agent_id
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version;

CREATE TABLE workflow_proposal_revisions (
    id             bigserial PRIMARY KEY,
    proposal_id    uuid NOT NULL REFERENCES workflow_proposals(id) ON DELETE CASCADE,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    revision       integer NOT NULL CHECK (revision > 0),
    summary        text NOT NULL,
    input          text NOT NULL DEFAULT '',
    repo           text NOT NULL DEFAULT '',
    proposed_state jsonb,
    actor          text NOT NULL DEFAULT '',
    actor_agent_id text NOT NULL DEFAULT '',
    agent_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL,
    bot_id         uuid REFERENCES bots(id) ON DELETE SET NULL,
    bot_turn_id    uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    at             timestamptz NOT NULL DEFAULT now(),
    UNIQUE (proposal_id, revision)
);

CREATE INDEX workflow_proposal_revisions_proposal ON workflow_proposal_revisions (proposal_id, revision DESC);
CREATE INDEX workflow_proposal_revisions_account ON workflow_proposal_revisions (account_id, at DESC);

COMMENT ON TABLE workflow_proposal_revisions IS 'Revision history of workflow proposals: each edit to a pending proposal''s summary, input, repo, or proposed_state records a new revision and who made it';
COMMENT ON COLUMN workflow_proposal_revisions.revision IS '1-based revision number matching workflow_proposals.revision';
COMMENT ON COLUMN workflow_proposal_revisions.agent_token_id IS 'Agent approval token or bot agent session that made this revision; NULL for non-token edits';
COMMENT ON COLUMN workflow_proposal_revisions.bot_id IS 'Bot whose agent session made this revision; NULL otherwise';
COMMENT ON COLUMN workflow_proposal_revisions.bot_turn_id IS 'Bot turn that made this revision; NULL otherwise';

ALTER TABLE workflow_proposal_revisions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_proposal_revisions FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE workflow_proposal_events (
    id             bigserial PRIMARY KEY,
    proposal_id    uuid NOT NULL REFERENCES workflow_proposals(id) ON DELETE CASCADE,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    kind           text NOT NULL CHECK (kind IN ('approved', 'rejected', 'edited', 'withdrawn', 'undone', 'reopened')),
    actor          text NOT NULL DEFAULT '',
    actor_agent_id text NOT NULL DEFAULT '',
    agent_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL,
    bot_id         uuid REFERENCES bots(id) ON DELETE SET NULL,
    bot_turn_id    uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    revision       integer,
    reason         text NOT NULL DEFAULT '',
    on_behalf_of   boolean NOT NULL DEFAULT false,
    at             timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX workflow_proposal_events_proposal ON workflow_proposal_events (proposal_id, id);
CREATE INDEX workflow_proposal_events_account ON workflow_proposal_events (account_id, at DESC);

COMMENT ON TABLE workflow_proposal_events IS 'Audit history of actions and decisions on workflow proposals (approved, rejected, edited, withdrawn, undone, reopened), recording which agent approval token or bot session acted on the owner''s behalf';
COMMENT ON COLUMN workflow_proposal_events.on_behalf_of IS 'True when an agent approval token or bot agent session acted on the owner''s behalf';

ALTER TABLE workflow_proposal_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_proposal_events FOR SELECT
    USING (account_id = (SELECT current_account_id()));
