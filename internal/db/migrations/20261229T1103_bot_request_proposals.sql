-- The proposal that started a run. Alone here for the same reason as
-- the launches before it.
CREATE INDEX bot_request_started ON workflow_proposals (started_run_id)
    WHERE started_run_id IS NOT NULL;
