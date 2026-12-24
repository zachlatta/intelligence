-- Host queue priority ordering (6 tiers), per-schedule queue order setting, and persisted
-- priority reason so each run page explains why the run went first.
-- Zero-downtime compatible: new columns have safe defaults, workflow_run_queue preserves its
-- exact column list, and workflow_run_queue_priority exposes tier and reason details.

ALTER TABLE workflow_schedules
    ADD COLUMN IF NOT EXISTS queue_priority text NOT NULL DEFAULT 'scheduled'
    CHECK (queue_priority IN ('scheduled', 'normal'));
COMMENT ON COLUMN workflow_schedules.queue_priority IS
    'Queue order for runs started by this schedule: scheduled (default; ahead of resumed and new runs, still obeying host capacity checks) or normal (back in line by normal age, for background or audit schedules)';

ALTER TABLE workflow_runs
    ADD COLUMN IF NOT EXISTS queue_priority_reason text NOT NULL DEFAULT '';
COMMENT ON COLUMN workflow_runs.queue_priority_reason IS
    'Why this run was prioritized in its host queue (started_by_hand, immediate, approved_signoff, landing, watch, scheduled, resumed, fairness, or normal)';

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
    s.queue_priority
FROM workflow_schedules s
JOIN workflows w ON w.id = s.workflow_id
LEFT JOIN LATERAL (SELECT f.outcome, f.slot, f.reason FROM workflow_schedule_firings f
    WHERE f.schedule_id = s.id ORDER BY f.created_at DESC, f.id DESC LIMIT 1) lf ON true
LEFT JOIN LATERAL (SELECT r.id, r.status FROM workflow_runs r
    WHERE r.schedule_id = s.id ORDER BY r.created_at DESC LIMIT 1) lr ON true;

CREATE OR REPLACE VIEW workflow_run_queue_priority WITH (security_invoker = true) AS
WITH ranked AS (
    SELECT r.id AS run_id, r.account_id, r.host, r.workflow_id,
           coalesce(
               nullif(r.task_summary, ''),
               (SELECT nullif(btrim(p.summary), '') FROM workflow_proposals p WHERE p.started_run_id = r.id ORDER BY p.created_at DESC, p.id DESC LIMIT 1),
               r.title
           ) AS title,
           r.queue_reason,
           coalesce(r.resume_queued_at, r.created_at) AS queued_at,
           r.priority,
           CASE
               WHEN r.started_by_hand THEN 1
               WHEN r.priority = 'immediate' THEN 2
               WHEN coalesce(v.definition->'steps'->r.step->>'id', '') = 'watch'
                    OR coalesce(v.definition->'steps'->r.step->>'id', '') LIKE 'watch-%'
                    OR lower(coalesce(v.definition->'steps'->r.step->>'title', '')) ~ '\mwatch\M'
                    OR EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'landed')
                    OR coalesce(v.definition->'steps'->r.step->>'id', '') = 'land'
                    OR coalesce(v.definition->'steps'->r.step->>'id', '') LIKE 'land-%'
                    OR EXISTS (SELECT 1 FROM repo_land_requests lr WHERE lr.run_id = r.id AND lr.status IN ('waiting', 'landing'))
                    OR EXISTS (SELECT 1 FROM land_approvals la WHERE la.run_id = r.id)
                    OR EXISTS (
                        SELECT 1 FROM workflow_run_events e
                        WHERE e.run_id = r.id AND e.kind = 'signoff_approved'
                          AND NOT EXISTS (SELECT 1 FROM signoff_changes c WHERE c.run_id = r.id AND c.approved_event_id = e.id AND c.hold_state IN ('waiting', 'broken', 'withdrawn'))
                          AND NOT EXISTS (SELECT 1 FROM workflow_run_events e2 WHERE e2.run_id = r.id AND e2.kind = 'back' AND e2.id > e.id)
                    ) THEN 3
               WHEN r.schedule_id IS NOT NULL AND coalesce(ws.queue_priority, 'scheduled') = 'scheduled' THEN 4
               WHEN r.resume_queued_at IS NOT NULL
                    OR r.workspace_id <> ''
                    OR r.orchestrator_id <> ''
                    OR r.project_agent_id <> ''
                    OR r.step > 0
                    OR EXISTS (SELECT 1 FROM workflow_run_host_moves hm WHERE hm.run_id = r.id AND hm.kind = 'reschedule') THEN 5
               ELSE 6
           END AS queue_tier,
           CASE
               WHEN r.started_by_hand THEN 'started_by_hand'
               WHEN r.priority = 'immediate' THEN 'immediate'
               WHEN coalesce(v.definition->'steps'->r.step->>'id', '') = 'watch'
                    OR coalesce(v.definition->'steps'->r.step->>'id', '') LIKE 'watch-%'
                    OR lower(coalesce(v.definition->'steps'->r.step->>'title', '')) ~ '\mwatch\M'
                    OR EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'landed') THEN 'watch'
               WHEN coalesce(v.definition->'steps'->r.step->>'id', '') = 'land'
                    OR coalesce(v.definition->'steps'->r.step->>'id', '') LIKE 'land-%'
                    OR EXISTS (SELECT 1 FROM repo_land_requests lr WHERE lr.run_id = r.id AND lr.status IN ('waiting', 'landing')) THEN 'landing'
               WHEN EXISTS (SELECT 1 FROM land_approvals la WHERE la.run_id = r.id)
                    OR EXISTS (
                        SELECT 1 FROM workflow_run_events e
                        WHERE e.run_id = r.id AND e.kind = 'signoff_approved'
                          AND NOT EXISTS (SELECT 1 FROM signoff_changes c WHERE c.run_id = r.id AND c.approved_event_id = e.id AND c.hold_state IN ('waiting', 'broken', 'withdrawn'))
                          AND NOT EXISTS (SELECT 1 FROM workflow_run_events e2 WHERE e2.run_id = r.id AND e2.kind = 'back' AND e2.id > e.id)
                    ) THEN 'approved_signoff'
               WHEN r.schedule_id IS NOT NULL AND coalesce(ws.queue_priority, 'scheduled') = 'scheduled' THEN 'scheduled'
               WHEN r.resume_queued_at IS NOT NULL
                    OR r.workspace_id <> ''
                    OR r.orchestrator_id <> ''
                    OR r.project_agent_id <> ''
                    OR r.step > 0
                    OR EXISTS (SELECT 1 FROM workflow_run_host_moves hm WHERE hm.run_id = r.id AND hm.kind = 'reschedule') THEN 'resumed'
               ELSE 'normal'
           END AS queue_priority_reason
    FROM workflow_runs r
    JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
    LEFT JOIN workflow_schedules ws ON ws.id = r.schedule_id
    WHERE r.status = 'queued' OR r.start_retry_queued
)
SELECT run_id, account_id, host, workflow_id, title,
       row_number() OVER (PARTITION BY host ORDER BY queue_tier, queued_at, run_id) AS position,
       queue_reason, queued_at, priority, queue_tier, queue_priority_reason
FROM ranked;

COMMENT ON VIEW workflow_run_queue_priority IS
    'Queued workflow runs and due start retries per host in 6-tier priority order, including queue_tier (1..6) and queue_priority_reason';

CREATE OR REPLACE VIEW workflow_run_queue WITH (security_invoker = true) AS
SELECT run_id, account_id, host, workflow_id, title, position, queue_reason, queued_at, priority
FROM workflow_run_queue_priority;
