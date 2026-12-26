-- A change of only a schedule's host that a host key asks for waits beside the schedule, as a change
-- of only its model does. It is not a new version of the schedule (workflow_schedules_count_revision)
-- until it is approved.
ALTER TABLE workflow_schedules ADD COLUMN pending_host jsonb;
COMMENT ON COLUMN workflow_schedules.pending_host IS
    'A change of only the host that a host key asked for on an approved schedule: {host, why, by, at}, host as in the host column (empty for none, auto, or a host). The schedule keeps firing where it was approved to until a browser approves it; NULL when none waits';
COMMENT ON COLUMN workflow_schedules.host IS
    'The host its runs start on and wait for, by name; auto for any with room; empty for the one with the most room';

-- As 20261224T2042 made it, with that change and the schedule's version, which together name what an
-- approval saw.
CREATE OR REPLACE VIEW workflow_schedule_status WITH (security_invoker = true) AS
SELECT s.id, s.account_id, s.name, s.status, s.workflow_id, w.name AS workflow_name,
    s.cron, s.timezone, s.every_seconds, s.run_at, s.host, s.repo, s.overlap,
    s.next_fire_at, s.last_fired_at, s.fired_count, s.max_runs, s.expires_at,
    s.approved_at, s.created_by, s.source, s.end_reason,
    lf.outcome AS last_outcome, lf.slot AS last_slot, lf.reason AS last_reason,
    lr.id AS last_run_id, lr.status AS last_run_status,
    (SELECT count(*) FROM workflow_runs r WHERE r.schedule_id = s.id
        AND r.status NOT IN ('succeeded', 'failed', 'canceled')) AS live_runs,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'started') AS started,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'skipped') AS skipped,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'missed') AS missed,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'refused') AS refused,
    s.queue_priority,
    s.runs_may_end,
    s.orchestrator_provider, s.orchestrator_model, s.orchestrator_thinking, s.orchestrator_model_group,
    s.pending_model, s.updated_at,
    s.pending_host, s.revision
FROM workflow_schedules s
JOIN workflows w ON w.id = s.workflow_id
LEFT JOIN LATERAL (SELECT f.outcome, f.slot, f.reason FROM workflow_schedule_firings f
    WHERE f.schedule_id = s.id ORDER BY f.created_at DESC, f.id DESC LIMIT 1) lf ON true
LEFT JOIN LATERAL (SELECT r.id, r.status FROM workflow_runs r
    WHERE r.schedule_id = s.id ORDER BY r.created_at DESC LIMIT 1) lr ON true;
