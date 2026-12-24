-- Whether what a run last said it does (workflow_runs.current_activity) is still what it does. A run
-- that was queued, held or parked after its last report kept showing that report as current.
-- One rule for the pages and for SQL readers, beside the rest of what they show of an activity.
-- Zero-downtime: one column more at the end of the view, which the version before this one reads by name.
CREATE OR REPLACE VIEW workflow_run_activity WITH (security_invoker = true) AS
SELECT r.id AS run_id,
       r.account_id,
       ws.waiting_on AS activity_waiting_on,
       CASE WHEN ws.waiting_on <> '' OR
           (r.activity_eta_estimated AND r.activity_eta <= now())
           THEN NULL ELSE r.activity_eta END AS activity_eta,
       r.activity_eta_estimated AND ws.waiting_on = '' AND r.activity_eta > now()
           AS activity_eta_estimated,
       CASE
           WHEN r.status IN ('succeeded', 'failed', 'canceled') THEN 'ended'
           WHEN r.status = 'queued' OR r.start_retry_queued THEN 'queued'
           WHEN r.status IN ('waiting', 'parked_signoff') AND EXISTS (
               SELECT 1 FROM signoff_changes h WHERE h.run_id = r.id AND h.hold_state = 'waiting') THEN 'held'
           WHEN r.status = 'stalled' THEN 'stalled'
           WHEN r.status IN ('finding_project', 'starting', 'running') THEN ''
           ELSE 'waiting'
       END AS activity_superseded_by
FROM workflow_runs r
JOIN workflow_run_wait_status ws ON ws.run_id = r.id;

COMMENT ON COLUMN workflow_run_activity.activity_superseded_by IS
    'Why workflow_runs.current_activity is not what the run does now: queued, held (approved, and held for another run), waiting, stalled or ended; empty while the run is at work. Its age is activity_updated_at';
