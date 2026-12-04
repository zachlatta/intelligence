-- Which runtime a workflow run or a Grimm session runs on, so V2 container runs can live alongside
-- V1 ones. Every existing and new row is 'paseo' (V1: agents on a host's Paseo daemon), and every
-- background loop that drives a run or session through Paseo selects only runtime = 'paseo'.
-- 'container' is reserved for V2 and refused by the app until that runtime is enabled.
ALTER TABLE workflow_runs
    ADD COLUMN runtime text NOT NULL DEFAULT 'paseo' CHECK (runtime IN ('paseo', 'container'));
COMMENT ON COLUMN workflow_runs.runtime IS 'Runtime the run executes on, snapshotted from its workflow definition at start: paseo (V1, the host''s Paseo daemon) or container (V2, not enabled yet)';

ALTER TABLE grimm_sessions
    ADD COLUMN runtime text NOT NULL DEFAULT 'paseo' CHECK (runtime IN ('paseo', 'container'));
COMMENT ON COLUMN grimm_sessions.runtime IS 'Runtime the session''s manager and workers run on: paseo (V1, the host''s Paseo daemon) or container (V2, not enabled yet)';
