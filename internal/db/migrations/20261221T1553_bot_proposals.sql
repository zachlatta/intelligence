-- Bot lifecycle proposals (bot_create, bot_update, bot_delete) and pre-approvable agent token
-- actions for full bot management (bot_edit, bot_delete).

ALTER TABLE workflow_proposals
    DROP CONSTRAINT workflow_proposals_operation_check;

ALTER TABLE workflow_proposals
    ADD CONSTRAINT workflow_proposals_operation_check
        CHECK (operation IN ('create', 'update', 'delete', 'run', 'bot_create', 'bot_update', 'bot_delete')),
    ADD COLUMN bot_id uuid REFERENCES bots(id) ON DELETE SET NULL;

CREATE INDEX workflow_proposals_bot
    ON workflow_proposals (bot_id, created_at DESC)
    WHERE bot_id IS NOT NULL;

COMMENT ON COLUMN workflow_proposals.bot_id IS 'Bot created, updated or archived by a bot_create, bot_update or bot_delete proposal; NULL for workflow proposals and pending bot_create proposals';

-- Keep every column of workflow_proposal_status in order (including the proposal lifecycle columns
-- revision through filed_by_agent_id) and append bot_id, bot_slug and bot_name. Bot operations have
-- no workflow, so only workflow operations compare before_state with the workflow; bot_update and
-- bot_delete compare with the bot instead. Other views select from this one, so it is replaced in
-- place (CREATE OR REPLACE may only append columns), never dropped.
CREATE OR REPLACE VIEW workflow_proposal_status WITH (security_invoker = true) AS
SELECT p.id, p.account_id, p.proposer, p.operation, p.workflow_id, p.summary, p.proposed_by, p.run_id,
    p.withdraw_reason, p.replaces_id, p.before_state, p.proposed_state, p.after_state, p.status,
    p.created_at, p.expires_at, p.decided_at, p.undone_at, p.undo_state, p.input, p.started_run_id,
    CASE
    WHEN p.status <> 'pending' THEN p.status
    WHEN p.expires_at <= now() THEN 'expired'
    WHEN p.operation IN ('update', 'delete', 'run') AND p.before_state IS DISTINCT FROM
        jsonb_build_object('name', w.name, 'description', w.description,
          'version', w.version, 'isDefault', w.is_default,
          'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition) THEN 'stale'
    WHEN p.operation IN ('bot_update', 'bot_delete') AND (
        b.id IS NULL
        OR b.deleted_at IS NOT NULL
        OR (p.before_state ? 'updatedAt' AND (p.before_state->>'updatedAt')::timestamptz IS DISTINCT FROM b.updated_at)
    ) THEN 'stale'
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
    p.filed_by_agent_id,
    p.bot_id,
    coalesce(b.slug, p.proposed_state->>'slug', p.before_state->>'slug', '') AS bot_slug,
    coalesce(b.name, p.proposed_state->>'name', p.before_state->>'name', '') AS bot_name
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
LEFT JOIN bots b ON b.id = p.bot_id;

-- Allow explicit bot_edit and bot_delete actions on agent approval tokens, alongside every existing
-- action (including the proposal lifecycle actions).
ALTER TABLE agent_approval_tokens
    DROP CONSTRAINT agent_approval_tokens_requested_actions_check,
    DROP CONSTRAINT agent_approval_tokens_actions_check;

ALTER TABLE agent_approval_tokens
    ADD CONSTRAINT agent_approval_tokens_requested_actions_check
        CHECK (cardinality(requested_actions) > 0
            AND requested_actions <@ ARRAY[
                'approve', 'deny', 'input', 'launch', 'create',
                'proposal-approve', 'proposal-reject', 'proposal-edit', 'proposal-withdraw',
                'proposal-approve-privileged', 'bot_edit', 'bot_delete'
            ]::text[]),
    ADD CONSTRAINT agent_approval_tokens_actions_check
        CHECK (actions IS NULL OR (cardinality(actions) > 0
            AND actions <@ ARRAY[
                'approve', 'deny', 'input', 'launch', 'create',
                'proposal-approve', 'proposal-reject', 'proposal-edit', 'proposal-withdraw',
                'proposal-approve-privileged', 'bot_edit', 'bot_delete'
            ]::text[]));

COMMENT ON COLUMN agent_approval_tokens.requested_actions IS 'Actions the agent asked for: approve (sign-off), deny (refuse an ask or sign-off), input (reply to an ask or send more input), launch (start runs of the selected workflows), create (make a new workflow definition or non-primary bot), proposal-approve, proposal-reject, proposal-edit, proposal-withdraw, proposal-approve-privileged, bot_edit (edit any bot, its files and routines) or bot_delete (archive a bot)';
COMMENT ON COLUMN agent_approval_tokens.actions IS 'Actions the human granted (NULL until approved)';
COMMENT ON COLUMN agent_approval_token_uses.bot_id IS 'Bot the use touched (bot_create, bot_update, bot_delete, bot_file_put, bot_file_delete, bot_routine_create, bot_routine_update, bot_routine_delete, bot_message, bot_thread, bot_routine_run, bot_turn_cancel, bot_gate_test, bot_gate_test_command); NULL otherwise';
