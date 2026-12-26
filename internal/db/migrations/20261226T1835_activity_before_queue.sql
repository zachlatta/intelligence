-- A run's last report from before it last left the queue (workflow_runs.dequeued_at) is not what it does
-- now, though it is at work again: until it reports again, workflow_run_activity.activity_superseded_by
-- is 'resumed'. A run that simply works on was not dequeued since, and keeps its report.
-- Zero-downtime: the same columns; the version before this one shows any reason it is given.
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
           WHEN r.status IN ('finding_project', 'starting', 'running') THEN
               CASE WHEN r.activity_updated_at < r.dequeued_at THEN 'resumed' ELSE '' END
           ELSE 'waiting'
       END AS activity_superseded_by,
       ws.needs_owner
FROM workflow_runs r
JOIN workflow_run_wait_status ws ON ws.run_id = r.id;
COMMENT ON COLUMN workflow_run_activity.activity_superseded_by IS
    'Why workflow_runs.current_activity is not what the run does now: queued, held (approved, and held for another run), waiting, stalled, ended, or resumed (at work again, but it said so before it last left the queue); empty while the run is at work on it. Its age is activity_updated_at';
COMMENT ON COLUMN workflow_runs_in_flight.status_current IS 'Whether status_text is what it does now: said in the last 30 minutes, and the run was not queued, held, parked or stalled since, nor back at work from the queue since (workflow_run_activity.activity_superseded_by)';
