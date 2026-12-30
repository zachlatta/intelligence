-- The machine each run is assigned to, as people see it: "auto" while any may take it, and a name only
-- when it needs that one. workflow_runs.host always names one, as each run waits in some host's queue,
-- so a run nobody named a machine for looked as if it had one. Computed as it is read: a run that is
-- moved, named, set to auto, taken or canceled needs no other write.
CREATE VIEW workflow_run_assigned_hosts WITH (security_invoker = true) AS
SELECT r.id AS run_id, r.account_id,
       CASE
           -- V2: it has no host until the pool scheduler places it
           WHEN r.runtime = 'container' THEN CASE
               WHEN r.host <> '' THEN r.host
               WHEN r.host_auto THEN 'auto'
               ELSE coalesce((SELECT p.affinity FROM run_placements p WHERE p.run_id = r.id), '') END
           -- the host it is on took it, or a fixed action ran there
           WHEN r.fixed_action <> '' OR r.launched_at IS NOT NULL OR r.workspace_id <> ''
               OR r.start_retry_queued OR r.start_retry_at IS NOT NULL OR r.resume_queued_at IS NOT NULL THEN r.host
           WHEN r.status IN ('canceled', 'failed') AND (r.dequeued_at IS NOT NULL OR r.project_command IS NOT NULL
               OR r.project_agent_id <> '' OR r.orchestrator_id <> '') THEN r.host
           WHEN r.status NOT IN ('queued', 'waiting_dependency', 'dependency_blocked', 'canceled', 'failed') THEN r.host
           -- not begun: the queue may move it at once (unbegunSQL and mayOverflowSQL, internal/workflow/placement.go)
           WHEN r.host_auto THEN 'auto'
           WHEN r.host_named IS FALSE AND NOT r.started_by_hand AND r.step = 0 AND r.burst_barred <> 'returned'
               AND NOT EXISTS (SELECT 1 FROM workflow_run_host_moves m WHERE m.run_id = r.id AND m.kind = 'reschedule') THEN 'auto'
           ELSE r.host
       END AS assigned_host
FROM workflow_runs r;

COMMENT ON VIEW workflow_run_assigned_hosts IS 'The machine each workflow run is assigned to, as the pages show it';
COMMENT ON COLUMN workflow_run_assigned_hosts.assigned_host IS
    'auto while any host with room may take the run (nobody named one, and none has begun it, also when it ended so), and for a V2 run for any host that is on none now; else the host it was named for or began on. Empty for a V2 run whose named host is no longer recorded';
COMMENT ON COLUMN workflow_runs.host IS
    'The host the run is on, or whose queue it waits in, which the queue may change while nobody named one: workflow_run_assigned_hosts says whether it is assigned to this one or to auto. Empty for a V2 run not placed yet';

-- Each queued run's place in the line of the host it is assigned to. The runs for auto wait in several
-- hosts' queues, and V2's in the pool, but are one line, so each has a place of its own in it.
CREATE VIEW workflow_run_assigned_queue WITH (security_invoker = true) AS
SELECT q.run_id, q.account_id, q.assigned_host, q.title,
       CASE WHEN q.assigned_host = 'auto'
           THEN row_number() OVER (PARTITION BY q.account_id, q.assigned_host = 'auto' ORDER BY q.queue_tier, q.queued_at, q.run_id)
           ELSE row_number() OVER (PARTITION BY q.account_id, coalesce(nullif(q.host, ''), q.assigned_host) ORDER BY q.queue_tier, q.queued_at, q.run_id)
       END AS position,
       q.queue_reason, q.queued_at, q.queue_tier, q.queue_priority_reason
FROM (SELECT p.*, (SELECT a.assigned_host FROM workflow_run_assigned_hosts a WHERE a.run_id = p.run_id) AS assigned_host
      FROM workflow_run_queue_priority p) q;

COMMENT ON VIEW workflow_run_assigned_queue IS
    'Queued workflow runs and due start retries, each with its place in the line of the host it is assigned to, as the pages show it (workflow_run_queue_priority has the place in each host''s own queue)';
COMMENT ON COLUMN workflow_run_assigned_queue.position IS
    'Its place, 1 first, by priority tier and then age: for auto among all runs any host may take; for a named host among all runs that wait there, so those any host may take that wait there count too';
