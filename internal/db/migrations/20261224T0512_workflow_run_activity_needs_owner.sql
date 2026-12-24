-- workflow_run_activity also says whether the run waits on its owner (workflow_run_wait_status's
-- needs_owner, last), so that a page showing a run's activity and its wait reads the run's wait once.
CREATE OR REPLACE VIEW workflow_run_activity WITH (security_invoker = true) AS
SELECT r.id AS run_id,
       r.account_id,
       ws.waiting_on AS activity_waiting_on,
       CASE WHEN ws.waiting_on <> '' OR
           (r.activity_eta_estimated AND r.activity_eta <= now())
           THEN NULL ELSE r.activity_eta END AS activity_eta,
       r.activity_eta_estimated AND ws.waiting_on = '' AND r.activity_eta > now()
           AS activity_eta_estimated,
       ws.needs_owner
FROM workflow_runs r
JOIN workflow_run_wait_status ws ON ws.run_id = r.id;
COMMENT ON VIEW workflow_run_activity IS 'Display-safe activity ETA and effective waiting-on target: reflects bot ownership and safety fallbacks; hides waits and expired server estimates. needs_owner says whether the run waits on its owner.';
