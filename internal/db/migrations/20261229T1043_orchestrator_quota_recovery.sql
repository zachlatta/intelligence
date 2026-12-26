-- The run row serializes the stall watchdog, input, model waits and moves.
ALTER TABLE workflow_runs ADD COLUMN orchestrator_recovery jsonb;
COMMENT ON COLUMN workflow_runs.orchestrator_recovery IS
    'Paseo quota recovery. Old agent and transcript boundary, step, phase, last command and reason. A replacement stays fenced to the new orchestrator_id.';

CREATE INDEX workflow_runs_quota_old_agent
    ON workflow_runs (host, (orchestrator_recovery->>'Old'))
    WHERE orchestrator_recovery IS NOT NULL;
