-- Runs that owed an answer and ended (failed or canceled) without one, for the Needs you list.
--
-- workflow_runs_unanswered waits 30 minutes, leaves out canceled runs and keeps a steered run until
-- the run it went to answers. An ended run will never answer by itself, so it is listed at once,
-- canceled runs included, until someone answers it, retries it (a retry links itself through
-- retried_from_run_id and steers the request to the new run) or dismisses it (a not_needed
-- resolution with its reason). Any resolution takes it off: steered, not_needed or legacy.
CREATE VIEW workflow_runs_ended_unanswered WITH (security_invoker = true) AS
SELECT r.id, r.account_id, r.workflow_id, r.host, r.title, r.status, r.error, r.requested_at, r.finished_at,
       r.orchestrator_id = '' AND r.project_agent_id = '' AS nothing_ran
FROM workflow_runs r
JOIN workflow_run_answer_status st ON st.id = r.id
WHERE r.answer_expected
  AND r.status IN ('failed', 'canceled')
  AND st.answered_at IS NULL
  AND st.resolution IS NULL
  AND NOT EXISTS (SELECT 1 FROM workflow_runs x WHERE x.retried_from_run_id = r.id);
COMMENT ON VIEW workflow_runs_ended_unanswered IS 'Runs that expected an answer and ended failed or canceled with no checked answer, no answer resolution (steered, not needed, legacy) and no retry: the Needs you list offers Retry (failed runs) and Dismiss (records not_needed with a reason). nothing_ran: no agent started.';
