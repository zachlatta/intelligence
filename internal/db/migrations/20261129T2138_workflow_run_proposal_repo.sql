-- A run proposal may name an explicit repository directory (for example via Grimm's
-- `workflow request --repo`). Empty: no explicit repo (match-mode workflows use the project finder).
-- When set, approval skips the project finder and starts the run directly in that repository.
ALTER TABLE workflow_proposals ADD COLUMN repo text NOT NULL DEFAULT '';
COMMENT ON COLUMN workflow_proposals.repo IS 'Run proposals: optional explicit repository directory chosen for the run; skips project finder when set';

-- Backfill any existing Grimm run proposals that recorded a repo on grimm_workflow_runs.
UPDATE workflow_proposals p
SET repo = g.repo
FROM grimm_workflow_runs g
WHERE g.proposal_id = p.id AND p.repo = '' AND g.repo <> '';

-- Record the explicitly requested repository on workflow_runs too, so direct API runs and
-- retries (including retries of retries) preserve the explicit repo without re-running the finder.
ALTER TABLE workflow_runs ADD COLUMN requested_repo text NOT NULL DEFAULT '';
COMMENT ON COLUMN workflow_runs.requested_repo IS 'Explicit repository directory requested for this run (via API, proposal, or retry); empty when chosen by finder or workflow definition';

UPDATE workflow_runs r
SET requested_repo = p.repo
FROM workflow_proposals p
WHERE p.started_run_id = r.id AND r.requested_repo = '' AND p.repo <> '';

-- Append repo at the end so workflow_proposal_status keeps its existing column order.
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
    p.repo
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version;
