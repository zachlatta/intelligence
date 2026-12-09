-- Any agent can ask a model group for a model outside a workflow run (POST /api/model-suggestions,
-- `intelligence workflow suggest <group>`, the MCP tool suggest_model). Such a suggestion has no run
-- or step; it is still charged to its quota pool like a run's, since the charge reads provider,
-- login and long_window only.
--   host:         the host whose candidates were ranked (a run's host for run suggestions; the
--                 chosen host when the caller named none)
--   requested_by: 'run' for a run's suggestions; otherwise 'host:<name>' (a host key),
--                 'session' (a signed-in browser) or 'mcp:<token id>'
ALTER TABLE workflow_model_suggestions
    ALTER COLUMN run_id DROP NOT NULL,
    ALTER COLUMN step DROP NOT NULL,
    ADD COLUMN host text,
    ADD COLUMN requested_by text NOT NULL DEFAULT 'run';

UPDATE workflow_model_suggestions s SET host = r.host FROM workflow_runs r WHERE r.id = s.run_id;

ALTER TABLE workflow_model_suggestions
    ADD CONSTRAINT workflow_model_suggestions_requester CHECK (
        (run_id IS NOT NULL AND step IS NOT NULL AND requested_by = 'run')
        OR (run_id IS NULL AND step IS NULL AND requested_by <> 'run'));

COMMENT ON COLUMN workflow_model_suggestions.host IS 'Host whose model_group_candidates were ranked, or the chosen host when the caller named none (NULL if nothing was chosen)';
COMMENT ON COLUMN workflow_model_suggestions.requested_by IS 'run, or for a suggestion outside a run: host:<name>, session or mcp:<token id>';
