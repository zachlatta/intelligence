-- V2 workflow runs (runtime v2): a container run whose gateway is down waits in waiting_gateway,
-- and one the gateway refused because no subscription login can serve its provider waits in
-- waiting_quota (doc 04 §2.3 a). Both hold the run's container and resume to running by
-- themselves; only container runs ever enter them, as with waiting_budget.
ALTER TABLE workflow_runs DROP CONSTRAINT workflow_runs_status_check;
ALTER TABLE workflow_runs ADD CONSTRAINT workflow_runs_status_check CHECK (
    status IN (
        'waiting_dependency',
        'dependency_blocked',
        'queued',
        'finding_project',
        'starting',
        'running',
        'waiting',
        'waiting_budget',
        'waiting_gateway',
        'waiting_quota',
        'stalled',
        'succeeded',
        'failed',
        'canceled'
    )
);
