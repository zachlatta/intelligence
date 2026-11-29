-- Runs waiting on Zach release their host hold and park their agents; when answered while the
-- host is full, they re-enter the queue at the front (ahead of normal queued runs) and resume
-- cleanly when capacity returns.
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS park_command uuid REFERENCES commands(id);
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS resume_queued_at timestamptz;
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS resume_prompt text NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS resume_event_id bigint REFERENCES workflow_run_events(id);

CREATE OR REPLACE VIEW workflow_run_queue WITH (security_invoker = true) AS
SELECT r.id AS run_id, r.account_id, r.host, r.workflow_id,
       coalesce(nullif(r.task_summary, ''), r.title) AS title,
       row_number() OVER (PARTITION BY r.host ORDER BY
           (r.priority = 'immediate') DESC,
           (r.resume_queued_at IS NOT NULL) DESC,
           coalesce(r.resume_queued_at, r.created_at),
           r.id) AS position,
       r.queue_reason,
       coalesce(r.resume_queued_at, r.created_at) AS queued_at,
       r.priority
FROM workflow_runs r
WHERE r.status = 'queued' OR r.start_retry_queued;
