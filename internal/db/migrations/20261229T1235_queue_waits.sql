-- Since when each run waits in its host's queue. Until now only its place in line was readable
-- (workflow_run_queue.queued_at), which an answered run, a moved one and one released from its
-- dependencies have from before they began to wait there.
-- Zero-downtime: a nullable column and a new view, which the version before this one does not know.
ALTER TABLE workflow_runs ADD COLUMN queue_wait_told_at timestamptz;
COMMENT ON COLUMN workflow_runs.queue_wait_told_at IS
    'When the bot that owns this run was last told that the run, which had begun, waits long in its host''s queue; NULL when never. Told once for each wait: again only when it is before workflow_run_queue_waits.waiting_since';

-- Each queue pass reads it for every queued run while it holds the host's queue lock.
CREATE INDEX workflow_run_events_wait_began ON workflow_run_events (run_id, at) WHERE kind IN ('queued', 'start_retry');

CREATE VIEW workflow_run_queue_waits WITH (security_invoker = true) AS
SELECT r.id AS run_id,
       r.account_id,
       r.host,
       greatest(coalesce((SELECT max(e.at) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind IN ('queued', 'start_retry')), r.created_at),
                r.moved_at) AS waiting_since,
       r.resume_queued_at IS NOT NULL OR r.workspace_id <> '' OR r.orchestrator_id <> '' OR r.project_agent_id <> '' OR r.step > 0
           OR EXISTS (SELECT 1 FROM workflow_run_host_moves m WHERE m.run_id = r.id AND m.kind = 'reschedule') AS began,
       r.queue_wait_told_at AS told_at
FROM workflow_runs r
WHERE r.runtime = 'paseo' AND (r.status = 'queued' OR r.start_retry_queued);

COMMENT ON VIEW workflow_run_queue_waits IS
    'Each run in a host''s queue and since when it waits there. Join workflow_run_queue on run_id for its place in line and why it waits';
COMMENT ON COLUMN workflow_run_queue_waits.waiting_since IS
    'When this wait began: the run was queued, its start retry was scheduled, or it came to this host';
COMMENT ON COLUMN workflow_run_queue_waits.began IS
    'Whether the run did some work before this wait (it was answered, came home from a burst host, or an agent or workspace of its exists)';
COMMENT ON COLUMN workflow_run_queue_waits.told_at IS
    'workflow_runs.queue_wait_told_at: when its owner bot was last told of a long wait. At or after waiting_since: told of this one';
