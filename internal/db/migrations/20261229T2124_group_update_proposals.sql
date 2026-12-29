-- deploy: overlap (the list of operations only grows)
-- One proposal may update several workflows (workflow_update) or several schedules (schedule_update),
-- all or none. Its states are {"name", "items": [{"id", "name", "state"}]} instead of one state.
ALTER TABLE workflow_proposals DROP CONSTRAINT workflow_proposals_operation_check;
ALTER TABLE workflow_proposals ADD CONSTRAINT workflow_proposals_operation_check
    CHECK (operation IN ('create', 'update', 'delete', 'run', 'workflow_update', 'schedule_update',
        'bot_create', 'bot_update', 'bot_delete', 'bot_unarchive', 'channel_post'));
COMMENT ON COLUMN workflow_proposals.operation IS 'What approval does: create, update or delete one workflow; run (start one run); workflow_update or schedule_update (several workflows or schedules, all or none: each state is {"name", "items": [{"id", "name", "state"}]}); bot_create, bot_update, bot_delete or bot_unarchive; channel_post (post one message in Channels)';

-- Whether any one item of a group is no longer as before_state has it. A schedule's firings move neither
-- its revision nor, until it ends, its status. plpgsql, which Postgres plans when it is first called: needs_you
-- and its count read workflow_proposal_status, and with no such proposal waiting they plan none of this.
CREATE FUNCTION workflow_proposal_group_changed(account bigint, operation text, before_state jsonb) RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY INVOKER SET search_path = public, pg_temp AS $$
BEGIN
    IF workflow_proposal_group_changed.operation = 'workflow_update' THEN
        RETURN EXISTS (
            SELECT 1 FROM jsonb_array_elements(workflow_proposal_group_changed.before_state->'items') i
            LEFT JOIN workflows w ON w.id = (i->>'id')::uuid AND w.account_id = account
            LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
            WHERE i->'state' IS DISTINCT FROM
                jsonb_build_object('name', w.name, 'description', w.description,
                  'version', w.version, 'isDefault', w.is_default,
                  'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition));
    END IF;
    RETURN EXISTS (
        SELECT 1 FROM jsonb_array_elements(workflow_proposal_group_changed.before_state->'items') i
        LEFT JOIN workflow_schedules s ON s.id = (i->>'id')::uuid AND s.account_id = account
        WHERE s.id IS NULL OR s.revision <> (i->'state'->>'revision')::integer
            OR s.status <> i->'state'->>'status' OR s.pending_model IS NOT NULL OR s.pending_host IS NOT NULL);
END $$;
COMMENT ON FUNCTION workflow_proposal_group_changed(bigint, text, jsonb) IS 'Whether a workflow or schedule of a workflow_update or schedule_update proposal changed since it was proposed: workflow_proposal_status calls it';

-- workflow_proposal_status, as 20261229T1411_channel_post_proposals has it, with that.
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
    WHEN p.operation = 'bot_unarchive' AND (
        b.id IS NULL
        OR b.deleted_at IS NULL
        OR (p.before_state ? 'updatedAt' AND (p.before_state->>'updatedAt')::timestamptz IS DISTINCT FROM b.updated_at)
    ) THEN 'stale'
    WHEN p.operation = 'channel_post' AND NOT channel_post_fresh(p.account_id, p.proposed_state) THEN 'stale'
    WHEN p.operation IN ('workflow_update', 'schedule_update')
        AND public.workflow_proposal_group_changed(p.account_id, p.operation, p.before_state) THEN 'stale'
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
    coalesce(b.name, p.proposed_state->>'name', p.before_state->>'name', '') AS bot_name,
    p.reason
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
LEFT JOIN bots b ON b.id = p.bot_id;
